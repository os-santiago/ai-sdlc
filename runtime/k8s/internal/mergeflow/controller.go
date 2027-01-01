// Package mergeflow joins historical publication facts to fresh issue, policy
// and forge checks. Only the explicitly enabled release-manager loop calls it;
// it has no external route.
package mergeflow

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/checkretry"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergerecovery"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergewriter"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/merging"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publication"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publicationflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verificationflow"
)

var ErrMerge = errors.New("merge controller authority unavailable or denied")

type Gates interface {
	Collect(context.Context, mergegate.Expected, mergegate.Policy) (mergegate.Observation, error)
}
type Transport interface {
	Merge(context.Context, mergegate.Expected, int, mergewriter.Fence) (mergewriter.Receipt, error)
}
type Runtime struct {
	DB         *store.DB
	Policy     verificationflow.PolicyLoader
	Review     publicationflow.ReviewLoader
	Identity   func() (authority.Identity, error)
	GatePolicy func(projectSHA256 string) (mergegate.Policy, error)
	Gates      Gates
	Writer     Transport
	// Superseder, when set, closes stranded pull requests with one comment
	// (Strandings, issue #1508); unset, stranded publications are only
	// recorded and reported.
	Superseder Superseder
	// StrandingFinishTimeout bounds recording one supersession or branch
	// deletion outcome; zero, or more than SupersessionFinishTimeout, means
	// SupersessionFinishTimeout (finishBound).
	StrandingFinishTimeout time.Duration
	// Reconciler and Observer, when both set, resolve an uncertain merge
	// effect that quarantines merges by a read-only forge observation.
	Reconciler *mergerecovery.Reconciler
	Observer   mergerecovery.Observer
	// Rotation, when set, orders selection so a publication whose gate stays
	// unready cannot hold later ones, and parks one whose pull request was
	// closed. It must outlive a single poll.
	Rotation *Rotation
	// Selector, when set, replaces store selection (DB.NextRotatedMergePublication)
	// with the same contract; tests use it to observe the rotation passed.
	Selector func(context.Context, store.MergeSelection, store.MergeRotation) (string, error)
	// Waiting, when set, receives the bounded blockers of a publication whose
	// gate is not ready, so the caller can log and count them. It never
	// carries forge text.
	Waiting func(Wait)
	// Stopped, when set, receives the bounded description of a publication
	// this poll stopped for good (StateRequiredCheckFailed), so the caller
	// can log its pull request. Like Waiting, it never carries forge text.
	Stopped func(Wait)
	// RequiredCheckFailed, when set, receives a publication whose gate
	// observed a required check that failed for good on the expected head,
	// before the refusal is signed and recorded, with at most
	// RequiredCheckFailedTimeout to act: the poll stops waiting for it at
	// that deadline even if it ignores its context. CI-failure repair decides there
	// (cifailureflow). The journal still decides the outcome: RefuseMerge
	// stops the publication unless a repair round of it is open.
	RequiredCheckFailed func(context.Context, Wait)
	// InfraRetry, when set, classifies a required check that failed for
	// good before it is refused (issue #1358): when every failed required
	// check failed on infrastructure (checkretry signatures), the failed
	// jobs are re-run once per head instead. The re-run's own failure, and
	// any other failure (or with InfraRetry unset), is refused as
	// store.MergeRequiredCheckFailed as before, so CI-failure repair still
	// decides on it.
	InfraRetry InfraRetry
	// Infra, when set, receives the bounded outcome of each infrastructure
	// classification, for the log and the metric. It never carries forge
	// or log text.
	Infra func(InfraOutcome)
	// Now, when set, replaces the wall clock of the infrastructure retry's
	// backoff and register window (tests).
	Now func() time.Time
}

// InfraRetry classifies the failed required checks of the expected head
// and re-runs their failed jobs (checkretry.Client over
// mergegate.Client.FailedRuns). ClassifyNonRequired classifies the failed
// checks that are not required of a head the gate reports
// NonRequiredCheckFailed (mergegate.Client.FailedNonRequiredRuns, issue
// #1502).
type InfraRetry interface {
	Classify(context.Context, mergegate.Expected) (checkretry.Classification, error)
	ClassifyNonRequired(context.Context, mergegate.Expected) (checkretry.Classification, error)
	Rerun(context.Context, checkretry.Classification) error
}

// Infrastructure retry bounds (issue #1358). The failed jobs of a head are
// re-run at most store.MaxInfraRetriesPerHead times (once), no earlier than
// InfraRetryBackoff after the failed run completed and only once every
// workflow run of them has completed (GitHub refuses rerun-failed-jobs
// before). Until the re-run is recorded, the controller waits for the
// workflow runs, and out a transient forge error, for at most
// InfraRunCompleteWindow after the failure completed: waiting spends
// nothing, and the window fits long sibling jobs. Then it keeps today's
// refusal. Once the re-run is recorded, a failure on a newer run attempt
// than the recorded one is the re-run's own failure (GitHub's attempts, no
// clock), refused as store.MergeRequiredCheckFailed. A failure still on the
// recorded attempt is the run that was re-run: for at most
// InfraRetryRegisterWindow after the record the controller waits for the
// re-run to show, waits out transient forge errors, and sends the re-run
// again while GitHub reports no newer attempt of the recorded runs (a
// restart between the record and the call, or a transient refusal of it:
// no re-run exists yet, so this is not a second one; GitHub refuses a re-run
// of a run whose re-run is already queued or in progress). A re-run that
// never showed by then is refused as store.MergeRequiredCheckFailed.
// InfraClassifyTimeout bounds the forge reads of one classification.
//
// The windows compare the release manager's clock with GitHub's completion
// time (InfraRunCompleteWindow) and with the database's record time
// (InfraRetryRegisterWindow); skew between them only moves a window, never
// the decision between a re-run's failure and the run that was re-run.
const (
	InfraRetryBackoff        = 60 * time.Second
	InfraRunCompleteWindow   = 60 * time.Minute
	InfraRetryRegisterWindow = 10 * time.Minute
	InfraClassifyTimeout     = 15 * time.Second
)

// Infrastructure retry states of PollOnce. StateInfraRetry: the failed
// jobs were re-run and the journal recorded it. StateInfraRetryWaiting: the
// workflow run, the backoff, a transient forge error or the re-run has not
// passed or shown yet.
const (
	StateInfraRetry        = "merge-required-check-infra-retry"
	StateInfraRetryWaiting = "merge-waiting-for-infra-retry"
)

// A head held only by failed checks that are not required, under the
// manifest's strictChecks (mergegate.Observation.NonRequiredCheckFailed,
// issues #1502 and #1589). Waiting never turns it ready, so the controller
// classifies the failures like a failed required check:
//
//   - on infrastructure, the failed jobs are re-run once per head (the same
//     journal record and windows as a required check, StateInfraRetry). When
//     the forge cannot re-run them (CodeQL default setup answers 403 "cannot
//     be retried"), the credential lacks the Actions write permission, the
//     re-run failed again, or it never showed, the publication is stopped
//     with StateNonRequiredCheckInfraFailure (store reason
//     non-required-check-infra-failure);
//   - otherwise (a real finding, or a classification that cannot be read)
//     it still blocks: the controller waits (StateNonRequiredCheckWaiting)
//     until NonRequiredCheckFailedWindow after the newest failure completed,
//     so a person may re-run or dismiss the check, then stops the
//     publication with StateNonRequiredCheckFailed (store reason
//     non-required-check-failed).
//
// The policy never merges past a failed check: strictChecks declares that
// every reported check must pass, and a failed CodeQL analysis means the
// code was not scanned. Each stop is terminal and frees the issue's lane
// at once; the issue is delivered again by the re-delivery procedure.
const (
	StateNonRequiredCheckInfraFailure = "merge-non-required-check-infra-failure"
	StateNonRequiredCheckFailed       = "merge-non-required-check-failed"
	StateNonRequiredCheckWaiting      = "merge-waiting-for-non-required-check"
	NonRequiredCheckFailedWindow      = 60 * time.Minute
)

// InfraOutcome is the bounded result of one infrastructure classification:
// a state of InfraStates, the matched signature ID (checkretry table) and a
// cause of InfraCauses for a classification that kept today's refusal.
// NonRequired is set for the classification of failed checks that are not
// required (issue #1502).
type InfraOutcome struct {
	PullRequest             int
	State, Signature, Cause string
	NonRequired             bool
}

// InfraStates is the closed set of InfraOutcome states.
//
// infra-retry-exhausted is the re-run's own failure: refused as
// required-check-failed, with the signature of the failure it re-ran, so
// platform noise stays visible without hiding a candidate defect from
// CI-failure repair.
//
// non-required-wait: a check that is not required failed without a
// signature (or its classification could not be read) and the controller
// waits within NonRequiredCheckFailedWindow.
var InfraStates = []string{"not-infrastructure", "classification-unavailable", "backoff", "run-pending", "rerun-requested", "rerun-failed", "rerun-pending", "rerun-not-registered", "infra-retry-exhausted", "non-required-wait"}

// InfraCauses is the closed set of InfraOutcome causes. not-retryable: the
// forge cannot re-run the workflow run at all (a dynamic run such as CodeQL
// default setup); the failure is refused or stopped at once with that cause.
//
// evidence-changed: the classification was not read from the snapshot of
// the head's checks the controller decides on (its checks digest differs
// from the observation's, or an observation re-collected before a stop
// differs from the one classified: a failed run replaced on the same head,
// issue #1589). Nothing is decided on it; the poll waits and the next one
// observes and classifies again.
var InfraCauses = []string{"", checkretry.CauseNoSignature, checkretry.CauseNotActions, checkretry.CauseTooMany, "permission-actions-read", "permission-actions-write", "rate-limited", "forge-refused", "not-retryable", "run-not-completed", "unavailable", "evidence-changed"}

// infraCause names a forge error of the infrastructure retry with a cause
// of InfraCauses: permission for a missing Actions permission (read or
// write), rate-limited and forge-refused for the forge's other refusals.
func infraCause(e error, permission string) string {
	switch {
	case errors.Is(e, checkretry.ErrPermission):
		return permission
	case errors.Is(e, checkretry.ErrRateLimited):
		return "rate-limited"
	case errors.Is(e, checkretry.ErrNotRetryable):
		return "not-retryable"
	case errors.Is(e, checkretry.ErrRefused):
		return "forge-refused"
	}
	return "unavailable"
}

// RequiredCheckFailedTimeout bounds the RequiredCheckFailed hook, so the
// gate observation is still fresh enough to sign the refusal after it
// (sign requires five seconds of its 25-second validity left).
const RequiredCheckFailedTimeout = 10 * time.Second

// StateRequiredCheckFailed is the PollOnce state of a publication whose gate
// observed a required check on the expected head that concluded as failed
// (mergegate.Observation.RequiredCheckFailed). The release manager records
// the stop in the merge journal (store.MergeJournal.RefuseMerge, reason
// store.MergeRequiredCheckFailed) and never selects the publication again,
// instead of waiting on the gate until the publication's authority expires.
const StateRequiredCheckFailed = "merge-required-check-failed"

// Wait describes a published pull request the gate holds. Reasons is the
// sorted closed set of gate reasons (mergegate.Reasons); UnresolvedThreads is
// the gate's count of unresolved review threads.
type Wait struct {
	State             string
	PullRequest       int
	Reasons           []string
	UnresolvedThreads int
	// UnresolvedThreadsUnknown: the pull request has more review threads
	// than the gate can see, so UnresolvedThreads is 0 and the count unknown.
	UnresolvedThreadsUnknown bool
	// Infra is the infrastructure classification that decided a stop or a
	// wait (zero when none ran), so the stop's diagnostic names it. Like
	// every field above it holds only closed-set values.
	Infra InfraOutcome
	// The waiting publication, for follow-up steps such as external review
	// planning; never logged.
	PublicationID, CandidateID, ProjectSHA256 string
	Expected                                  mergegate.Expected
}

// waitStates maps each gate reason to the wait state that names it, in the
// order a wait state is chosen when several blockers hold one pull request:
// the first present reason names the state, and Wait.Reasons lists them all.
// native-merge-not-ready comes last because the forge reports it for any of
// the other blockers too.
var waitStates = []struct{ reason, state string }{
	{mergegate.ReasonNativeProtectionInsufficient, "merge-waiting-for-protection"},
	{mergegate.ReasonChecksNotPassed, "merge-waiting-for-checks"},
	{mergegate.ReasonChangesRequested, "merge-waiting-for-changes-requested"},
	{mergegate.ReasonThreadsUnresolved, "merge-waiting-for-review-threads"},
	{mergegate.ReasonNativeMergeNotReady, "merge-waiting-for-mergeability"},
}

// WaitStates is the closed set of states PollOnce returns for a gate that is
// not ready. "merge-waiting" names a gate that is not ready without a known
// reason.
func WaitStates() []string {
	out := []string{}
	for _, w := range waitStates {
		out = append(out, w.state)
	}
	return append(out, "merge-waiting")
}

// waitFor names the blockers of an observation that is not ready. Reasons
// outside the closed set are dropped, so nothing else reaches a log.
func waitFor(o mergegate.Observation) Wait {
	present := map[string]bool{}
	for _, reason := range o.Reasons {
		present[reason] = true
	}
	w := Wait{State: "merge-waiting", PullRequest: o.Expected.PullRequest, Reasons: []string{}}
	for _, known := range mergegate.Reasons {
		if present[known] {
			w.Reasons = append(w.Reasons, known)
		}
	}
	for _, candidate := range waitStates {
		if present[candidate.reason] {
			w.State = candidate.state
			break
		}
	}
	if present[mergegate.ReasonThreadsUnresolved] {
		switch {
		case o.UnresolvedThreadsUnknown:
			w.UnresolvedThreadsUnknown = true
		case o.UnresolvedThreads > 0 && o.UnresolvedThreads <= 100:
			w.UnresolvedThreads = o.UnresolvedThreads
		}
	}
	return w
}

func (r Runtime) journal() *store.MergeJournal {
	return store.NewMergeJournal(r.DB, func() (authority.Policy, error) { p, _, _, e := r.Policy(); return p, e })
}

// expected is the pull request state a merge must observe. Its head is the
// published commit or, once external review repair pushed rounds, the last
// pushed round's result, whose recorded parent chain leads back to the
// published commit (store.ExternalReviewMergeTarget); the tree is that head's
// and the lineage that recorded chain, so the gate accepts the head only with
// exactly the parent the lineage proves (the base for the published commit,
// the previous head for a round result). The base, branch and pull request
// never change.
func (r Runtime) expected(ctx context.Context, c publication.Command, f store.PublishedRecord) (mergegate.Expected, error) {
	var proof store.PublicationProof
	var effects []store.PublicationEvidence
	if authority.DecodeStrict(f.Proof, &proof) != nil || authority.DecodeStrict(f.Effects, &effects) != nil || len(effects) != 4 || proof.PublicationID != c.ID() {
		return mergegate.Expected{}, ErrMerge
	}
	target, e := r.DB.ExternalReviewMergeTarget(ctx, c.ID(), proof.CommitSHA, effects[0].Receipt.SHA)
	if e != nil {
		return mergegate.Expected{}, ErrMerge
	}
	return mergegate.Expected{Repository: c.Repository, PullRequest: proof.PullRequest, HeadSHA: target.Head, BaseSHA: c.SourceSHA, TreeSHA: target.Tree, Branch: proof.Branch, Lineage: target.Lineage}, nil
}

// gateChange names the first difference between the queued gate and its
// pre-send re-observation (for a gate no longer ready, its blocker in wait
// state precedence), or "" when the fresh observation is the same ready
// gate. Every name is a fixed constant.
func gateChange(queued, current mergegate.Observation) string {
	switch {
	case !queued.Ready || queued.MergeAuthorized || len(queued.Reasons) != 0:
		return "gate-queued-invalid"
	case current.MergeAuthorized:
		return "gate-not-ready"
	case !current.Ready || len(current.Reasons) != 0:
		// The same precedence as the wait states names the real blocker.
		present := map[string]bool{}
		for _, reason := range current.Reasons {
			present[reason] = true
		}
		for _, w := range waitStates {
			if present[w.reason] {
				return "gate-" + w.reason
			}
		}
		return "gate-not-ready"
	case queued.Expected != current.Expected:
		return "gate-changed-expected"
	case queued.PolicySHA256 != current.PolicySHA256:
		return "gate-changed-policy"
	case queued.ChecksSHA256 != current.ChecksSHA256:
		return "gate-changed-checks"
	case queued.ReviewsSHA256 != current.ReviewsSHA256:
		return "gate-changed-reviews"
	}
	return ""
}

// StopError names the bounded stage that stopped a claimed merge run. The
// stage is diagnostic only: the journal, not this controller, decides whether
// the run sent nothing (store.StopMerge records "not-sent" only when, under the
// request's row lock, no merge effect exists or the only one is sealed
// not-sent). So a "publication-fence" stop whose not-sent seal failed, or an
// "effect-intent" stop whose intent commit landed, stays "uncertain" and is
// never retried. Exhausted is set when the journal recorded this not-sent
// request as the publication's last allowed attempt. It unwraps to ErrMerge.
//
// Gate, for a "gate-unavailable" stop, names the check that refused the
// pre-send gate re-observation (mergegate.DenialReason; see DiagnosticGate).
type StopError struct {
	Stage     string
	Exhausted bool
	Gate      string
}

func (e StopError) Error() string { return "merge stopped at " + e.Stage }
func (e StopError) Unwrap() error { return ErrMerge }

// AttemptsExhausted reports whether a stop ended the publication's last
// allowed merge attempt (store.MergeAttempts) without sending anything.
func AttemptsExhausted(err error) bool {
	var stop StopError
	return errors.As(err, &stop) && stop.Exhausted
}

func stopped(stage string) error { return StopError{Stage: stage} }

// stopStages is the closed set of stage names a StopError may carry.
var stopStages = map[string]bool{
	// Before the claim or before any merge effect was begun.
	"request": true, "claim": true, "publication-fence": true, "gate-policy": true, "gate-manifest": true,
	"gate-unavailable": true, "gate-deadline": true, "gate-queued-invalid": true, "gate-not-ready": true,
	"gate-native-merge-not-ready": true, "gate-native-protection-insufficient": true,
	"gate-checks-not-passed": true, "gate-review-changes-requested": true, "gate-review-threads-unresolved": true,
	"gate-changed-expected": true, "gate-changed-policy": true, "gate-changed-checks": true,
	"gate-changed-reviews": true, "effect-intent": true, "transport-before-send": true,
	// After the merge request may have been sent.
	"transport": true, "sent-fence": true, "acknowledge": true, "finish": true,
}

// DiagnosticStage is bounded controller metadata for the stop log, for example
// "gate-changed-checks" or "transport". It never carries a response body, URL,
// credential or forge text; anything outside the closed set is "unknown".
func DiagnosticStage(err error) string {
	var stop StopError
	if !errors.As(err, &stop) || !stopStages[stop.Stage] {
		return "unknown"
	}
	return stop.Stage
}

// DiagnosticGate is the bounded gate denial of a stop or of an unavailable
// observation (mergegate.Denials), "unavailable" for a gate error without a
// denial reason, or "" when err carries none. It never carries forge text.
func DiagnosticGate(err error) string {
	var stop StopError
	var observation ObservationError
	gate := ""
	switch {
	case errors.As(err, &stop):
		gate = stop.Gate
	case errors.As(err, &observation):
		gate = observation.Gate
	}
	if gate == "" || gate == "unavailable" || slices.Contains(mergegate.Denials, gate) {
		return gate
	}
	return "unknown"
}

// ObservationError is a poll that ended "merge-observation-unavailable": the
// gate could not observe, or refused, the expected pull request. Gate names
// the check that refused it (mergegate.DenialReason), "unavailable" for a
// gate error without a reason. It unwraps to ErrMerge.
type ObservationError struct {
	PullRequest int
	Gate        string
}

func (e ObservationError) Error() string {
	return "merge observation unavailable: " + e.Gate
}
func (e ObservationError) Unwrap() error { return ErrMerge }

// gateDenial names a gate error for the stop log.
func gateDenial(e error) string {
	if reason := mergegate.DenialReason(e); reason != "" {
		return reason
	}
	return "unavailable"
}

// observationUnavailable is the error of a poll whose gate observation of
// the pull request failed.
func observationUnavailable(pullRequest int, e error) error {
	return ObservationError{PullRequest: pullRequest, Gate: gateDenial(e)}
}

// selection is the current merge selection: the authority, intake
// configuration, execution profile, review profile and configuration and
// verification recipe the merge loop requires a publication to have been
// recorded under.
func (r Runtime) selection() (authority.Policy, store.MergeSelection, error) {
	if r.Policy == nil || r.Review == nil {
		return authority.Policy{}, store.MergeSelection{}, ErrMerge
	}
	p, intake, profile, e := r.Policy()
	if e != nil {
		return p, store.MergeSelection{}, ErrMerge
	}
	review, e := r.Review()
	if e != nil {
		return p, store.MergeSelection{}, ErrMerge
	}
	return p, store.MergeSelection{AuthorityRevision: p.Revision(), IntakeConfiguration: intake.Digest(), ExecutionProfile: profile, ReviewProfile: review.Profile, ReviewConfiguration: review.Configuration, RecipeRevision: verification.CurrentRecipeRevision(p.Repository), Repository: p.Repository}, nil
}

// PollOnce is called only by the owning component loop. Waiting for CI does not
// reserve or extend a lease. An uncertain write blocks the component, and a
// publication whose request may have been sent is never turned into a fresh
// request. Only a request the journal recorded as "not-sent" (stopped before
// any merge effect was begun, or with its only effect sealed not-sent) leaves
// its publication selectable again, for a bounded number of attempts and only
// after the stopped command has expired (store.NextMergePublication). Each
// attempt observes the gate afresh and signs a new command.
func (r Runtime) PollOnce(ctx context.Context) (string, error) {
	if r.DB == nil || r.Policy == nil || r.Review == nil || r.Identity == nil || r.GatePolicy == nil || r.Gates == nil || r.Writer == nil {
		return "", ErrMerge
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	j := r.journal()
	if j.ExpireMerges(ctx) != nil {
		return "", ErrMerge
	}
	blocked, e := j.MergeBlocked(ctx)
	if e != nil {
		return "", ErrMerge
	}
	if blocked {
		if r.Reconciler == nil || r.Observer == nil {
			return "merge-quarantined", ErrMerge
		}
		// The failed request stays failed: reconciliation only records what the
		// forge shows. The quarantine lifts once no uncertain effect remains;
		// the next poll then selects work as usual.
		if _, _, e = r.Reconciler.Step(ctx, r.Observer); e != nil {
			return "merge-quarantined", ErrMerge
		}
		if blocked, e = j.MergeBlocked(ctx); e != nil || blocked {
			return "merge-quarantined", ErrMerge
		}
		return "merge-reconciled", nil
	}
	id, e := j.NextMerge(ctx)
	if e != nil {
		return "", ErrMerge
	}
	// observedGate receives the run's pre-send gate re-observation; for a
	// publication selected by this poll it replaces the wait recorded below.
	var observedGate func(mergegate.Observation)
	if id == "" {
		p, selection, e := r.selection()
		if e != nil {
			return "", ErrMerge
		}
		selectNext := r.DB.NextRotatedMergePublication
		if r.Selector != nil {
			selectNext = r.Selector
		}
		publicationID, e := selectNext(ctx, selection, r.Rotation.snapshot())
		if e != nil {
			return "", ErrMerge
		}
		if publicationID == "" {
			return "", nil
		}
		// Every selected publication goes to the back of the rotation,
		// whatever this poll finds, so the next poll offers the next one.
		// The rotation also keeps the publication's latest wait (cleared by
		// a gate observation that is not a wait, kept when the gate could
		// not be observed), so wait metrics do not depend on which
		// publication or request one poll happened to handle.
		park := ""
		var waited *Wait
		gateObserved := false
		defer func() { r.Rotation.observed(publicationID, park, gateObserved, waited) }()
		observedGate = func(o mergegate.Observation) {
			waited = nil
			if !o.Ready || len(o.Reasons) != 0 {
				wait := waitFor(o)
				waited = &wait
			}
		}
		c, fact, e := publicationflow.CurrentPublishedProof(ctx, r.DB, r.Policy, r.Review, publicationID)
		if e != nil {
			return "merge-authority-denied", ErrMerge
		}
		want, e := r.expected(ctx, c, fact)
		if e != nil {
			return "", ErrMerge
		}
		// The gate's merge settings come from the manifest the policy that
		// authorized the publication binds, never another policy load's.
		if p.Revision() != c.AuthorityRevision {
			return "", ErrMerge
		}
		gp, e := r.GatePolicy(p.ProjectSHA256)
		if errors.Is(e, mergegate.ErrManifest) {
			return "merge-gate-manifest", stopped("gate-manifest")
		}
		if e != nil {
			return "", ErrMerge
		}
		observed, e := r.Gates.Collect(ctx, want, gp)
		switch {
		case errors.Is(e, mergegate.ErrClosed):
			gateObserved = true
			// An observation, not a fault: the publication is parked (with a
			// growing backoff) so it is not re-observed every cycle, and is
			// observed again in case the pull request is reopened.
			park = ParkClosed
			return "merge-pull-request-closed", nil
		case errors.Is(e, mergegate.ErrMergedOutside):
			gateObserved = true
			park = ParkMergedOutside
			return "merge-pull-request-merged-outside", nil
		case e != nil:
			return "merge-observation-unavailable", observationUnavailable(want.PullRequest, e)
		}
		gateObserved = true
		// waitOn records and reports the wait of an infrastructure step.
		waitOn := func(step infraStep) string {
			wait := waitFor(step.observed)
			if step.state != "" {
				wait.State = step.state
			}
			wait.Infra = step.outcome
			wait.PublicationID, wait.CandidateID, wait.ProjectSHA256, wait.Expected = publicationID, c.CandidateID, p.ProjectSHA256, want
			waited = &wait
			if r.Waiting != nil {
				r.Waiting(wait)
			}
			return wait.State
		}
		var infra InfraOutcome
		if !observed.Ready && observed.NonRequiredCheckFailed && !observed.RequiredCheckFailed && r.InfraRetry != nil {
			// Issue #1502: a head held only by failed checks that are
			// not required is re-run once on infrastructure, otherwise
			// stopped after a bounded wait, instead of holding the lane.
			step := r.nonRequiredRetry(ctx, j, publicationID, c, fact, want, gp, observed)
			switch {
			case step.err != nil:
				return step.state, step.err
			case step.wait:
				return waitOn(step), nil
			case step.state != "":
				return step.state, nil
			}
			stopState := StateNonRequiredCheckFailed
			if step.reason == store.MergeNonRequiredCheckInfraFailure {
				stopState = StateNonRequiredCheckInfraFailure
			}
			request, state, e := r.sign(ctx, publicationID, c, fact, want, step.observed)
			if e != nil {
				return state, e
			}
			switch e = j.RefuseNonRequiredMerge(ctx, request, step.reason); {
			case errors.Is(e, store.ErrMergeRoundOpen):
				// An external review round may still push a new head.
				return waitOn(infraStep{observed: step.observed, outcome: step.outcome}), nil
			case e != nil:
				park = ParkRefusalDenied
				return "merge-refusal-denied", ErrMerge
			}
			if r.Stopped != nil {
				stop := waitFor(step.observed)
				stop.State, stop.Infra, stop.PublicationID, stop.CandidateID, stop.ProjectSHA256, stop.Expected = stopState, step.outcome, publicationID, c.CandidateID, p.ProjectSHA256, want
				r.Stopped(stop)
			}
			return stopState, nil
		}
		if !observed.Ready && observed.RequiredCheckFailed {
			// Terminal, not a wait: the observation was stable across the
			// gate's double read of the head's checks, a re-run in progress
			// counts as pending, and an unavailable observation never gets
			// here. A refusal that cannot be recorded is retried next poll.
			// While an external review round may still push a new head
			// (store.ErrMergeRoundOpen) the publication waits instead.
			if r.InfraRetry != nil {
				// An infrastructure failure is re-run once per head
				// instead (issue #1358); any other failure, or one that
				// cannot be classified, is refused as before.
				step := r.infraRetry(ctx, j, publicationID, c, fact, want, gp, observed)
				if step.err != nil || step.state != "" || step.wait {
					if step.wait {
						return waitOn(step), nil
					}
					return step.state, step.err
				}
				observed = step.observed
				infra = step.outcome
			}
			stopState := StateRequiredCheckFailed
			if r.RequiredCheckFailed != nil {
				failed := waitFor(observed)
				failed.State, failed.PublicationID, failed.CandidateID, failed.ProjectSHA256, failed.Expected = StateRequiredCheckFailed, publicationID, c.CandidateID, p.ProjectSHA256, want
				// The bound holds even for a hook that ignores its context:
				// the poll stops waiting at the deadline and the journal
				// decides with whatever the hook recorded by then.
				hookCtx, cancel := context.WithTimeout(ctx, RequiredCheckFailedTimeout)
				done := make(chan struct{})
				go func() {
					defer close(done)
					r.RequiredCheckFailed(hookCtx, failed)
				}()
				select {
				case <-done:
				case <-hookCtx.Done():
				}
				cancel()
				// The hook read the forge meanwhile: the refusal binds a
				// fresh observation of the same failed runs (the same
				// checks digest). A failed run replaced or re-run in the
				// meantime is a wait, decided again next poll.
				current, e := r.Gates.Collect(ctx, want, gp)
				if e != nil {
					return "merge-observation-unavailable", observationUnavailable(want.PullRequest, e)
				}
				if current.Ready || !current.RequiredCheckFailed || current.NonRequiredCheckFailed || current.Expected != want || current.ChecksSHA256 != observed.ChecksSHA256 {
					return waitOn(infraStep{observed: current, outcome: infra}), nil
				}
				observed = current
			}
			request, state, e := r.sign(ctx, publicationID, c, fact, want, observed)
			if e != nil {
				return state, e
			}
			switch e = j.RefuseMerge(ctx, request); {
			case errors.Is(e, store.ErrMergeRoundOpen):
				// Falls through to the wait below.
			case e != nil:
				// Backs off like a closed pull request, so a refusal the
				// journal keeps denying stops (and logs) once per park,
				// not every poll.
				park = ParkRefusalDenied
				return "merge-refusal-denied", ErrMerge
			default:
				if r.Stopped != nil {
					stop := waitFor(observed)
					stop.State, stop.Infra, stop.PublicationID, stop.CandidateID, stop.ProjectSHA256, stop.Expected = stopState, infra, publicationID, c.CandidateID, p.ProjectSHA256, want
					r.Stopped(stop)
				}
				return stopState, nil
			}
		}
		if !observed.Ready {
			wait := waitFor(observed)
			wait.PublicationID, wait.CandidateID, wait.ProjectSHA256, wait.Expected = publicationID, c.CandidateID, p.ProjectSHA256, want
			waited = &wait
			if r.Waiting != nil {
				r.Waiting(wait)
			}
			return wait.State, nil
		}
		request, state, e := r.sign(ctx, publicationID, c, fact, want, observed)
		if e != nil {
			return state, e
		}
		if j.QueueMerge(ctx, request) != nil {
			return "merge-queue-denied", ErrMerge
		}
		id = request.ID
	}
	if e = r.run(ctx, j, id, observedGate); e != nil {
		var stop StopError
		if errors.As(e, &stop) {
			if exhausted, err := j.MergeAttemptsExhausted(ctx, id); err == nil && exhausted {
				stop.Exhausted = true
				e = stop
			}
		}
		return "merge-stopped", e
	}
	return "merge-complete", nil
}

// infraStep is the result of the infrastructure retry step: a refusal
// (store.MergeRequiredCheckFailed) with the fresh observation to sign it on,
// or a state for this poll (a wait when wait is set; an empty state of a
// wait is the observation's own wait state), or an error.
type infraStep struct {
	observed mergegate.Observation
	state    string
	wait     bool
	err      error
	// reason is the store refusal reason of a refusal: "" for
	// store.MergeRequiredCheckFailed, or a non-required reason.
	reason string
	// outcome is the last classification reported on the way.
	outcome InfraOutcome
}

func (r Runtime) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// reporter reports each classification outcome of one step to Infra and
// keeps the last one for the step's diagnostic.
type reporter struct {
	r           Runtime
	pr          int
	nonRequired bool
	last        InfraOutcome
}

// unbound reports whether a classification cannot be decided on with the
// observation it was taken for: its failed runs were listed from another
// snapshot of the head's checks (another checks digest), or, read without
// error, from no known snapshot. A classification that failed before the
// listing carries no digest and only its error counts.
func unbound(cls checkretry.Classification, e error, observed mergegate.Observation) bool {
	return cls.ChecksSHA256 != observed.ChecksSHA256 && (e == nil || cls.ChecksSHA256 != "")
}

// failedAt is the time the decision windows count from: the newest
// completion of the failures that make the observed head terminal, from the
// same snapshot as its flag (mergegate.Observation.FailedAt), never a later
// forge read that may fail. A bound classification's own completion time is
// the same instant and only stands in when the observation has none.
func failedAt(cls checkretry.Classification, e error, observed mergegate.Observation) time.Time {
	if !observed.FailedAt.IsZero() || unbound(cls, e, observed) {
		return observed.FailedAt
	}
	return cls.CompletedAt
}

// fresh re-collects the gate before a refusal or a re-run record and keeps
// it only while it is the observation the step classified: the same head,
// the same terminal kind and the same checks digest (so the same failed
// runs). Anything else is a wait, never a decision on stale evidence.
func (r Runtime) fresh(ctx context.Context, want mergegate.Expected, gp mergegate.Policy, observed mergegate.Observation, rep *reporter) infraStep {
	fresh, e := r.Gates.Collect(ctx, want, gp)
	if e != nil {
		return infraStep{state: "merge-observation-unavailable", err: observationUnavailable(want.PullRequest, e)}
	}
	if fresh.Ready || fresh.Expected != want || fresh.RequiredCheckFailed != observed.RequiredCheckFailed || fresh.NonRequiredCheckFailed != observed.NonRequiredCheckFailed || (!fresh.RequiredCheckFailed && !fresh.NonRequiredCheckFailed) {
		return infraStep{observed: fresh, wait: true}
	}
	if fresh.ChecksSHA256 != observed.ChecksSHA256 {
		rep.report("classification-unavailable", "", "evidence-changed")
		return infraStep{observed: fresh, state: StateInfraRetryWaiting, wait: true}
	}
	return infraStep{observed: fresh}
}

func (p *reporter) report(state, signature, cause string) {
	p.last = InfraOutcome{PullRequest: p.pr, State: state, Signature: signature, Cause: cause, NonRequired: p.nonRequired}
	if p.r.Infra != nil {
		p.r.Infra(p.last)
	}
}

// transient reports whether a forge error of the infrastructure retry may
// pass by waiting: any error but a missing permission or a workflow run the
// forge cannot re-run.
func transient(e error) bool {
	return !errors.Is(e, checkretry.ErrPermission) && !errors.Is(e, checkretry.ErrNotRetryable)
}

// infraRetry decides a required check that failed for good on the expected
// head (issue #1358). It classifies the failed required checks' logs; when
// every one failed on infrastructure it re-runs their failed jobs once per
// head, recording the re-run in the merge journal first (so a restart never
// spends a second one). Every refusal it returns is
// store.MergeRequiredCheckFailed: for a failure without a signature, a
// classification that cannot be read, a refused re-run, and the re-run's own
// failure alike, so a candidate defect is never hidden from CI-failure
// repair. An observation that went stale on the way is a wait.
func (r Runtime) infraRetry(ctx context.Context, j *store.MergeJournal, publicationID string, c publication.Command, fact store.PublishedRecord, want mergegate.Expected, gp mergegate.Policy, observed mergegate.Observation) infraStep {
	rep := &reporter{r: r, pr: want.PullRequest}
	step := r.requiredInfraStep(ctx, j, publicationID, c, fact, want, gp, observed, rep)
	step.outcome = rep.last
	return step
}

func (r Runtime) requiredInfraStep(ctx context.Context, j *store.MergeJournal, publicationID string, c publication.Command, fact store.PublishedRecord, want mergegate.Expected, gp mergegate.Policy, observed mergegate.Observation, rep *reporter) infraStep {
	retry, retried, e := j.InfraRetryOf(ctx, publicationID, want.HeadSHA)
	if e != nil {
		return infraStep{state: "merge-observation-unavailable", err: ErrMerge}
	}
	classifyCtx, cancel := context.WithTimeout(ctx, InfraClassifyTimeout)
	cls, e := r.InfraRetry.Classify(classifyCtx, want)
	cancel()
	waiting := infraStep{observed: observed, state: StateInfraRetryWaiting, wait: true}
	refuse := func() infraStep {
		// The forge reads took time: the refusal binds a fresh terminal
		// observation of the same head and the same failed runs. A gate
		// that turned ready, pending or changed meanwhile is a wait, never
		// a refusal.
		return r.fresh(ctx, want, gp, observed, rep)
	}
	if unbound(cls, e, observed) {
		// The runs classified are not this observation's (a failed run
		// replaced while the logs were read): decide nothing on either.
		rep.report("classification-unavailable", "", "evidence-changed")
		return waiting
	}
	failed := failedAt(cls, e, observed)
	registering := retried && r.now().Before(retry.RecordedAt.Add(InfraRetryRegisterWindow))
	// Before the record, waiting spends nothing until the window after the
	// failure ends.
	early := !retried && !failed.IsZero() && r.now().Before(failed.Add(InfraRunCompleteWindow))
	switch {
	case e != nil:
		cause := infraCause(e, "permission-actions-read")
		rep.report("classification-unavailable", "", cause)
		if transient(e) && (registering || early) {
			// A transient forge or log host error (5xx, a rate limit, a
			// log not yet available): wait for it within the window.
			return waiting
		}
		return refuse()
	case !cls.Infrastructure():
		rep.report("not-infrastructure", "", cls.Cause)
		return refuse()
	case retried && cls.After(retry.Runs):
		// Every failed job ran on a newer attempt than the recorded one:
		// the re-run itself failed. One re-run per head is spent; the
		// failure is refused like any other, with the signature in the
		// outcome so platform noise stays visible.
		rep.report("infra-retry-exhausted", cls.Signature, "")
		return refuse()
	case registering && cls.RunsCompleted && len(cls.NotAdvanced(retry.Runs)) > 0:
		// Recorded, but GitHub reports no newer attempt of some recorded
		// runs: their re-run was not sent (a restart between the record
		// and the call) or was refused transiently, possibly after the
		// forge accepted another recorded run's (issue #1589). Sending it
		// now is the head's one re-run, not a second, and only of the
		// recorded runs still on their recorded attempt, never of one
		// whose re-run started or of a workflow run that failed since. If
		// an earlier call was accepted but its response lost, its re-run is
		// queued or in progress: GitHub refuses to re-run such a run (a
		// transient refusal here), and its newer attempt shows on a later
		// poll.
		resend := cls
		resend.Runs = cls.NotAdvanced(retry.Runs)
		return r.rerun(ctx, rep, resend, observed, refuse)
	case registering:
		// The re-run has started or is about to show.
		rep.report("rerun-pending", cls.Signature, "")
		return waiting
	case retried:
		// The re-run never showed within the window. The check did not
		// fail twice on infrastructure: today's refusal, with the
		// diagnostic.
		rep.report("rerun-not-registered", cls.Signature, "")
		return refuse()
	case !cls.RunsCompleted:
		// GitHub re-runs the failed jobs of a completed workflow run only:
		// wait for the run's other jobs before the head's one re-run.
		if early {
			rep.report("run-pending", cls.Signature, "")
			return waiting
		}
		rep.report("classification-unavailable", cls.Signature, "run-not-completed")
		return refuse()
	case r.now().Before(failed.Add(InfraRetryBackoff)):
		rep.report("backoff", cls.Signature, "")
		return waiting
	}
	step := refuse()
	if step.err != nil || step.wait {
		return step
	}
	// The record's signed gate names the run attempts that are re-run, so
	// a later poll tells the re-run's own failure from them.
	record := step.observed
	record.InfraRetryRuns = cls.Runs
	request, state, e := r.sign(ctx, publicationID, c, fact, want, record)
	if e != nil {
		return infraStep{state: state, err: e}
	}
	switch e = j.RecordInfraRetry(ctx, request); {
	case errors.Is(e, store.ErrMergeRoundOpen):
		return infraStep{observed: step.observed, wait: true}
	case errors.Is(e, store.ErrInfraRetrySpent):
		// Recorded meanwhile: the next poll decides on it.
		return infraStep{observed: step.observed, state: StateInfraRetryWaiting, wait: true}
	case e != nil:
		return infraStep{state: "merge-infra-retry-denied", err: ErrMerge}
	}
	return r.rerun(ctx, rep, cls, observed, refuse)
}

// nonRequiredRetry decides a head the gate reports NonRequiredCheckFailed
// (issue #1502; see StateNonRequiredCheckInfraFailure). It returns a wait,
// the head's one re-run (StateInfraRetry, recorded in the journal before the
// forge call exactly as for a required check), or a refusal with its
// non-required reason bound to a fresh terminal observation.
func (r Runtime) nonRequiredRetry(ctx context.Context, j *store.MergeJournal, publicationID string, c publication.Command, fact store.PublishedRecord, want mergegate.Expected, gp mergegate.Policy, observed mergegate.Observation) infraStep {
	rep := &reporter{r: r, pr: want.PullRequest, nonRequired: true}
	step := r.nonRequiredStep(ctx, j, publicationID, c, fact, want, gp, observed, rep)
	step.outcome = rep.last
	return step
}

func (r Runtime) nonRequiredStep(ctx context.Context, j *store.MergeJournal, publicationID string, c publication.Command, fact store.PublishedRecord, want mergegate.Expected, gp mergegate.Policy, observed mergegate.Observation, rep *reporter) infraStep {
	retry, retried, e := j.InfraRetryOf(ctx, publicationID, want.HeadSHA)
	if e != nil {
		return infraStep{state: "merge-observation-unavailable", err: ErrMerge}
	}
	classifyCtx, cancel := context.WithTimeout(ctx, InfraClassifyTimeout)
	cls, e := r.InfraRetry.ClassifyNonRequired(classifyCtx, want)
	cancel()
	waiting := infraStep{observed: observed, state: StateInfraRetryWaiting, wait: true}
	refuse := func(reason string) func() infraStep {
		return func() infraStep {
			// A fresh terminal observation of the same head and the same
			// failed runs: a gate that turned ready, pending,
			// required-failed or changed meanwhile is a wait, never this
			// refusal.
			step := r.fresh(ctx, want, gp, observed, rep)
			if step.err == nil && !step.wait {
				step.reason = reason
			}
			return step
		}
	}
	infraFailure := refuse(store.MergeNonRequiredCheckInfraFailure)
	if unbound(cls, e, observed) {
		// The runs classified are not this observation's (a failed run
		// replaced while the logs were read): decide nothing on either.
		rep.report("classification-unavailable", "", "evidence-changed")
		return waiting
	}
	failed := failedAt(cls, e, observed)
	registering := retried && r.now().Before(retry.RecordedAt.Add(InfraRetryRegisterWindow))
	// The bounded wait: until the window after the newest failure ends,
	// counted from the observation's own failure time, so a classification
	// that could not be read (no completion time) still waits. An
	// observation without one (never one of Collect's) waits too: the next
	// poll observes again.
	early := failed.IsZero() || r.now().Before(failed.Add(NonRequiredCheckFailedWindow))
	// notInfrastructure: the check still blocks under strictChecks, for
	// the bounded wait (one non-required-wait outcome per poll), then the
	// publication stops with the classification's own outcome.
	notInfrastructure := func(state, cause string) infraStep {
		if early {
			rep.report("non-required-wait", "", cause)
			return infraStep{observed: observed, state: StateNonRequiredCheckWaiting, wait: true}
		}
		rep.report(state, "", cause)
		return refuse(store.MergeNonRequiredCheckFailed)()
	}
	switch {
	case e != nil:
		cause := infraCause(e, "permission-actions-read")
		if transient(e) && registering {
			rep.report("classification-unavailable", "", cause)
			return waiting
		}
		// A classification that cannot be read is no infrastructure
		// failure.
		return notInfrastructure("classification-unavailable", cause)
	case !cls.Infrastructure():
		return notInfrastructure("not-infrastructure", cls.Cause)
	case retried && cls.After(retry.Runs):
		rep.report("infra-retry-exhausted", cls.Signature, "")
		return infraFailure()
	case registering && cls.RunsCompleted && len(cls.NotAdvanced(retry.Runs)) > 0:
		// As for a required check: only the recorded runs whose re-run
		// has not started.
		resend := cls
		resend.Runs = cls.NotAdvanced(retry.Runs)
		return r.rerun(ctx, rep, resend, observed, infraFailure)
	case registering:
		rep.report("rerun-pending", cls.Signature, "")
		return waiting
	case retried:
		rep.report("rerun-not-registered", cls.Signature, "")
		return infraFailure()
	case !cls.RunsCompleted:
		if early {
			rep.report("run-pending", cls.Signature, "")
			return waiting
		}
		rep.report("classification-unavailable", cls.Signature, "run-not-completed")
		return infraFailure()
	case r.now().Before(failed.Add(InfraRetryBackoff)):
		rep.report("backoff", cls.Signature, "")
		return waiting
	}
	step := infraFailure()
	if step.err != nil || step.wait {
		return step
	}
	record := step.observed
	record.InfraRetryRuns = cls.Runs
	request, state, e := r.sign(ctx, publicationID, c, fact, want, record)
	if e != nil {
		return infraStep{state: state, err: e}
	}
	switch e = j.RecordInfraRetry(ctx, request); {
	case errors.Is(e, store.ErrMergeRoundOpen):
		return infraStep{observed: step.observed, wait: true}
	case errors.Is(e, store.ErrInfraRetrySpent):
		return infraStep{observed: step.observed, state: StateInfraRetryWaiting, wait: true}
	case e != nil:
		return infraStep{state: "merge-infra-retry-denied", err: ErrMerge}
	}
	return r.rerun(ctx, rep, cls, observed, infraFailure)
}

// rerun sends the recorded re-run. A missing Actions write permission, or a
// workflow run the forge cannot re-run (not-retryable), keeps today's
// refusal, with the diagnostic; a transient refusal (rate limit,
// 5xx, 409, a run that has not completed) waits, and a later poll sends it
// again within the register window while GitHub reports no newer attempt.
// The record stays either way: the head never gets a second re-run.
func (r Runtime) rerun(ctx context.Context, rep *reporter, cls checkretry.Classification, observed mergegate.Observation, refuse func() infraStep) infraStep {
	e := r.InfraRetry.Rerun(ctx, cls)
	if e == nil {
		rep.report("rerun-requested", cls.Signature, "")
		return infraStep{state: StateInfraRetry}
	}
	rep.report("rerun-failed", cls.Signature, infraCause(e, "permission-actions-write"))
	if transient(e) {
		return infraStep{observed: observed, state: StateInfraRetryWaiting, wait: true}
	}
	return refuse()
}

// sign re-checks the selected publication and the authority, then signs a
// merge command bound to the observed gate: a ready gate for QueueMerge, or
// a concluded failed required check for RefuseMerge (the journal verifies
// which). On failure the state names the step for the stop log, or is "".
func (r Runtime) sign(ctx context.Context, publicationID string, c publication.Command, fact store.PublishedRecord, want mergegate.Expected, observed mergegate.Observation) (store.MergeRequest, string, error) {
	current, currentFact, e := publicationflow.CurrentPublishedProof(ctx, r.DB, r.Policy, r.Review, publicationID)
	if e != nil || current != c || currentFact.Digest() != fact.Digest() {
		return store.MergeRequest{}, "", ErrMerge
	}
	p, _, _, e := r.Policy()
	if e != nil || p.Revision() != c.AuthorityRevision {
		return store.MergeRequest{}, "", ErrMerge
	}
	key, e := r.Identity()
	if e != nil || key.Role != "release-manager" {
		return store.MergeRequest{}, "", ErrMerge
	}
	gate, _ := json.Marshal(observed)
	now := time.Now()
	expires := observed.ObservedAt.Add(25 * time.Second)
	if !expires.After(now.Add(5 * time.Second)) {
		return store.MergeRequest{}, "merge-observation-expired", ErrMerge
	}
	command := merging.Command{Version: merging.Version, PublicationID: publicationID, PublicationRecordSHA256: fact.Digest(), GateSHA256: authority.Digest(gate), Repository: c.Repository, IssueNumber: c.IssueNumber, PullRequest: want.PullRequest, HeadSHA: want.HeadSHA, BaseSHA: want.BaseSHA, TreeSHA: want.TreeSHA, Branch: want.Branch, Lineage: want.Lineage, AuthorityRevision: p.Revision(), IssuedAt: now.UnixMilli(), ExpiresAt: expires.UnixMilli()}
	payload, _ := json.Marshal(command)
	receipt, e := key.Seal(p, command.ID(), "merge-publication", payload)
	if e != nil {
		return store.MergeRequest{}, "", ErrMerge
	}
	if _, e = merging.Verify(p, receipt, payload, now); e != nil {
		return store.MergeRequest{}, "", ErrMerge
	}
	signed, _ := json.Marshal(receipt)
	request := store.MergeRequest{ID: command.ID(), PublicationID: publicationID, RecordDigest: fact.Digest(), GateDigest: command.GateSHA256, AuthorityRevision: p.Revision(), PayloadDigest: authority.Digest(payload), Payload: payload, Receipt: signed, Gate: gate, ExpiresAt: time.UnixMilli(command.ExpiresAt)}
	return request, "", nil
}

func (r Runtime) run(ctx context.Context, j *store.MergeJournal, id string, observedGate func(mergegate.Observation)) (err error) {
	request, e := j.ReadMerge(ctx, id)
	if e != nil {
		return stopped("request")
	}
	p, _, _, e := r.Policy()
	if e != nil {
		return stopped("request")
	}
	var signed authority.Receipt
	if authority.DecodeStrict(request.Receipt, &signed) != nil {
		return stopped("request")
	}
	command, e := merging.Verify(p, signed, request.Payload, time.Now())
	if e != nil || command.ID() != id {
		return stopped("request")
	}
	var gate mergegate.Observation
	if authority.DecodeStrict(request.Gate, &gate) != nil {
		return stopped("request")
	}
	claim, e := j.ClaimMerge(ctx, id)
	if e != nil {
		return stopped("claim")
	}
	ctx, cancel := context.WithDeadline(ctx, claim.Until)
	defer cancel()
	defer func() {
		if recover() != nil {
			err = stopped("transport")
		}
		if err != nil {
			// The journal records "not-sent" instead when, under the claim
			// lock, no merge effect was begun or the only one is sealed
			// not-sent; any other stop stays uncertain.
			cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			_ = j.StopMerge(cleanup, claim, "uncertain")
		}
	}()
	bound := func(ctx context.Context, c publication.Command, fact store.PublishedRecord, e error) error {
		if e != nil || fact.Digest() != command.PublicationRecordSHA256 || c.AuthorityRevision != command.AuthorityRevision {
			return ErrMerge
		}
		want, e := r.expected(ctx, c, fact)
		if e != nil || want != gate.Expected || c.IssueNumber != command.IssueNumber {
			return ErrMerge
		}
		return j.CheckMerge(ctx, claim)
	}
	// fence guards everything up to and including the last pre-send check: the
	// issue must still be the same open, eligible generation.
	fence := func(ctx context.Context) error {
		c, fact, e := publicationflow.CurrentPublishedProof(ctx, r.DB, r.Policy, r.Review, command.PublicationID)
		return bound(ctx, c, fact, e)
	}
	// sent guards the stages after the merge request may have been sent: the
	// writer's post-response check, the acknowledgement and the finish. For a
	// manifest repository the pull request says "Closes #N", so the merge itself
	// closes the issue and the intake records a new generation. Like the other
	// post-effect stages, recording the outcome binds to the claim, lease,
	// authority, immutable publication fact, gate, request digest and receipt,
	// not to issue state the effect itself changes.
	sent := func(ctx context.Context) error {
		c, fact, e := publicationflow.SentPublishedProof(ctx, r.DB, r.Policy, r.Review, command.PublicationID)
		return bound(ctx, c, fact, e)
	}
	var effect store.MergeEffect
	calls, armed := 0, false
	// presend holds the stage that refused the first fence call, so the stop
	// names why no merge request was sent.
	presend, presendGate := "", ""
	transportFence := func(ctx context.Context, digest string) error {
		calls++
		if calls > 2 {
			return ErrMerge
		}
		if calls == 1 {
			deny := func(stage string) error { presend = stage; return ErrMerge }
			if fence(ctx) != nil {
				return deny("publication-fence")
			}
			authorizing, _, _, e := r.Policy()
			if e != nil || authorizing.Revision() != command.AuthorityRevision {
				return deny("publication-fence")
			}
			gp, e := r.GatePolicy(authorizing.ProjectSHA256)
			if errors.Is(e, mergegate.ErrManifest) {
				return deny("gate-manifest")
			}
			if e != nil {
				return deny("gate-policy")
			}
			current, e := r.Gates.Collect(ctx, gate.Expected, gp)
			if e != nil {
				if ctx.Err() != nil {
					// The claim (capped by the gate's lifetime) ended while
					// the gate was being observed again.
					return deny("gate-deadline")
				}
				presendGate = gateDenial(e)
				return deny("gate-unavailable")
			}
			if observedGate != nil {
				observedGate(current)
			}
			if change := gateChange(gate, current); change != "" {
				return deny(change)
			}
			if fence(ctx) != nil {
				return deny("publication-fence")
			}
			effect, e = j.BeginMergeEffect(ctx, claim, digest)
			if e != nil {
				return deny("effect-intent")
			}
			if fence(ctx) != nil {
				cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
				defer stop()
				_ = j.SealMergeNotSent(cleanup, effect)
				return deny("publication-fence")
			}
			armed = true
			return nil
		}
		// The writer's second call follows the merge response.
		if !armed || effect.RequestDigest != digest || sent(ctx) != nil {
			return ErrMerge
		}
		return nil
	}
	receipt, e := r.Writer.Merge(ctx, gate.Expected, command.IssueNumber, transportFence)
	if e != nil || calls != 2 || effect.Token == "" {
		switch {
		case presend != "":
			return StopError{Stage: presend, Gate: presendGate}
		case !armed:
			return stopped("transport-before-send")
		}
		return stopped("transport")
	}
	if sent(ctx) != nil {
		return stopped("sent-fence")
	}
	stored := store.MergeReceipt{Version: receipt.Version, CommitSHA: receipt.CommitSHA, HeadSHA: receipt.HeadSHA, BaseSHA: receipt.BaseSHA, TreeSHA: receipt.TreeSHA, PullRequest: receipt.PullRequest}
	if j.AcknowledgeMergeEffect(ctx, effect, stored) != nil {
		return stopped("acknowledge")
	}
	if sent(ctx) != nil {
		return stopped("sent-fence")
	}
	evidence, e := j.ReadMergeEvidence(ctx, claim)
	if e != nil {
		return stopped("finish")
	}
	raw, _ := json.Marshal(evidence)
	proof := store.MergeProof{Version: "ai-sdlc.merge-proof/v1", MergeID: id, PublicationID: command.PublicationID, PublicationRecordSHA256: claim.RecordDigest, GateSHA256: claim.GateDigest, EffectSHA256: authority.Digest(raw), Receipt: stored}
	raw, _ = json.Marshal(proof)
	if sent(ctx) != nil {
		return stopped("sent-fence")
	}
	if j.FinishMerge(ctx, claim, raw) != nil {
		return stopped("finish")
	}
	return nil
}
