package deliveryflow

import (
	"context"
	"strings"

	"encoding/json"
	"errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/deployment"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// registryAttempts bounds the reads of a released image's facts.
const registryAttempts = 3

// sourceAttempts bounds the reads of a claimed run's merged record.
const sourceAttempts = 3

// renewAttempts bounds the renewals of a claim before it counts as lost, so
// a short database blip around a patch does not quarantine the run.
const renewAttempts = 3

// ErrDeliveryFlow is the controller's single sanitized error.
var ErrDeliveryFlow = errors.New("delivery reconciliation stopped safely")

// Installed is the reviewed scope loaded on every poll: the authority
// policy's repository and environment, and the bound manifest's delivery
// section.
type Installed struct {
	Repository  string
	Environment string
	Delivery    project.Delivery
	// Tekton are the manifest's reviewed tekton.modules entries (services,
	// Maven arguments, browser variant) that a dependency refresh uses.
	Tekton map[string]project.TektonModule
	// DependencyGlobs select the merges that need a dependency refresh
	// (project.Manifest.DependencyKeyGlobs).
	DependencyGlobs []string
	// ProtectsPOMs reports whether the bound manifest's verification guards
	// every pom.xml and the repository root's .mvn directory
	// (project.Manifest.ProtectsPOMs): the dependency refresh compiles and
	// packages the merged build outside the sandbox, so
	// delivery.dependencyRefresh is refused without it.
	ProtectsPOMs bool
	// Frozen is the authority policy's freeze: while set, nothing is
	// claimed (new merges are still recorded and their runs stay queued),
	// and a claimed or resumed run's deploy stage stops before its
	// production patch (the policy is re-read at that effect boundary).
	Frozen bool
}

// Settings are the controller's installation values (chart or installer),
// never taken from the manifest.
type Settings struct {
	// Registry is the pinned delivery registry (host:port for zot,
	// host[:port][/path] for internal and external). A manifest whose
	// delivery.registry differs is refused: the controller builds, pushes
	// (through the CI task's credential) and reads only this registry.
	Registry string
	// RegistryMode is the pinned registry's mode (zero value: zot).
	RegistryMode project.RegistryMode
	// RegistryInsecure admits plain HTTP or unverified TLS to an external
	// registry (chart delivery.registryInsecure, explicit).
	RegistryInsecure bool
	// RegistryAddress, when set, is the zot registry's IPv4:port for CI
	// pods; otherwise Registry's host is resolved. Internal and external
	// registries are named by host, never resolved.
	RegistryAddress string
	RuntimeClass    string
	// Window bounds how old a merge may be to be delivered.
	Window time.Duration
	// Lease is the claim lease, renewed on every observation.
	Lease time.Duration
	// Poll is the observation interval while a build, rollout or smoke
	// check is pending.
	Poll time.Duration
	// BuildTimeout bounds the image pipeline (it has its own 1h timeout).
	BuildTimeout time.Duration
	// DependencyRefresh runs the reviewed maven-dependencies pipelines on
	// the merged revision before packaging a merge whose changed paths
	// touch dependency key files (refresh.go). The chart sets it only with
	// a repository manager.
	DependencyRefresh bool
	// RefreshTimeout bounds each refresh pipeline (it has its own 1h
	// timeout).
	RefreshTimeout time.Duration
	// ApprovalRequired is the optional approval gate (chart value
	// delivery.approval.required, off by default): a run that released its
	// image is held before the production patch until an operator approves
	// it (approval.go). It is an installation setting, never the manifest's:
	// a merged change cannot turn off its own gate.
	ApprovalRequired bool
	// ApprovalTimeout is how long a hold waits for an approval before it is
	// stopped safely (approval-expired). It applies to held runs even with
	// the gate turned off since.
	ApprovalTimeout time.Duration
}

// Controller runs one delivery at a time.
type Controller struct {
	Journal   Journal
	Load      func() (Installed, error)
	Pipelines Pipelines
	Registry  Registry
	Cluster   Cluster
	Prober    Prober
	// Lookup resolves the registry host when Settings.RegistryAddress is empty.
	Lookup func(context.Context, string) ([]string, error)
	// TaskEgress reads the egress label of the installed maven-dependencies
	// Task (dependency refresh only; nil refuses every refresh).
	TaskEgress func(context.Context) (string, error)
	// RefreshSettings reports whether the repository manager's consumer
	// settings (ConfigMap ai-sdlc-maven-settings in ai-sdlc-ci) are
	// published (dependency refresh only; nil refuses every refresh).
	RefreshSettings func(context.Context) error
	Settings        Settings
	// Now and Sleep are the clock (tests replace them).
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error
	// Log receives one bounded line per transition (no content, no secret).
	Log func(string)
	// unverified holds merges whose record could not be read or verified,
	// with when; they are left out of the next polls for unverifiedRetry so
	// they never hold back the merges after them.
	unverified map[string]time.Time
	// heldDetail is the last logged set of held modules.
	heldDetail string
}

// unverifiedRetry is how long an unverifiable merge is left out.
const unverifiedRetry = time.Hour

func (c *Controller) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Controller) sleep(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *Controller) log(s string) {
	if c.Log != nil {
		c.Log(s)
	}
}

func (c *Controller) settings() Settings {
	s := c.Settings
	if s.Window <= 0 {
		s.Window = 6 * time.Hour
	}
	if s.Lease <= 0 {
		s.Lease = 2 * time.Minute
	}
	if s.Poll <= 0 {
		s.Poll = 5 * time.Second
	}
	if s.BuildTimeout <= 0 {
		s.BuildTimeout = 70 * time.Minute
	}
	if s.RefreshTimeout <= 0 {
		s.RefreshTimeout = defaultRefreshTimeout
	}
	if s.ApprovalTimeout <= 0 {
		s.ApprovalTimeout = DefaultApprovalTimeout
	}
	return s
}

// guard returns the pre-claim stop reason that refuses every delivery of the
// installed scope, or "".
func (c *Controller) guard(inst Installed) string {
	if inst.Delivery.RequireEnvironment(inst.Environment) != nil {
		return "environment-mismatch"
	}
	// An unset pinned registry never equals a valid manifest registry.
	if inst.Delivery.Registry != c.Settings.Registry {
		return "registry-mismatch"
	}
	// The integrated registry holds only the delivery namespace's images.
	if c.Settings.RegistryMode == project.RegistryInternal && c.Settings.Registry != project.OpenShiftRegistry+"/"+inst.Environment {
		return "registry-mismatch"
	}
	return ""
}

// PollOnce recovers lapsed claims, records the runs of new merges, then
// claims and delivers at most one run. It returns a bounded state name.
func (c *Controller) PollOnce(ctx context.Context) (string, error) {
	if c.Journal == nil || c.Load == nil {
		return "", ErrDeliveryFlow
	}
	if n, err := c.Journal.RecoverDeliveries(ctx); err != nil {
		return "", ErrDeliveryFlow
	} else if n > 0 {
		c.log("delivery-recovered runs=" + strconv.Itoa(n))
	}
	inst, err := c.Load()
	if err != nil {
		return "", ErrDeliveryFlow
	}
	if err := c.enqueue(ctx, inst); err != nil {
		return "", ErrDeliveryFlow
	}
	// A frozen authority policy claims nothing, as intake observes nothing.
	// The freeze stops no queued run: queued runs stay queued (a newer merge
	// of the same module still supersedes them, as always) and recording new
	// merges goes on, so a freeze longer than the delivery window loses no
	// merge. A run claimed before the freeze is stopped at the deploy
	// boundary instead: deploy re-reads the policy right before the patch.
	if inst.Frozen {
		return "delivery-policy-frozen", nil
	}
	// A run held for approval that was approved, or whose deadline passed,
	// is finished first (approval.go); it needs no dependency refresh.
	if run, ok, err := c.Journal.ResumeDelivery(ctx, c.settings().Lease, c.settings().ApprovalTimeout); err != nil {
		return "", ErrDeliveryFlow
	} else if ok {
		state, err := c.resume(ctx, inst, &run)
		c.log("delivery-" + state + " module=" + run.Module + " revision=" + run.SourceSHA[:12])
		return "delivery-" + state, err
	}
	// With the dependency refresh, nothing is claimed until the refresh can
	// run: the fill Task in repository-manager mode and the manager's
	// settings published (the installer publishes them after the chart, so a
	// merge waiting during an install is not failed for want of them). The
	// runs stay queued; recording new merges goes on.
	if c.Settings.DependencyRefresh {
		// The fill compiles and packages the merged POMs outside the
		// sandbox, so it is enabled only for a manifest whose verification
		// protects them (the installer refuses the combination). If the
		// setting still reaches the controller nothing is claimed — as for
		// the readiness below — and nothing is read from the cluster.
		if !inst.ProtectsPOMs {
			return "delivery-refresh-unprotected", nil
		}
		if !c.refreshReady(ctx) {
			return "delivery-refresh-not-ready", nil
		}
	}
	// The claim never takes a run of a module with a quarantine no operator
	// cleared (the journal's own condition, so it is atomic with the claim):
	// such runs stay queued while other modules deliver.
	run, ok, err := c.Journal.ClaimDelivery(ctx, c.settings().Lease)
	if err != nil {
		return "", ErrDeliveryFlow
	}
	if !ok {
		return c.held(ctx, inst)
	}
	state, err := c.deliver(ctx, inst, &run)
	c.log("delivery-" + state + " module=" + run.Module + " revision=" + run.SourceSHA[:12])
	return "delivery-" + state, err
}

// held reports a poll that claimed nothing: delivery-module-quarantined, with
// one line per held module, when a quarantine holds queued runs, else
// delivery-awaiting-approval, with one line per held run, when runs wait for
// an approval, else delivery-idle. A quarantine that holds no queued run is
// reported only by the operator's list-quarantines (and the flow console
// andon).
func (c *Controller) held(ctx context.Context, inst Installed) (string, error) {
	quarantines, err := c.Journal.DeliveryQuarantines(ctx, inst.Repository)
	if err != nil {
		return "", ErrDeliveryFlow
	}
	state := "delivery-idle"
	seen := map[string]bool{}
	var lines []string
	for _, q := range quarantines {
		// The list is newest first within a module: the first names it.
		if q.Held == 0 || seen[q.Module] {
			continue
		}
		seen[q.Module] = true
		state = "delivery-module-quarantined"
		lines = append(lines, "delivery-module-quarantined module="+q.Module+" run="+q.RunID+" reason="+q.Reason+" held="+strconv.Itoa(q.Held))
	}
	approvals, err := c.Journal.DeliveryApprovals(ctx, inst.Repository)
	if err != nil {
		return "", ErrDeliveryFlow
	}
	for _, a := range approvals {
		if state == "delivery-idle" {
			state = "delivery-awaiting-approval"
		}
		lines = append(lines, "delivery-awaiting-approval module="+a.Module+" run="+a.RunID+" since="+a.Since.UTC().Format(time.RFC3339)+
			" approved="+strconv.FormatBool(a.ApprovedAt != nil))
	}
	// The state is reported every poll; the detail only when it changes.
	if detail := strings.Join(lines, "\n"); detail != c.heldDetail {
		c.heldDetail = detail
		for _, line := range lines {
			c.log(line)
		}
	}
	return state, nil
}

// enqueue records the runs of every new verified merge of the repository.
func (c *Controller) enqueue(ctx context.Context, inst Installed) error {
	var exclude []string
	for id, at := range c.unverified {
		if c.now().Sub(at) < unverifiedRetry {
			exclude = append(exclude, id)
		} else {
			delete(c.unverified, id)
		}
	}
	sort.Strings(exclude)
	ids, err := c.Journal.UndeliveredMerges(ctx, inst.Repository, c.now().Add(-c.settings().Window), 20, exclude...)
	if err != nil {
		return err
	}
	for _, id := range ids {
		source, paths, err := c.Journal.ReadDeliverySource(ctx, id)
		if err != nil && !errors.Is(err, store.ErrDeliveryChangedPaths) && !errors.Is(err, store.ErrDeliveryUnverified) {
			// A failed read (the database) is retried on the next poll.
			c.log("delivery-merge-unreadable")
			continue
		}
		if errors.Is(err, store.ErrDeliveryUnverified) {
			// A record that does not verify is never delivered; it is left
			// out for unverifiedRetry so it never holds back later merges.
			c.log("delivery-unverified-merge")
			if c.unverified == nil {
				c.unverified = map[string]time.Time{}
			}
			if len(c.unverified) < 1000 {
				c.unverified[id] = c.now()
			}
			continue
		}
		if source.Repository != inst.Repository {
			continue
		}
		plans := c.plan(inst, paths, c.guard(inst), err != nil)
		if err := c.Journal.EnqueueDelivery(ctx, source, plans); err != nil {
			return err
		}
	}
	return nil
}

// Plan chooses the runs of one merge. A refusal of the scope (guard) or a
// merge without verified changed paths stops every declared module (a
// recorded stop, never a delivery). Otherwise the modules whose paths match
// a changed path are queued; a real, non-empty change that matches no
// module path (a shared file) queues every module.
func Plan(d project.Delivery, changed []string, guard string, noPaths bool) []store.DeliveryPlan {
	reason := guard
	if reason == "" && (noPaths || len(changed) == 0) {
		reason = "no-changed-paths"
	}
	modules := d.Modules
	if reason == "" {
		modules = d.SelectModules(changed)
		// The run start lists the modules in one bounded attribute value
		// (sorted names joined by ":", at most 64 characters): a run whose
		// plan cannot be stated is stopped, never delivered without it.
		if !ModulePlanFits(modules) {
			reason = "module-plan-too-long"
		}
	}
	plans := make([]store.DeliveryPlan, 0, len(modules))
	for _, module := range modules {
		plans = append(plans, store.DeliveryPlan{Module: module.Name, Reason: reason})
	}
	return plans
}

// errClaimLost aborts a delivery whose claim lapsed: nothing more is sent;
// recovery ends the run.
var errClaimLost = errors.New("delivery claim lost")

func (c *Controller) renew(ctx context.Context, run *store.DeliveryRun) error {
	for attempt := 0; attempt < renewAttempts; attempt++ {
		err := c.Journal.RenewDelivery(ctx, run, c.settings().Lease)
		if err == nil {
			return nil
		}
		// A claim another writer ended, or whose lease lapsed, is lost for
		// good; only a failed write is tried again.
		if errors.Is(err, store.ErrDeliveryClaimLost) || c.sleep(ctx, time.Second) != nil {
			return errClaimLost
		}
	}
	return errClaimLost
}

// finish ends the run and returns its state name.
func (c *Controller) finish(ctx context.Context, run *store.DeliveryRun, state, reason, cause string) (string, error) {
	if err := c.Journal.FinishDelivery(ctx, run, state, reason, cause); err != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	if reason == "" {
		return state, nil
	}
	return state + "-" + reason, nil
}

func (c *Controller) complete(ctx context.Context, run *store.DeliveryRun, kind string, o store.DeliveryOutcome) error {
	if err := c.Journal.CompleteDeliveryEffect(ctx, run, kind, o); err != nil {
		return errClaimLost
	}
	return nil
}

func failed(diagnostic string) store.DeliveryOutcome {
	return store.DeliveryOutcome{Outcome: store.OutcomeFailed, Diagnostic: diagnostic}
}

// deliver runs one claimed run to a terminal state.
func (c *Controller) deliver(ctx context.Context, inst Installed, run *store.DeliveryRun) (string, error) {
	module, ok := inst.Delivery.Module(run.Module)
	// The scope is checked again at claim time: the manifest or policy may
	// have changed since the run was queued.
	if reason := c.guard(inst); reason != "" || run.Repository != inst.Repository {
		if reason == "" {
			reason = "environment-mismatch"
		}
		return c.finish(ctx, run, store.DeliveryStopped, reason, "")
	}
	if !ok {
		return c.finish(ctx, run, store.DeliveryStopped, "module-unknown", "")
	}
	// The row is not trusted: the merged record is verified again (signed
	// authority, digests) and must name exactly this revision, repository,
	// issue and record digest, and the module must be in the plan its
	// verified changed paths select.
	reason, paths, err := c.verifySource(ctx, inst, run)
	switch {
	case err != nil:
		// A failed read: nothing was sent; the claim lapses and recovery
		// stops the run (expired).
		return "claim-lost", ErrDeliveryFlow
	case reason != "":
		return c.finish(ctx, run, store.DeliveryStopped, reason, "")
	}
	// A merge that changed dependency key files first refreshes the shared
	// Maven cache the offline image build reads (refresh.go).
	refresh := NeedsRefresh(c.Settings.DependencyRefresh, inst.DependencyGlobs, paths)
	if c.Settings.DependencyRefresh && !refresh {
		// An older merge of the module whose run never built (superseded by
		// this one, or failed before its image) may have changed the key
		// files: this tree carries its dependencies, these paths do not.
		pending, err := c.Journal.DeliveryRefreshPending(ctx, run)
		if err != nil {
			// A failed read: nothing was sent; the claim lapses.
			return "claim-lost", ErrDeliveryFlow
		}
		refresh = pending
	}
	if refresh {
		if state, err := c.refresh(ctx, inst, module, run); state != "" {
			return state, err
		}
	}
	image, state, err := c.build(ctx, inst, module, run)
	if image == "" {
		return state, err
	}
	if state, err := c.release(ctx, inst, module, run, image); state != "" {
		return state, err
	}
	if c.Settings.ApprovalRequired {
		return c.hold(ctx, run, image)
	}
	return c.deploy(ctx, inst, module, run, image)
}

// verifySource re-verifies the claimed run against its merged record. It
// returns a stop reason, or an error for a failed read, and the verified
// changed paths of the merge.
func (c *Controller) verifySource(ctx context.Context, inst Installed, run *store.DeliveryRun) (string, []string, error) {
	// A failed read is retried within a bound while the claim is live, so
	// one database blip does not end the merge's only run.
	var source store.MergedBuildSource
	var paths []string
	var err error
	for attempt := 0; attempt < sourceAttempts; attempt++ {
		if attempt > 0 && (c.sleep(ctx, c.settings().Poll) != nil || c.renew(ctx, run) != nil) {
			return "", nil, errClaimLost
		}
		source, paths, err = c.Journal.ReadDeliverySource(ctx, run.MergeID)
		if err == nil || errors.Is(err, store.ErrDeliveryUnverified) || errors.Is(err, store.ErrDeliveryChangedPaths) {
			break
		}
	}
	switch {
	case errors.Is(err, store.ErrDeliveryUnverified), errors.Is(err, store.ErrDeliveryChangedPaths):
		return "source-unverified", nil, nil
	case err != nil:
		return "", nil, err
	}
	if source.MergeID != run.MergeID || source.SourceSHA != run.SourceSHA || source.Repository != run.Repository || source.IssueNumber != run.IssueNumber ||
		source.MergeRecordSHA256 != run.MergeRecordSHA256 || !source.MergedAt.Equal(run.MergedAt) {
		return "source-unverified", nil, nil
	}
	// The record verifies; the current manifest must still select the
	// module for its changed paths (a manifest change since the run was
	// queued may have dropped it).
	for _, plan := range c.plan(inst, paths, "", false) {
		if plan.Module == run.Module && plan.Reason == "" {
			return "", paths, nil
		}
	}
	return "module-unselected", nil, nil
}

// build runs the image pipeline and returns the image pinned by digest, or
// the terminal state.
func (c *Controller) build(ctx context.Context, inst Installed, module project.DeliveryModule, run *store.DeliveryRun) (string, string, error) {
	s := c.settings()
	address := s.RegistryAddress
	if s.RegistryMode == project.RegistryInternal || s.RegistryMode == project.RegistryExternal {
		address = project.RegistryHost(s.Registry)
	} else if address == "" {
		lookup := c.Lookup
		if lookup == nil {
			return "", "claim-lost", ErrDeliveryFlow
		}
		resolved, err := ResolveRegistryAddress(ctx, s.Registry, lookup)
		if err != nil {
			state, err := c.finish(ctx, run, store.DeliveryFailed, "registry-unavailable", "")
			return "", state, err
		}
		address = resolved
	}
	request := ImageRequest{Name: PipelineRunName(run.ID), RunID: run.ID, Repository: run.Repository, Revision: run.SourceSHA, Module: module.Name, Path: module.Source(),
		BaseImage: inst.Delivery.BaseImage, Registry: s.Registry, RegistryMode: s.RegistryMode, RegistryAddress: address, RuntimeClass: s.RuntimeClass}
	object, err := request.PipelineRun()
	if err != nil {
		state, err := c.finish(ctx, run, store.DeliveryFailed, "build-failed", "")
		return "", state, err
	}
	if err := c.Journal.BeginDeliveryEffect(ctx, run, store.EffectPipelineRun, store.DeliveryIntent{ResourceName: request.Name}); err != nil {
		return "", "claim-lost", ErrDeliveryFlow
	}
	call, cancel := bounded(ctx)
	name, uid, err := c.Pipelines.Create(call, object)
	cancel()
	if err != nil && !confirmedRefusal(err) {
		// The response was lost: the run may exist under its deterministic
		// name. Reconcile it instead of failing (or creating it twice).
		call, cancel := bounded(ctx)
		existing, getErr := c.Pipelines.Get(call, request.Name)
		cancel()
		switch {
		case getErr == nil && ownedRun(existing, request):
			name, uid, err = request.Name, runUIDOf(existing), nil
		case apierrors.IsNotFound(getErr):
			// Confirmed absent: the create did not happen.
		default:
			// Unknown: a PipelineRun may exist; the intent stays open and
			// the run is quarantined for a person.
			state, err := c.finish(ctx, run, store.DeliveryQuarantined, "uncertain", "")
			return "", state, err
		}
	}
	if err != nil || name != request.Name {
		if c.complete(ctx, run, store.EffectPipelineRun, failed("build-failed")) != nil {
			return "", "claim-lost", ErrDeliveryFlow
		}
		state, err := c.finish(ctx, run, store.DeliveryFailed, "build-failed", "")
		return "", state, err
	}
	deadline := c.now().Add(s.BuildTimeout)
	repository := s.Registry + "/" + module.Name
	for {
		call, cancel := bounded(ctx)
		current, err := c.Pipelines.Get(call, name)
		cancel()
		if err == nil {
			outcome, done, err := ObserveImageRun(current)
			if done {
				digest := ImageDigest(outcome.Image, repository)
				if err != nil || !outcome.Succeeded || !outcome.Passed || outcome.Commit != run.SourceSHA || digest == "" || outcome.Name != name {
					// A build that packaged (Maven passed, at the requested
					// commit) but returned no image of this module failed
					// in the push task.
					diagnostic := "build-failed"
					if err == nil && outcome.Passed && outcome.Commit == run.SourceSHA && outcome.Name == name {
						diagnostic = "image-push-failed"
					}
					if c.complete(ctx, run, store.EffectPipelineRun, store.DeliveryOutcome{Outcome: store.OutcomeFailed, Diagnostic: diagnostic, ResourceUID: validUID(uid)}) != nil {
						return "", "claim-lost", ErrDeliveryFlow
					}
					state, err := c.finish(ctx, run, store.DeliveryFailed, diagnostic, "")
					return "", state, err
				}
				if c.complete(ctx, run, store.EffectPipelineRun, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded, ResourceUID: validUID(uid), Image: outcome.Image}) != nil {
					return "", "claim-lost", ErrDeliveryFlow
				}
				return outcome.Image, "", nil
			}
		}
		if !c.now().Before(deadline) {
			if c.complete(ctx, run, store.EffectPipelineRun, store.DeliveryOutcome{Outcome: store.OutcomeFailed, Diagnostic: "build-timeout", ResourceUID: validUID(uid)}) != nil {
				return "", "claim-lost", ErrDeliveryFlow
			}
			state, err := c.finish(ctx, run, store.DeliveryFailed, "build-timeout", "")
			return "", state, err
		}
		if c.sleep(ctx, s.Poll) != nil || c.renew(ctx, run) != nil {
			return "", "claim-lost", ErrDeliveryFlow
		}
	}
}

func validUID(uid string) string {
	if len(uid) == 36 {
		return uid
	}
	return ""
}

// Release is the unsigned release record of one delivered image.
type Release struct {
	Version           string    `json:"version"`
	Signed            bool      `json:"signed"`
	RunID             string    `json:"runID"`
	MergeID           string    `json:"mergeID"`
	MergeRecordSHA256 string    `json:"mergeRecordSHA256"`
	Repository        string    `json:"repository"`
	IssueNumber       int       `json:"issueNumber"`
	SourceSHA         string    `json:"sourceSHA"`
	Module            string    `json:"module"`
	Pipeline          string    `json:"pipeline"`
	PipelineRun       string    `json:"pipelineRun"`
	BaseImage         string    `json:"baseImage"`
	Image             string    `json:"image"`
	RevisionLabel     string    `json:"revisionLabel"`
	VerifiedAt        time.Time `json:"verifiedAt"`
}

// ReleaseVersion names the unsigned release record contract.
const ReleaseVersion = "ai-sdlc.delivery-release/v1"

// release verifies the pushed image in the pinned registry and records the
// unsigned release. It returns "" when the run continues.
func (c *Controller) release(ctx context.Context, inst Installed, module project.DeliveryModule, run *store.DeliveryRun, image string) (string, error) {
	if err := c.Journal.AdvanceDelivery(ctx, run, store.StageRelease); err != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	if err := c.Journal.BeginDeliveryEffect(ctx, run, store.EffectRelease, store.DeliveryIntent{Image: image}); err != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	stop := func(diagnostic string) (string, error) {
		if c.complete(ctx, run, store.EffectRelease, failed(diagnostic)) != nil {
			return "claim-lost", ErrDeliveryFlow
		}
		return c.finish(ctx, run, store.DeliveryFailed, diagnostic, "")
	}
	// A registry read is retried within a bound before it counts as
	// unavailable.
	var facts ImageFacts
	var err error
	for attempt := 0; attempt < registryAttempts; attempt++ {
		if attempt > 0 && (c.sleep(ctx, c.settings().Poll) != nil || c.renew(ctx, run) != nil) {
			return "claim-lost", ErrDeliveryFlow
		}
		call, cancel := bounded(ctx)
		facts, err = c.Registry.Inspect(call, image, run.SourceSHA)
		cancel()
		if err == nil || errors.Is(err, ErrRegistryRedirect) {
			// A refused redirect is configuration: retrying cannot help.
			break
		}
	}
	if errors.Is(err, ErrRegistryRedirect) {
		// The journal keeps its reason (registry-unavailable); the log line
		// names the cause and its fix, never the redirect URL.
		c.log("delivery-registry-redirect-refused module=" + module.Name + " revision=" + run.SourceSHA[:12] +
			" hint=set spec.disableRedirect=true on configs.imageregistry.operator.openshift.io/cluster")
	}
	if err != nil {
		return stop("registry-unavailable")
	}
	if digestOf(facts.TagDigest) == "" || digestOf(facts.TagDigest) != ImageDigest(image, c.Settings.Registry+"/"+module.Name) {
		return stop("digest-mismatch")
	}
	if facts.Revision != run.SourceSHA {
		return stop("revision-mismatch")
	}
	record, _ := json.Marshal(Release{Version: ReleaseVersion, Signed: false, RunID: run.ID, MergeID: run.MergeID, MergeRecordSHA256: run.MergeRecordSHA256,
		Repository: run.Repository, IssueNumber: run.IssueNumber, SourceSHA: run.SourceSHA, Module: module.Name, Pipeline: ImagePipeline,
		PipelineRun: PipelineRunName(run.ID), BaseImage: inst.Delivery.BaseImage, Image: image, RevisionLabel: facts.Revision, VerifiedAt: c.now().UTC()})
	if c.complete(ctx, run, store.EffectRelease, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded, Image: image, Record: record}) != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	return "", nil
}

// apiTimeout bounds every single Kubernetes, Tekton or registry call, so a
// request the server accepted but never answers cannot hold the sequential
// poll loop; a timed-out observation is retried until the stage's deadline.
const apiTimeout = 30 * time.Second

func bounded(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, apiTimeout)
}

// observed is the Deployment state a patch is conditioned on.
type observed struct {
	uid        string
	index      int
	image      string
	digest     string // the image the pods run, by digest
	generation int64
}

// observe reads the module's Deployment and the digest its pods run. The
// digest is required: the image reference's own digest, or the ready pods'
// uniform imageID digest for a tag reference. Without it a rollback could
// not be verified, so the delivery does not start.
func (c *Controller) observe(ctx context.Context, namespace string, module project.DeliveryModule) (observed, error) {
	call, cancel := bounded(ctx)
	d, err := c.Cluster.GetDeployment(call, namespace, module.Deployment)
	cancel()
	if apierrors.IsNotFound(err) {
		return observed{}, ErrPrecondition
	}
	if err != nil {
		return observed{}, err
	}
	index := slices.IndexFunc(d.Containers, func(x Container) bool { return x.Name == module.Container })
	if index < 0 || len(d.Selector) == 0 {
		return observed{}, ErrPrecondition
	}
	o := observed{uid: d.UID, index: index, image: d.Containers[index].Image, generation: d.Generation}
	o.digest = referenceDigest(o.image)
	if o.digest == "" {
		call, cancel := bounded(ctx)
		pods, err := c.Cluster.ListPods(call, namespace, d.Selector)
		cancel()
		if err != nil {
			return observed{}, err
		}
		for _, pod := range pods {
			for _, status := range pod.Containers {
				if status.Name != module.Container || !pod.Ready || pod.Terminating {
					continue
				}
				digest := digestOf(status.ImageID)
				if digest == "" || (o.digest != "" && digest != o.digest) {
					return observed{}, ErrPrecondition
				}
				o.digest = digest
			}
		}
		if o.digest == "" {
			return observed{}, ErrPrecondition
		}
	}
	return o, nil
}

// patch replaces the container image from o.image to target, conditioned on
// the observed Deployment (UID, generation, container name, current image).
// It returns the generation of the patched object from the API server's own
// answer, ErrPrecondition when the API server refused the condition
// (nothing changed), or errPatchUncertain for any other outcome: a lost
// answer is never resolved by a later read, which could show another
// writer's generation or a patch the server applies later.
func (c *Controller) patch(ctx context.Context, namespace string, module project.DeliveryModule, o observed, target string) (int64, error) {
	raw, err := deployment.CompileImagePatch(deployment.ImagePatch{UID: o.uid, Generation: o.generation, Index: o.index, Container: module.Container, Current: o.image, Image: target})
	if err != nil {
		return 0, ErrPrecondition
	}
	call, cancel := bounded(ctx)
	d, err := c.Cluster.PatchDeployment(call, namespace, module.Deployment, raw)
	cancel()
	switch {
	case errors.Is(err, ErrPrecondition):
		return 0, err
	case err != nil:
		return 0, errPatchUncertain
	case d.UID == o.uid && o.index < len(d.Containers) && d.Containers[o.index].Name == module.Container &&
		d.Containers[o.index].Image == target && d.Generation > o.generation:
		return d.Generation, nil
	default:
		return 0, errPatchUncertain
	}
}

var errPatchUncertain = errors.New("patch outcome unknown")

// rollout waits until the Deployment (the patched object, by UID, at or
// after the patched generation) is fully rolled out and every ready pod
// runs digest. It returns "" on success or rollout-timeout or
// rollout-failed (a progress deadline, or another object under the name);
// errClaimLost aborts.
func (c *Controller) rollout(ctx context.Context, run *store.DeliveryRun, namespace string, module project.DeliveryModule, target observed, seconds int) (string, error) {
	uid, generation, digest := target.uid, target.generation, target.digest
	// still reports that d is the patched object at the patched generation,
	// still running the patched image in the module's container.
	still := func(d Deployment) bool {
		return d.UID == uid && d.Generation == generation && target.index < len(d.Containers) &&
			d.Containers[target.index].Name == module.Container && d.Containers[target.index].Image == target.image
	}
	s := c.settings()
	deadline := c.now().Add(time.Duration(seconds) * time.Second)
	for {
		call, cancel := bounded(ctx)
		d, err := c.Cluster.GetDeployment(call, namespace, module.Deployment)
		cancel()
		if err == nil {
			if !still(d) {
				// Another object, or another writer's change: never
				// combine observations of different specifications.
				return "rollout-failed", nil
			}
			if d.ProgressDeadlineExceeded && d.ObservedGeneration >= d.Generation {
				return "rollout-failed", nil
			}
			if rolledOut(d) {
				call, cancel := bounded(ctx)
				pods, err := c.Cluster.ListPods(call, namespace, d.Selector)
				cancel()
				if err == nil && podsRun(pods, module.Container, digest, d.Replicas) {
					// Read again: the pods must belong to the same
					// specification, still fully rolled out.
					call, cancel := bounded(ctx)
					again, err := c.Cluster.GetDeployment(call, namespace, module.Deployment)
					cancel()
					if err == nil && still(again) && rolledOut(again) {
						return "", nil
					}
					if err == nil && !still(again) {
						return "rollout-failed", nil
					}
				}
			}
		}
		if !c.now().Before(deadline) {
			return "rollout-timeout", nil
		}
		if c.sleep(ctx, s.Poll) != nil || c.renew(ctx, run) != nil {
			return "", errClaimLost
		}
	}
}

func rolledOut(d Deployment) bool {
	return d.Replicas > 0 && d.ObservedGeneration >= d.Generation && d.UpdatedReplicas == d.Replicas && d.ReadyReplicas == d.Replicas &&
		d.AvailableReplicas == d.Replicas && d.UnavailableReplicas == 0 && len(d.Selector) > 0
}

// podsRun reports that at least replicas ready, non-terminating pods run the
// container with digest, and that no ready pod runs another digest.
func podsRun(pods []Pod, container, digest string, replicas int32) bool {
	if digest == "" {
		return false
	}
	matching := int32(0)
	for _, pod := range pods {
		if !pod.Ready || pod.Terminating {
			continue
		}
		for _, status := range pod.Containers {
			if status.Name != container {
				continue
			}
			if digestOf(status.ImageID) != digest {
				return false
			}
			matching++
		}
	}
	return matching >= replicas
}

// smoke requests every smoke path through the module's Service DNS name
// (the Deployment name in the production namespace, on the module port)
// until one round answers 200 everywhere or seconds pass. It returns ""
// on success or smoke-failed; errClaimLost aborts.
func (c *Controller) smoke(ctx context.Context, run *store.DeliveryRun, namespace string, module project.DeliveryModule, seconds int) (string, error) {
	s := c.settings()
	deadline := c.now().Add(time.Duration(seconds) * time.Second)
	for {
		if c.smokeRound(ctx, namespace, module) {
			return "", nil
		}
		if !c.now().Before(deadline) {
			return "smoke-failed", nil
		}
		if c.sleep(ctx, s.Poll) != nil || c.renew(ctx, run) != nil {
			return "", errClaimLost
		}
	}
}

// smokeRound requests every smoke path once through the module's Service
// DNS name and reports whether every request answered 200.
func (c *Controller) smokeRound(ctx context.Context, namespace string, module project.DeliveryModule) bool {
	base := "http://" + module.Deployment + "." + namespace + ".svc.cluster.local:" + strconv.Itoa(module.Port)
	for _, path := range module.Smoke {
		request, cancel := context.WithTimeout(ctx, 5*time.Second)
		status, err := c.Prober.Get(request, base+path)
		cancel()
		if err != nil || status != 200 {
			return false
		}
	}
	return true
}

// Soak diagnostics: the failure a soak rollback answers.
const (
	SoakSmokeFailed = "soak-smoke-failed"
	SoakRestart     = "soak-restart"
	SoakUnready     = "soak-unready"
)

// soakObservationGrace is how many poll intervals past the soak window the
// controller keeps trying to read the module's pods when the read at the
// end of the window failed; without a pod observation at or after the end
// the soak is not certified.
const soakObservationGrace = 3

// podWatch is what the soak remembers of one pod, by UID (or name when the
// API server reported none): the container restart counts when it was first
// seen, and whether it was ever seen ready.
type podWatch struct {
	restarts map[string]int32
	ready    bool
}

// soakWatch follows the module's pods through the soak window.
type soakWatch map[string]*podWatch

// observe compares one pod list with what the soak saw before. A container
// whose restart count grew since its pod was first seen is soak-restart; a
// pod that was seen ready and is now not ready, terminating or gone is
// soak-unready. A pod first seen not ready (one that is still starting) is
// followed until it becomes ready; its restart counts are its baseline.
func (w soakWatch) observe(pods []Pod) string {
	present := map[string]bool{}
	diagnostic := ""
	for _, pod := range pods {
		key := pod.UID
		if key == "" {
			key = "name/" + pod.Name
		}
		present[key] = true
		seen := w[key]
		if seen == nil {
			seen = &podWatch{restarts: map[string]int32{}}
			for _, status := range pod.Containers {
				seen.restarts[status.Name] = status.RestartCount
			}
			w[key] = seen
		}
		for _, status := range pod.Containers {
			baseline, ok := seen.restarts[status.Name]
			if !ok {
				seen.restarts[status.Name] = status.RestartCount
				continue
			}
			if status.RestartCount > baseline {
				return SoakRestart
			}
		}
		switch {
		case pod.Ready && !pod.Terminating:
			seen.ready = true
		case seen.ready:
			diagnostic = SoakUnready
		}
	}
	for key, seen := range w {
		if seen.ready && !present[key] {
			diagnostic = SoakUnready
		}
	}
	return diagnostic
}

// soak keeps production under observation for seconds after the first
// passing smoke round (delivery.soakSeconds): on every round the module's
// pods must show no container restart and no ready pod that left readiness,
// and every smoke path must answer 200. It returns "" once the window has
// passed with a pod observation at or after its end, or soak-restart,
// soak-unready or soak-smoke-failed at the first failing round (a pod read
// that keeps failing past the window is soak-unready: readiness was not
// confirmed); errClaimLost aborts.
func (c *Controller) soak(ctx context.Context, run *store.DeliveryRun, namespace string, module project.DeliveryModule, seconds int) (string, error) {
	s := c.settings()
	deadline := c.now().Add(time.Duration(seconds) * time.Second)
	grace := deadline.Add(soakObservationGrace * s.Poll)
	watch := soakWatch{}
	var selector map[string]string
	for {
		observed := false
		if selector == nil {
			call, cancel := bounded(ctx)
			d, err := c.Cluster.GetDeployment(call, namespace, module.Deployment)
			cancel()
			if err == nil && len(d.Selector) > 0 {
				selector = d.Selector
			}
		}
		if selector != nil {
			call, cancel := bounded(ctx)
			pods, err := c.Cluster.ListPods(call, namespace, selector)
			cancel()
			if err == nil {
				if diagnostic := watch.observe(pods); diagnostic != "" {
					return diagnostic, nil
				}
				observed = true
			}
		}
		if !c.smokeRound(ctx, namespace, module) {
			return SoakSmokeFailed, nil
		}
		now := c.now()
		if observed && !now.Before(deadline) {
			return "", nil
		}
		if !now.Before(grace) {
			return SoakUnready, nil
		}
		if c.sleep(ctx, s.Poll) != nil || c.renew(ctx, run) != nil {
			return "", errClaimLost
		}
	}
}

// deploy patches, verifies the rollout and production, and rolls back once.
func (c *Controller) deploy(ctx context.Context, inst Installed, module project.DeliveryModule, run *store.DeliveryRun, image string) (string, error) {
	namespace := inst.Delivery.Namespace
	digest := referenceDigest(image)
	if err := c.Journal.AdvanceDelivery(ctx, run, store.StageDeploy); err != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	// A Deployment already on the released image is refused by the patch
	// compiler (current == image), like any other precondition.
	o, err := c.observe(ctx, namespace, module)
	if err := c.Journal.BeginDeliveryEffect(ctx, run, store.EffectPatch, store.DeliveryIntent{ResourceName: module.Deployment, PreviousImage: o.image, Image: image}); err != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	refuse := func() (string, error) {
		if c.complete(ctx, run, store.EffectPatch, failed("patch-precondition")) != nil {
			return "claim-lost", ErrDeliveryFlow
		}
		return c.finish(ctx, run, store.DeliveryFailed, "patch-precondition", "")
	}
	// The rollback target must be admissible: the previous image pinned by
	// digest must be a module image of the pinned registry (the Deployment
	// admission policy admits nothing else). The installation therefore
	// starts every managed Deployment on such an image (the production
	// role's bootstrap does); otherwise the delivery does not start.
	if err == nil && ImageDigest(pinned(o.image, o.digest), c.Settings.Registry+"/"+module.Name) == "" {
		err = ErrPrecondition
	}
	if errors.Is(err, ErrPrecondition) {
		return refuse()
	}
	if err != nil {
		// The Deployment could not be read: nothing was sent.
		if c.complete(ctx, run, store.EffectPatch, store.DeliveryOutcome{Outcome: store.OutcomeNotSent}) != nil {
			return "claim-lost", ErrDeliveryFlow
		}
		return c.finish(ctx, run, store.DeliveryStopped, "deployment-unavailable", "")
	}
	// Renew right before and after the patch, so the claim covers the
	// whole window in which the effect may be sent (a claim that lapses
	// anyway leaves the intent open, and recovery quarantines the run).
	if c.renew(ctx, run) != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	// The freeze was last read by the poll that claimed or resumed the
	// run; read it again here, at the last boundary before the production
	// patch is sent (the authority rule checks the freeze at every effect
	// boundary). A freeze set since stops the run with the patch recorded
	// not-sent: nothing is patched, rolled out or probed.
	fresh, err := c.Load()
	if err != nil {
		// A failed read: nothing was sent, so the patch intent is closed
		// not-sent; the claim lapses and recovery stops the run as
		// expired instead of quarantining an open intent as uncertain.
		_ = c.complete(ctx, run, store.EffectPatch, store.DeliveryOutcome{Outcome: store.OutcomeNotSent})
		return "claim-lost", ErrDeliveryFlow
	}
	if fresh.Frozen {
		if c.complete(ctx, run, store.EffectPatch, store.DeliveryOutcome{Outcome: store.OutcomeNotSent}) != nil {
			return "claim-lost", ErrDeliveryFlow
		}
		return c.finish(ctx, run, store.DeliveryStopped, "policy-frozen", "")
	}
	generation, err := c.patch(ctx, namespace, module, o, image)
	if c.renew(ctx, run) != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	switch {
	case errors.Is(err, ErrPrecondition):
		return refuse()
	case err != nil:
		// Production may run the new image or not: leave the intent open
		// and quarantine the run for a person.
		return c.finish(ctx, run, store.DeliveryQuarantined, "uncertain", "")
	}
	if c.complete(ctx, run, store.EffectPatch, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded, ResourceUID: o.uid}) != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	released := observed{uid: o.uid, index: o.index, image: image, digest: digest, generation: generation}
	if err := c.Journal.BeginDeliveryEffect(ctx, run, store.EffectRollout, store.DeliveryIntent{Image: image}); err != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	diagnostic, err := c.rollout(ctx, run, namespace, module, released, inst.Delivery.RolloutSeconds)
	if err != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	if diagnostic != "" {
		if c.complete(ctx, run, store.EffectRollout, failed(diagnostic)) != nil {
			return "claim-lost", ErrDeliveryFlow
		}
		return c.rollback(ctx, inst, module, run, o, released, diagnostic)
	}
	if c.complete(ctx, run, store.EffectRollout, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded}) != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	if err := c.Journal.AdvanceDelivery(ctx, run, store.StageProductionVerify); err != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	if err := c.Journal.BeginDeliveryEffect(ctx, run, store.EffectSmoke, store.DeliveryIntent{}); err != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	diagnostic, err = c.smoke(ctx, run, namespace, module, inst.Delivery.SmokeSeconds)
	if err != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	if diagnostic != "" {
		if c.complete(ctx, run, store.EffectSmoke, failed(diagnostic)) != nil {
			return "claim-lost", ErrDeliveryFlow
		}
		return c.rollback(ctx, inst, module, run, o, released, diagnostic)
	}
	if c.complete(ctx, run, store.EffectSmoke, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded}) != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	// An operator's failure drill (docs/operations/delivery-controller.md#failure-drill):
	// only after the real smoke checks passed (a real failure has already
	// rolled back above, and leaves the drill armed), the journal consumes
	// the module's armed drill and records the drill failure, and the run
	// takes the real rollback, whose recovery runs the real smoke checks
	// against the restored image.
	drill, drilled, err := c.Journal.InjectDeliveryDrill(ctx, run)
	if err != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	if drilled {
		c.log("delivery-drill-injected module=" + module.Name + " drill=" + drill + " run=" + run.ID)
		return c.rollback(ctx, inst, module, run, o, released, store.DrillSmokeFailed)
	}
	if seconds := inst.Delivery.SoakSeconds; seconds > 0 {
		// The soak window: its intent is the soak start, its outcome the
		// soak end. Any failure takes the same bounded rollback.
		if err := c.Journal.BeginDeliveryEffect(ctx, run, store.EffectSoak, store.DeliveryIntent{}); err != nil {
			return "claim-lost", ErrDeliveryFlow
		}
		diagnostic, err = c.soak(ctx, run, namespace, module, seconds)
		if err != nil {
			return "claim-lost", ErrDeliveryFlow
		}
		if diagnostic != "" {
			if c.complete(ctx, run, store.EffectSoak, failed(diagnostic)) != nil {
				return "claim-lost", ErrDeliveryFlow
			}
			return c.rollback(ctx, inst, module, run, o, released, diagnostic)
		}
		if c.complete(ctx, run, store.EffectSoak, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded}) != nil {
			return "claim-lost", ErrDeliveryFlow
		}
	}
	return c.finish(ctx, run, store.DeliverySucceeded, "", "")
}

// rollback restores the observed previous image once, conditioned on the
// Deployment still being the object and generation the delivery patch
// produced (so a later writer's change is never overwritten), then verifies
// the recovery: the rollout to the previous digest and the smoke checks.
// The journal refuses a second rollback of the run.
func (c *Controller) rollback(ctx context.Context, inst Installed, module project.DeliveryModule, run *store.DeliveryRun, before, released observed, cause string) (string, error) {
	namespace := inst.Delivery.Namespace
	if err := c.Journal.BeginDeliveryEffect(ctx, run, store.EffectRollback, store.DeliveryIntent{ResourceName: module.Deployment, PreviousImage: before.image}); err != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	quarantine := func(diagnostic, reason string) (string, error) {
		if diagnostic != "" && c.complete(ctx, run, store.EffectRollback, failed(diagnostic)) != nil {
			return "claim-lost", ErrDeliveryFlow
		}
		return c.finish(ctx, run, store.DeliveryQuarantined, reason, cause)
	}
	// Restore the previous image by its digest, never by a tag that may
	// have moved since it was observed.
	previous := pinned(before.image, before.digest)
	if c.renew(ctx, run) != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	generation, err := c.patch(ctx, namespace, module, released, previous)
	if c.renew(ctx, run) != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	switch {
	case errors.Is(err, ErrPrecondition):
		return quarantine("patch-precondition", "rollback-uncertain")
	case err != nil:
		return quarantine("", "rollback-uncertain")
	}
	if c.complete(ctx, run, store.EffectRollback, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded, ResourceUID: before.uid}) != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	if err := c.Journal.BeginDeliveryEffect(ctx, run, store.EffectRecovery, store.DeliveryIntent{}); err != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	diagnostic, err := c.rollout(ctx, run, namespace, module, observed{uid: before.uid, index: before.index, image: previous, digest: before.digest, generation: generation}, inst.Delivery.RolloutSeconds)
	if err != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	reason := "rollback-uncertain"
	if diagnostic == "" {
		reason = "recovery-failed"
		diagnostic, err = c.smoke(ctx, run, namespace, module, inst.Delivery.SmokeSeconds)
		if err != nil {
			return "claim-lost", ErrDeliveryFlow
		}
	}
	if diagnostic != "" {
		if c.complete(ctx, run, store.EffectRecovery, failed(diagnostic)) != nil {
			return "claim-lost", ErrDeliveryFlow
		}
		return c.finish(ctx, run, store.DeliveryQuarantined, reason, cause)
	}
	if c.complete(ctx, run, store.EffectRecovery, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded}) != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	return c.finish(ctx, run, store.DeliveryFailed, "rolled-back", cause)
}

// ModulePlanFits reports whether the modules' run-start list (names sorted
// and joined by ":") fits one flow-event attribute value (64 characters).
func ModulePlanFits(modules []project.DeliveryModule) bool {
	n := -1
	for _, module := range modules {
		n += len(module.Name) + 1
	}
	return n <= 64
}

// confirmedRefusal reports an API answer that refused the create (so it did
// not happen), as opposed to a lost or timed-out response.
func confirmedRefusal(err error) bool {
	// Only answers that refuse the request before it is stored; any other
	// status (5xx with or without a cause, 409 AlreadyExists, 429) is
	// reconciled by name.
	return apierrors.IsBadRequest(err) || apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) || apierrors.IsInvalid(err) ||
		apierrors.IsNotFound(err) || apierrors.IsMethodNotSupported(err)
}

// ownedRun reports that a PipelineRun is the one this request creates: the
// image pipeline, labelled with the delivery run.
func ownedRun(object map[string]any, r ImageRequest) bool {
	metadata, _ := object["metadata"].(map[string]any)
	labels, _ := metadata["labels"].(map[string]any)
	spec, _ := object["spec"].(map[string]any)
	ref, _ := spec["pipelineRef"].(map[string]any)
	return metadata["name"] == r.Name && labels["ai-sdlc.io/delivery-run"] == strings.TrimPrefix(r.RunID, "delivery-")[:40] &&
		labels["ai-sdlc.io/revision"] == r.Revision && ref["name"] == ImagePipeline
}

func runUIDOf(object map[string]any) string {
	metadata, _ := object["metadata"].(map[string]any)
	uid, _ := metadata["uid"].(string)
	return uid
}

// pinned returns image pinned by digest: unchanged when it already ends in
// that digest, else its repository (any tag or digest removed) at digest.
func pinned(image, digest string) string {
	if referenceDigest(image) == digest {
		return image
	}
	repository := image
	if i := strings.Index(repository, "@"); i >= 0 {
		repository = repository[:i]
	}
	if slash, colon := strings.LastIndex(repository, "/"), strings.LastIndex(repository, ":"); colon > slash {
		repository = repository[:colon]
	}
	return repository + "@sha256:" + digest
}

// referenceDigest returns the sha256 hex of an image reference pinned by
// digest ("<repository>@sha256:<hex>"), or "". A tag that looks like a digest
// ("repo/sha256:<hex>") is not a digest.
func referenceDigest(reference string) string {
	i := strings.LastIndex(reference, "@sha256:")
	if i < 0 || !sha256Hex.MatchString(reference[i+len("@sha256:"):]) {
		return ""
	}
	return reference[i+len("@sha256:"):]
}
