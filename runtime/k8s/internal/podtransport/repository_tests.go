package podtransport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidateformat"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// VerifierNamespace is the only namespace repository test pods run in: its
// single deny-all policy is checked before every effect.
const VerifierNamespace = "ai-sdlc-verifiers"

// TestsRun is one compiled repository-tests run: its settings, its pod and
// the exact source tree it may import. It is not authority: the caller fences
// every effect with current signed ownership and a durable effect ledger.
// No method is retried; an uncertain effect fails the whole verification.
type TestsRun struct {
	resources *Resources
	run       string
	sourceSHA string
	treeSHA   string
	tree      workspacebundle.Bundle
	timeout   time.Duration
	analysis  time.Duration // the run's analysis commands, 0 without
	services  time.Duration // the longest service readiness wait, 0 without
	runs      int
	imported  bool
	tests     string // container ID of the tests container seen by Import
	format    bool   // the format run (repositorytests.RunFormat)
}

// PlanTestsRun compiles the run and checks, before any effect, that source is
// a valid bundle of exactly the pod's source revision and tree.
func PlanTestsRun(client *Client, p repositorytests.Pod, admission RuntimeClassAdmission, source []byte, expires time.Time) (*TestsRun, error) {
	if len(source) == 0 || len(source) > workspacebundle.MaxWireBytes {
		return nil, ErrTransport
	}
	bundle, err := workspacebundle.ReadVerified(bytes.NewReader(source), workspacebundle.Digest(source), p.SourceSHA)
	if err != nil {
		return nil, ErrTransport
	}
	return PlanTestsRunTree(client, p, admission, bundle, expires)
}

// PlanTestsRunTree is PlanTestsRun for a decoded tree. The run keeps tree,
// sharing its file bytes with the caller, who must not modify them, and
// encodes it only while importing: three runs over one source hold the
// source once instead of three wire encodings.
func PlanTestsRunTree(client *Client, p repositorytests.Pod, admission RuntimeClassAdmission, tree workspacebundle.Bundle, expires time.Time) (*TestsRun, error) {
	if client == nil || client.http == nil || client.config == nil || p.Namespace != VerifierNamespace || !time.Now().Before(expires) || tree.SourceSHA != p.SourceSHA {
		return nil, ErrTransport
	}
	if digest, err := tree.TreeDigest(); err != nil || digest != p.TreeSHA256 {
		return nil, ErrTransport
	}
	if _, err := workspacebundle.EncodedSize(tree); err != nil {
		return nil, ErrTransport
	}
	files := make([]workspacebundle.File, len(tree.Files))
	copy(files, tree.Files)
	tree = workspacebundle.Bundle{Version: tree.Version, SourceSHA: tree.SourceSHA, Files: files}
	w, err := repositorytests.CompilePod(p)
	if err != nil {
		return nil, ErrTransport
	}
	t := &TestsRun{resources: &Resources{client: client, binding: Binding{Namespace: p.Namespace, RuntimeClass: p.RuntimeClass, Admission: admission}, expires: expires},
		run: p.Run, sourceSHA: p.SourceSHA, treeSHA: p.TreeSHA256, tree: tree, runs: repositorytests.Repetitions(p.Run, p.Verification),
		timeout: time.Duration(p.Verification.TimeoutSeconds) * time.Second, analysis: time.Duration(repositorytests.AnalysisSeconds(p.Run, p.Verification)) * time.Second,
		services: time.Duration(p.Verification.ServiceReadySeconds()) * time.Second}
	if p.Run == repositorytests.RunFormat {
		// One result line after the formatter's two runs; no service.
		t.format, t.runs, t.analysis, t.services = true, 1, 0, 0
		t.timeout = 2 * time.Duration(p.Verification.Format.TimeoutSeconds) * time.Second
	}
	config, _ := json.Marshal(w.ConfigMap)
	pod, _ := json.Marshal(w.Pod)
	if authority.DecodeStrict(config, &t.resources.config) != nil || authority.DecodeStrict(pod, &t.resources.pod) != nil {
		return nil, ErrTransport
	}
	return t, nil
}

// Names returns the compiled settings and pod names, for the effect ledger.
func (t *TestsRun) Names() (config, pod string) {
	return t.resources.config.Name, t.resources.pod.Name
}

func (t *TestsRun) CreateConfig(ctx context.Context) (string, error) {
	if t == nil {
		return "", ErrTransport
	}
	if err := t.resources.isolation(ctx); err != nil {
		return "", createRefusal{reason: "isolation", cause: err}
	}
	return t.resources.CreateConfig(ctx)
}

func (t *TestsRun) CreatePod(ctx context.Context, configUID string) (string, error) {
	if t == nil {
		return "", ErrTransport
	}
	if err := t.resources.isolation(ctx); err != nil {
		return "", createRefusal{reason: "isolation", cause: err}
	}
	return t.resources.CreatePodObserved(ctx, configUID)
}

func (t *TestsRun) DeletePod(ctx context.Context, uid string) error {
	if t == nil {
		return ErrTransport
	}
	return t.resources.DeletePod(ctx, uid)
}

func (t *TestsRun) DeleteConfig(ctx context.Context, uid string) error {
	if t == nil {
		return ErrTransport
	}
	return t.resources.DeleteConfig(ctx, uid)
}

// RunCleanup deletes one run's acknowledged pod and settings later. It keeps
// only the client, the namespace and the two names: no tree, settings or
// pod template.
type RunCleanup struct {
	resources *Resources
}

// Cleanup returns the run's deletion handle.
func (t *TestsRun) Cleanup() RunCleanup {
	if t == nil || t.resources == nil {
		return RunCleanup{}
	}
	r := t.resources
	return RunCleanup{resources: &Resources{client: r.client, binding: Binding{Namespace: r.binding.Namespace},
		config: core.ConfigMap{ObjectMeta: meta.ObjectMeta{Name: r.config.Name}}, pod: core.Pod{ObjectMeta: meta.ObjectMeta{Name: r.pod.Name}}}}
}

// DeletePod deletes the acknowledged pod; one already gone (404, or a 409
// on the UID precondition: the name now holds another object) is deleted.
func (c RunCleanup) DeletePod(ctx context.Context, uid string) error {
	return goneIsRemoved(c.resources.DeletePod(ctx, uid))
}

// DeleteConfig deletes the acknowledged settings, as DeletePod.
func (c RunCleanup) DeleteConfig(ctx context.Context, uid string) error {
	return goneIsRemoved(c.resources.DeleteConfig(ctx, uid))
}

func goneIsRemoved(err error) error {
	if RemovalStep(err) == "delete-status-409" {
		return nil
	}
	return err
}

// testsObservation is one exact read of the pod.
type testsObservation struct {
	phase      core.PodPhase
	transfer   string // container ID of the running sidecar, or ""
	tests      string // container ID of the tests container, or ""
	testsState string // "waiting", "running" or "completed"
	// testsStarted is when the running tests container started, as the
	// kubelet reports it (whole seconds, the node's clock), or zero.
	testsStarted time.Time
}

// observe reads the pod by its compiled name and checks the exact template,
// UID and every container status: the init copy completed once, the sidecar
// never restarted, and the tests container is waiting, running or completed
// with exit code 0. Anything else (a failed run included) is an error.
func (t *TestsRun) observe(ctx context.Context, uid string) (testsObservation, error) {
	r := t.resources
	raw, status, err := r.readPod(ctx)
	if err != nil {
		return testsObservation{}, testsFailure(requestStep("observe", err), err)
	}
	if status != 200 {
		return testsObservation{}, testsFailure("observe-status", ErrTransport)
	}
	var pod core.Pod
	if authority.DecodeStrict(raw, &pod) != nil || !exactPodTemplate(pod, r.pod, uid, r.binding.Admission) || len(pod.Status.EphemeralContainerStatuses) != 0 ||
		len(pod.Status.InitContainerStatuses) > len(r.pod.Spec.InitContainers) || len(pod.Status.ContainerStatuses) > 1 {
		return testsObservation{}, testsFailure("observe-template", ErrTransport)
	}
	o := testsObservation{phase: pod.Status.Phase, testsState: "waiting"}
	if o.phase != core.PodPending && o.phase != core.PodRunning && o.phase != core.PodSucceeded {
		// With restartPolicy Never a failed tests or install-runner
		// container fails the pod in the same status update, so name it.
		detail := ""
		if o.phase == core.PodFailed {
			detail = failedPhaseDetail(pod)
		}
		return testsObservation{}, testsError{step: "observe-phase", cause: ErrTransport, detail: detail}
	}
	images := map[string]string{}
	for _, c := range append(append([]core.Container{}, r.pod.Spec.InitContainers...), r.pod.Spec.Containers...) {
		images[c.Name] = c.Image
	}
	seen := map[string]bool{}
	// A sidecar (transfer or a manifest service) that stopped before the
	// tests completed means the pod is ending without a result.
	sidecarStopped := false
	// Manifest services seen terminated, checked against the tests
	// container's end once every status is read.
	var servicesStopped []core.ContainerStatus
	var testsFinished meta.Time
	for _, s := range append(append([]core.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...) {
		pin, known := images[s.Name]
		// The role is named only from the compiled names; a name the pod
		// reports but the template lacks is "unknown", never echoed.
		role := containerUnknown
		if known {
			role = containerRole(s.Name)
		}
		if !known || seen[s.Name] || len(s.Image) > 1024 || len(s.ImageID) > 1024 {
			return testsObservation{}, containerFailure(role, conditionUnexpectedState)
		}
		if s.RestartCount != 0 || s.LastTerminationState.Terminated != nil || s.LastTerminationState.Running != nil || s.LastTerminationState.Waiting != nil {
			return testsObservation{}, containerFailure(role, restartCondition(s))
		}
		seen[s.Name] = true
		if s.ImageID != "" && (!imageIDPattern.MatchString(s.ImageID) || !imageMatchesPin(s.Image, s.ImageID, pin)) {
			return testsObservation{}, containerFailure(role, conditionImageMismatch)
		}
		// A container the runtime created but has not started is reported
		// waiting with its ID and no reason (see createdStatus); it counts
		// as waiting. Every other container with an ID has a pinned image ID.
		created := createdStatus(s)
		started := s.ContainerID != "" && !created
		if started && (!containerIDPattern.MatchString(s.ContainerID) || s.ImageID == "") {
			return testsObservation{}, containerFailure(role, conditionUnexpectedState)
		}
		waiting := created || s.State.Waiting != nil && s.State.Running == nil && s.State.Terminated == nil && s.ContainerID == "" &&
			(s.State.Waiting.Reason == "ContainerCreating" || s.State.Waiting.Reason == "PodInitializing")
		running := s.State.Running != nil && s.State.Waiting == nil && s.State.Terminated == nil && started
		completed := s.State.Terminated != nil && s.State.Running == nil && s.State.Waiting == nil && started &&
			s.State.Terminated.ExitCode == 0 && s.State.Terminated.ContainerID == s.ContainerID
		switch s.Name {
		case "install-runner":
			if !waiting && !completed && !(running && o.phase == core.PodPending) {
				return testsObservation{}, containerFailure(role, runnerCondition(role, s))
			}
		case "transfer":
			// The kubelet stops the sidecar once the tests end, possibly before
			// the phase changes; its exit then no longer matters.
			stopped := s.State.Terminated != nil && s.State.Running == nil && s.State.Waiting == nil && started
			if !waiting && !running && !stopped {
				return testsObservation{}, containerFailure(role, statusCondition(s))
			}
			if running {
				o.transfer = s.ContainerID
			} else if stopped {
				sidecarStopped = true
			}
		case "tests":
			switch {
			case running:
				o.tests, o.testsState, o.testsStarted = s.ContainerID, "running", s.State.Running.StartedAt.Time
			case completed:
				o.tests, o.testsState = s.ContainerID, "completed"
				testsFinished = s.State.Terminated.FinishedAt
			case !waiting:
				return testsObservation{}, containerFailure(role, runnerCondition(role, s))
			}
		default:
			// A manifest service (the only other compiled name): waiting,
			// running or, once the tests end, stopped by the kubelet. A
			// restart was refused above, so a service that crashed and came
			// back never serves a later repetition unnoticed.
			stopped := s.State.Terminated != nil && s.State.Running == nil && s.State.Waiting == nil && started
			if !strings.HasPrefix(s.Name, repositorytests.ServiceContainerPrefix) || (!waiting && !running && !stopped) {
				return testsObservation{}, containerFailure(role, statusCondition(s))
			}
			if stopped {
				sidecarStopped = true
				servicesStopped = append(servicesStopped, s)
			}
		}
	}
	if (o.phase == core.PodSucceeded || sidecarStopped) && o.testsState != "completed" {
		return testsObservation{}, testsFailure("observe-progress", ErrTransport)
	}
	for _, stop := range servicesStopped {
		if !kubeletStop(stop.State.Terminated, testsFinished) {
			return testsObservation{}, testsError{step: "observe-service", cause: ErrTransport, detail: containerService + ":" + statusCondition(stop)}
		}
	}
	return o, nil
}

// kubeletStop reports whether a terminated service was stopped by the
// kubelet after the tests ended, rather than dying while they ran. A service
// that crashed or was OOM-killed while the tests ran would make them fail
// fast, and in the cross run such failures would read as tests that fail on
// the old code: a false acceptance. So a stopped service counts only when it
// finished no earlier than the tests container, was not OOM-killed and exited
// as a kubelet stop does (0, or 143/137 for SIGTERM/SIGKILL). Kubernetes
// reports these times in whole seconds, so a crash in the same second as the
// tests' end with one of those exit codes is not distinguishable.
func kubeletStop(stop *core.ContainerStateTerminated, testsFinished meta.Time) bool {
	return !testsFinished.IsZero() && !stop.FinishedAt.IsZero() && !stop.FinishedAt.Before(&testsFinished) &&
		stop.Reason != "OOMKilled" && (stop.ExitCode == 0 || stop.ExitCode == 137 || stop.ExitCode == 143)
}

func (t *TestsRun) poll(ctx context.Context, uid string, deadline time.Time, done func(testsObservation) bool) (testsObservation, error) {
	ctx, cancel := context.WithDeadline(ctx, minDeadline(deadline, t.resources.expires))
	defer cancel()
	for {
		o, err := t.observe(ctx, uid)
		if err != nil {
			return testsObservation{}, err
		}
		if done(o) {
			return o, nil
		}
		select {
		case <-ctx.Done():
			return testsObservation{}, ErrTransport
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// TestsStatus is one non-blocking observation of a run's pod.
type TestsStatus struct {
	Ready     bool // the sidecar and the tests container run: import may start
	Succeeded bool // the tests container completed and the pod succeeded
}

// Status observes the pod once. Any state outside the expected progression
// (a failed container, a restart, a changed template) is an error.
func (t *TestsRun) Status(ctx context.Context, uid string) (TestsStatus, error) {
	if t == nil || !resourceUID.MatchString(uid) {
		return TestsStatus{}, testsFailure("observe-uid", ErrTransport)
	}
	o, err := t.observe(ctx, uid)
	if err != nil {
		return TestsStatus{}, err
	}
	return TestsStatus{Ready: o.phase == core.PodRunning && o.transfer != "" && o.testsState == "running", Succeeded: o.phase == core.PodSucceeded}, nil
}

// Prepare waits until the pod is ready, then imports (see Import).
func (t *TestsRun) Prepare(ctx context.Context, uid string) error {
	if t == nil || !resourceUID.MatchString(uid) || t.tests != "" {
		return ErrTransport
	}
	if _, err := t.poll(ctx, uid, time.Now().Add(repositorytests.PullSeconds*time.Second), func(o testsObservation) bool {
		return o.phase == core.PodRunning && o.transfer != "" && o.testsState == "running"
	}); err != nil {
		return err
	}
	return t.Import(ctx, uid)
}

// Import requires a ready pod (the runner is then waiting for its marker),
// imports the exact source tree through the sidecar and publishes the ready
// marker. The same sidecar and tests container instances must be observed
// before and after. It runs at most once per run.
func (t *TestsRun) Import(ctx context.Context, uid string) error {
	if t == nil || !resourceUID.MatchString(uid) || t.tests != "" || t.imported {
		return testsFailure("import-repeat", ErrTransport)
	}
	t.imported = true
	before, err := t.observe(ctx, uid)
	if err != nil {
		return importFailure("import-before", err)
	}
	if before.phase != core.PodRunning || before.transfer == "" || before.testsState != "running" {
		return testsFailure("import-before-state", ErrTransport)
	}
	// The runner waits ReadySeconds from its own start; one run's import and
	// ready share importStepsBound, and importBound keeps them inside the
	// run's window.
	ctx, cancel := context.WithDeadline(ctx, minDeadline(time.Now().Add(importStepsBound), t.resources.expires))
	defer cancel()
	session := &Session{client: t.resources.client, expected: t.resources.pod, identity: modelmailbox.Identity{Attempt: "repository-tests", PodUID: uid}, expires: t.resources.expires, helper: "transfer"}
	// The wire encoding exists only for this exchange.
	source, err := workspacebundle.Encode(t.tree)
	if err != nil {
		return testsFailure("import-encode", ErrTransport)
	}
	digest := workspacebundle.Digest(source)
	size := len(source)
	now := time.Now()
	bound := importBound(size, before.testsStarted, now)
	startedAgo := "unknown"
	if !before.testsStarted.IsZero() {
		startedAgo = fmt.Sprint(int64(now.Sub(before.testsStarted) / time.Second))
	}
	if bound <= 0 {
		// The runner's marker window has already closed by the kubelet's
		// start time, or the node's clock is far behind this one: either
		// way the stop names the window, and startedAgoSeconds tells them
		// apart (a runner cannot really be older than its pod's run).
		importLog("repository tests import: run=%s bytes=%s startedAgoSeconds=%s boundSeconds=0 elapsedSeconds=0 outcome=import-window",
			repositorytests.LedgerKind(t.run), sizeClass(size), startedAgo)
		return testsFailure("import-window", ErrTransport)
	}
	started := time.Now()
	raw, code, err := session.exchangeFixed(ctx, helperOperation{
		command:    []string{"/workspace-transfer", "import", "--pod-uid", uid, "--source-sha", t.sourceSHA, "--digest", digest},
		inputLimit: workspacebundle.MaxWireBytes, outputLimit: 2048, frames: 1024, timeout: bound, stdin: true,
	}, source)
	source = nil
	outcome := "ok"
	if err != nil {
		outcome = exchangeStep("import-transfer", ctx, err)
	} else if code != 0 {
		outcome = "import-exit"
	}
	// Sizes and durations only: never a path, a name or helper output.
	importLog("repository tests import: run=%s bytes=%s startedAgoSeconds=%s boundSeconds=%d elapsedSeconds=%d outcome=%s",
		repositorytests.LedgerKind(t.run), sizeClass(size), startedAgo, int64(bound/time.Second), int64(time.Since(started)/time.Second), outcome)
	if err != nil {
		return testsFailure(outcome, ErrTransport)
	}
	if code != 0 {
		return testsFailure("import-exit", ErrTransport)
	}
	var receipt struct {
		Imported     *bool   `json:"imported"`
		Files        *int    `json:"files"`
		SourceSHA    *string `json:"sourceSHA"`
		BundleSHA256 *string `json:"bundleSHA256"`
	}
	if authority.DecodeStrict(raw, &receipt) != nil || receipt.Imported == nil || !*receipt.Imported || receipt.Files == nil || *receipt.Files != len(t.tree.Files) ||
		receipt.SourceSHA == nil || *receipt.SourceSHA != t.sourceSHA || receipt.BundleSHA256 == nil || *receipt.BundleSHA256 != digest {
		return testsFailure("import-receipt", ErrTransport)
	}
	if after, err := t.observe(ctx, uid); err != nil {
		return importFailure("import-after", err)
	} else if after.transfer != before.transfer || after.tests != before.tests || after.testsState != "running" {
		return testsFailure("import-after-state", ErrTransport)
	}
	raw, code, err = session.exchangeFixed(ctx, helperOperation{
		command: []string{"/workspace-transfer", "ready", "--pod-uid", uid, "--source-sha", t.sourceSHA, "--tree-sha256", t.treeSHA},
		frames:  1024, timeout: 60 * time.Second,
	}, nil)
	if err != nil {
		return testsFailure(exchangeStep("ready-transfer", ctx, err), ErrTransport)
	}
	if code != 0 || len(raw) != 0 {
		return testsFailure("ready-exit", ErrTransport)
	}
	// From here on the repository's code controls /workspaces: no further
	// helper runs in this pod.
	if after, err := t.observe(ctx, uid); err != nil {
		return importFailure("ready-after", err)
	} else if after.tests != before.tests || (after.testsState == "running" && after.transfer != before.transfer) {
		return testsFailure("ready-after-state", ErrTransport)
	}
	t.tests = before.tests
	return nil
}

// ReadFormatResult waits for a format run's pod to succeed, then reads the
// tests container's bounded log: exactly one candidateformat.Result line,
// from the same container instance Import observed. The result is untrusted
// formatter output; candidateformat.Apply decides what of it to keep.
func (t *TestsRun) ReadFormatResult(ctx context.Context, uid string) (candidateformat.Result, error) {
	if t == nil || !t.format || t.tests == "" || !resourceUID.MatchString(uid) {
		return candidateformat.Result{}, ErrTransport
	}
	deadline := time.Now().Add(t.resultWindow())
	if _, err := t.poll(ctx, uid, deadline, func(o testsObservation) bool { return o.phase == core.PodSucceeded }); err != nil {
		return candidateformat.Result{}, err
	}
	if o, err := t.observe(ctx, uid); err != nil || o.phase != core.PodSucceeded || o.tests != t.tests {
		return candidateformat.Result{}, ErrTransport
	}
	r := t.resources
	limit := int64(candidateformat.MaxResultBytes + 1)
	raw, err := r.fetch(ctx, r.url("pods", r.pod.Name)+"/log?container=tests&limitBytes="+url.QueryEscape(itoa(limit+1)), "*/*", limit)
	if err != nil {
		return candidateformat.Result{}, err
	}
	if after, err := t.observe(ctx, uid); err != nil || after.phase != core.PodSucceeded || after.tests != t.tests {
		return candidateformat.Result{}, ErrTransport
	}
	body, ok := bytes.CutSuffix(raw, []byte("\n"))
	if !ok || bytes.ContainsAny(body, "\n\r") {
		return candidateformat.Result{}, ErrTransport
	}
	result, err := candidateformat.ParseResult(body)
	if err != nil {
		return candidateformat.Result{}, ErrTransport
	}
	return result, nil
}

// ReadResult waits for the pod to succeed, then collects (see Collect).
func (t *TestsRun) ReadResult(ctx context.Context, uid string) ([]repositorytests.Run, []byte, error) {
	if t == nil || t.format || t.tests == "" || !resourceUID.MatchString(uid) {
		return nil, nil, ErrTransport
	}
	deadline := time.Now().Add(t.resultWindow())
	if _, err := t.poll(ctx, uid, deadline, func(o testsObservation) bool { return o.phase == core.PodSucceeded }); err != nil {
		return nil, nil, err
	}
	return t.Collect(ctx, uid)
}

// resultWindow is how long ReadResult waits after the import: the longest
// service readiness, every repetition's timeout, the analysis and a margin.
func (t *TestsRun) resultWindow() time.Duration {
	return t.services + time.Duration(t.runs)*t.timeout + t.analysis + repositorytests.MarginSeconds*time.Second
}

// Collect requires a succeeded pod (the runner exits 0 only after it wrote
// every result) and reads the tests container's bounded log: exactly one
// result line per repetition, from the same container instance Import
// observed. It returns the runs and the exact log bytes for the proof. The
// one exception is a runner that stopped repeating after a repetition the
// timeout or the out-of-memory killer killed (issue #1303): fewer lines are
// accepted only when the last one, and no other, carries that kill
// (repositorytests.Run.InfrastructureKill), which the decision turns into an
// infrastructure stop.
func (t *TestsRun) Collect(ctx context.Context, uid string) ([]repositorytests.Run, []byte, error) {
	if t == nil || t.format || t.tests == "" || !resourceUID.MatchString(uid) {
		return nil, nil, ErrTransport
	}
	if o, err := t.observe(ctx, uid); err != nil || o.phase != core.PodSucceeded || o.tests != t.tests {
		return nil, nil, ErrTransport
	}
	r := t.resources
	limit := int64(t.runs * (repositorytests.MaxResultBytes + 1))
	if limit > maxResultLogBytes {
		return nil, nil, ErrTransport
	}
	raw, err := r.fetch(ctx, r.url("pods", r.pod.Name)+"/log?container=tests&limitBytes="+url.QueryEscape(itoa(limit+1)), "*/*", limit)
	if err != nil {
		return nil, nil, err
	}
	after, err := t.observe(ctx, uid)
	if err != nil || after.phase != core.PodSucceeded || after.tests != t.tests {
		return nil, nil, ErrTransport
	}
	body, ok := bytes.CutSuffix(raw, []byte("\n"))
	lines := bytes.Split(body, []byte("\n"))
	if !ok || len(lines) > t.runs || bytes.ContainsRune(body, '\r') {
		return nil, nil, ErrTransport
	}
	runs := make([]repositorytests.Run, 0, t.runs)
	for i, line := range lines {
		run, err := repositorytests.ParseRun(line)
		// Only the last line may end the repetitions early, and only by an
		// infrastructure kill.
		if err != nil || (run.InfrastructureKill() != "" && i != len(lines)-1) {
			return nil, nil, ErrTransport
		}
		runs = append(runs, run)
	}
	if len(runs) != t.runs && runs[len(runs)-1].InfrastructureKill() == "" {
		return nil, nil, ErrTransport
	}
	return runs, append([]byte(nil), raw...), nil
}

// maxResultLogBytes bounds the result log Collect reads from one tests
// pod (issue #1868): at most project.MaxVerificationRepeat result lines of
// repositorytests.MaxResultBytes each, about 3.8 MiB at 8192 test cases.
// It stays below kubeletDefaultContainerLogMaxBytes, so the kubelet's log
// rotation cannot cut a result set on a cluster with the default
// containerLogMaxSize (a cluster configured below 4 MiB could; Collect then
// refuses the short log, never decides on it). The fetch reads it within
// its 5-second request timeout, which needs about 0.8 MB/s from the API
// server.
const maxResultLogBytes = 4 * 1024 * 1024

// kubeletDefaultContainerLogMaxBytes is the kubelet's default
// containerLogMaxSize (10Mi), above which it rotates a container's log.
const kubeletDefaultContainerLogMaxBytes = 10 * 1024 * 1024

func itoa(n int64) string {
	raw, _ := json.Marshal(n)
	return string(raw)
}

// testsError names the bounded step of a repository-tests observation or
// import that failed. It unwraps to the original error (ErrTransport or
// ErrPermission), so every caller stops exactly as before; the step only
// refines the verification stop diagnostic.
type testsError struct {
	step   string
	cause  error
	detail string // role:condition of an observe-container or observe-service stop, or ""
}

func (e testsError) Error() string { return "repository tests stopped at " + e.step }
func (e testsError) Unwrap() error { return e.cause }

func testsFailure(step string, err error) error { return testsError{step: step, cause: err} }

// importFailure prefixes the failed observation step with the import step it
// belongs to, for example import-before-observe-request. Import has always
// stopped with ErrTransport, whatever the observation's cause.
func importFailure(step string, err error) error {
	detail := ""
	if observed := TestsStep(err); observed != "" {
		step += "-" + observed
		detail = TestsDetail(err)
	}
	return testsError{step: step, cause: ErrTransport, detail: detail}
}

// The container roles and conditions an observe-container or observe-service
// stop names (TestsDetail). They are fixed constants derived from the
// compiled container names and numeric or constant-compared status fields:
// the pod's own names, reasons and messages never reach a diagnostic.
const (
	containerInstallRunner = "install-runner"
	containerTransfer      = "transfer"
	containerTests         = "tests"
	containerService       = "service" // any manifest service sidecar
	containerUnknown       = "unknown" // a status whose name the template lacks

	conditionRestarted       = "restarted"
	conditionRestartedOOM    = "restarted-oom-killed"
	conditionRestartedSignal = "restarted-signal"
	conditionImageMismatch   = "image-mismatch"
	conditionUnexpectedState = "unexpected-state"
	conditionExitNonzero     = "exit-nonzero"
	conditionOOMKilled       = "oom-killed"
	conditionSignal          = "signal"
)

// containerRole names a compiled container's role.
func containerRole(name string) string {
	switch name {
	case containerInstallRunner, containerTransfer, containerTests:
		return name
	}
	if strings.HasPrefix(name, repositorytests.ServiceContainerPrefix) {
		return containerService
	}
	return containerUnknown
}

// terminatedCondition classifies a refused container's terminated state:
// OOM-killed (the runtime's OOMKilled reason, compared and never copied),
// killed by a signal (exit code 129 to 192: 128 plus a signal number), or
// another nonzero exit. A container the runtime could not start (reason
// StartError or ContainerCannotRun) and any other refused state (waiting
// with an error, running when it may not, or a terminated state that does
// not match the container) is unexpected-state.
func terminatedCondition(terminated *core.ContainerStateTerminated) string {
	switch {
	case terminated == nil:
		return conditionUnexpectedState
	case terminated.Reason == "OOMKilled":
		return conditionOOMKilled
	case terminated.Reason == "StartError" || terminated.Reason == "ContainerCannotRun":
		return conditionUnexpectedState
	case terminated.ExitCode > 128 && terminated.ExitCode <= 192:
		return conditionSignal
	case terminated.ExitCode != 0:
		return conditionExitNonzero
	}
	return conditionUnexpectedState
}

// restartCondition says why a container restarted, from its own previous
// termination: one recorded with a well-formed container ID of an earlier
// instance (never the current one). An OOM kill or a signal is named;
// anything else, or a previous termination without that identity, is
// plain restarted.
func restartCondition(s core.ContainerStatus) string {
	last := s.LastTerminationState.Terminated
	if last == nil || !containerIDPattern.MatchString(last.ContainerID) || last.ContainerID == s.ContainerID {
		return conditionRestarted
	}
	switch terminatedCondition(last) {
	case conditionOOMKilled:
		return conditionRestartedOOM
	case conditionSignal:
		return conditionRestartedSignal
	}
	return conditionRestarted
}

// failedPhaseDetail names the tests or install-runner container whose own
// termination (statusCondition) failed the pod, tests first, or "" when
// neither did or a name is reported twice.
func failedPhaseDetail(pod core.Pod) string {
	statuses := map[string]core.ContainerStatus{}
	twice := map[string]bool{}
	for _, s := range append(append([]core.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...) {
		if _, ok := statuses[s.Name]; ok {
			twice[s.Name] = true
		}
		statuses[s.Name] = s
	}
	for _, role := range []string{containerTests, containerInstallRunner} {
		s, ok := statuses[role]
		if !ok || twice[role] || s.State.Terminated == nil {
			continue
		}
		if condition := runnerCondition(role, s); condition != conditionUnexpectedState {
			return role + ":" + condition
		}
	}
	return ""
}

// statusCondition classifies a refused container status. A terminated
// state that does not belong to the observed container (its container ID
// differs, or the status has none) is unexpected-state whatever its exit:
// another container's OOM kill or signal is never reported as this one's.
func statusCondition(s core.ContainerStatus) string {
	if t := s.State.Terminated; t != nil && (s.ContainerID == "" || t.ContainerID != s.ContainerID) {
		return conditionUnexpectedState
	}
	return terminatedCondition(s.State.Terminated)
}

// runnerCondition is statusCondition for the runner's containers (tests and
// install-runner): an exit-nonzero termination also names the runner's own
// failure code, as exit-nonzero:<code>, when the container's termination
// message is exactly one of that container's enumerated codes
// (repositorytests.RunnerFailureCode, issue 958). Any other message (free
// text, a code of the other container, a newline, an oversized or empty
// one) is dropped and the condition stays exit-nonzero. Repository code can
// write the message file, so the code only refines the stop log's detail;
// it never changes the stop, its stage or a verdict.
func runnerCondition(role string, s core.ContainerStatus) string {
	condition := statusCondition(s)
	if condition != conditionExitNonzero || (role != containerTests && role != containerInstallRunner) {
		return condition
	}
	if code := repositorytests.RunnerFailureCode(role, s.State.Terminated.Message); code != "" {
		return condition + ":" + code
	}
	return condition
}

// containerFailure is an observe-container stop naming the container's role
// and refused condition.
func containerFailure(role, condition string) error {
	return testsError{step: "observe-container", cause: ErrTransport, detail: role + ":" + condition}
}

// ContainerFailureForTest is the observe-container stop the observation
// returns for the named container's refused status, for other packages'
// end-to-end detail tests.
func ContainerFailureForTest(name string, s core.ContainerStatus) error {
	role := containerRole(name)
	return containerFailure(role, runnerCondition(role, s))
}

// exchangeStep names a failed helper exchange: denied, timed out (its own
// bound or the caller's deadline) or another transport failure. The
// exchange's own bound (helperOperation.timeout, or the session's expiry)
// ends inside exchangeFixed, whose context the caller never sees: it is
// recognized by the transport error it returns (#1731; before, such an
// expiry was named -request, as if the stream had failed).
func exchangeStep(step string, ctx context.Context, err error) string {
	var failed transportError
	switch {
	case errors.Is(err, ErrPermission):
		return step + "-permission"
	case ctx.Err() != nil, errors.As(err, &failed) && (failed.cause == "deadline" || failed.cause == "expired"):
		return step + "-timeout"
	case helperStep(err) == "helper-upgrade":
		// The exec upgrade was refused on both protocols (#1168).
		return step + "-upgrade"
	}
	return step + "-request"
}

// Import bounds (#1731). The import of a run's tree gets importFloor plus
// one second per importRate bytes, at most importCeiling, and never past
// the run's own marker window: the runner waits ReadySeconds from its start
// for the marker, and importReadyReserve of that is kept for the ready
// step. The ceiling keeps the same reserve inside Import's shared outer
// bound for one run's import and ready, importStepsBound (90 s, unchanged
// when ReadySeconds grew to 240 s for the sequential imports, #1740). The
// floor is the previous fixed bound. importFloor and importRate are
// variables for tests.
var (
	importFloor = 30 * time.Second
	importRate  = 1 << 20 // bytes per second
)

const (
	importStepsBound   = 90 * time.Second
	importReadyReserve = 15 * time.Second
	importCeiling      = importStepsBound - importReadyReserve
)

// importLog records each import's size class and duration; tests replace it.
var importLog = log.Printf

// importBound is the import exchange's bound for a tree of size wire bytes
// into a run whose tests container started at started (zero when unknown),
// observed at now. The window cap compares the kubelet's start time (the
// node's clock) with now (this process's clock), while the runner measures
// its window on the node's clock alone. A node clock behind this one makes
// the cap too short by the skew: an import may be cut, or refused as
// import-window once the skew reaches ReadySeconds-importReadyReserve
// (225 s); startedAgoSeconds in the log shows it. A node clock ahead makes
// the cap too long by the skew: the ceiling and Import's outer deadline
// still bound the exchange, and the runner's own exit ends a late import.
func importBound(size int, started, now time.Time) time.Duration {
	bound := importFloor + time.Duration(size/importRate)*time.Second
	bound = min(max(bound, importFloor), importCeiling)
	if !started.IsZero() {
		bound = min(bound, max(started.Add(repositorytests.ReadySeconds*time.Second-importReadyReserve).Sub(now), 0))
	}
	return bound
}

// sizeClass names a size by its power-of-two bucket, a bounded value.
func sizeClass(size int) string {
	for _, class := range []struct {
		limit int
		name  string
	}{{1 << 20, "lt1MiB"}, {4 << 20, "lt4MiB"}, {16 << 20, "lt16MiB"}, {64 << 20, "lt64MiB"}} {
		if size < class.limit {
			return class.name
		}
	}
	return "ge64MiB"
}

var testsSteps = regexp.MustCompile(`^((import-before|import-after|ready-after)-)?observe-(uid|request|permission|status|template|phase|container|progress|service)$|^(import-(repeat|encode|before-state|after-state|exit|receipt)|ready-(exit|after-state)|import-window|(import|ready)-transfer-(request|permission|timeout|upgrade))$`)

// TestsStep returns the failed repository-tests step, or "" for any other
// error.
func TestsStep(err error) string {
	var failed testsError
	if errors.As(err, &failed) && testsSteps.MatchString(failed.step) {
		return failed.step
	}
	return ""
}

// KnownTestsStep reports whether step is one TestsStep can return.
func KnownTestsStep(step string) bool { return testsSteps.MatchString(step) }

var (
	// testsDetails is every role:condition, plus the runner's own failure
	// code after exit-nonzero for the tests and install-runner containers,
	// each only with its own codes.
	testsDetails = regexp.MustCompile(`^(install-runner|transfer|tests|service|unknown):(restarted|restarted-oom-killed|restarted-signal|image-mismatch|unexpected-state|exit-nonzero|oom-killed|signal)$` +
		`|^tests:exit-nonzero:(` + codeAlternation(repositorytests.RunnerFailureCodes(containerTests)) + `)$` +
		`|^install-runner:exit-nonzero:(` + codeAlternation(repositorytests.RunnerFailureCodes(containerInstallRunner)) + `)$`)
	detailedTestStep = regexp.MustCompile(`(^|-)observe-(container|service|phase)$`)
)

// codeAlternation is a regular expression alternation of fixed codes.
func codeAlternation(codes []string) string {
	quoted := make([]string, len(codes))
	for i, code := range codes {
		quoted[i] = regexp.QuoteMeta(code)
	}
	return strings.Join(quoted, "|")
}

// TestsDetail returns the container role and condition of a failed
// observe-container, observe-service or observe-phase step, for example
// tests:oom-killed or tests:exit-nonzero:services-not-ready, or "" for any
// other error. It refines TestsStep and never replaces it.
func TestsDetail(err error) string {
	var failed testsError
	if errors.As(err, &failed) && testsSteps.MatchString(failed.step) && detailedTestStep.MatchString(failed.step) && testsDetails.MatchString(failed.detail) {
		return failed.detail
	}
	return ""
}

// KnownTestsDetail reports whether detail is one TestsDetail can return.
func KnownTestsDetail(detail string) bool { return testsDetails.MatchString(detail) }
