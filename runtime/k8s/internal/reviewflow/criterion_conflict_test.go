package reviewflow

import (
	"context"
	"errors"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewresult"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

type fakeRejecter struct {
	feedback, conflict int
	err                error
}

func (f *fakeRejecter) RejectReviewWithFeedback(context.Context, store.ReviewClaim, reviewresult.Result) error {
	f.feedback++
	return f.err
}
func (f *fakeRejecter) RejectReviewCriterionConflict(context.Context, store.ReviewClaim, reviewresult.Result) error {
	f.conflict++
	return f.err
}

// A bound request for changes that marks a criterion conflict ends the run
// as criterion-conflict through the conflict record; any other request for
// changes stays request-changes, the repair path (issue #1022).
func TestRejectionNamesTheCriterionConflictVerdict(t *testing.T) {
	conflict := reviewresult.Result{Verdict: "request_changes", FinalMessage: "Criterion 2 contradicts criterion 3.\nCRITERION-CONFLICT\nVERDICT: request_changes"}
	plain := reviewresult.Result{Verdict: "request_changes", FinalMessage: "Add a test.\nVERDICT: request_changes"}
	withheld := reviewresult.Result{Verdict: "request_changes", FinalMessage: reviewresult.WithheldFeedback, FinalSHA256: "a"}
	for name, c := range map[string]struct {
		result             reviewresult.Result
		stage              string
		feedback, conflict int
	}{
		"conflict": {conflict, "criterion-conflict", 0, 1},
		"plain":    {plain, "request-changes", 1, 0},
		"withheld": {withheld, "request-changes", 1, 0},
	} {
		f := &fakeRejecter{}
		var stopped ControllerError
		if err := reject(context.Background(), f, store.ReviewClaim{}, c.result); !errors.As(err, &stopped) || stopped.Stage != c.stage || f.feedback != c.feedback || f.conflict != c.conflict {
			t.Fatal(name, err, f)
		}
		if DiagnosticStage(stopped) != c.stage {
			t.Fatal(name, "diagnostic", DiagnosticStage(stopped))
		}
		failing := &fakeRejecter{err: errors.New("commit")}
		if err := reject(context.Background(), failing, store.ReviewClaim{}, c.result); !errors.As(err, &stopped) || stopped.Stage != "rejection-commit" {
			t.Fatal(name, "commit failure", err)
		}
	}
	if DiagnosticStage(ControllerError{Stage: "approval-criterion-conflict"}) != "approval-criterion-conflict" {
		t.Fatal("approval conflict stage unnamed")
	}
}

// An approval stops as approval-criterion-conflict only when it carries the
// exact marker right before its verdict line; an approval whose text has a
// "## Criterion-conflict" heading followed by "None." still publishes
// (issue #1022, audit F2). Both messages parse as approvals.
func TestApprovalStopsOnlyOnTheStrictMarker(t *testing.T) {
	for message, stops := range map[string]bool{
		"Checked the change and its tests.\n## Criterion-conflict\nNone.\nVERDICT: approve": false,
		"Checked the change.\n**Criterion conflict:** none found.\nVERDICT: approve":        false,
		"Checked the change.\nVERDICT: approve":                                             false,
		"Criterion 2 contradicts criterion 3.\nCRITERION-CONFLICT\nVERDICT: approve":        true,
		"Why.\n>\tCRITERION-CONFLICT\nCRITERION-CONFLICT\nVERDICT: approve":                 true,
	} {
		verdict, err := reviewresult.Verdict(message)
		if err != nil || verdict != "approve" {
			t.Fatal("not an approval", message, err)
		}
		if approvalConflicts(reviewresult.Result{Verdict: verdict, FinalMessage: message}) != stops {
			t.Fatal(message)
		}
	}
	if approvalConflicts(reviewresult.Result{Verdict: "request_changes", FinalMessage: "Why.\nCRITERION-CONFLICT\nVERDICT: request_changes"}) {
		t.Fatal("a request for changes is no approval")
	}
}
