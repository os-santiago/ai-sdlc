package execution_test

import (
	"context"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repairflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewresult"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// A review rejected on a criterion conflict (issue #1022) stops the work
// without spending the repair the profile allows: the run fails with reason
// criterion-conflict, its feedback is retained, and the verifier's repair
// handoff finds nothing to forward, so no repair command, child or budget
// exists. The same fixture rejected as an ordinary request for changes
// forwards a repair (TestConnectedRepair*).
func TestCriterionConflictStopsWithoutARepair(t *testing.T) {
	f := execution.NewCriterionConflictRepairFixtureForTest(t)
	ctx := context.Background()
	var state, reason, cleanup string
	if err := f.Admin.Pool.QueryRow(`SELECT state,reason,cleanup_state FROM review_runs WHERE id=$1`, f.Review.ID).Scan(&state, &reason, &cleanup); err != nil ||
		state != "failed" || reason != store.ReviewCriterionConflict || cleanup != "complete" {
		t.Fatal("conflict journal", state, reason, cleanup, err)
	}
	var message string
	if err := f.Admin.Pool.QueryRow(`SELECT convert_from(decision,'UTF8')::jsonb->>'finalMessage' FROM review_feedback WHERE review_id=$1`, f.Review.ID).Scan(&message); err != nil || message != execution.CriterionConflictMessage {
		t.Fatal("conflict feedback not retained", err)
	}
	if next, err := f.Verifier.NextRepairFeedback(ctx); err != nil || next != "" {
		t.Fatal("conflict offered to repair", next, err)
	}
	if _, err := f.Verifier.ReadReviewFeedback(ctx, f.Review.ID); err == nil {
		t.Fatal("conflict feedback readable as repair feedback")
	}
	if sent, err := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); err != nil || sent {
		t.Fatal("repair handoff", sent, err)
	}
	for _, table := range []string{"review_repair_handoffs", "review_repair_stops", "execution_repairs", "repair_model_budgets"} {
		var n int
		if err := f.Admin.Pool.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil || n != 0 {
			t.Fatal("repair state after a conflict", table, n, err)
		}
	}
	var outbox int
	if err := f.Admin.Pool.QueryRow(`SELECT count(*) FROM authorized_outbox WHERE operation='repair-candidate'`).Scan(&outbox); err != nil || outbox != 0 {
		t.Fatal("repair command after a conflict", outbox, err)
	}
	// A summary with the marker can never be recorded as a repairable
	// rejection, nor one without it as a conflict.
	conflict := reviewresult.Result{Verdict: "request_changes", FinalMessage: execution.CriterionConflictMessage, Iterations: 2, ReadCalls: 1}
	plain := reviewresult.Result{Verdict: "request_changes", FinalMessage: "Add a test.\nVERDICT: request_changes", Iterations: 2, ReadCalls: 1}
	if f.Verifier.RejectReviewWithFeedback(ctx, store.ReviewClaim{ID: f.Review.ID}, conflict) == nil || f.Verifier.RejectReviewCriterionConflict(ctx, store.ReviewClaim{ID: f.Review.ID}, plain) == nil {
		t.Fatal("rejection kinds confused")
	}
}
