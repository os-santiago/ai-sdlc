package verificationflow

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/secretscan"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/sourcefetch"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

type ControllerError struct{ Stage string }

func (e ControllerError) Error() string { return "verification stopped at " + e.Stage }

type BehaviorProof struct {
	Version               string               `json:"version"`
	Command               verification.Command `json:"command"`
	ToolchainImage        string               `json:"toolchainImage"`
	BaselineResultSHA256  string               `json:"baselineResultSHA256"`
	CandidateResultSHA256 string               `json:"candidateResultSHA256"`
	ReferenceResultSHA256 string               `json:"referenceResultSHA256,omitempty"`
	// v2 (repository-tests/v1): the cross run's result digest and the
	// reviewable decision with its summary.
	CrossResultSHA256     string            `json:"crossResultSHA256,omitempty"`
	Decision              json.RawMessage   `json:"decision,omitempty"`
	ResourceUIDs          map[string]string `json:"resourceUIDs"`
	BehaviorVerified      bool              `json:"behaviorVerified"`
	PublicationAuthorized bool              `json:"publicationAuthorized"`
}

// Behavior proof versions: v1 for the reference recipes (five resources),
// v2 for repository-tests/v1 (settings and three runs).
const (
	BehaviorProofV1 = "ai-sdlc.behavior-proof/v1"
	BehaviorProofV2 = "ai-sdlc.behavior-proof/v2"
)

// DecisionError is a verified refusal of the candidate: the repository-tests
// rules decided after their runs completed, or the candidate baseline refused
// it before any run. The reason is the decision, not an uncertainty. An
// infrastructure decision (Infrastructure) is the one exception: the rules
// decided that the runs could not judge the candidate, so it is stopped, not
// refused.
type DecisionError struct {
	Reason string
	// Secret is set only for the "candidate-secret" refusal. It names the
	// rule and path class, never the matched text or the path.
	Secret secretscan.Finding
	// Harness is set only for the "harness-changed" refusal: the bounded
	// kind of the refused change (repositorytests.HarnessKind), for the
	// stop log.
	Harness string
	// Run and Repetition are set only for an infrastructure kill stop
	// (repositorytests.VerificationTimeout or VerificationOutOfMemory): the
	// first killed run (repositorytests.InfrastructureStop) and its 1-based
	// repetition, for the stop log.
	Run        string
	Repetition int
	// Diagnostics are the failed runs' operator-only detail: output
	// excerpts, already sanitized again here, and the cross run's failed
	// test digests. They are only logged (OperatorDiagnostics): never
	// stored, bound into a proof or passed to a model or reviewer.
	Diagnostics []RunDiagnostic
	// Review is the independent reviewer's confirmation outcome
	// (ReviewConfirmed, ReviewDisagreed or ReviewUncertain) of an
	// already-satisfied decision, set only on the stop it led to: the
	// already-satisfied refusal, or the "no-failing-test" refusal a
	// disagreement turned it into (issue #1102). ReviewNotAsked marks an
	// already-satisfied decision the reviewer was not asked about (no
	// verification repair or no reviewer configured, issue #1337). Only
	// logged (StopDetail).
	Review string
	// Evidence is the already-satisfied decision's evidence kind
	// (repositorytests.EvidenceNewTests or EvidenceModifiedFiles), set on
	// the already-satisfied refusal and on the stop it led to. It decides
	// whether an unconfirmed stop keeps its repair (issue #1337).
	Evidence string
	// Failure is the candidate run's FailureSummary on a "candidate-failed"
	// refusal of a run given SummarizeArgument, and CandidateResultSHA256 the
	// digest of the candidate result lines it was read from. The controller
	// records them with the refusal (FailureRecord); never logged.
	Failure               *repositorytests.FailureSummary
	CandidateResultSHA256 string
}

// Infrastructure reports whether the decision is an infrastructure outcome
// (repositorytests.InfrastructureReason, for example
// candidate-dependencies-unavailable) rather than a refusal of the
// candidate: the verifier stops safely as uncertain and logs the reason and
// the failed runs' operator-only excerpts.
func (e DecisionError) Infrastructure() bool { return repositorytests.InfrastructureReason(e.Reason) }

// AlreadySatisfied reports whether the decision is the already-satisfied
// outcome (repositorytests.AlreadySatisfied, issue #1100): the candidate only
// added tests that already pass on the base code. Unlike an infrastructure
// stop it is recorded as a refusal with its decision, so the flow console
// names it; like one it carries no failure record, so it is never repaired.
// The operator log names the outcome without the "refused-" prefix.
func (e DecisionError) AlreadySatisfied() bool { return e.Reason == repositorytests.AlreadySatisfied }

// verificationWindowStage names the stop of runs that were still going when
// the signed verification command's window was about to end (issue #1852):
// the window, not the manifest's run budget (runs-deadline), bounded them.
const verificationWindowStage = repositorytests.VerificationWindow

// verificationWindowStopMargin is the time the runs keep before the
// command's expiry: the deferred stop first removes the pods (bounded at
// 30 s) and then records the stop (3 s), and a stop record names its
// decision only while the request is live (expires_at), so the margin covers
// both, one poll tick and the clock difference between the verifier and the
// database.
const verificationWindowStopMargin = 60 * time.Second

// windowStop is the verification-window stop: an infrastructure outcome
// (DecisionError.Infrastructure), so the deferred stop records it as
// uncertain with its decision, never as a refusal, a failure record or a
// repair.
func windowStop() error { return DecisionError{Reason: repositorytests.VerificationWindow} }

// runsBound is the stop, with its stage, of the runs' wait at now, or none:
// runs-deadline once the longest run pod's deadline (the manifest's run
// budget) has passed, verification-window from the window's end on (the
// command's expiry less verificationWindowStopMargin). When a poll finds both
// limits past, the one that expired first names the stop: the window only
// when it ended strictly before the deadline, so runs-deadline keeps
// precedence when the deadline came first or at the same instant.
func runsBound(now, deadline, window time.Time) (string, error) {
	deadlinePast, windowPast := now.After(deadline), !now.Before(window)
	switch {
	case windowPast && (!deadlinePast || window.Before(deadline)):
		return verificationWindowStage, windowStop()
	case deadlinePast:
		return "runs-deadline", ControllerError{"runs-deadline"}
	}
	return "", nil
}

// windowBound is a fence limit for the runs' loop: limit (zero means the
// claim's own bound), and never past the window's end.
func windowBound(limit, window time.Time) time.Time {
	if limit.IsZero() || window.Before(limit) {
		return window
	}
	return limit
}

// windowOr is the stop of a loop step (a renewal or a fence) that failed with
// e: verification-window when the window itself refused the step's evidence
// wait (fenceWait's fenceLimitReached at the window, its reserve included),
// else the step's own stage with the renewal cause e carries (renewalStage,
// issue #1861), for example runs-renew-claim-bound-stale. A refusal at the
// claim's bound, at a no-wait limit before the window, a failed renewal, a
// changed proof or a lost claim keeps the step's own stage, also after the
// window has ended.
//
// Known limit: the window is checked between steps, and every wait is
// bounded by it, but a status read or an import already in flight at the
// window's end is bounded only by its own timeout and the command's expiry;
// one that outlives the margin stops under its own stage, recorded as a
// plain uncertain stop.
func windowOr(e error, window time.Time, stage string) (string, error) {
	var limited fenceLimitReached
	if errors.As(e, &limited) && limited.at.Equal(window) {
		return verificationWindowStage, windowStop()
	}
	stage = renewalStage(stage, e)
	return stage, ControllerError{stage}
}

// fenceLimitReached is a fence's refusal when the caller's limit, not the
// claim's bound, ended its evidence wait (evidenceWaitLimited): at is that
// limit. windowBound never returns a limit past the window, so a refusal at
// the window is the window's (windowOr).
type fenceLimitReached struct{ at time.Time }

func (e fenceLimitReached) Error() string { return "verification evidence wait reached its limit" }

// fenceWait is a fence's evidence wait (awaitFreshProof) bounded by limit as
// well as by claimUntil: a zero limit is the claim's own bound. A stale
// refusal that the limit ended, because less than evidenceClaimReserve and
// one evidenceRetry pause was left before it, is fenceLimitReached; one that
// the claim's bound ended stays the stale refusal, as does every other
// result.
func fenceWait(ctx context.Context, limit time.Time, claimUntil func() time.Time, check func() (verification.Command, error)) (verification.Command, error) {
	byLimit := false
	until := func() time.Time {
		bound := claimUntil()
		byLimit = !limit.IsZero() && limit.Before(bound)
		if byLimit {
			return limit
		}
		return bound
	}
	checks, pauses := 0, 0
	started := time.Now()
	current, e := awaitFreshProofPausing(ctx, until, func() (verification.Command, error) {
		checks++
		return check()
	}, func() { pauses++ })
	if byLimit && errors.As(e, new(evidenceWaitLimited)) {
		e = fenceLimitReached{at: limit}
	}
	if pauses > 0 {
		// Only a wait that actually paused is logged (also one its context
		// ended during the first pause): how many checks, how long since the
		// fence began and how it ended, from a closed set (issue #1861).
		log.Printf("verification evidence wait: checks=%d waitedSeconds=%d outcome=%s", checks, int(time.Since(started)/time.Second), waitOutcome(e))
	}
	return current, e
}

// waitOutcome is the outcome a fence's evidence wait that paused logs: fresh,
// verification-window when its limit ended it, or the proof cause. A limit
// that allows a pause is always the window (windowBound): a no-wait limit
// (at or before now) never pauses, so it never reaches this line.
func waitOutcome(e error) string {
	switch {
	case e == nil:
		return "fresh"
	case errors.As(e, new(fenceLimitReached)):
		return verificationWindowStage
	}
	return proofCause(e)
}

// runsContextStop names the end of the runs' wait on its context: ctx is the
// run-phase context, bounded by the command's expiry, and parent the
// caller's. When ctx's own deadline ended it and the caller had not, the
// window bounded the runs (verification-window); a caller's cancellation or
// deadline (a shutdown) stays runs-context.
func runsContextStop(parent, ctx context.Context) (string, error) {
	if parent.Err() == nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return verificationWindowStage, windowStop()
	}
	return "runs-context", ControllerError{"runs-context"}
}

// SecretRefusal is the reason of a candidate that adds a credential.
const SecretRefusal = "candidate-secret"

func (e DecisionError) Error() string {
	if e.Infrastructure() || e.AlreadySatisfied() {
		return "verification stopped: " + e.Reason
	}
	return "verification refused: " + e.Reason
}

// ValidBehaviorProof checks the shape every consumer requires of a passed
// behavior proof for the command.
func ValidBehaviorProof(b BehaviorProof, c verification.Command) bool {
	if !b.BehaviorVerified || b.PublicationAuthorized || b.Command != c {
		return false
	}
	keys := []string{"config", "baseline", "candidate", "reference", "tests"}
	switch {
	case b.Version == BehaviorProofV1 && c.Recipe != repositorytests.Recipe && len(b.Decision) == 0 && b.CrossResultSHA256 == "":
	case b.Version == BehaviorProofV2 && c.Recipe == repositorytests.Recipe && len(b.Decision) != 0 && b.ReferenceResultSHA256 == "" &&
		workspacebundle.ValidDigest(b.BaselineResultSHA256) && workspacebundle.ValidDigest(b.CrossResultSHA256) &&
		workspacebundle.ValidDigest(b.CandidateResultSHA256) && b.ToolchainImage != "":
		keys = []string{"config", "baseline", "tests", "candidate"}
		var d repositorytests.Decision
		// A dependency maintenance pass (repositorytests.DecideWith) names
		// its rule both in the reason and in the summary, and is valid only
		// while the installation still enables the rule: turning the policy
		// off stops review, publication and merge of such passes.
		if authority.DecodeStrict(b.Decision, &d) != nil || !d.Passed || !repositorytests.PassedReason(d.Reason) ||
			(d.Reason == repositorytests.DependencyMaintenance) != d.Summary.DependencyMaintenance ||
			(d.Reason == repositorytests.DependencyMaintenance && !DependencyMaintenanceInstalled()) {
			return false
		}
	default:
		return false
	}
	if len(b.ResourceUIDs) != len(keys) {
		return false
	}
	for _, key := range keys {
		if b.ResourceUIDs[key] == "" {
			return false
		}
	}
	return true
}

// PassMode is the named rule a passed behavior proof passed by, other than
// a test failing on the base code: repositorytests.DependencyMaintenance
// for a dependency maintenance pass, "" otherwise (also for a proof that
// does not decode). Consumers check ValidBehaviorProof first.
func PassMode(b BehaviorProof) string {
	var d repositorytests.Decision
	if b.Version != BehaviorProofV2 || authority.DecodeStrict(b.Decision, &d) != nil || !d.Passed ||
		d.Reason != repositorytests.DependencyMaintenance || !d.Summary.DependencyMaintenance {
		return ""
	}
	return d.Reason
}

// Run consumes only an already signed durable inbox identifier. It never
// accepts arbitrary commands, adopts claims, invokes a model, or publishes code.
// Its pods run in the default sandbox RuntimeClass.
func Run(ctx context.Context, db *store.DB, load PolicyLoader, id string, client *podtransport.Client, image string) (proof BehaviorProof, err error) {
	return RunWithMailbox(ctx, db, load, id, client, image, "", executor.DefaultRuntimeClass, podtransport.RuntimeClassAdmission{})
}

// RunWithMailbox also receives the installation's pinned mailbox image, which
// carries the repository-tests runner and transfer helper, and the installed
// sandbox RuntimeClass every verification pod runs in, with what the preflight
// observed that class's admission adds to each pod.
// It reads source anonymously; Runtime.PollOnce uses the installation's reader.
func RunWithMailbox(ctx context.Context, db *store.DB, load PolicyLoader, id string, client *podtransport.Client, image, mailboxImage, runtimeClass string, admission podtransport.RuntimeClassAdmission) (proof BehaviorProof, err error) {
	return runWithMailbox(ctx, db, load, id, client, image, mailboxImage, runtimeClass, admission, sourcefetch.Reader{}, false, false, nil, nil, repositorytests.Policy{}, nil)
}

// runWithMailbox fetches the pinned source with reader: anonymously, or with
// the installation's repository-scoped read credential, which stays in this
// controller and never reaches a pod, ConfigMap, proof or log. With summarize
// (verification failure summaries enabled), the repository-tests candidate run
// is asked for a FailureSummary, and a "candidate-failed" refusal records it
// as a FailureRecord in the refusal's own transaction. With repairable
// (verification repair enabled), that transaction also records the refusal
// fact. With overlays (trusted resolution enabled), a candidate whose
// dependency version update needs releases gets them resolved into its
// sealed overlay before its run, within a bounded wait. With caches (the
// automated cache refresh enabled), a base key without a sealed cache gets
// it filled from the pinned base revision and sealed, within a bounded wait,
// instead of stopping at once. policy is the installation's verification
// policy (repositorytests.DecideWith): the zero value decides as before.
// With confirm (and repairable), an already-satisfied decision is put to the
// independent reviewer before it is recorded (reviewAlreadySatisfied, issue
// #1102); without it, or without the reviewer's explicit confirmation, it is
// recorded as "no-failing-test" (unconfirmedAlreadySatisfied, issue #1337).
func runWithMailbox(ctx context.Context, db *store.DB, load PolicyLoader, id string, client *podtransport.Client, image, mailboxImage, runtimeClass string, admission podtransport.RuntimeClassAdmission, reader sourcefetch.Reader, summarize, repairable bool, overlays *OverlayResolution, caches *CacheFill, policy repositorytests.Policy, confirm AlreadySatisfiedConfirmer) (proof BehaviorProof, err error) {
	if db == nil || load == nil || client == nil {
		return proof, ControllerError{"configuration"}
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()
	c, record, snapshot, err := CurrentProof(ctx, db, load, id)
	if err != nil {
		return proof, ControllerError{"authority"}
	}
	request, err := db.ReadVerification(ctx, id)
	if err != nil {
		return proof, ControllerError{"request"}
	}
	claim, err := db.ClaimVerification(ctx, id, request.PayloadDigest)
	if err != nil {
		return proof, ControllerError{"claim"}
	}
	ctx, claimCancel := context.WithDeadline(ctx, claim.Until)
	defer claimCancel()
	stage := "authority"
	var resources *podtransport.VerificationResources
	var testRuns map[string]*podtransport.TestsRun // by ledger kind
	candidateTree := ""                            // the candidate run's tree digest
	configUID := ""
	pods := map[string]string{}
	cleaned := false
	cleanupAttempted := false
	cleanup := func() error {
		cleanupAttempted = true
		cleanupCtx, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		failed := false
		if resources != nil {
			for kind, uid := range pods {
				if resources.DeletePod(cleanupCtx, kind, uid) != nil {
					failed = true
				}
			}
			if configUID != "" && resources.DeleteConfig(cleanupCtx, configUID) != nil {
				failed = true
			}
		} else if testRuns != nil {
			for kind, uid := range pods {
				if testRuns[kind] == nil || testRuns[kind].DeletePod(cleanupCtx, uid) != nil {
					failed = true
				}
			}
			if configUID != "" && testRuns["baseline"].DeleteConfig(cleanupCtx, configUID) != nil {
				failed = true
			}
		} else if configUID != "" || len(pods) != 0 {
			failed = true
		}
		if failed {
			return ControllerError{"cleanup"}
		}
		if db.ConfirmVerificationCleanup(cleanupCtx, claim) != nil {
			return ControllerError{"cleanup"}
		}
		cleaned = true
		return nil
	}
	defer func() {
		if recover() != nil {
			err = ControllerError{stage}
		}
		if !cleaned && !cleanupAttempted {
			if e := cleanup(); e != nil {
				// Keep the stage that stopped the run for the diagnostic.
				err = cleanupAfter{cause: e, stage: stage, detail: testsDetailOf(err)}
			}
		}
		if err != nil {
			proof = BehaviorProof{}
			stopCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			reason := "uncertain"
			var refused DecisionError
			// A refusal is recorded only while the claim is still valid; the
			// cleanup above may have outlived it.
			// An infrastructure decision (repositorytests.InfrastructureReason)
			// is no refusal: it stops as uncertain, without a decision, a
			// failure record or a repair, like a stop before the runs.
			if errors.As(err, &refused) && (!refused.Infrastructure() && db.CheckVerificationClaim(stopCtx, claim) == nil) {
				reason = "comparison-failed"
			}
			// A failure summary is recorded with the refusal or not at all;
			// failing to record it never blocks the refusal itself.
			if record, ok := failureToRecord(summarize, repairable, reason, refused, claim.ID, request.PayloadDigest, candidateTree); ok {
				recordCtx, stopRecord := context.WithTimeout(context.Background(), 2*time.Second)
				recorded := db.StopVerificationWithFailureDetail(recordCtx, claim, request.PayloadDigest, record, repairable, stopDetail(reason, refused)) == nil
				stopRecord()
				if recorded {
					return
				}
				// The failed attempt may have used up stopCtx: the plain
				// refusal gets a fresh bound of its own.
				fresh, stopFresh := context.WithTimeout(context.Background(), 3*time.Second)
				defer stopFresh()
				stopCtx = fresh
			}
			stopVerification(stopCtx, db, claim, reason, refused)
		}
	}()
	// The fence waits, within the bound of awaitFreshProof, only while the
	// sole refusal is stale issue evidence (an intake scan that did not
	// complete, for example on a GitHub 5xx); it acts on nothing meanwhile.
	// Any other refusal, a changed proof or a lost claim stops at once.
	// fenceBy is fence with an extra deadline for its wait. A zero limit is
	// the claim's own bound; a limit at or before now means no wait at all
	// (the old immediate stop), used while a ready runner may be waiting for
	// its import marker.
	// A refusal its limit caused is fenceLimitReached (fenceWait), so the
	// runs' loop can tell the window's refusal from any other.
	fenceBy := func(limit time.Time) error {
		current, e := fenceWait(ctx, limit, func() time.Time { return claim.Until }, func() (verification.Command, error) {
			current, _, _, e := CurrentProof(ctx, db, load, id)
			return current, e
		})
		var limited fenceLimitReached
		if errors.As(e, &limited) {
			return limited
		}
		// Every other refusal names its cause (renewalStop, issue #1861) and
		// still refuses as verification.ErrVerification.
		if e != nil {
			return renewalStop{proofCause(e)}
		}
		if current != c {
			return renewalStop{renewProofChanged}
		}
		if e := db.CheckVerificationClaim(ctx, claim); e != nil {
			return renewalStop{claimCause(e)}
		}
		return nil
	}
	fence := func() error { return fenceBy(time.Time{}) }
	if fence() != nil {
		return proof, ControllerError{stage}
	}
	stage = "source"
	source, e := reader.Fetch(ctx, c.Repository, c.SourceSHA)
	if e != nil {
		stage = sourceStage(e)
		return proof, ControllerError{stage}
	}
	create := func(kind string, apply func(context.Context) (string, error)) error {
		// claim is read at the call: a renewed claim bounds the create.
		// A create never waits for fresh evidence: a test pod's runner may
		// soon wait for its import marker (repositorytests.ReadySeconds), and
		// a wait at the config would leave the following pod creates only
		// the claim reserve, with no renewal in between.
		createFence := func() error { return fenceBy(time.Now()) }
		return createEffect(ctx, db, claim, kind, createFence, apply, func(uid string) {
			if kind == "config" {
				configUID = uid
			} else {
				pods[kind] = uid
			}
		})
	}
	stage = "recipe"
	inputs, e := verification.Prepare(c.Repository, c.Recipe, snapshot.Issue.Body, source, record.Delta)
	if e != nil {
		return proof, ControllerError{stage}
	}
	// The candidate baseline runs before any pod exists, so a candidate that
	// adds a credential is refused without running its code, and the
	// independent reviewer never receives it. Only the finding's rule and
	// path class leave the scanner.
	if refused := candidateBaseline(source, inputs.Delta()); refused != nil {
		// A refusal is recorded only under current authority.
		if fence() != nil {
			return proof, ControllerError{"authority"}
		}
		return proof, refused
	}
	// A candidate publication would refuse is refused here too, before any
	// pod runs, so no verification, review or publication round is spent on
	// it (#982). The rules are publication's own (publication.CheckScope),
	// over the manifest the authorizing policy binds.
	if refused, e := publicationScope(load, c, inputs.Delta()); e != nil {
		return proof, e
	} else if refused != nil {
		if fence() != nil {
			return proof, ControllerError{"authority"}
		}
		// No run built a tree: the failure record binds the candidate tree
		// the delta declares (verification.Prepare checked it against the
		// command), or it could not be recorded and the refusal would never
		// be repairable.
		candidateTree = inputs.Delta().CandidateTreeSHA256
		return proof, *refused
	}
	// A candidate that changes only modules other than the one the issue
	// explicitly declares is refused here too, before any pod runs (#1353):
	// tests that pass in the wrong module never show the requested change.
	if refused, e := moduleConformance(load, c, snapshot.Issue.Title, snapshot.Issue.Body, source, inputs.Delta()); e != nil {
		return proof, e
	} else if refused != nil {
		if fence() != nil {
			return proof, ControllerError{"authority"}
		}
		candidateTree = inputs.Delta().CandidateTreeSHA256
		return proof, *refused
	}
	if c.Recipe == repositorytests.Recipe {
		// The settings come from the manifest the current policy binds; the
		// command's authority revision covers that digest, and every fence
		// re-checks it.
		p, _, _, e := load()
		if e != nil || p.Revision() != c.AuthorityRevision || p.ProjectSHA256 == "" {
			return proof, ControllerError{stage}
		}
		m, ok := project.Bound(c.Repository, p.ProjectSHA256)
		if !ok || m.Verification == nil {
			return proof, ControllerError{stage}
		}
		v := *m.Verification
		// An admitted issue may name one advised dependency override
		// (issue #1531): only that exact pom.xml change is accepted beyond
		// the version update grammar, and only for the pom.xml it names.
		trees, e := repositorytests.BuildTreesWith(source, inputs.Delta(), v, issueOverride(snapshot.Issue.Body))
		if e != nil {
			return proof, ControllerError{stage}
		}
		// The runs take minutes (image pulls, three concurrent pods, repeated
		// candidate runs), and so can a candidate overlay's resolution, so
		// the claim is renewed from here on; the work stays bounded by the
		// command's expiry and each pod's deadline.
		claimCancel()
		var bounded context.CancelFunc
		ctx, bounded = context.WithDeadline(parent, time.UnixMilli(c.ExpiresAt))
		defer bounded()
		renewBy := func(limit time.Time) error {
			if time.Until(claim.Until) > 150*time.Second {
				return nil
			}
			renewed, e := db.RenewVerificationClaim(ctx, claim)
			if e != nil {
				return renewalStop{claimCause(e)}
			}
			claim = renewed
			return fenceBy(limit)
		}
		renew := func() error { return renewBy(time.Time{}) }
		// A manifest with dependencies reads the sealed cache of the base
		// tree's dependency files on every run. A candidate can change
		// those files only by a dependency version update, whose releases
		// the candidate run reads from its sealed overlay when one exists.
		cache, e := dependencyCache(ctx, client, v, trees.Baseline)
		if e == stopDependencyUnavailable {
			// The automated refresh fills the base key's cache from the
			// pinned base revision and seals it; the wait renews the claim.
			// Without a sealed cache in time the stop stays.
			if request, ok := cacheRequest(caches, m, v, trees.Baseline, c.Repository, c.SourceSHA); ok &&
				fillDependencyCache(ctx, client, request, cacheBudget(caches, v, time.UnixMilli(c.ExpiresAt), time.Now()), fence, renew) {
				cache, e = project.DependencyClaimName(request.Key), nil
			}
		}
		if e != nil {
			stage = e.Error()
			return proof, ControllerError{stage}
		}
		overlay := dependencyOverlay(ctx, client, v, trees.Baseline, trees.Candidate)
		if request, ok := overlayRequest(overlays, v, trees); ok && overlay == "" {
			// The trusted resolution stage fills the overlay from the
			// version changes' coordinates only. Waiting for it renews the
			// claim; without a sealed overlay in time the candidate runs
			// without one.
			overlay = resolveDependencyOverlay(ctx, client, request, overlayBudget(overlays, v, time.UnixMilli(c.ExpiresAt), time.Now()), fence, renew)
		}
		testRuns = map[string]*podtransport.TestsRun{}
		for _, run := range repositorytests.RunNames() {
			bundle, _ := trees.Tree(run)
			tree, treeErr := bundle.TreeDigest()
			if treeErr != nil {
				return proof, ControllerError{stage}
			}
			if run == repositorytests.RunCandidate {
				candidateTree = tree
			}
			p := testsPod(c, run, tree, v, cache, overlay, mailboxImage, runtimeClass, summarize)
			// The run shares the tree's bytes with source and encodes it only
			// while importing, so three runs do not hold three wire copies.
			planned, e := podtransport.PlanTestsRunTree(client, p, admission, bundle, time.UnixMilli(c.ExpiresAt))
			if e != nil {
				return proof, ControllerError{stage}
			}
			testRuns[repositorytests.LedgerKind(run)] = planned
		}
		// Each create is bounded by the claim (createEffect): renew first,
		// so a claim the waits above left short does not cut a POST.
		if renewed := renew(); renewed != nil {
			stage = renewalStage("runs-renew", renewed)
			return proof, ControllerError{stage}
		}
		stage = "config"
		if e := create("config", func(ctx context.Context) (string, error) { return testRuns["baseline"].CreateConfig(ctx) }); e != nil {
			stage = createStage(stage, e)
			return proof, ControllerError{stage}
		}
		for _, run := range repositorytests.RunNames() {
			kind := repositorytests.LedgerKind(run)
			stage = kind
			if e := create(kind, func(ctx context.Context) (string, error) { return testRuns[kind].CreatePod(ctx, configUID) }); e != nil {
				stage = createStage(stage, e)
				return proof, ControllerError{stage}
			}
		}
		deadline := time.Now()
		for _, run := range repositorytests.RunNames() {
			deadline = maxTime(deadline, time.Now().Add(time.Duration(repositorytests.DeadlineSeconds(run, v))*time.Second))
		}
		// Every stop in this loop names a bounded step: runs-* for the
		// whole set of runs, or the run and its step (for example
		// candidate-import-transfer-timeout). The stop itself is unchanged,
		// and the stage is kept for a failed cleanup's diagnostic.
		imported, finished := map[string]bool{}, map[string]bool{}
		// The runs stop verificationWindowStopMargin before the command's
		// expiry, named verification-window (issue #1852), so the stop
		// record that names it is written while the request is still live.
		window := time.UnixMilli(c.ExpiresAt).Add(-verificationWindowStopMargin)
		// noWaitUntilImported is the fence limit for this loop: until every
		// run is imported, a fence never waits for fresh evidence (it stops at
		// once, as before), because a ready runner waits only
		// repositorytests.ReadySeconds for its import marker and a wait here
		// could outlast it. Once every run is imported, the waits apply again.
		noWaitUntilImported := func() time.Time {
			if len(imported) < len(testRuns) {
				return time.Now()
			}
			return time.Time{}
		}
		// windowLimit bounds every evidence wait in this loop by the window
		// as well (issue #1852): a renewal's or an import's fence never
		// waits past it, and a step whose wait the window refused names the
		// window (windowOr) instead of its own stage.
		windowLimit := func() time.Time { return windowBound(noWaitUntilImported(), window) }
		for len(finished) < len(testRuns) {
			if next, e := runsBound(time.Now(), deadline, window); e != nil {
				stage = next
				return proof, e
			}
			if renewed := renewBy(windowLimit()); renewed != nil {
				next, e := windowOr(renewed, window, "runs-renew")
				stage = next
				return proof, e
			}
			for _, run := range repositorytests.RunNames() {
				kind := repositorytests.LedgerKind(run)
				if finished[kind] {
					continue
				}
				stage = kind
				status, e := testRuns[kind].Status(ctx, pods[kind])
				if e != nil {
					stage = testsStage(stage, e)
					return proof, withTestsDetail(ControllerError{stage}, e)
				}
				switch {
				case status.Ready && !imported[kind]:
					// Each run imports as soon as it is ready: its runner
					// waits for the marker only a bounded time.
					// Renew first so the claim covers this whole import,
					// and again after the fence: a fence that waited for
					// fresh evidence used part of the claim (it never
					// renews it), and the renewal repeats the fence.
					// No evidence wait before an import (noWaitUntilImported).
					limit := windowLimit()
					if renewed := renewBy(limit); renewed != nil {
						next, e := windowOr(renewed, window, stage+"-import-renew")
						stage = next
						return proof, e
					}
					if fenced := fenceBy(limit); fenced != nil {
						next, e := windowOr(fenced, window, stage+"-import-fence")
						stage = next
						return proof, e
					}
					if renewed := renewBy(limit); renewed != nil {
						next, e := windowOr(renewed, window, stage+"-import-renew")
						stage = next
						return proof, e
					}
					// An import is the loop's longest step: start one only
					// inside the window.
					if next, e := runsBound(time.Now(), deadline, window); e != nil {
						stage = next
						return proof, e
					}
					if e := testRuns[kind].Import(ctx, pods[kind]); e != nil {
						stage = testsStage(stage, e)
						return proof, withTestsDetail(ControllerError{stage}, e)
					}
					imported[kind] = true
				case status.Succeeded && imported[kind]:
					finished[kind] = true
				case status.Succeeded:
					stage += "-unimported-success"
					return proof, ControllerError{stage}
				}
			}
			select {
			case <-ctx.Done():
				next, e := runsContextStop(parent, ctx)
				stage = next
				return proof, e
			case <-time.After(time.Second):
			}
		}
		stage = "results"
		decision, logs, e := compareRunsWith(v, trees.Changes, policy, overlay != "", func(run string) ([]repositorytests.Run, []byte, error) {
			kind := repositorytests.LedgerKind(run)
			if renew() != nil || fence() != nil {
				return nil, nil, verification.ErrVerification
			}
			return testRuns[kind].Collect(ctx, pods[kind])
		}, fence, func(next string) { stage = next })
		e = settleAlreadySatisfied(e, repairable, confirm, func(refused DecisionError) error {
			// The runs are done: remove their pods before the question, so
			// the sandbox is not held while the reviewer answers.
			stage = "cleanup"
			if cleanup() != nil {
				return ControllerError{stage}
			}
			stage = "comparison"
			q := alreadySatisfiedQuestion(c.Repository, c.IssueNumber, snapshot.Issue.Title, snapshot.Issue.Body, inputs.Delta(), trees.Baseline)
			q.Evidence = refused.Evidence
			return reviewAlreadySatisfied(ctx, confirm, q, refused, time.UnixMilli(c.ExpiresAt).Add(-alreadySatisfiedStopMargin), renew, fence)
		})
		if e != nil {
			return proof, e
		}
		if fence() != nil {
			return proof, ControllerError{"authority"}
		}
		stage = "cleanup"
		if cleanup() != nil {
			return proof, ControllerError{stage}
		}
		if fence() != nil {
			return proof, ControllerError{"authority"}
		}
		uids := map[string]string{"config": configUID}
		for kind, uid := range pods {
			uids[kind] = uid
		}
		raw, _ := json.Marshal(decision)
		proof = BehaviorProof{Version: BehaviorProofV2, Command: c, ToolchainImage: v.Image, BaselineResultSHA256: logs["baseline"], CandidateResultSHA256: logs["candidate"],
			CrossResultSHA256: logs["tests"], Decision: raw, ResourceUIDs: uids, BehaviorVerified: true, PublicationAuthorized: false}
		encoded, _ := json.Marshal(proof)
		if db.FinishVerificationWith(ctx, claim, encoded, []string{"baseline", "candidate", "config", "tests"}) != nil {
			return BehaviorProof{}, ControllerError{"commit"}
		}
		return proof, nil
	}
	resources, e = podtransport.PlanVerification(client, c, inputs, image, runtimeClass, admission)
	if e != nil {
		return proof, ControllerError{stage}
	}
	stage = "config"
	if e := create("config", func(ctx context.Context) (string, error) { return resources.CreateConfig(ctx) }); e != nil {
		stage = createStage(stage, e)
		return proof, ControllerError{stage}
	}
	for _, kind := range []string{"baseline", "candidate", "reference", "tests"} {
		stage = kind
		if e := create(kind, func(ctx context.Context) (string, error) { return resources.CreatePod(ctx, kind, configUID) }); e != nil {
			stage = createStage(stage, e)
			return proof, ControllerError{stage}
		}
	}
	stage = "results"
	if fence() != nil {
		return proof, ControllerError{stage}
	}
	results, e := resources.ReadResults(ctx, pods)
	if e != nil {
		return proof, ControllerError{stage}
	}
	stage = "comparison"
	if verification.CompareRecipe(c.Recipe, results.Baseline, results.Candidate, results.Reference) != nil {
		return proof, ControllerError{stage}
	}
	if fence() != nil {
		return proof, ControllerError{"authority"}
	}
	stage = "cleanup"
	if cleanup() != nil {
		return proof, ControllerError{stage}
	}
	if fence() != nil {
		return proof, ControllerError{"authority"}
	}
	uids := map[string]string{"config": configUID}
	for kind, uid := range pods {
		uids[kind] = uid
	}
	proof = BehaviorProof{Version: BehaviorProofV1, Command: c, ToolchainImage: image, BaselineResultSHA256: authority.Digest(results.Baseline), CandidateResultSHA256: authority.Digest(results.Candidate), ReferenceResultSHA256: authority.Digest(results.Reference), ResourceUIDs: uids, BehaviorVerified: true, PublicationAuthorized: false}
	raw, _ := json.Marshal(proof)
	if db.FinishVerification(ctx, claim, raw) != nil {
		return BehaviorProof{}, ControllerError{"commit"}
	}
	return proof, nil
}

// issueOverride is the advised dependency override the admitted issue's
// body names (project.ParseAdvisedOverride, issue #1531), or nil. The body
// is the one the command's candidate snapshot binds, admitted under the
// trigger label like every other issue; the marker can only narrow what the
// verifier accepts to one exact pom.xml change.
func issueOverride(body string) *project.AdvisedOverride {
	if o, ok := project.ParseAdvisedOverride(body); ok {
		return &o
	}
	return nil
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
