package verificationflow

import (
	"context"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// effectLedger is the part of the verifier's durable effect ledger that a
// create uses (*store.DB).
type effectLedger interface {
	BeginVerificationEffect(context.Context, store.VerificationClaim, string) (store.VerificationEffect, error)
	CancelUnsentVerificationEffect(context.Context, store.VerificationEffect) error
	AcknowledgeVerificationEffect(context.Context, store.VerificationEffect, string) error
}

// createEffect performs one ledgered create: fence, record intent, fence,
// apply, then acknowledge the UID the API server named. apply receives a
// context bounded by the claim's Until (issue #1188). The bound is best
// effort: it keeps a create from starting after the claim ended on this
// process's clock, and the settled reconciliation
// (store.VerificationReconciliations) waits a further 120 seconds on the
// database clock. A process frozen inside the POST itself, or skew of more
// than that window between this host's and the database's clocks, can still
// land a late create after the effect was recorded as not sent; hosts keep
// their clocks synchronized (NTP) for the window to hold. record learns every
// UID the create named, even when a later check failed.
//
// A definitive refusal (a quota, RBAC or admission denial, or a POST never
// sent) proves nothing exists under the name: the effect is recorded as not
// sent, so cleanup completes and the stop reads refused-<reason> instead of
// quarantining every later verification (issue #1186).
func createEffect(ctx context.Context, ledger effectLedger, claim store.VerificationClaim, kind string, fence func() error, apply func(context.Context) (string, error), record func(string)) error {
	if fence() != nil {
		return createStop{"fence"}
	}
	effect, e := ledger.BeginVerificationEffect(ctx, claim, kind)
	if e != nil {
		return createStop{"ledger"}
	}
	if fence() != nil {
		unsentCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
		// Cleanup requires an observable durable cancellation. A restart
		// must never infer no-send merely from the missing UID.
		_ = ledger.CancelUnsentVerificationEffect(unsentCtx, effect)
		stop()
		return createStop{"fence"}
	}
	createCtx, stopCreate := context.WithDeadline(ctx, claim.Until)
	uid, e := apply(createCtx)
	stopCreate()
	if uid != "" {
		record(uid)
	}
	if e != nil {
		if reason, refused := podtransport.CreateRefusal(e); refused && uid == "" {
			unsentCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
			cancelled := ledger.CancelUnsentVerificationEffect(unsentCtx, effect) == nil
			stop()
			if cancelled {
				return createStop{"refused-" + reason}
			}
			return createStop{"create"}
		}
		// The create response named the object even though a later check
		// failed: record that UID, or cleanup could never remove it and
		// the verifier would stay blocked.
		if uid != "" {
			ackCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
			_ = ledger.AcknowledgeVerificationEffect(ackCtx, effect, uid)
			stop()
		}
		return createStop{"create"}
	}
	if ledger.AcknowledgeVerificationEffect(ctx, effect, uid) != nil {
		return createStop{"acknowledge"}
	}
	if fence() != nil {
		return createStop{"fence"}
	}
	return nil
}
