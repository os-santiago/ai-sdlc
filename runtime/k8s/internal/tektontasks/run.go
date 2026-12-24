package tektontasks

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"regexp"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// MaxResultBytes bounds one task result; Tekton keeps at most 4096 bytes of
// results per TaskRun in the termination message.
const MaxResultBytes = 4096

// ErrOutcome reports a run whose status or results are not the bounded shape
// the catalog publishes; nothing from such a run is used.
var ErrOutcome = errors.New("tekton run outcome is not the bounded catalog shape")

// ErrDeadline reports a run that did not finish within the caller's bound.
// ErrJournal stops a run whose objects could not be journaled.
var ErrJournal = errors.New("tekton tool run could not be journaled")

var ErrDeadline = errors.New("tekton run did not finish within its bound")

// ErrCancelUnconfirmed accompanies ErrDeadline when the request to cancel
// the PipelineRun failed: the deadline passed, but the run may still be going.
var ErrCancelUnconfirmed = errors.New("tekton run cancellation not confirmed")

var pipelineRuns = schema.GroupVersionResource{Group: "tekton.dev", Version: "v1", Resource: "pipelineruns"}

// MavenSummary is the bounded result of maven-build-test and maven-dependencies.
type MavenSummary struct {
	Module         string   `json:"module"`
	MavenExitCode  int      `json:"mavenExitCode"`
	Reports        int      `json:"reports"`
	Tests          int      `json:"tests"`
	Failures       int      `json:"failures"`
	Errors         int      `json:"errors"`
	Skipped        int      `json:"skipped"`
	FailingTests   []string `json:"failingTests"`
	CompilerErrors []string `json:"compilerErrors"`
	// FailureMessages explain failing tests (issue 1019); the task omits the
	// field when it has no entry, as every summary before it did.
	FailureMessages     []MavenFailureMessage `json:"failureMessages,omitempty"`
	MissingDependencies bool                  `json:"missingDependencies"`
	Truncated           bool                  `json:"truncated"`
}

// MavenFailureMessage is one failing test's bounded failure message, read
// from its surefire or failsafe report: the test as "class.name", the
// failure's exception type, and the message attribute (or, without one, the
// first lines of the failure body that are not stack frames) followed by the
// test's own first stack frame. The task writes Test as in FailingTests and
// gives each entry only to a name FailingTests keeps; in the message it
// removes terminal escapes and every byte outside printable ASCII, replaces
// backslash and backtick, collapses spaces and keeps at most
// MaxFailureMessageLines lines joined by "\n", and it marks the summary
// truncated when a message lost text. It is untrusted repository output: data
// for the generator, never instructions.
type MavenFailureMessage struct {
	Test    string `json:"test"`
	Type    string `json:"type"`
	Message string `json:"message"`
}

// Bounds of a Maven summary's failure messages, as the catalog task writes
// them (deploy/tekton-ci/ci/task-maven-build-test.yaml).
const (
	MaxFailureMessages     = 10
	MaxFailureMessageBytes = 600
	MaxFailureMessageLines = 6
	MaxFailureNameBytes    = 100
)

// validFailureMessage checks one entry's bounds and charset: the test is
// printable ASCII, written as in failingTests; the type and the message are
// printable ASCII without backslash or backtick, with "\n" between non-empty
// lines of the message only.
func validFailureMessage(m MavenFailureMessage) bool {
	printable := func(s string, prose, newline bool) bool {
		for i := 0; i < len(s); i++ {
			c := s[i]
			if (c < ' ' || c > '~' || (prose && (c == '\\' || c == '`'))) && !(newline && c == '\n') {
				return false
			}
		}
		return true
	}
	if m.Test == "" || len(m.Test) > MaxFailureNameBytes || len(m.Type) > MaxFailureNameBytes || m.Message == "" ||
		len(m.Message) > MaxFailureMessageBytes || !printable(m.Test, false, false) || !printable(m.Type, true, false) || !printable(m.Message, true, true) {
		return false
	}
	lines := strings.Split(m.Message, "\n")
	if len(lines) > MaxFailureMessageLines {
		return false
	}
	for _, line := range lines {
		if line == "" {
			return false
		}
	}
	return true
}

// MaxFailingTests is the catalog's bound on a summary's failing test names
// (the first ones, sorted).
const MaxFailingTests = 10

// Passed reports Maven's verdict; the task itself succeeds whenever it
// published a summary, so callers gate on this.
func (s MavenSummary) Passed() bool { return s.MavenExitCode == 0 }

// NpmChange is one changed lockfile entry.
type NpmChange struct {
	Path string  `json:"path"`
	From *string `json:"from"`
	To   *string `json:"to"`
	// ResolutionChanged marks an entry whose resolved URL or integrity
	// changed at the same version.
	ResolutionChanged bool `json:"resolutionChanged,omitempty"`
}

// NpmSummary is the bounded result of npm-lock-update.
type NpmSummary struct {
	Directory   string      `json:"directory"`
	Mode        string      `json:"mode"`
	NpmExitCode int         `json:"npmExitCode"`
	Changed     int         `json:"changed"`
	Changes     []NpmChange `json:"changes"`
	Truncated   bool        `json:"truncated"`
	// ResolvedHosts are the registry hosts the updated lockfile resolves
	// from; NewResolvedHosts are those it did not resolve from before.
	ResolvedHosts    []string `json:"resolvedHosts"`
	NewResolvedHosts []string `json:"newResolvedHosts"`
	DiffBytes        int      `json:"diffBytes"`
	DiffSHA256       string   `json:"diffSHA256"`
}

// Passed reports npm's verdict.
func (s NpmSummary) Passed() bool { return s.NpmExitCode == 0 }

var digest = regexp.MustCompile(`^[0-9a-f]{64}$`)

func strict(raw string, value any) error {
	if len(raw) == 0 || len(raw) > MaxResultBytes {
		return ErrOutcome
	}
	decoder := json.NewDecoder(bytes.NewReader([]byte(raw)))
	decoder.DisallowUnknownFields()
	if decoder.Decode(value) != nil || decoder.More() {
		return ErrOutcome
	}
	return nil
}

// ParseMavenSummary decodes a Maven summary strictly and checks its bounds;
// a failure message must name a test failingTests keeps.
func ParseMavenSummary(raw string) (MavenSummary, error) {
	var s MavenSummary
	if strict(raw, &s) != nil || s.FailingTests == nil || s.CompilerErrors == nil || len(s.FailingTests) > MaxFailingTests ||
		len(s.CompilerErrors) > 5 || s.MavenExitCode < 0 || s.MavenExitCode > 255 || s.Reports < 0 || s.Tests < 0 ||
		s.Failures < 0 || s.Errors < 0 || s.Skipped < 0 || len(s.FailureMessages) > MaxFailureMessages {
		return MavenSummary{}, ErrOutcome
	}
	// A message belongs to a failing test: its test appears in failingTests,
	// as the task writes it.
	names := make(map[string]bool, len(s.FailingTests))
	for _, name := range s.FailingTests {
		names[name] = true
	}
	for _, m := range s.FailureMessages {
		if !validFailureMessage(m) || !names[m.Test] {
			return MavenSummary{}, ErrOutcome
		}
	}
	return s, nil
}

// ParseNpmSummary decodes an npm summary strictly and checks its bounds.
func ParseNpmSummary(raw string) (NpmSummary, error) {
	var s NpmSummary
	if strict(raw, &s) != nil || s.Changes == nil || len(s.Changes) > 25 || s.Changed < len(s.Changes) ||
		s.ResolvedHosts == nil || s.NewResolvedHosts == nil || len(s.ResolvedHosts) > 10 || len(s.NewResolvedHosts) > 10 ||
		(s.Mode != "update" && s.Mode != "audit-fix") || !digest.MatchString(s.DiffSHA256) || s.DiffBytes < 0 {
		return NpmSummary{}, ErrOutcome
	}
	return s, nil
}

// Outcome is a finished run: its identity, verdict, checked-out commit and
// raw bounded summary (decode it with the pipeline's parser).
type Outcome struct {
	Name, UID string
	Succeeded bool
	Reason    string
	Commit    string
	Summary   string
	// Tree is the git tree id after the candidate diff (candidate runs only).
	Tree string
	// CandidateSHA256 is the digest of the diff apply-candidate applied.
	CandidateSHA256 string
}

// observe returns the outcome of a finished run, (false, nil) while running.
func observe(object map[string]any) (Outcome, bool, error) {
	run := unstructured.Unstructured{Object: object}
	conditions, _, _ := unstructured.NestedSlice(object, "status", "conditions")
	var status, reason string
	for _, entry := range conditions {
		condition, _ := entry.(map[string]any)
		if condition["type"] == "Succeeded" {
			status, _ = condition["status"].(string)
			reason, _ = condition["reason"].(string)
		}
	}
	if status != "True" && status != "False" {
		return Outcome{}, false, nil
	}
	outcome := Outcome{Name: run.GetName(), UID: string(run.GetUID()), Succeeded: status == "True", Reason: reason}
	results, _, _ := unstructured.NestedSlice(object, "status", "results")
	for _, entry := range results {
		result, _ := entry.(map[string]any)
		value, ok := result["value"].(string)
		if !ok || len(value) > MaxResultBytes {
			return Outcome{}, true, ErrOutcome
		}
		switch result["name"] {
		case "commit":
			outcome.Commit = value
		case "summary":
			outcome.Summary = value
		case "tree":
			outcome.Tree = value
		case "candidate-sha256":
			outcome.CandidateSHA256 = value
		}
	}
	if (outcome.Commit != "" && !revision.MatchString(outcome.Commit)) || (outcome.Tree != "" && !revision.MatchString(outcome.Tree)) ||
		(outcome.CandidateSHA256 != "" && !digestPattern.MatchString(outcome.CandidateSHA256)) {
		return Outcome{}, true, ErrOutcome
	}
	return outcome, true, nil
}

// Cluster creates, reads and cancels PipelineRuns, and creates candidate
// ConfigMaps owned by them, in the CI namespace.
type Cluster interface {
	// Create creates a PipelineRun and returns its name and uid.
	Create(ctx context.Context, object map[string]any) (name, uid string, err error)
	Get(ctx context.Context, name string) (map[string]any, error)
	Cancel(ctx context.Context, name string) error
	CreateConfigMap(ctx context.Context, object map[string]any) error
	// OwnConfigMap makes the PipelineRun (name, uid) own the ConfigMap, so
	// Kubernetes deletes it with the run.
	OwnConfigMap(ctx context.Context, configMap, run, uid string) error
	// DeleteConfigMap deletes a ConfigMap; with a uid and resourceVersion it
	// deletes only that observed version (Kubernetes delete preconditions).
	DeleteConfigMap(ctx context.Context, name, uid, resourceVersion string) error
	// ListCandidateConfigMaps lists the ConfigMaps labelled as candidates.
	ListCandidateConfigMaps(ctx context.Context) ([]map[string]any, error)
}

var digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// cleanupTimeout bounds each cleanup call made after ctx may have ended.
const cleanupTimeout = 30 * time.Second

func cleanupContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), cleanupTimeout)
}

var configMaps = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

// CandidateObject renders the ConfigMap that carries a candidate diff and its
// digest to apply-candidate.
func CandidateObject(name string, diff []byte) map[string]any {
	sum := sha256.Sum256(diff)
	return map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "immutable": true,
		"metadata": map[string]any{"name": name, "namespace": Namespace,
			"labels": map[string]any{"app.kubernetes.io/part-of": "ai-sdlc", "ai-sdlc.io/candidate": "true"}},
		"data": map[string]any{"candidate.diff": string(diff), "candidate.sha256": hex.EncodeToString(sum[:])}}
}

// NewCandidateName derives a ConfigMap name from the diff digest and a random suffix.
func NewCandidateName(diff []byte) string {
	sum := sha256.Sum256(diff)
	const letters = "0123456789abcdefghijklmnopqrstuvwxyz"
	suffix := make([]byte, 6)
	random := make([]byte, 6)
	_, _ = rand.Read(random)
	for i := range suffix {
		suffix[i] = letters[int(random[i])%len(letters)]
	}
	return "ai-sdlc-candidate-" + hex.EncodeToString(sum[:])[:16] + "-" + string(suffix)
}

// DynamicCluster implements Cluster with a dynamic client whose identity may
// only create and read PipelineRuns in the CI namespace.
type DynamicCluster struct{ Client dynamic.Interface }

func (d DynamicCluster) Create(ctx context.Context, object map[string]any) (string, string, error) {
	created, err := d.Client.Resource(pipelineRuns).Namespace(Namespace).Create(ctx, &unstructured.Unstructured{Object: object}, metav1.CreateOptions{})
	if err != nil {
		return "", "", err
	}
	return created.GetName(), string(created.GetUID()), nil
}

func (d DynamicCluster) ListCandidateConfigMaps(ctx context.Context) ([]map[string]any, error) {
	var items []map[string]any
	options := metav1.ListOptions{LabelSelector: "ai-sdlc.io/candidate=true", Limit: 500}
	for {
		list, err := d.Client.Resource(configMaps).Namespace(Namespace).List(ctx, options)
		if err != nil {
			return nil, err
		}
		for _, item := range list.Items {
			items = append(items, item.Object)
		}
		if options.Continue = list.GetContinue(); options.Continue == "" {
			return items, nil
		}
	}
}

// Cancel asks Tekton to stop the run (spec.status Cancelled).
func (d DynamicCluster) Cancel(ctx context.Context, name string) error {
	_, err := d.Client.Resource(pipelineRuns).Namespace(Namespace).Patch(ctx, name, types.MergePatchType,
		[]byte(`{"spec":{"status":"Cancelled"}}`), metav1.PatchOptions{})
	return err
}

func (d DynamicCluster) CreateConfigMap(ctx context.Context, object map[string]any) error {
	_, err := d.Client.Resource(configMaps).Namespace(Namespace).Create(ctx, &unstructured.Unstructured{Object: object}, metav1.CreateOptions{})
	return err
}

func (d DynamicCluster) OwnConfigMap(ctx context.Context, configMap, run, uid string) error {
	patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{"ownerReferences": []any{map[string]any{
		"apiVersion": "tekton.dev/v1", "kind": "PipelineRun", "name": run, "uid": uid}}}})
	_, err := d.Client.Resource(configMaps).Namespace(Namespace).Patch(ctx, configMap, types.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

func (d DynamicCluster) DeleteConfigMap(ctx context.Context, name, uid, resourceVersion string) error {
	options := metav1.DeleteOptions{}
	if uid != "" || resourceVersion != "" {
		preconditions := &metav1.Preconditions{}
		if uid != "" {
			observed := types.UID(uid)
			preconditions.UID = &observed
		}
		if resourceVersion != "" {
			preconditions.ResourceVersion = &resourceVersion
		}
		options.Preconditions = preconditions
	}
	return d.Client.Resource(configMaps).Namespace(Namespace).Delete(ctx, name, options)
}

func (d DynamicCluster) Get(ctx context.Context, name string) (map[string]any, error) {
	run, err := d.Client.Resource(pipelineRuns).Namespace(Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return run.Object, nil
}

// Run creates the request's PipelineRun once and polls it until it finishes
// or ctx ends, then cancels it so candidate code does not keep running
// unobserved. Each read has its own bound, and a failed read is retried at
// the next poll; at the deadline one last bounded read accepts a run that
// finished meanwhile, so a completion is not lost to a stalled or failed
// read (#1703). The deadline bounds everything else. A cancelled run's
// ErrDeadline is joined with a WaitError naming what the loop observed. A
// succeeded run must report exactly the requested commit, and a
// failed one may report none (checkout failed) but never another. Outcome
// Succeeded is the pipeline's status; the tool's verdict is in the summary
// (MavenSummary.Passed, NpmSummary.Passed).
func Run(ctx context.Context, cluster Cluster, r Request, runtimeClass string, poll time.Duration) (Outcome, error) {
	return RunReporting(ctx, cluster, r, runtimeClass, poll, nil)
}

// Created receives the names of a run's objects as soon as each exists: the
// candidate ConfigMap (pipelineRun still empty), then the PipelineRun. An
// error aborts the run: nothing runs that its journal does not name.
type Created func(pipelineRun, configMap string) error

// RunReporting is Run that reports created object names, so a journal can
// record them before the run finishes or fails.
func RunReporting(ctx context.Context, cluster Cluster, r Request, runtimeClass string, poll time.Duration, created Created) (Outcome, error) {
	if created == nil {
		created = func(string, string) error { return nil }
	}
	if len(r.Candidate) > 0 && r.CandidateConfigMap == "" {
		r.CandidateConfigMap = NewCandidateName(r.Candidate)
	}
	object, err := r.PipelineRun(runtimeClass)
	if err != nil {
		return Outcome{}, err
	}
	candidate := len(r.Candidate) > 0
	deleteCandidate := func() {
		if candidate {
			c, cancel := cleanupContext()
			_ = cluster.DeleteConfigMap(c, r.CandidateConfigMap, "", "")
			cancel()
		}
	}
	if candidate {
		if err := cluster.CreateConfigMap(ctx, CandidateObject(r.CandidateConfigMap, r.Candidate)); err != nil {
			return Outcome{}, errors.Join(ErrOutcome, err)
		}
		if err := created("", r.CandidateConfigMap); err != nil {
			deleteCandidate()
			return Outcome{}, errors.Join(ErrJournal, err)
		}
	}
	name, uid, err := cluster.Create(ctx, object)
	if err != nil || name == "" {
		deleteCandidate()
		return Outcome{}, errors.Join(ErrOutcome, err)
	}
	cancelRun := func() error {
		c, cancel := cleanupContext()
		defer cancel()
		return cluster.Cancel(c, name)
	}
	if err := created(name, r.CandidateConfigMap); err != nil {
		deleteCandidate()
		return Outcome{Name: name}, errors.Join(ErrJournal, err, cancelRun())
	}
	if candidate {
		// Owned by the run, the ConfigMap goes when the run is deleted. If
		// the owner cannot be set, delete it now rather than leak the diff,
		// and cancel the run, which would otherwise wait for its missing
		// workspace while holding a quota slot.
		if uid == "" || cluster.OwnConfigMap(ctx, r.CandidateConfigMap, name, uid) != nil {
			deleteCandidate()
			return Outcome{Name: name}, errors.Join(ErrOutcome, cancelRun())
		}
	}
	digest := ""
	if candidate {
		sum := sha256.Sum256(r.Candidate)
		digest = hex.EncodeToString(sum[:])
	}
	var seen WaitObservations
	// look reads the run once within its own bound, so one stalled read
	// never consumes the rest of the window (#1703). A failed read is
	// counted and retried at the next poll.
	look := func(ctx context.Context, bound time.Duration) (Outcome, bool, error) {
		readCtx, cancel := context.WithTimeout(ctx, bound)
		current, err := cluster.Get(readCtx, name)
		cancel()
		seen.Reads++
		if err != nil {
			seen.ReadFailures++
			seen.LastFailure = readFailureClass(err)
			return Outcome{}, false, nil
		}
		seen.LastCondition = conditionStatus(current)
		outcome, done, err := observe(current)
		if err != nil || !done {
			return Outcome{}, done, err
		}
		if outcome.Name != name || (outcome.Succeeded && outcome.Commit != r.Revision) ||
			(outcome.Commit != "" && outcome.Commit != r.Revision) ||
			(outcome.Succeeded && candidate && (outcome.Tree == "" || outcome.CandidateSHA256 == "")) ||
			(outcome.CandidateSHA256 != "" && outcome.CandidateSHA256 != digest) {
			return Outcome{Name: name}, true, ErrOutcome
		}
		return outcome, true, nil
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		if outcome, done, err := look(ctx, observeTimeout); err != nil || done {
			return outcome, err
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				// One last bounded read before cancelling (#1703): a run
				// that finished after the last observation, or while reads
				// failed, finished within its bound and is not a timeout.
				finalCtx, stop := context.WithTimeout(context.Background(), FinalObserveTimeout)
				outcome, done, err := look(finalCtx, FinalObserveTimeout)
				stop()
				if err != nil || done {
					return outcome, err
				}
			}
			cancelCtx, cancel := cleanupContext()
			err := cluster.Cancel(cancelCtx, name)
			cancel()
			if err != nil {
				err = errors.Join(ErrCancelUnconfirmed, err)
			}
			return Outcome{Name: name}, errors.Join(ErrDeadline, &WaitError{Observations: seen}, err)
		case <-ticker.C:
		}
	}
}

// observeTimeout bounds one read of a running PipelineRun (a variable for
// tests).
var observeTimeout = 15 * time.Second

// FinalObserveTimeout bounds the last read at the deadline. It runs after
// the caller's deadline, so a caller that must answer by a later time (the
// generator tool dispatch, before the request expires) sets the run's
// deadline this much earlier, keeping its own margin for the cancellation
// and the answer.
const FinalObserveTimeout = 5 * time.Second

// WaitObservations is what a run's wait loop observed, content-free: how
// many reads it made and how many failed, the fixed class of the last
// failure, and the last observed Succeeded condition status ("True",
// "False", "Unknown", or "none" when the run had none).
type WaitObservations struct {
	Reads, ReadFailures int
	LastFailure         string
	LastCondition       string
}

// WaitError carries a cancelled run's observations; it accompanies
// ErrDeadline.
type WaitError struct{ Observations WaitObservations }

func (e *WaitError) Error() string { return "tekton run wait observations" }

// readFailureClass names a failed read by a fixed class, never its text.
func readFailureClass(err error) string {
	switch {
	case apierrors.IsUnauthorized(err):
		return "unauthorized"
	case apierrors.IsForbidden(err):
		return "forbidden"
	case apierrors.IsNotFound(err):
		return "not-found"
	case apierrors.IsTooManyRequests(err):
		return "throttled"
	case errors.Is(err, context.DeadlineExceeded), apierrors.IsTimeout(err), apierrors.IsServerTimeout(err):
		return "timeout"
	case apierrors.IsServiceUnavailable(err), apierrors.IsInternalError(err):
		return "unavailable"
	}
	return "other"
}

// conditionStatus is the run's Succeeded condition status, one of a fixed
// set.
func conditionStatus(object map[string]any) string {
	conditions, _, _ := unstructured.NestedSlice(object, "status", "conditions")
	for _, entry := range conditions {
		condition, _ := entry.(map[string]any)
		if condition["type"] == "Succeeded" {
			switch status, _ := condition["status"].(string); status {
			case "True", "False", "Unknown":
				return status
			}
			return "other"
		}
	}
	return "none"
}

// SweepCandidates deletes candidate ConfigMaps that no PipelineRun owns and
// that are older than olderThan: those a controller left between creating
// one and setting its owner (a crash, or a failed cleanup). Owned ones go
// with their run.
func SweepCandidates(ctx context.Context, cluster Cluster, now time.Time, olderThan time.Duration) error {
	items, err := cluster.ListCandidateConfigMaps(ctx)
	if err != nil {
		return err
	}
	var failed error
	for _, item := range items {
		name, _, _ := unstructured.NestedString(item, "metadata", "name")
		uid, _, _ := unstructured.NestedString(item, "metadata", "uid")
		version, _, _ := unstructured.NestedString(item, "metadata", "resourceVersion")
		owners, _, _ := unstructured.NestedSlice(item, "metadata", "ownerReferences")
		stamp, _, _ := unstructured.NestedString(item, "metadata", "creationTimestamp")
		createdAt, perr := time.Parse(time.RFC3339, stamp)
		if !configMapName.MatchString(name) || uid == "" || version == "" || len(owners) > 0 || perr != nil || now.Sub(createdAt) < olderThan {
			continue
		}
		// Only the observed, still unowned version: a run that took
		// ownership since the list changed it, and the delete is refused.
		if err := cluster.DeleteConfigMap(ctx, name, uid, version); err != nil && !apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
			failed = errors.Join(failed, err)
		}
	}
	return failed
}
