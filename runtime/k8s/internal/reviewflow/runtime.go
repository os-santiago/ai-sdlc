package reviewflow

import (
	"context"
	"errors"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/sourcefetch"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verificationflow"
	"log"
	"time"
)

// Runtime consumes only passed behavior proofs or its already queued reviews.
// Cleanup can continue after policy revocation using original acknowledged UIDs.
type Runtime struct {
	DB     *store.DB
	Policy verificationflow.PolicyLoader
	Load   Loader
	Client *podtransport.Client
	// Source reads the pinned source: the zero Reader is anonymous; an
	// installed reader authenticates with the repository-scoped read
	// credential mounted only into the verifier container, never a reviewer pod.
	Source sourcefetch.Reader
}

// VerificationMayProceed keeps independent queues moving only when review has
// completed its work or performed no new work. Cleanup uncertainty and
// post-claim failures stop both; review-passed already confirms cleanup. An
// unavailable gateway or sandbox RuntimeClass stops review before any claim,
// and preparation is strictly pre-claim, so a transient source flake there
// defers the verification rather than stopping it. Only the exact stops
// PollOnce returns for those checks count: the bare ControllerError, or the
// sandbox stop with the check's reason attached. A stop wrapped any other way
// could come from a later step.
func VerificationMayProceed(state string, err error) bool {
	if err != nil {
		if cause, ok := podtransport.RuntimeClassStopCause(err); ok {
			err = cause
		}
		diagnostic, ok := err.(ControllerError)
		if !ok || diagnostic.CleanupPending {
			return false
		}
		switch diagnostic.Stage {
		case "gateway-unavailable", "gateway-profile-unfit", "sandbox-runtime-class",
			"preparation-source-unavailable", "preparation-source-rate-limited", "preparation-source-deadline":
			return true
		}
		return false
	}
	return state == "" || state == "rejected" || state == "review-passed"
}

func (r Runtime) PollOnce(ctx context.Context) (string, error) {
	if r.DB == nil || r.Policy == nil || r.Load == nil || r.Client == nil {
		return "", ControllerError{Stage: "configuration"}
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Minute)
	defer cancel()
	if r.DB.ExpireReviews(ctx) != nil {
		return "", ControllerError{Stage: "expiry"}
	}
	// A quarantined cleanup is resolved from observation once settled
	// (issue #1188); its run's cleanup then reopens and completes below.
	reconcileEffects(ctx, r.DB, r.Client, &malformedLog)
	cleanup, e := r.DB.NextReviewCleanup(ctx)
	if e != nil {
		return "", ControllerError{Stage: "cleanup"}
	}
	if cleanup.Claim.ID != "" {
		effects, e := r.DB.ReadReviewEffects(ctx, cleanup.Claim)
		removed := e == nil
		podName, configName, podUID, configUID := "", "", "", ""
		for _, effect := range effects {
			if effect.Kind != "config" && effect.Kind != "pod" {
				continue
			}
			if effect.NotSent {
				continue
			}
			if effect.UID == "" {
				removed = false
				continue
			}
			if effect.Kind == "config" {
				configName, configUID = effect.Name, effect.UID
			} else {
				podName, podUID = effect.Name, effect.UID
			}
		}
		if (podUID != "" || configUID != "") && r.Client.CleanupReviewAcknowledged(ctx, podName, configName, podUID, configUID) != nil {
			removed = false
		}
		if r.DB.FinishReviewCleanup(ctx, cleanup, removed) != nil || !removed {
			return "cleanup-pending", ControllerError{Stage: "cleanup", CleanupPending: true}
		}
	}
	blocked, e := r.DB.ReviewCleanupBlocked(ctx)
	if e != nil || blocked {
		return "cleanup-uncertain", ControllerError{Stage: "cleanup", CleanupPending: true}
	}
	reviewID, e := r.DB.NextReview(ctx)
	if e != nil {
		return "", ControllerError{Stage: "queue"}
	}
	id := ""
	if reviewID != "" {
		run, e := r.DB.ReadReview(ctx, reviewID)
		if e != nil {
			return "", ControllerError{Stage: "observation"}
		}
		config, e := loadConfiguration(ctx, r.Load)
		if errors.Is(e, store.ErrObservationUnavailable) {
			return "observation-unavailable", ControllerError{Stage: "observation"}
		}
		if e != nil || config.Digest() != run.ConfigurationDigest {
			if r.DB.RejectQueuedReview(ctx, reviewID) != nil {
				return "", ControllerError{Stage: "rejection"}
			}
			return "rejected", nil
		}
		id = run.VerificationID
	} else {
		p, _, _, e := r.Policy()
		if errors.Is(e, store.ErrObservationUnavailable) {
			return "observation-unavailable", ControllerError{Stage: "observation"}
		}
		if e != nil {
			return "", ControllerError{Stage: "authority"}
		}
		// Verifications signed under another recipe revision (before an
		// upgrade) are skipped: no current proof check accepts them.
		id, e = r.DB.NextVerifiedForReview(ctx, verification.CurrentRecipeRevision(p.Repository))
		if e != nil {
			return "", ControllerError{Stage: "queue"}
		}
	}
	if id == "" {
		return "", nil
	}
	if _, _, _, e = verificationflow.CurrentProof(ctx, r.DB, r.Policy, id); e != nil {
		if errors.Is(e, store.ErrObservationUnavailable) {
			return "observation-unavailable", ControllerError{Stage: "observation"}
		}
		if reviewID != "" && r.DB.RejectQueuedReview(ctx, reviewID) != nil {
			return "", ControllerError{Stage: "rejection"}
		}
		return "rejected", nil
	}
	// Cleanup and rejection above always run; claiming the review and creating
	// its pod require the sandbox class, observed now with this poll's client.
	config, e := loadConfiguration(ctx, r.Load)
	if e != nil {
		return "", ControllerError{Stage: "configuration"}
	}
	sandbox := Sandbox{RuntimeClass: config.SandboxRuntimeClass()}
	// An unknown class (a transient API failure) refuses the claim too.
	if sandbox.Admission, e = r.Client.CheckRuntimeClass(ctx, sandbox.RuntimeClass); e != nil {
		state := "sandbox-runtime-class-unavailable"
		if podtransport.RuntimeClassUnknown(e) {
			state = "sandbox-runtime-class-unknown"
		}
		return state, podtransport.WithRuntimeClassReason(ControllerError{Stage: "sandbox-runtime-class"}, e)
	}
	if _, e = run(ctx, r.DB, r.Policy, r.Load, id, r.Client, sandbox, r.Source.Fetch); e != nil {
		return "stopped", e
	}
	return "review-passed", nil
}

// malformedLog paces this process's malformed-row log.
var malformedLog verificationflow.SkipPacer

// reconcileEffectsLimit bounds the observations of one poll.
const reconcileEffectsLimit = 4

// reconcileLedger is the part of the review ledger that reconciliation uses
// (*store.DB).
type reconcileLedger interface {
	ReviewReconciliations(context.Context, int) ([]store.ReviewReconciliation, []string, error)
	ResolveReviewEffect(context.Context, store.ReviewReconciliation, string) error
	PaceReviewReconciliation(context.Context, store.ReviewClaim) error
}

// effectObserver reads a review effect's deterministic resource
// (*podtransport.Client).
type effectObserver interface {
	ObserveReview(ctx context.Context, kind, name, workItem, assignment string) (string, bool, error)
}

// reconcileEffects resolves settled, unresolved create effects of
// quarantined reviews (store.ReviewReconciliations) as the verifier does
// (verificationflow): from a read-only observation of each effect's
// deterministic name, absent proves nothing remains and present (an object
// carrying the run's identity) names the UID cleanup then deletes. An
// observation that resolves nothing paces that run's next observation; the
// quarantine stays until an observation resolves it. Each outcome is one
// bounded line; skipped malformed rows are logged at most once per
// verificationflow.SkipLogWindow per run.
func reconcileEffects(ctx context.Context, ledger reconcileLedger, observer effectObserver, pacer *verificationflow.SkipPacer) {
	pending, skipped, err := ledger.ReviewReconciliations(ctx, reconcileEffectsLimit)
	for _, line := range pacer.LogSkipped("review", skipped, time.Now()) {
		log.Print(line)
	}
	if err != nil {
		return
	}
	for _, item := range pending {
		effect := item.Effect
		outcome := "unresolved"
		uid, present, err := observer.ObserveReview(ctx, effect.Kind, effect.Name, item.WorkItem, item.Assignment)
		if err == nil {
			if !present {
				uid = ""
			}
			if ledger.ResolveReviewEffect(ctx, item, uid) == nil {
				outcome = "absent"
				if present {
					outcome = "observed"
				}
			}
		}
		if outcome == "unresolved" {
			_ = ledger.PaceReviewReconciliation(ctx, effect.Claim)
		}
		log.Print("review cleanup reconciliation: effect=" + effect.Kind + " outcome=" + outcome)
	}
}
