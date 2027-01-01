package verificationflow

import (
	"context"
	"errors"
	"log"
	"os"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/sourcefetch"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
)

// Runtime has no externally callable claim or advance operation. Its queue is
// populated only by the authenticated component inbox. Cleanup remains possible
// after authority revocation, but never adopts resources from names alone.
type Runtime struct {
	DB     *store.DB
	Load   PolicyLoader
	Client *podtransport.Client
	Image  string
	// MailboxImage carries the repository-tests runner and transfer helper.
	MailboxImage string
	// RuntimeClass is the installed sandbox RuntimeClass for verification pods.
	RuntimeClass string
	// Source reads the pinned source: the zero Reader is anonymous; an
	// installed reader authenticates with the repository-scoped read
	// credential mounted only into this controller's container.
	Source sourcefetch.Reader
	// FailureSummary records the bounded failure summary of a
	// "candidate-failed" refusal (AI_SDLC_VERIFICATION_FAILURE_SUMMARY; off
	// by default, so pods and the journal stay as before).
	FailureSummary bool
	// VerificationRepair also records the refusal fact of such a refusal
	// in the same transaction (AI_SDLC_VERIFICATION_REPAIR; requires
	// FailureSummary), from which the repair handoff queues
	// (docs/operations/verification-repair.md).
	VerificationRepair bool
	// DependencyOverlay enables the trusted resolution of candidate
	// dependency overlays (AI_SDLC_DEPENDENCY_OVERLAY); nil keeps the
	// read-only overlay check.
	DependencyOverlay *OverlayResolution
	// DependencyCacheAuto enables the automated refresh and seal of the
	// base dependency cache (AI_SDLC_DEPENDENCY_CACHE_AUTO); nil keeps the
	// dependencies-unavailable stop for a missing cache.
	DependencyCacheAuto *CacheFill
	// DependencyMaintenance enables the dependency maintenance rule of
	// repository-tests verification (AI_SDLC_VERIFICATION_DEPENDENCY_MAINTENANCE,
	// repositorytests.DecideWith); off by default, so decisions stay as
	// before.
	DependencyMaintenance bool
	// AlreadySatisfiedReview asks the independent reviewer to confirm an
	// already-satisfied decision before it is recorded (issue #1102). It
	// applies only with VerificationRepair, as before. Only its explicit
	// confirmation records the already-satisfied stop (issue #1337); nil,
	// or any other answer, records the "no-failing-test" refusal
	// (unconfirmedAlreadySatisfied).
	AlreadySatisfiedReview AlreadySatisfiedConfirmer
}

// DependencyMaintenanceInstalled reports whether this process's installation
// currently enables the dependency maintenance rule. The chart renders the
// setting into the configuration every component reads, so the verifier
// (which decides, reviews and hands off) and the release manager (which
// publishes and merges) agree; ValidBehaviorProof refuses a maintenance pass
// without it.
func DependencyMaintenanceInstalled() bool {
	on, err := ParseDependencyMaintenance(os.Getenv)
	return err == nil && on
}

// ParseDependencyMaintenance reads AI_SDLC_VERIFICATION_DEPENDENCY_MAINTENANCE:
// unset or "false" is off, "true" is on, and any other value is an error, so
// a typo never silently changes the gate.
func ParseDependencyMaintenance(getenv func(string) string) (bool, error) {
	switch getenv("AI_SDLC_VERIFICATION_DEPENDENCY_MAINTENANCE") {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	}
	return false, ControllerError{"configuration"}
}

// SandboxUnavailable reports that a poll stopped only because the sandbox
// RuntimeClass check failed. That check runs after expiry, cleanup and
// rejection completed and before any claim, so handoff of approved work may
// still proceed in the same cycle.
//
// Only the exact stop PollOnce returns for that check counts: the bare
// ControllerError, or that error with the check's reason attached. A stop
// wrapped in any other way could come from a later step (after a claim), so
// it is never treated as safe for the handoff.
func SandboxUnavailable(err error) bool {
	if cause, ok := podtransport.RuntimeClassStopCause(err); ok {
		err = cause
	}
	stopped, ok := err.(ControllerError)
	return ok && stopped.Stage == sandboxRuntimeClassStage
}

// sandboxRuntimeClassStage is the stage of PollOnce's stop before a claim
// when the sandbox RuntimeClass check fails.
const sandboxRuntimeClassStage = "sandbox-runtime-class"

func (r Runtime) PollOnce(ctx context.Context) (string, error) {
	if r.DB == nil || r.Load == nil || r.Client == nil {
		return "", ControllerError{"configuration"}
	}
	// Repository-tests verifications renew their claim while pods run; the
	// bound covers the longest command lifetime plus cleanup.
	ctx, cancel := context.WithTimeout(ctx, verification.MaxCommandAge+5*time.Minute)
	defer cancel()
	if r.DB.ExpireVerifications(ctx) != nil {
		return "", ControllerError{"expiry"}
	}
	// A quarantined cleanup is resolved from observation once settled
	// (issue #1186); its request's cleanup then reopens and completes below.
	r.reconcileEffects(ctx)
	cleanup, err := r.DB.NextVerificationCleanup(ctx)
	if err != nil {
		return "", ControllerError{"cleanup"}
	}
	if cleanup.Claim.ID != "" {
		effects, e := r.DB.ReadVerificationEffects(ctx, cleanup.Claim)
		removed := e == nil
		for _, kind := range []string{"baseline", "candidate", "reference", "tests", "config"} {
			for _, effect := range effects {
				if effect.Kind == kind {
					if effect.NotSent {
						continue
					}
					if effect.UID == "" {
						removed = false
						continue
					}
					if r.Client.CleanupVerification(ctx, effect.Kind, effect.Name, effect.UID) != nil {
						removed = false
					}
				}
			}
		}
		if r.DB.FinishVerificationCleanup(ctx, cleanup, removed) != nil || !removed {
			return "cleanup-pending", ControllerError{"cleanup"}
		}
	}
	blocked, err := r.DB.VerificationCleanupBlocked(ctx)
	if err != nil || blocked {
		return "cleanup-uncertain", ControllerError{"cleanup"}
	}
	id, err := r.DB.NextVerification(ctx)
	if err != nil {
		return "", ControllerError{"queue"}
	}
	if id == "" {
		return "", nil
	}
	command, _, _, err := CurrentProof(ctx, r.DB, r.Load, id)
	if err != nil {
		if errors.Is(err, store.ErrObservationUnavailable) {
			return "observation-unavailable", ControllerError{"authority"}
		}
		if r.DB.RejectQueuedVerification(ctx, id) != nil {
			return "", ControllerError{"rejection"}
		}
		return "rejected", nil
	}
	// Expiry, cleanup and rejection above always run; claiming the work and
	// creating its pods require the sandbox class, observed now with this
	// poll's client.
	// An unknown class (a transient API failure) refuses the claim too.
	admission, err := r.Client.CheckRuntimeClass(ctx, r.RuntimeClass)
	if err != nil {
		state := "sandbox-runtime-class-unavailable"
		if podtransport.RuntimeClassUnknown(err) {
			state = "sandbox-runtime-class-unknown"
		}
		return state, podtransport.WithRuntimeClassReason(ControllerError{sandboxRuntimeClassStage}, err)
	}
	// An installed read credential that cannot be used is an installation
	// fault, not the delivery's: like a missing sandbox class, it refuses the
	// claim, so no queued verification is consumed by it. (A credential the
	// forge rejects is only observable by the fetch, after the claim.)
	if r.Source.Check(command.Repository) != nil {
		return "source-credential-invalid", ControllerError{"source-credential-invalid"}
	}
	proof, err := runWithMailbox(ctx, r.DB, r.Load, id, r.Client, r.Image, r.MailboxImage, r.RuntimeClass, admission, r.Source, r.FailureSummary, r.FailureSummary && r.VerificationRepair, r.DependencyOverlay, r.DependencyCacheAuto, repositorytests.Policy{DependencyMaintenance: r.DependencyMaintenance}, r.AlreadySatisfiedReview)
	if err != nil {
		return "stopped", err
	}
	// The operator log names a pass by the dependency maintenance rule.
	if mode := PassMode(proof); mode != "" {
		return "behavior-verified " + mode, nil
	}
	return "behavior-verified", nil
}

// reconcileEffectsLimit bounds the observations of one poll.
const reconcileEffectsLimit = 4

// reconcileLedger is the part of the verifier's ledger that reconciliation
// uses (*store.DB).
type reconcileLedger interface {
	VerificationReconciliations(context.Context, int) ([]store.VerificationEffect, []string, error)
	ResolveVerificationEffect(context.Context, store.VerificationEffect, string) error
	PaceVerificationReconciliation(context.Context, store.VerificationClaim) error
}

// effectObserver reads an effect's deterministic resource (*podtransport.Client).
type effectObserver interface {
	ObserveVerification(ctx context.Context, command, kind, name string) (string, bool, error)
}

// reconcileEffects resolves settled, unresolved effects of quarantined
// verifications (store.VerificationReconciliations) from a read-only
// observation of each effect's deterministic name: absent proves nothing
// remains, present (an object of that request) names the UID cleanup then
// deletes. An observation that resolves nothing paces that request's next
// observation; the quarantine stays until an observation resolves it. Each
// outcome is one bounded line; skipped malformed rows are logged at most
// once per SkipLogWindow per request.
func (r Runtime) reconcileEffects(ctx context.Context) {
	reconcileEffects(ctx, r.DB, r.Client, &malformedLog)
}

// malformedLog paces this process's malformed-row log.
var malformedLog SkipPacer

func reconcileEffects(ctx context.Context, ledger reconcileLedger, observer effectObserver, pacer *SkipPacer) {
	effects, skipped, err := ledger.VerificationReconciliations(ctx, reconcileEffectsLimit)
	for _, line := range pacer.LogSkipped("verification", skipped, time.Now()) {
		log.Print(line)
	}
	if err != nil {
		return
	}
	for _, effect := range effects {
		outcome := "unresolved"
		uid, present, err := observer.ObserveVerification(ctx, effect.Claim.ID, effect.Kind, effect.Name)
		if err == nil {
			if !present {
				uid = ""
			}
			if ledger.ResolveVerificationEffect(ctx, effect, uid) == nil {
				outcome = "absent"
				if present {
					outcome = "observed"
				}
			}
		}
		if outcome == "unresolved" {
			_ = ledger.PaceVerificationReconciliation(ctx, effect.Claim)
		}
		log.Print("verification cleanup reconciliation: effect=" + effect.Kind + " outcome=" + outcome)
	}
}
