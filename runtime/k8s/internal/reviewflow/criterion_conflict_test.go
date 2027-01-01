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
	findings           []reviewresult.Finding
	err                error
}

func (f *fakeRejecter) RejectReviewWithFindings(_ context.Context, _ store.ReviewClaim, _ reviewresult.Result, findings []reviewresult.Finding) error {
	f.feedback++
	f.findings = findings
	return f.err
}
func (f *fakeRejecter) RejectReviewCriterionConflictWithFindings(_ context.Context, _ store.ReviewClaim, _ reviewresult.Result, findings []reviewresult.Finding) error {
	f.conflict++
	f.findings = findings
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
		if err := reject(context.Background(), f, store.ReviewClaim{}, c.result, 3); !errors.As(err, &stopped) || stopped.Stage != c.stage || f.feedback != c.feedback || f.conflict != c.conflict {
			t.Fatal(name, err, f)
		}
		if DiagnosticStage(stopped) != c.stage {
			t.Fatal(name, "diagnostic", DiagnosticStage(stopped))
		}
		failing := &fakeRejecter{err: errors.New("commit")}
		if err := reject(context.Background(), failing, store.ReviewClaim{}, c.result, 3); !errors.As(err, &stopped) || stopped.Stage != "rejection-commit" {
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

// A request for changes records its enumerated findings with the rejection
// (issue #1504): the controller passes reviewresult.Findings over the
// review's acceptance criteria to the store, for a plain request for
// changes and a criterion conflict alike, and none for withheld text.
func TestRejectionRecordsEnumeratedFindings(t *testing.T) {
	plain := reviewresult.Result{Verdict: "request_changes", FinalMessage: "FINDING criterion=2 category=missing-test severity=blocking\nFINDING criterion=7 category=regression severity=major\nThe second criterion has no test.\nVERDICT: request_changes"}
	f := &fakeRejecter{}
	if err := reject(context.Background(), f, store.ReviewClaim{}, plain, 3); err == nil || f.feedback != 1 {
		t.Fatal(err, f)
	}
	want := []reviewresult.Finding{{Criterion: 2, Category: "missing-test", Severity: "blocking"}, {Criterion: 0, Category: "regression", Severity: "major"}}
	if len(f.findings) != len(want) || f.findings[0] != want[0] || f.findings[1] != want[1] {
		t.Fatalf("findings %+v", f.findings)
	}
	conflict := reviewresult.Result{Verdict: "request_changes", FinalMessage: "FINDING criterion=1 category=criterion-unmet severity=blocking\nCriterion 1 contradicts criterion 2.\nCRITERION-CONFLICT\nVERDICT: request_changes"}
	f = &fakeRejecter{}
	if err := reject(context.Background(), f, store.ReviewClaim{}, conflict, 2); err == nil || f.conflict != 1 || len(f.findings) != 1 || f.findings[0].Criterion != 1 {
		t.Fatal(err, f)
	}
	withheld := reviewresult.Result{Verdict: "request_changes", FinalMessage: reviewresult.WithheldFeedback, FinalSHA256: "a"}
	f = &fakeRejecter{}
	if err := reject(context.Background(), f, store.ReviewClaim{}, withheld, 2); err == nil || f.feedback != 1 || f.findings != nil {
		t.Fatal(err, f)
	}
}
