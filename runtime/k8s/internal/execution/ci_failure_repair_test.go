package execution_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/cifailure"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/cifailureflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergeflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

type ciFailedChecks struct{ reads int }

func (c *ciFailedChecks) FailedChecks(context.Context, mergegate.Expected) ([]cifailure.RawCheck, error) {
	c.reads++
	return []cifailure.RawCheck{{Name: "build", Conclusion: "failure", Total: 1,
		Annotations: []cifailure.RawAnnotation{{Path: ".github", StartLine: 2245, Level: "failure", Message: "Process completed with exit code 1."}}}}, nil
}

// ciFailureHarness wires a CI-failure repair planner on the store into the
// merge controller's RequiredCheckFailed hook and records its outcomes.
func ciFailureHarness(t *testing.T, cfg cifailure.Config) (*retryHarness, *ciFailedChecks, *[]cifailureflow.Outcome) {
	h := newRetryHarness(t)
	h.gateObserving(false, true, []string{mergegate.ReasonChecksNotPassed, mergegate.ReasonNativeMergeNotReady}, nil)
	checks := &ciFailedChecks{}
	outcomes := &[]cifailureflow.Outcome{}
	planner := cifailureflow.Planner{Rounds: h.f.DB, Policy: func() (cifailure.Config, error) { return cfg, nil }, Checks: checks}
	h.r.RequiredCheckFailed = func(ctx context.Context, w mergeflow.Wait) {
		if w.State != mergeflow.StateRequiredCheckFailed || w.PublicationID != h.f.PublicationID || w.CandidateID == "" || w.Expected.HeadSHA == "" {
			t.Error("hook subject", w)
		}
		if _, ok := ctx.Deadline(); !ok {
			t.Error("unbounded hook")
		}
		out, e := planner.Step(ctx, cifailureflow.Subject{PublicationID: w.PublicationID, CandidateID: w.CandidateID, Expected: w.Expected})
		if e != nil {
			t.Error("planner", e)
		}
		*outcomes = append(*outcomes, out)
	}
	return h, checks, outcomes
}

// Disabled, the hook reads nothing and the stop is recorded as before.
func TestCIFailureRepairDisabledKeepsTheStop(t *testing.T) {
	h, checks, outcomes := ciFailureHarness(t, cifailure.Default())
	if state, e := h.r.PollOnce(context.Background()); e != nil || state != mergeflow.StateRequiredCheckFailed {
		t.Fatal(state, e)
	}
	if checks.reads != 0 || len(*outcomes) != 1 || (*outcomes)[0].State != "disabled" {
		t.Fatal("disabled step read", checks.reads, *outcomes)
	}
	if h.count(t, `SELECT count(*) FROM merge_requests WHERE reason='`+store.MergeRequiredCheckFailed+`'`) != 1 {
		t.Fatal("stop not recorded")
	}
}

// Enabled, the decision runs on the store's lineage before the refusal and
// is plan-ready with the bounded evidence counts. This stage records no
// round, so the journal still records the stop, and nothing else is written.
func TestCIFailureRepairDecidesBeforeTheStop(t *testing.T) {
	cfg := cifailure.Default()
	cfg.Enabled = true
	h, checks, outcomes := ciFailureHarness(t, cfg)
	if state, e := h.r.PollOnce(context.Background()); e != nil || state != mergeflow.StateRequiredCheckFailed || h.writes != 0 {
		t.Fatal(state, e, h.writes)
	}
	if checks.reads != 1 || len(*outcomes) != 1 || (*outcomes)[0] != (cifailureflow.Outcome{State: "plan-ready", Checks: 1, Annotations: 1}) {
		t.Fatal("decision", checks.reads, *outcomes)
	}
	// The legacy outbox is never truncated by the fixture and keeps rows
	// other components' tests committed on the shared database, so a
	// command is checked in the release manager's own authorized_outbox,
	// scoped to this stage's repair operation.
	if h.count(t, `SELECT count(*) FROM external_review_rounds`) != 0 || h.count(t, `SELECT count(*) FROM authorized_outbox WHERE operation='`+externalreview.Operation+`'`) != 0 {
		t.Fatal("the decision recorded a round or a command")
	}
	if h.count(t, `SELECT count(*) FROM merge_requests WHERE reason='`+store.MergeRequiredCheckFailed+`'`) != 1 {
		t.Fatal("stop not recorded")
	}
}

// With a repair round of the publication open, the decision reads no forge
// evidence (round-open) and the journal turns the refusal into a wait; once
// the round ended without a push the budget is spent and the stop is
// recorded.
func TestCIFailureRepairWaitsForAnOpenRoundThenStops(t *testing.T) {
	cfg := cifailure.Default()
	cfg.Enabled = true
	h, checks, outcomes := ciFailureHarness(t, cfg)
	ctx := context.Background()
	lineage, _ := json.Marshal(map[string]any{"publicationID": h.f.PublicationID, "round": 1})
	round := store.ExternalReviewRound{ID: "external-repair-" + strings.Repeat("a", 64), PublicationID: h.f.PublicationID, Round: 1, Lineage: lineage,
		LineageSHA256: authority.Digest(lineage), Items: []byte(`[{"thread":"PRRT_a"}]`), FeedbackSHA256: strings.Repeat("c", 64), DeadlineAt: time.Now().Add(time.Hour)}
	if e := h.f.DB.PlanExternalReviewRound(ctx, round); e != nil {
		t.Fatal(e)
	}
	if state, e := h.r.PollOnce(ctx); e != nil || state != "merge-waiting-for-checks" {
		t.Fatal("open round", state, e)
	}
	if checks.reads != 0 || (*outcomes)[0].State != "round-open" {
		t.Fatal("open round decision", checks.reads, *outcomes)
	}
	if _, e := h.f.Admin.Pool.Exec(`UPDATE external_review_rounds SET state='expired',finished_at=clock_timestamp(),deadline_at=clock_timestamp()-interval '1 second',created_at=clock_timestamp()-interval '1 hour'`); e != nil {
		t.Fatal(e)
	}
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateRequiredCheckFailed {
		t.Fatal("stop after the round ended", state, e)
	}
	if checks.reads != 0 || (*outcomes)[1].State != "budget-exhausted" {
		t.Fatal("ended round decision", checks.reads, *outcomes)
	}
}

// A pending check is a wait: the hook is never called.
func TestCIFailureRepairHookOnlyForAFailedCheck(t *testing.T) {
	cfg := cifailure.Default()
	cfg.Enabled = true
	h, checks, outcomes := ciFailureHarness(t, cfg)
	h.gateObserving(false, false, []string{mergegate.ReasonChecksNotPassed}, nil)
	if state, e := h.r.PollOnce(context.Background()); e != nil || state != "merge-waiting-for-checks" || checks.reads != 0 || len(*outcomes) != 0 {
		t.Fatal(state, e, checks.reads, *outcomes)
	}
}

// A hook that ignores its context cannot delay the stop beyond the bound:
// the poll waits at most RequiredCheckFailedTimeout, then signs and records
// the refusal on the still-fresh observation.
func TestCIFailureRepairHookBoundHoldsForAHookIgnoringItsContext(t *testing.T) {
	h := newRetryHarness(t)
	h.gateObserving(false, true, []string{mergegate.ReasonChecksNotPassed}, nil)
	release := make(chan struct{})
	defer close(release)
	h.r.RequiredCheckFailed = func(context.Context, mergeflow.Wait) { <-release }
	start := time.Now()
	state, e := h.r.PollOnce(context.Background())
	elapsed := time.Since(start)
	if e != nil || state != mergeflow.StateRequiredCheckFailed {
		t.Fatal(state, e)
	}
	if elapsed < mergeflow.RequiredCheckFailedTimeout || elapsed > mergeflow.RequiredCheckFailedTimeout+5*time.Second {
		t.Fatal("hook bound", elapsed)
	}
	if h.count(t, `SELECT count(*) FROM merge_requests WHERE reason='`+store.MergeRequiredCheckFailed+`'`) != 1 {
		t.Fatal("stop not recorded after the bound")
	}
}
