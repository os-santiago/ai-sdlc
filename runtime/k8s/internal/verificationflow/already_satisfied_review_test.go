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
	return DecisionError{Reason: repositorytests.AlreadySatisfied, CandidateResultSHA256: strings.Repeat("c", 64), Evidence: repositorytests.EvidenceNewTests}
}

func modifiedFilesForTest() DecisionError {
	d := alreadySatisfiedForTest()
	d.Evidence = repositorytests.EvidenceModifiedFiles
	return d
}

// recordsRepair reports whether a stop records the missing-tests failure
// record an installation with verification repair repairs.
func recordsRepair(refused DecisionError) bool {
	_, recorded := failureToRecord(true, true, "comparison-failed", refused, "verification-"+strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("d", 64))
	return recorded
}

// Issue #1337: only the reviewer's explicit confirmation records the
// already-satisfied stop, which the flow console and the delivery funnel
// count as resolved. A disagreement, an uncertain answer, any other value,
// or no reviewer at all records the "no-failing-test" refusal (unresolved).
// For new-test evidence it carries no failure record (no repair, as the
// decide/v7 stop had none); nothing makes the candidate pass.
func TestOnlyAConfirmationResolvesAnAlreadySatisfiedStop(t *testing.T) {
	ok := func() error { return nil }
	deadline := time.Now().Add(time.Minute)
	confirmed := reviewAlreadySatisfied(context.Background(), func(context.Context, AlreadySatisfiedQuestion) string { return ReviewConfirmed }, AlreadySatisfiedQuestion{}, alreadySatisfiedForTest(), deadline, ok, ok)
	var refused DecisionError
	if !errors.As(confirmed, &refused) || !refused.AlreadySatisfied() || refused.Review != ReviewConfirmed || refused.Failure != nil || recordsRepair(refused) {
		t.Fatalf("confirmed: %#v", confirmed)
	}
	if stopDecision("comparison-failed", refused) != repositorytests.AlreadySatisfied || DiagnosticStage(confirmed) != repositorytests.AlreadySatisfied ||
		StopDetail(confirmed) != "review=confirmed evidence=new-tests" {
		t.Fatal(stopDecision("comparison-failed", refused), DiagnosticStage(confirmed), StopDetail(confirmed))
	}
	for answer, want := range map[string]string{
		ReviewDisagreed: ReviewDisagreed,
		ReviewUncertain: ReviewUncertain,
		"":              ReviewUncertain,
		"approve":       ReviewUncertain,
		"ANSWER: YES":   ReviewUncertain,
	} {
		e := reviewAlreadySatisfied(context.Background(), func(context.Context, AlreadySatisfiedQuestion) string { return answer }, AlreadySatisfiedQuestion{}, alreadySatisfiedForTest(), deadline, ok, ok)
		var refused DecisionError
		if !errors.As(e, &refused) || refused.Reason != "no-failing-test" || refused.AlreadySatisfied() || refused.Review != want || refused.Failure != nil || len(refused.Diagnostics) != 0 {
			t.Fatalf("answer %q: %#v", answer, e)
		}
		for _, repairable := range []bool{true, false} {
			if _, recorded := failureToRecord(true, repairable, "comparison-failed", refused, "id", "digest", "tree"); recorded {
				t.Fatalf("answer %q recorded a failure record, repairable %v", answer, repairable)
			}
		}
		if stopDecision("comparison-failed", refused) != "no-failing-test" || DiagnosticStage(e) != "refused-no-failing-test" || StopDetail(e) != "review="+want+" evidence=new-tests" {
			t.Fatal(answer, stopDecision("comparison-failed", refused), DiagnosticStage(e), StopDetail(e))
		}
	}
	// No reviewer asked (verification repair off).
	e := unconfirmedAlreadySatisfied(alreadySatisfiedForTest(), ReviewNotAsked)
	if e.Reason != "no-failing-test" || e.Failure != nil || StopDetail(e) != "review=not-asked evidence=new-tests" {
		t.Fatalf("not asked: %#v %s", e, StopDetail(e))
	}
}

// Issue #1337: modified-file evidence (an assertion added to an existing
// test file, the quarkus-super-heroes #94 shape, and every shape the audit
// probed that a report cannot tell from it) is resolved only on an explicit
// confirmation. Unconfirmed, it is exactly decide/v11's repairable
// "no-failing-test", with the canonical empty summary.
func TestModifiedFileEvidenceNeedsAConfirmation(t *testing.T) {
	ok := func() error { return nil }
	deadline := time.Now().Add(time.Minute)
	confirmed := reviewAlreadySatisfied(context.Background(), func(context.Context, AlreadySatisfiedQuestion) string { return ReviewConfirmed }, AlreadySatisfiedQuestion{}, modifiedFilesForTest(), deadline, ok, ok)
	var refused DecisionError
	if !errors.As(confirmed, &refused) || !refused.AlreadySatisfied() || recordsRepair(refused) || StopDetail(confirmed) != "review=confirmed evidence=modified-files" {
		t.Fatalf("confirmed: %#v", confirmed)
	}
	stops := map[string]error{"not asked": unconfirmedAlreadySatisfied(modifiedFilesForTest(), ReviewNotAsked)}
	for _, answer := range []string{ReviewDisagreed, ReviewUncertain, "approve"} {
		stops[answer] = reviewAlreadySatisfied(context.Background(), func(context.Context, AlreadySatisfiedQuestion) string { return answer }, AlreadySatisfiedQuestion{}, modifiedFilesForTest(), deadline, ok, ok)
	}
	for name, e := range stops {
		var refused DecisionError
		if !errors.As(e, &refused) || refused.Reason != "no-failing-test" || refused.Failure == nil || !failuresummary.IsEmpty(*refused.Failure) ||
			refused.CandidateResultSHA256 != strings.Repeat("c", 64) || !recordsRepair(refused) {
			t.Fatalf("%s: %#v", name, e)
		}
		// Without verification repair it is a plain refusal, as in v11.
		if _, recorded := failureToRecord(true, false, "comparison-failed", refused, "id", "digest", "tree"); recorded {
			t.Fatal(name, "recorded a failure record without verification repair")
		}
		if stopDecision("comparison-failed", refused) != "no-failing-test" {
			t.Fatal(name, stopDecision("comparison-failed", refused))
		}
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
	if asked || !errors.As(e, &refused) || refused.Reason != "no-failing-test" || refused.Review != ReviewUncertain {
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
	if !errors.As(e, &refused) || refused.Reason != "no-failing-test" || refused.Review != ReviewUncertain {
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
	q := alreadySatisfiedQuestion("example/app", 43, "Count heroes", body, delta, workspacebundle.Bundle{})
	if q.Repository != "example/app" || q.IssueNumber != 43 || q.Title != "Count heroes" || q.Body != body || len(q.Tests) != 1 ||
		q.Tests[0].Path != "src/test/java/HeroCountTest.java" || string(q.Tests[0].Content) != "class HeroCountTest {}" {
		t.Fatalf("%+v", q)
	}
	if len(q.AcceptanceCriteria) != 1 || !strings.Contains(q.AcceptanceCriteria[0], "/api/heroes/count") {
		t.Fatal("criteria", q.AcceptanceCriteria)
	}
	if q.Tests[0].Before != nil {
		t.Fatal("an added file has no base content")
	}
	// A modified file carries its base content, read from the base tree
	// (issue #1337), so the reviewer sees what the candidate added.
	modified := candidate.Delta{Changes: []candidate.Change{{Path: "src/test/java/HeroCountTest.java", Before: &candidate.Identity{Mode: 0o644, Bytes: 6, SHA256: strings.Repeat("e", 64)},
		After: &workspacebundle.File{Mode: 0o644, Data: []byte("class HeroCountTest { void more() {} }")}}}}
	base := workspacebundle.Bundle{Files: []workspacebundle.File{{Path: "src/test/java/HeroCountTest.java", Mode: 0o644, Data: []byte("class HeroCountTest {}")}}}
	q = alreadySatisfiedQuestion("example/app", 94, "Limit", body, modified, base)
	if len(q.Tests) != 1 || string(q.Tests[0].Before) != "class HeroCountTest {}" || string(q.Tests[0].Content) != "class HeroCountTest { void more() {} }" {
		t.Fatalf("modified %+v", q.Tests)
	}
}

// Issue #1337: the step runWithMailbox takes after the comparison
// (controller_wiring_test pins the call). Without verification repair or a
// reviewer, an already-satisfied refusal is never asked about and never
// resolved: it is the not-asked unconfirmed stop for its evidence kind.
// Other errors pass unchanged and are never asked about.
func TestSettleAlreadySatisfiedAsksOnlyWithRepairAndAReviewer(t *testing.T) {
	confirm := func(context.Context, AlreadySatisfiedQuestion) string { return ReviewConfirmed }
	for _, refused := range []DecisionError{alreadySatisfiedForTest(), modifiedFilesForTest()} {
		for name, gate := range map[string]struct {
			repairable bool
			confirm    AlreadySatisfiedConfirmer
		}{"no repair": {false, confirm}, "no reviewer": {true, nil}, "neither": {false, nil}} {
			asked := false
			e := settleAlreadySatisfied(refused, gate.repairable, gate.confirm, func(DecisionError) error { asked = true; return refused })
			var stop DecisionError
			if asked || !errors.As(e, &stop) || stop.AlreadySatisfied() || stop.Reason != "no-failing-test" || stop.Review != ReviewNotAsked ||
				recordsRepair(stop) != (refused.Evidence == repositorytests.EvidenceModifiedFiles) ||
				StopDetail(e) != "review=not-asked evidence="+refused.Evidence {
				t.Fatalf("%s %s: asked %v %#v", refused.Evidence, name, asked, e)
			}
		}
		var got DecisionError
		e := settleAlreadySatisfied(refused, true, confirm, func(r DecisionError) error { got = r; return errors.New("asked") })
		if e == nil || e.Error() != "asked" || got.Evidence != refused.Evidence {
			t.Fatal("with repair and a reviewer the question decides", e)
		}
	}
	other := DecisionError{Reason: "regression"}
	if e := settleAlreadySatisfied(other, false, nil, nil); !errors.As(e, &other) || other.Reason != "regression" || other.Review != "" {
		t.Fatal("other errors pass unchanged", e)
	}
	if e := settleAlreadySatisfied(nil, true, confirm, func(DecisionError) error { t.Fatal("asked without a refusal"); return nil }); e != nil {
		t.Fatal(e)
	}
}
