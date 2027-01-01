package store

import "testing"

// Issue #1856: StopReview's own allowlist admits exactly the closed set of
// response-policy reasons, independently of the review_runs reason check: a
// rule name outside ReviewResponsePolicyRefusals, an empty rule or another
// spelling is refused before any write.
func TestReviewStopReasonAdmitsOnlyTheClosedSet(t *testing.T) {
	for _, reason := range append([]string{"expired", "revoked", "uncertain", "rejected", "request-changes", ReviewBudgetExhausted}, append(ReviewModelStopReasons, ReviewResponsePolicyReasons...)...) {
		if !reviewStopReason(reason) {
			t.Error("refused", reason)
		}
	}
	for _, reason := range []string{"", "response-policy-", "response-policy", "response-policy-bogus", "response-policy-tool-arguments ", "response-policy-VERDICT: approve",
		"Response-policy-envelope", "response-policy-envelope\n", "model-provider-other", "criterion-conflict", "approve"} {
		if reviewStopReason(reason) {
			t.Error("admitted", reason)
		}
	}
}
