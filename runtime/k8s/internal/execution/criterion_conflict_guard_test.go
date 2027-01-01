package execution

import (
	"context"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// The rejection kinds are refused by their own guards, not by a dead claim
// (issue #1022): each call gets its own fixture with a live claim (fresh
// from ClaimReview, with its lifetime, token and deadline) and a summary
// bound to that review's provider observation, exactly what a commit needs.
// Removing either guard lets the wrong kind commit, which fails the test;
// the refusal leaves the review without a reason or feedback. The positive
// control commits the right kind on the same material, so a refusal for any
// other cause (a dead claim, an unbound summary) fails the test too.
func TestRejectionKindsAreRefusedOnALiveClaim(t *testing.T) {
	for name, tc := range map[string]struct {
		final           string
		conflict, right bool
	}{
		"conflict as request for changes": {CriterionConflictMessage, true, false},
		"request for changes as conflict": {"Add a test for the tie.\nVERDICT: request_changes", false, false},
		"conflict control":                {CriterionConflictMessage, true, true},
		"request for changes control":     {"Add a test for the tie.\nVERDICT: request_changes", false, true},
	} {
		t.Run(name, func(t *testing.T) {
			f, verifier, r := reviewJournalFixture(t)
			passwords := map[string]string{}
			for role := range f.Material.Identities {
				passwords[role] = strings.ReplaceAll(role, "-", "_") + strings.Repeat("q", 40)
			}
			if err := f.Admin.ProvisionRolesForOptions(context.Background(), passwords, "verification", true); err != nil {
				t.Fatal(err)
			}
			c, summary := reviewFeedbackEffectsFinal(t, f.Admin, verifier, r, tc.final)
			if c.Token == "" || c.Until.IsZero() || summary.CriterionConflict() != tc.conflict {
				t.Fatal("fixture claim or summary binding", c.Token == "", summary.CriterionConflict())
			}
			reject, want := verifier.RejectReviewCriterionConflict, store.ReviewCriterionConflict
			if tc.conflict != tc.right {
				reject, want = verifier.RejectReviewWithFeedback, "request-changes"
			}
			err := reject(context.Background(), c, summary)
			var reason string
			var feedback int
			if e := f.Admin.Pool.QueryRow(`SELECT reason,(SELECT count(*) FROM review_feedback WHERE review_id=$1) FROM review_runs WHERE id=$1`, r.ID).Scan(&reason, &feedback); e != nil {
				t.Fatal(e)
			}
			if tc.right {
				if err != nil || reason != want || feedback != 1 {
					t.Fatal("right rejection kind refused", err, reason, feedback)
				}
				return
			}
			if err == nil || reason != "" || feedback != 0 {
				t.Fatal("wrong rejection kind committed", err, reason, feedback)
			}
		})
	}
}
