package store

import "errors"

// ModelRefusal is a deterministic refusal of a model call reservation: the
// request or the durable model policy can never admit the call, so a retry of
// the same bytes would be refused the same way. Nothing was reserved: the
// refusal comes from a check of the request itself or from inside a
// reservation transaction that rolled back. Reason is one of the Refusal
// constants, never request, model or database text.
//
// Every other reservation error stays uncertain: storage may or may not have
// committed, and the caller must treat it as such.
type ModelRefusal struct{ Reason string }

// The enumerated ModelRefusal reasons.
const (
	// RefusalRequestTooLarge: the request is larger than one call admits
	// (modelmailbox.MaxRequestBytes, 128 KiB).
	RefusalRequestTooLarge = "request-too-large"
	// RefusalModelPolicy: the call window, the request shape (model,
	// messages, fields), the call reference or the durable ledger binding is
	// outside the model policy.
	RefusalModelPolicy = "model-policy"
	// RefusalBudgetExhausted: the request does not fit the remaining input
	// budget of the ledger that refused it.
	RefusalBudgetExhausted = "budget-exhausted"
)

func (e ModelRefusal) Error() string { return "model call refused: " + e.Reason }

// Unwrap keeps errors.Is(err, errModelPolicy) true for every refusal.
func (e ModelRefusal) Unwrap() error { return errModelPolicy }

// ModelRefusalReason returns the enumerated reason of a deterministic
// refusal, or "" for any other error, which remains uncertain.
func ModelRefusalReason(err error) string {
	var refused ModelRefusal
	if errors.As(err, &refused) {
		switch refused.Reason {
		case RefusalRequestTooLarge, RefusalModelPolicy, RefusalBudgetExhausted:
			return refused.Reason
		}
	}
	return ""
}
