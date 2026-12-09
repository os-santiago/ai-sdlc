package verificationflow

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

func alreadySatisfiedForTest() DecisionError {
	return DecisionError{Reason: repositorytests.AlreadySatisfied, CandidateResultSHA256: strings.Repeat("c", 64)}
}

// Issue #1102: the reviewer's answer is used only to disagree. A
// disagreement turns the already-satisfied stop into the repairable
// "no-failing-test" refusal with the canonical empty summary (exactly what
// Decide's own no-failing-test carries); a confirmation, an uncertain
// answer or any other value keeps the already-satisfied stop. Nothing makes
// the candidate pass.
func TestReviewerOnlyDisagreesWithAnAlreadySatisfiedStop(t *testing.T) {
	ok := func() error { return nil }
	deadline := time.Now().Add(time.Minute)
	for answer, want := range map[string]string{
		ReviewConfirmed: ReviewConfirmed,
		ReviewUncertain: ReviewUncertain,
		"":              ReviewUncertain,
		"approve":       ReviewUncertain,
		"ANSWER: NO":    ReviewUncertain,
	} {
		e := reviewAlreadySatisfied(context.Background(), func(context.Context, AlreadySatisfiedQuestion) string { return answer }, AlreadySatisfiedQuestion{}, alreadySatisfiedForTest(), deadline, ok, ok)
		var refused DecisionError
		if !errors.As(e, &refused) || !refused.AlreadySatisfied() || refused.Review != want || refused.Failure != nil {
			t.Fatalf("answer %q: %#v", answer, e)
		}
		if _, recorded := failureToRecord(true, true, "comparison-failed", refused, "id", "digest", "tree"); recorded {
			t.Fatalf("answer %q made the stop repairable", answer)
		}
		if StopDetail(e) != "review="+want || DiagnosticStage(e) != repositorytests.AlreadySatisfied {
			t.Fatal(answer, StopDetail(e), DiagnosticStage(e))
		}
	}
	e := reviewAlreadySatisfied(context.Background(), func(context.Context, AlreadySatisfiedQuestion) string { return ReviewDisagreed }, AlreadySatisfiedQuestion{}, alreadySatisfiedForTest(), deadline, ok, ok)
	var refused DecisionError
	if !errors.As(e, &refused) || refused.Reason != "no-failing-test" || refused.AlreadySatisfied() || refused.Review != ReviewDisagreed ||
		refused.Failure == nil || !failuresummary.IsEmpty(*refused.Failure) || refused.CandidateResultSHA256 != strings.Repeat("c", 64) || len(refused.Diagnostics) != 0 {
		t.Fatalf("disagreement: %#v", e)
	}
	// Repairable exactly as a decided no-failing-test: a failure record only
	// with verification repair, and its decision recorded with the stop.
	if _, recorded := failureToRecord(true, true, "comparison-failed", refused, "verification-"+strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("d", 64)); !recorded {
		t.Fatal("a disagreement did not record the missing-tests failure record")
	}
	if _, recorded := failureToRecord(true, false, "comparison-failed", refused, "verification-"+strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("d", 64)); recorded {
		t.Fatal("a disagreement recorded a failure record without verification repair")
	}
	if stopDecision("comparison-failed", refused) != "no-failing-test" || DiagnosticStage(e) != "refused-no-failing-test" || StopDetail(e) != "review=disagreed" {
		t.Fatal(stopDecision("comparison-failed", refused), DiagnosticStage(e), StopDetail(e))
	}
}

// The question runs under the live claim: it is renewed while the reviewer
// answers, and a lost claim or authority is a controller stop, so nothing is
// recorded as a refusal under it. No time left asks nothing.
func TestAlreadySatisfiedReviewKeepsTheClaim(t *testing.T) {
	ok := func() error { return nil }
	lost := func() error { return errors.New("lost") }
	disagree := func(context.Context, AlreadySatisfiedQuestion) string { return ReviewDisagreed }
	var controller ControllerError
	if e := reviewAlreadySatisfied(context.Background(), disagree, AlreadySatisfiedQuestion{}, alreadySatisfiedForTest(), time.Now().Add(time.Minute), ok, lost); !errors.As(e, &controller) || controller.Stage != "authority" {
		t.Fatal("a lost fence recorded the answer", e)
	}
	if e := reviewAlreadySatisfied(context.Background(), disagree, AlreadySatisfiedQuestion{}, alreadySatisfiedForTest(), time.Now().Add(time.Minute), lost, ok); !errors.As(e, &controller) || controller.Stage != "authority" {
		t.Fatal("a lost claim recorded the answer", e)
	}
	asked := false
	e := reviewAlreadySatisfied(context.Background(), func(context.Context, AlreadySatisfiedQuestion) string { asked = true; return ReviewDisagreed },
		AlreadySatisfiedQuestion{}, alreadySatisfiedForTest(), time.Now().Add(-time.Second), ok, ok)
	var refused DecisionError
	if asked || !errors.As(e, &refused) || !refused.AlreadySatisfied() || refused.Review != ReviewUncertain {
		t.Fatal("a question without time", asked, e)
	}
	// The reviewer's call is bounded by the deadline, and a panic in it is
	// an uncertain answer.
	e = reviewAlreadySatisfied(context.Background(), func(ctx context.Context, _ AlreadySatisfiedQuestion) string {
		if _, ok := ctx.Deadline(); !ok {
			return ReviewDisagreed
		}
		panic("reviewer")
	}, AlreadySatisfiedQuestion{}, alreadySatisfiedForTest(), time.Now().Add(time.Minute), ok, ok)
	if !errors.As(e, &refused) || !refused.AlreadySatisfied() || refused.Review != ReviewUncertain {
		t.Fatal("panic", e)
	}
	if DiagnosticStage(ControllerError{"already-satisfied-review-renew"}) != "already-satisfied-review-renew" {
		t.Fatal("renew stop stage unknown")
	}
}

// The question carries the signed issue's title, body and acceptance
// criteria, and the candidate's changed files with their candidate content.
func TestAlreadySatisfiedQuestionData(t *testing.T) {
	body := "Count heroes.\n\n## Acceptance criteria\n- GET /api/heroes/count returns the number of heroes\n"
	delta := candidate.Delta{Changes: []candidate.Change{{Path: "src/test/java/HeroCountTest.java", After: &workspacebundle.File{Mode: 0o644, Data: []byte("class HeroCountTest {}")}}}}
	q := alreadySatisfiedQuestion("example/app", 43, "Count heroes", body, delta)
	if q.Repository != "example/app" || q.IssueNumber != 43 || q.Title != "Count heroes" || q.Body != body || len(q.Tests) != 1 ||
		q.Tests[0].Path != "src/test/java/HeroCountTest.java" || string(q.Tests[0].Content) != "class HeroCountTest {}" {
		t.Fatalf("%+v", q)
	}
	if len(q.AcceptanceCriteria) != 1 || !strings.Contains(q.AcceptanceCriteria[0], "/api/heroes/count") {
		t.Fatal("criteria", q.AcceptanceCriteria)
	}
}
