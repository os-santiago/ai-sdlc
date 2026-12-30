package execution_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repairflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
)

// Per-kind repair budgets (issue #1876): a generation profile with
// maxRepairs 2 allows one verification repair and one review repair per
// issue, at most three attempts. The second repair repairs the first
// repair's child; a repair never follows a repair of the same kind; a third
// refusal is terminal.

// repairStep forwards the latest refusal of one kind (verification or
// review) through the signed verifier hand-off, derives its child through
// the orchestrator's signed inbox (a replay is a duplicate), runs the child
// to a captured candidate and hands it to verification. It returns the
// child and the child's verification request.
func repairStep(t *testing.T, f execution.RepairFixtureForTest, verificationKind bool, attempt int) (string, string) {
	t.Helper()
	ctx := context.Background()
	handoff := repairflow.Handoff
	if verificationKind {
		handoff = repairflow.VerificationHandoff
	}
	if sent, e := handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("handoff", attempt, sent, e)
	}
	if duplicate, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil || duplicate {
		t.Fatal("derive", attempt, duplicate, e)
	}
	if duplicate, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil || !duplicate {
		t.Fatal("replayed derivation", attempt, duplicate, e)
	}
	var child string
	var budget int
	var chained *string
	if e := f.Admin.Pool.QueryRow(`SELECT child_request_id,repair_budget,parent_repair_child FROM execution_repairs WHERE attempt=$1`, attempt).Scan(&child, &budget, &chained); e != nil ||
		budget != 2 || (attempt == 2) != (chained == nil) {
		t.Fatal("per-kind lineage", attempt, budget, chained, e)
	}
	if _, e := relayRepair(t, f, "execute-work", nil); e != nil {
		t.Fatal("child inbox", attempt, e)
	}
	p, l := f.Prepare(t, child)
	a, e := executor.ParseAssignment(p.Assignment(), authority.Digest(p.Assignment()), time.Now())
	if e != nil || a.Attempt != attempt || a.Repair == nil || a.Repair.Reference.Verification() != verificationKind {
		t.Fatal("repair assignment", attempt, a.Attempt, e)
	}
	captureRepairChildAt(t, f, child, p, l, attempt)
	var verificationID string
	if e := f.Admin.Pool.QueryRow(`SELECT id FROM verification_requests WHERE candidate_id=$1`, child).Scan(&verificationID); e != nil {
		t.Fatal(e)
	}
	return child, verificationID
}

// requirePublishable proves the passed review is the work item's next
// publication hand-off: the delivery path starts from it.
func requirePublishable(t *testing.T, f execution.RepairFixtureForTest, passed store.PassedReview) {
	t.Helper()
	if _, e := f.Admin.Pool.Exec(`GRANT SELECT ON publication_handoffs TO aisdlc_verifier`); e != nil {
		t.Fatal(e)
	}
	selection := store.PublicationSelection{AuthorityRevision: f.Policy.Revision(), IntakeConfiguration: f.Config.Digest(), ExecutionProfile: f.Command.ProfileSHA256,
		ReviewProfile: passed.Run.ProfileDigest, ReviewConfiguration: passed.Run.ConfigurationDigest, RecipeRevision: verification.CurrentRecipeRevision(f.Policy.Repository)}
	if id, e := f.Verifier.NextPublicationHandoff(context.Background(), selection); e != nil || id != passed.Run.VerificationID {
		t.Fatal("repaired candidate not selected for publication", id, e)
	}
	if status, children := workStatus(t, f); status != "running" || children != 2 {
		t.Fatal("work item", status, children)
	}
}

// A verification repair, then a review repair of its child, then delivery:
// the second repair is attempt 3, chains onto the first repair's child, and
// its allowance is what the budget has left after both earlier attempts.
func TestConnectedPerKindRepairVerificationThenReviewDelivers(t *testing.T) {
	f, refused := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{PerKind: true})
	ctx := context.Background()
	first, firstVerification := repairStep(t, f, true, 2)
	review := execution.RejectRepairReviewForTest(t, f, firstVerification)
	second, secondVerification := repairStep(t, f, false, 3)
	var parentVerification, parentReview, parentCandidate, chained string
	if e := f.Admin.Pool.QueryRow(`SELECT (SELECT parent_verification_id FROM execution_repairs WHERE attempt=2),r.parent_review_id,r.parent_candidate_id,r.parent_repair_child
 FROM execution_repairs r WHERE r.child_request_id=$1`, second).Scan(&parentVerification, &parentReview, &parentCandidate, &chained); e != nil ||
		parentVerification != refused || parentReview != review.ID || parentCandidate != first || chained != first {
		t.Fatal("chain", parentVerification, parentReview, parentCandidate, chained, e)
	}
	var outcome string
	if e := f.Admin.Pool.QueryRow(`SELECT outcome FROM review_repair_handoffs WHERE review_id=$1`, review.ID).Scan(&outcome); e != nil || outcome != "forwarded" {
		t.Fatal("review hand-off", outcome, e)
	}
	// The three attempts share the one work item budget: the second repair
	// gets the budget's capacity minus the first attempt's and the first
	// repair's reservations, never a fresh allowance.
	var budget, used, firstMax, firstUsed, secondMax int
	if e := f.Admin.Pool.QueryRow(`SELECT b.max_calls,b.reserved_calls,f.max_calls,f.reserved_calls,s.max_calls FROM model_budgets b
 JOIN execution_repairs fr ON fr.work_item_uuid=b.work_item_uuid AND fr.attempt=2 JOIN repair_model_budgets f ON f.allocation_id=fr.child_allocation_id
 JOIN execution_repairs sr ON sr.work_item_uuid=b.work_item_uuid AND sr.attempt=3 JOIN repair_model_budgets s ON s.allocation_id=sr.child_allocation_id
 WHERE b.work_item_uuid=$1`, f.Command.WorkItemID).Scan(&budget, &used, &firstMax, &firstUsed, &secondMax); e != nil {
		t.Fatal(e)
	}
	if firstMax != budget-used || secondMax != budget-used-firstUsed || secondMax != 2 || used+firstUsed+1 > budget {
		t.Fatal("allowances", budget, used, firstMax, firstUsed, secondMax)
	}
	passed := execution.ApproveRepairReviewForTest(t, f, secondVerification)
	if passed.Run.CandidateID != second {
		t.Fatal("passed review", passed.Run.CandidateID)
	}
	requirePublishable(t, f, passed)
	// Nothing derives a fourth attempt or a closure.
	if sent, e := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || sent {
		t.Fatal("hand-off after delivery", sent, e)
	}
	if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || sent {
		t.Fatal("verification hand-off after delivery", sent, e)
	}
}

// A review repair, then a verification repair of its child, then delivery:
// the order of the kinds is free; each kind is spent once.
func TestConnectedPerKindRepairReviewThenVerificationDelivers(t *testing.T) {
	f, original := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{PerKind: true, ReviewFirst: true})
	execution.RejectRepairReviewForTest(t, f, original)
	first, firstVerification := repairStep(t, f, false, 2)
	execution.RefuseRepairableForTest(t, f, firstVerification)
	second, secondVerification := repairStep(t, f, true, 3)
	var chained, parentVerification string
	if e := f.Admin.Pool.QueryRow(`SELECT parent_repair_child,parent_verification_id FROM execution_repairs WHERE child_request_id=$1`, second).Scan(&chained, &parentVerification); e != nil ||
		chained != first || parentVerification != firstVerification {
		t.Fatal("chain", chained, parentVerification, e)
	}
	requirePublishable(t, f, execution.ApproveRepairReviewForTest(t, f, secondVerification))
}

// A refusal of the second repair's candidate is terminal, of either kind:
// the budget is spent, the orchestrator closes the work through the signed
// stop, and the work holds exactly two repairs.
func TestConnectedPerKindRepairThirdRefusalIsTerminal(t *testing.T) {
	for _, kind := range []string{"review", "verification"} {
		t.Run(kind, func(t *testing.T) {
			f, _ := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{PerKind: true})
			ctx := context.Background()
			_, firstVerification := repairStep(t, f, true, 2)
			execution.RejectRepairReviewForTest(t, f, firstVerification)
			_, secondVerification := repairStep(t, f, false, 3)
			var outcome string
			if kind == "review" {
				third := execution.RejectRepairReviewForTest(t, f, secondVerification)
				if sent, e := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || sent {
					t.Fatal("third hand-off", sent, e)
				}
				if e := f.Admin.Pool.QueryRow(`SELECT outcome FROM review_repair_handoffs WHERE review_id=$1`, third.ID).Scan(&outcome); e != nil {
					t.Fatal(e)
				}
			} else {
				execution.RefuseRepairableForTest(t, f, secondVerification)
				if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || sent {
					t.Fatal("third hand-off", sent, e)
				}
				outcome = verificationOutcome(t, f, secondVerification)
			}
			if outcome != "terminal-rejection" {
				t.Fatal("third refusal not terminal", outcome)
			}
			if _, e := relayRepair(t, f, "stop-rejected-work", nil); e != nil {
				t.Fatal("closure", e)
			}
			if status, children := workStatus(t, f); status != "failed" || children != 2 {
				t.Fatal("budget not spent", status, children)
			}
		})
	}
}

// A repair never follows a repair of the same kind: the repaired
// candidate's refusal of the kind already spent is terminal, and the work
// closes with one repair.
func TestConnectedPerKindRepairSameKindTwiceIsRefused(t *testing.T) {
	t.Run("verification", func(t *testing.T) {
		f, _ := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{PerKind: true})
		ctx := context.Background()
		_, firstVerification := repairStep(t, f, true, 2)
		execution.RefuseRepairableForTest(t, f, firstVerification)
		if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || sent {
			t.Fatal("second verification hand-off", sent, e)
		}
		if outcome := verificationOutcome(t, f, firstVerification); outcome != "terminal-rejection" {
			t.Fatal("second verification repair", outcome)
		}
		if _, e := relayRepair(t, f, "stop-rejected-work", nil); e != nil {
			t.Fatal("closure", e)
		}
		if status, children := workStatus(t, f); status != "failed" || children != 1 {
			t.Fatal("same kind twice", status, children)
		}
	})
	t.Run("review", func(t *testing.T) {
		f, original := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{PerKind: true, ReviewFirst: true})
		ctx := context.Background()
		execution.RejectRepairReviewForTest(t, f, original)
		_, firstVerification := repairStep(t, f, false, 2)
		second := execution.RejectRepairReviewForTest(t, f, firstVerification)
		if sent, e := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || sent {
			t.Fatal("second review hand-off", sent, e)
		}
		var outcome string
		if e := f.Admin.Pool.QueryRow(`SELECT outcome FROM review_repair_handoffs WHERE review_id=$1`, second.ID).Scan(&outcome); e != nil || outcome != "terminal-rejection" {
			t.Fatal("second review repair", outcome, e)
		}
		if _, e := relayRepair(t, f, "stop-rejected-work", nil); e != nil {
			t.Fatal("closure", e)
		}
		if status, children := workStatus(t, f); status != "failed" || children != 1 {
			t.Fatal("same kind twice", status, children)
		}
	})
}

// The database keeps every bound even against a direct write by its owner:
// a chained repair under budget 1, a second repair of the same kind (either
// kind), a fourth attempt, a chain onto another candidate and a second
// repair chained onto itself (next to a shared-budget repair, or alone) are
// all refused, while the one legal chain is admitted. before runs on the
// lineage before the row is copied (the existing row made a review repair,
// or removed so the forged row stands alone); after runs on the copy. Inside the rolled-back transaction the
// lineage's other foreign keys are dropped, so each forged row meets only
// the constraint under test.
func TestPerKindRepairLineageConstraints(t *testing.T) {
	const chain = `attempt=3,repair_budget=2,parent_repair_child=child_request_id,parent_candidate_id=child_request_id`
	const asReview = `,parent_verification_id=NULL,parent_review_id=gen_random_uuid()::text`
	// The chain key (work item, child, budget) matches the row's own child.
	const selfChain = `UPDATE forged SET parent_repair_child=child_request_id,parent_candidate_id=child_request_id`
	for name, c := range map[string]struct {
		perKind       bool
		before, after string
		change        string
		refusal       string
	}{
		"the legal chain":                         {perKind: true, change: chain + asReview},
		"a chain onto a shared-budget repair":     {change: chain + asReview, refusal: "execution_repairs_chain"},
		"a shared-budget second repair":           {change: `attempt=3,parent_repair_child=child_request_id,parent_candidate_id=child_request_id` + asReview, refusal: "execution_repairs_chain_shape"},
		"a second repair of the same kind":        {perKind: true, change: chain + `,parent_verification_id=gen_random_uuid()::text`, refusal: "execution_repairs_one_verification"},
		"a fourth attempt":                        {perKind: true, change: `attempt=4,repair_budget=2,parent_repair_child=child_request_id,parent_candidate_id=child_request_id` + asReview, refusal: "execution_repairs_attempt_check"},
		"a chain onto another candidate":          {perKind: true, change: `attempt=3,repair_budget=2,parent_repair_child=child_request_id` + asReview, refusal: "execution_repairs_chain_shape"},
		"a second repair at attempt 2":            {perKind: true, change: `parent_candidate_id=child_request_id` + asReview, refusal: "execution_repairs_one_attempt"},
		"an unchained second repair at attempt 3": {perKind: true, change: `attempt=3,repair_budget=2,parent_candidate_id=child_request_id` + asReview, refusal: "execution_repairs_chain_shape"},
		"a second review repair": {perKind: true, before: `UPDATE execution_repairs SET parent_verification_id=NULL,parent_review_id=gen_random_uuid()::text`,
			change: chain + asReview, refusal: "execution_repairs_one_review"},
		"a self-chained second repair next to a shared-budget repair": {change: `attempt=3,repair_budget=2` + asReview,
			after: selfChain, refusal: "execution_repairs_chain_shape"},
		"a self-chained second repair alone": {perKind: true, before: `DELETE FROM execution_repairs`, change: `attempt=3,repair_budget=2` + asReview,
			after: selfChain, refusal: "execution_repairs_chain_shape"},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{PerKind: c.perKind})
			ctx := context.Background()
			if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
				t.Fatal("handoff", sent, e)
			}
			if _, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil {
				t.Fatal("derive", e)
			}
			tx, e := f.Admin.Pool.BeginTx(ctx, nil)
			if e != nil {
				t.Fatal(e)
			}
			defer tx.Rollback()
			if _, e = tx.ExecContext(ctx, `DO $$DECLARE c text; BEGIN
 FOR c IN SELECT conname FROM pg_constraint WHERE conrelid='execution_repairs'::regclass AND contype='f' AND conname<>'execution_repairs_chain' LOOP
  EXECUTE format('ALTER TABLE execution_repairs DROP CONSTRAINT %I', c);
 END LOOP; END$$`); e != nil {
				t.Fatal(e)
			}
			if _, e = tx.ExecContext(ctx, `CREATE TEMP TABLE forged ON COMMIT DROP AS SELECT * FROM execution_repairs`); e != nil {
				t.Fatal(e)
			}
			if c.before != "" {
				// Other tables' references to the lineage are not under test.
				if _, e = tx.ExecContext(ctx, `SET LOCAL session_replication_role=replica`); e != nil {
					t.Fatal(e)
				}
				if _, e = tx.ExecContext(ctx, c.before); e != nil {
					t.Fatal("before", e)
				}
				if _, e = tx.ExecContext(ctx, `SET LOCAL session_replication_role=origin`); e != nil {
					t.Fatal(e)
				}
			}
			if _, e = tx.ExecContext(ctx, `UPDATE forged SET child_request_id='execution-'||encode(sha256(gen_random_uuid()::text::bytea),'hex'),child_allocation_id=gen_random_uuid(),`+c.change); e != nil {
				t.Fatal(e)
			}
			if c.after != "" {
				if _, e = tx.ExecContext(ctx, c.after); e != nil {
					t.Fatal("after", e)
				}
			}
			_, e = tx.ExecContext(ctx, `INSERT INTO execution_repairs SELECT * FROM forged`)
			if c.refusal == "" {
				if e != nil {
					t.Fatal("legal chain refused", e)
				}
				return
			}
			if e == nil || !strings.Contains(e.Error(), c.refusal) {
				t.Fatal("forged lineage", e)
			}
		})
	}
}

// Two concurrent deliveries of the second repair's signed derivation spend
// the budget once: exactly one derives, the other is a duplicate or refused,
// and the work holds one attempt-3 repair whose allowance excludes the first
// repair's use.
func TestConnectedPerKindRepairConcurrentDerivationsSpendOnce(t *testing.T) {
	f, _ := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{PerKind: true})
	ctx := context.Background()
	_, firstVerification := repairStep(t, f, true, 2)
	execution.RejectRepairReviewForTest(t, f, firstVerification)
	if sent, e := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("review hand-off", sent, e)
	}
	type result struct {
		duplicate bool
		err       error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			duplicate, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator"))
			results <- result{duplicate, e}
		}()
	}
	close(start)
	derived := 0
	for range 2 {
		if r := <-results; r.err == nil && !r.duplicate {
			derived++
		}
	}
	var rows int
	if e := f.Admin.Pool.QueryRow(`SELECT count(*) FROM execution_repairs WHERE attempt=3`).Scan(&rows); e != nil || derived != 1 || rows != 1 {
		t.Fatal("concurrent derivations", derived, rows, e)
	}
}

// The second repair's allowance excludes the first repair's use at every
// layer, not only at derivation: an attempt-3 allowance forged one first
// repair's use too large (as if that use were still free) is refused when
// the worker reads it for activation, and, forged after a legal
// activation (allowance and allocation alike), when the worker reserves a
// model call against it (the ledger).
func TestConnectedPerKindSecondAllowanceExcludesTheFirstRepairAtEveryLayer(t *testing.T) {
	f, _ := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{PerKind: true})
	ctx := context.Background()
	_, firstVerification := repairStep(t, f, true, 2)
	execution.RejectRepairReviewForTest(t, f, firstVerification)
	if sent, e := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("review hand-off", sent, e)
	}
	// The first repair's child has a second allowance only as a per-kind
	// lineage row: read as a shared-budget row, it has none.
	var firstChild, firstAllocation string
	if e := f.Admin.Pool.QueryRow(`SELECT child_request_id,child_allocation_id FROM execution_repairs WHERE attempt=2`).Scan(&firstChild, &firstAllocation); e != nil {
		t.Fatal(e)
	}
	for _, c := range []struct {
		budget int
		ok     bool
	}{{1, false}, {2, true}} {
		if _, e := f.Admin.Pool.Exec(`UPDATE execution_repairs SET repair_budget=$1 WHERE attempt=2`, c.budget); e != nil {
			t.Fatal(e)
		}
		if _, e := f.Verifier.ReadRepairAllowance(ctx, f.Command.WorkItemID, firstChild, firstAllocation, 2); (e == nil) != c.ok {
			t.Fatal("second allowance under budget", c.budget, e)
		}
	}
	if duplicate, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil || duplicate {
		t.Fatal("derive", duplicate, e)
	}
	var child string
	var firstUse, allowance int
	if e := f.Admin.Pool.QueryRow(`SELECT r.child_request_id,c.max_calls,
 (SELECT o.reserved_calls FROM repair_model_budgets o JOIN execution_repairs x ON x.child_allocation_id=o.allocation_id WHERE x.attempt=2)
 FROM execution_repairs r JOIN repair_model_budgets c ON c.allocation_id=r.child_allocation_id WHERE r.attempt=3`).Scan(&child, &allowance, &firstUse); e != nil || firstUse < 1 {
		t.Fatal("second allowance", firstUse, e)
	}
	oversize := func(calls int) {
		t.Helper()
		if _, e := f.Admin.Pool.Exec(`UPDATE repair_model_budgets c SET max_calls=$1 FROM execution_repairs r WHERE r.child_allocation_id=c.allocation_id AND r.attempt=3`, calls); e != nil {
			t.Fatal(e)
		}
	}
	model, _ := json.Marshal(f.Runtime.Model)
	if _, _, e := f.Worker.RepairModelReservation(ctx, child, authority.Digest(model)); e != nil {
		t.Fatal("legal second allowance refused", e)
	}
	oversize(allowance + firstUse)
	if _, _, e := f.Worker.RepairModelReservation(ctx, child, authority.Digest(model)); e == nil {
		t.Fatal("activation read an allowance that spends the first repair's use again")
	}
	oversize(allowance)
	if _, e := relayRepair(t, f, "execute-work", nil); e != nil {
		t.Fatal("child inbox", e)
	}
	_, l := f.Prepare(t, child)
	pod := store.NewID()
	for _, kind := range []string{"config", "pod", "source"} {
		if e := l.RunEffect(ctx, kind, func(_ context.Context, in execution.EffectInput) (store.LifecycleResult, error) {
			r := store.LifecycleResult{UID: pod}
			if kind == "config" {
				r.UID = store.NewID()
			}
			if kind == "source" {
				r.Digest, r.Bytes = authority.Digest(in.Source), len(in.Source)
			}
			return r, nil
		}); e != nil {
			t.Fatal(kind, e)
		}
	}
	scope, e := l.ActivateModel(ctx, func(context.Context) (execution.ModelPolicy, error) { return f.Runtime.Model, nil })
	if e != nil || scope.Attempt != 3 {
		t.Fatal("second repair activation", scope.Attempt, e)
	}
	if e = l.RunEffect(ctx, "start", func(context.Context, execution.EffectInput) (store.LifecycleResult, error) {
		return store.LifecycleResult{UID: pod}, nil
	}); e != nil {
		t.Fatal(e)
	}
	// The allocation must equal its allowance (lockModel), so both are
	// forged: only the ledger's other-allowance bound is left to refuse.
	ledgerOversize := func(calls int) {
		t.Helper()
		oversize(calls)
		if _, e := f.Admin.Pool.Exec(`UPDATE model_allocations SET max_calls=$2 WHERE id=$1`, scope.AllocationID, calls); e != nil {
			t.Fatal(e)
		}
	}
	ledgerOversize(allowance + firstUse)
	request := []byte(`{"model":"fixture","messages":[{"role":"user","content":"second repair"}]}`)
	if reserved, e := f.Worker.ReserveModelCall(ctx, scope.AllocationID, pod, 1, request); e == nil && reserved.Reason == "reserved" {
		t.Fatal("the ledger reserved a call against an allowance that spends the first repair's use again")
	}
	ledgerOversize(allowance)
	if reserved, e := f.Worker.ReserveModelCall(ctx, scope.AllocationID, pod, 1, request); e != nil || reserved.Reason != "reserved" {
		t.Fatal("legal second allowance's call refused", reserved.Reason, e)
	}
}

// A forwarded second repair that was never derived becomes unreachable when
// the request of the candidate it repairs (the first repair's child)
// expires, not when the original request does: the original's expiry alone
// stops nothing, and the child's expiry stops the repair as expired with no
// unstarted child.
func TestConnectedPerKindUnderivedSecondRepairExpiresWithTheFirstChild(t *testing.T) {
	f, _ := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{PerKind: true})
	ctx := context.Background()
	firstChild, firstVerification := repairStep(t, f, true, 2)
	execution.RejectRepairReviewForTest(t, f, firstVerification)
	if sent, e := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("review hand-off", sent, e)
	}
	expire := func(request, at string) {
		t.Helper()
		if _, e := f.Admin.Pool.Exec(`UPDATE execution_requests SET expires_at=`+at+` WHERE id=$1`, request); e != nil {
			t.Fatal(e)
		}
	}
	var originalExpiry time.Time
	if e := f.Admin.Pool.QueryRow(`SELECT expires_at FROM execution_requests WHERE id=$1`, f.Command.ID()).Scan(&originalExpiry); e != nil {
		t.Fatal(e)
	}
	expire(f.Command.ID(), `clock_timestamp()`)
	time.Sleep(20 * time.Millisecond)
	if review, _, _, e := f.Verifier.NextRejectedStop(ctx, f.Policy.Repository); e != nil || review != "" {
		t.Fatal("the original's expiry stopped a second repair whose parent is live", review, e)
	}
	if _, e := f.Admin.Pool.Exec(`UPDATE execution_requests SET expires_at=$2 WHERE id=$1`, f.Command.ID(), originalExpiry); e != nil {
		t.Fatal(e)
	}
	expire(firstChild, `clock_timestamp()`)
	time.Sleep(20 * time.Millisecond)
	if review, reason, unstarted, e := f.Verifier.NextRejectedStop(ctx, f.Policy.Repository); e != nil || review == "" || reason != "expired" || unstarted != "" {
		t.Fatal("the first child's expiry did not stop the second repair", review, reason, unstarted, e)
	}
}
