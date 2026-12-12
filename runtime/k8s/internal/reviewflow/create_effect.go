package reviewflow

import (
	"context"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// effectLedger is the part of the review effect ledger that an effect uses
// (*store.DB).
type effectLedger interface {
	BeginReviewEffect(context.Context, store.ReviewClaim, string) (store.ReviewEffect, error)
	CancelUnsentReviewEffect(context.Context, store.ReviewEffect) error
	AcknowledgeReviewEffect(context.Context, store.ReviewEffect, string, string) error
}

// refusedCreate is a create the API server definitively refused, or that was
// never sent, recorded as not sent; reason is podtransport's bounded refusal
// reason, carried into the stop (for example config-refused-quota).
type refusedCreate struct{ reason string }

func (refusedCreate) Error() string { return ErrReview.Error() }

// refusedStage refines a create stage with its refusal reason.
func refusedStage(stage string, err error) string {
	if refused, ok := err.(refusedCreate); ok && podtransport.KnownCreateRefusal(refused.reason) {
		return stage + "-refused-" + refused.reason
	}
	return stage
}

// runEffect performs one ledgered effect: fence, record intent, fence,
// invoke, then acknowledge. invoke receives a context bounded by the claim's
// Until (issue #1188). The bound is best effort: it keeps a create from
// starting after the claim ended on this process's clock, and the settled
// reconciliation (store.ReviewReconciliations) waits a further 120 seconds
// on the database clock. A process frozen inside the POST itself, or skew of
// more than that window between this host's and the database's clocks, can
// still land a late create after the effect was recorded as not sent; hosts
// keep their clocks synchronized (NTP) for the window to hold.
//
// A definitive refusal (quota, RBAC, admission, or never sent) created
// nothing: it is recorded as not sent, so cleanup completes instead of
// quarantining every later review, and the stop names its reason (issue
// #1186). If that record fails, the plain error is returned and the effect
// stays for the settled reconciliation.
func runEffect(ctx context.Context, ledger effectLedger, claim store.ReviewClaim, kind string, fence func(context.Context) error, invoke func(context.Context) (string, string, error)) error {
	if fence(ctx) != nil {
		return ErrReview
	}
	intent, e := ledger.BeginReviewEffect(ctx, claim, kind)
	if e != nil {
		return e
	}
	if fence(ctx) != nil {
		cancelCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		_ = ledger.CancelUnsentReviewEffect(cancelCtx, intent)
		return ErrReview
	}
	invokeCtx, stopInvoke := context.WithDeadline(ctx, claim.Until)
	uid, digest, e := invoke(invokeCtx)
	stopInvoke()
	if e != nil {
		if reason, refused := podtransport.CreateRefusal(e); refused && uid == "" {
			cancelCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
			cancelled := ledger.CancelUnsentReviewEffect(cancelCtx, intent) == nil
			stop()
			if cancelled {
				return refusedCreate{reason}
			}
			return e
		}
		// A pod the create response named, though a later check failed:
		// acknowledge it so cleanup can delete exactly that object.
		if kind == "pod" && uid != "" {
			ackCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
			_ = ledger.AcknowledgeReviewEffect(ackCtx, intent, uid, digest)
			stop()
		}
		return e
	}
	if ledger.AcknowledgeReviewEffect(ctx, intent, uid, digest) != nil {
		return ErrReview
	}
	return fence(ctx)
}
