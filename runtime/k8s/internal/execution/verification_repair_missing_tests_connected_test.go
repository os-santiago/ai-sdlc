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
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repairflow"
)

// A missing-tests refusal ("no-test-change" or "no-failing-test") derives
// exactly one child through the same signed inboxes, lineage, reserve and
// budget as "candidate-failed". The child's feedback row holds only the
// reason and the empty summary, and its prompt only the fixed, trusted text
// that reason selects. A duplicate delivery derives nothing more, and a
// refusal of the repaired candidate (here "no-test-change" again) is
// terminal.
func TestConnectedVerificationRepairMissingTestsDerivesOneChildWithFixedFeedback(t *testing.T) {
	for _, reason := range repair.MissingTestsRefusals {
		t.Run(reason, func(t *testing.T) {
			f, refused := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{Reason: reason})
			ctx := context.Background()
			var recorded, decision string
			if e := f.Admin.Pool.QueryRow(`SELECT f.reason,s.decision FROM verification_failures f JOIN verification_stops s USING(verification_id) WHERE f.verification_id=$1`, refused).Scan(&recorded, &decision); e != nil ||
				recorded != reason || decision != reason {
				t.Fatal("refusal record", recorded, decision, e)
			}
			var parentBudget string
			if e := f.Admin.Pool.QueryRow(`SELECT row_to_json(b)::text FROM model_budgets b WHERE work_item_uuid=$1`, f.Command.WorkItemID).Scan(&parentBudget); e != nil {
				t.Fatal(e)
			}
			if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
				t.Fatal("handoff", sent, e)
			}
			if verificationOutcome(t, f, refused) != "forwarded" {
				t.Fatal("not forwarded")
			}
			if duplicate, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil || duplicate {
				t.Fatal("derive", duplicate, e)
			}
			if duplicate, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil || !duplicate {
				t.Fatal("duplicate derive", duplicate, e)
			}
			var child, parent, stored string
			var summary []byte
			var calls int
			if e := f.Admin.Pool.QueryRow(`SELECT r.child_request_id,r.parent_verification_id,f.reason,f.summary,b.max_calls FROM execution_repairs r JOIN verification_repair_feedback f USING(child_request_id)
 JOIN repair_model_budgets b ON b.allocation_id=r.child_allocation_id WHERE r.parent_review_id IS NULL`).Scan(&child, &parent, &stored, &summary, &calls); e != nil {
				t.Fatal("lineage", e)
			}
			empty, _ := json.Marshal(failuresummary.Empty())
			if parent != refused || stored != reason || string(summary) != string(empty) || calls != 3 {
				t.Fatal("lineage, feedback or remaining allowance", parent, stored, string(summary), calls)
			}
			if _, e := relayRepair(t, f, "execute-work", nil); e != nil {
				t.Fatal("child inbox", e)
			}
			p, l := f.Prepare(t, child)
			a, e := executor.ParseAssignment(p.Assignment(), authority.Digest(p.Assignment()), time.Now())
			if e != nil || a.Repair == nil || !a.Repair.Reference.Verification() || a.Repair.Reference.VerificationID != refused || a.Repair.Refusal != reason ||
				a.Repair.VerificationFailure != nil || a.Repair.RemainingCalls != 3 {
				t.Fatal("repair assignment", e)
			}
			prompt := executor.BuildPrompt(a, "reviewed-policy")
			section, _ := executor.MissingTestsSection(reason)
			if !strings.HasSuffix(prompt, section) || strings.Contains(prompt, executor.VerificationFailureTag) || strings.Contains(prompt, "untrusted-repair-feedback") {
				t.Fatal("prompt", prompt)
			}
			var after string
			if e = f.Admin.Pool.QueryRow(`SELECT row_to_json(b)::text FROM model_budgets b WHERE work_item_uuid=$1`, f.Command.WorkItemID).Scan(&after); e != nil || after != parentBudget {
				t.Fatal("parent budget changed", e)
			}
			captureRepairChild(t, f, child, p, l)
			var second string
			if e = f.Admin.Pool.QueryRow(`SELECT id FROM verification_requests WHERE candidate_id=$1`, child).Scan(&second); e != nil {
				t.Fatal(e)
			}
			execution.RefuseMissingTestsForTest(t, f, second, "no-test-change")
			if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || sent {
				t.Fatal("second handoff", sent, e)
			}
			if verificationOutcome(t, f, second) != "terminal-rejection" {
				t.Fatal("second refusal not terminal")
			}
			if _, e = relayRepair(t, f, "stop-rejected-work", nil); e != nil {
				t.Fatal("closure", e)
			}
			if status, children := workStatus(t, f); status != "failed" || children != 1 {
				t.Fatal("second refusal retried", status, children)
			}
		})
	}
}

// A candidate-failed repair's refusal of the repaired candidate for missing
// tests is terminal too: one repair per work item, of any trigger.
func TestConnectedVerificationRepairMissingTestsAfterARepairIsTerminal(t *testing.T) {
	f, _ := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{})
	ctx := context.Background()
	if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("handoff", sent, e)
	}
	if _, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil {
		t.Fatal("derive", e)
	}
	var child string
	if e := f.Admin.Pool.QueryRow(`SELECT child_request_id FROM execution_repairs`).Scan(&child); e != nil {
		t.Fatal(e)
	}
	if _, e := relayRepair(t, f, "execute-work", nil); e != nil {
		t.Fatal(e)
	}
	p, l := f.Prepare(t, child)
	a, e := executor.ParseAssignment(p.Assignment(), authority.Digest(p.Assignment()), time.Now())
	if e != nil || a.Repair == nil || a.Repair.Refusal != "" || a.Repair.VerificationFailure == nil {
		t.Fatal("candidate-failed assignment changed", e)
	}
	captureRepairChild(t, f, child, p, l)
	var second string
	if e = f.Admin.Pool.QueryRow(`SELECT id FROM verification_requests WHERE candidate_id=$1`, child).Scan(&second); e != nil {
		t.Fatal(e)
	}
	execution.RefuseMissingTestsForTest(t, f, second, "no-failing-test")
	if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || sent {
		t.Fatal("second handoff", sent, e)
	}
	if verificationOutcome(t, f, second) != "terminal-rejection" {
		t.Fatal("second refusal not terminal")
	}
	if _, e = relayRepair(t, f, "stop-rejected-work", nil); e != nil {
		t.Fatal("closure", e)
	}
	if status, children := workStatus(t, f); status != "failed" || children != 1 {
		t.Fatal("second refusal retried", status, children)
	}
}

// Without the verification repair opt-in, or without a per-test report, a
// missing-tests refusal stays terminal: one explicit outcome, no child, and
// the record never exposed.
func TestConnectedVerificationRepairMissingTestsIneligible(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		options execution.VerificationRepairOptionsForTest
		outcome string
	}{
		"profile not opted in": {execution.VerificationRepairOptionsForTest{Reason: "no-test-change", Disabled: true}, "not-authorized"},
		"no test report":       {execution.VerificationRepairOptionsForTest{Reason: "no-failing-test", NoTestReport: true}, "no-test-report"},
	} {
		t.Run(name, func(t *testing.T) {
			f, refused := execution.NewVerificationRepairFixtureForTest(t, c.options)
			if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || sent {
				t.Fatal("terminal handoff", sent, e)
			}
			if got := verificationOutcome(t, f, refused); got != c.outcome {
				t.Fatal("outcome", got)
			}
			var n int
			if e := f.Orchestrator.Pool.QueryRow(`SELECT count(*) FROM verification_failures`).Scan(&n); e != nil || n != 0 {
				t.Fatal("a terminal refusal exposed its record", n, e)
			}
			if _, e := relayRepair(t, f, "stop-rejected-work", nil); e != nil {
				t.Fatal("closure", e)
			}
			if status, children := workStatus(t, f); status != "failed" || children != 0 {
				t.Fatal("ineligible refusal", status, children)
			}
		})
	}
}

// The database binds a child's feedback reason to its failure record's, and
// keeps a missing-tests feedback summary exactly empty; the failure record
// admits no other refusal reason.
func TestConnectedVerificationRepairMissingTestsConstraints(t *testing.T) {
	f, refused := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{Reason: "no-test-change"})
	ctx := context.Background()
	if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("handoff", sent, e)
	}
	if _, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil {
		t.Fatal("derive", e)
	}
	leaked := []byte(`{"failingTests":["tests.T.injected"],"compilerErrors":[],"missingDependencies":false,"truncated":false}`)
	for name, q := range map[string]struct {
		query string
		args  []any
	}{
		"non-empty summary":   {`UPDATE verification_repair_feedback SET summary=$1::bytea,summary_digest=$2`, []any{leaked, authority.Digest(leaked)}},
		"another reason":      {`UPDATE verification_repair_feedback SET reason='no-failing-test'`, nil},
		"candidate-failed":    {`UPDATE verification_repair_feedback SET reason='candidate-failed'`, nil},
		"other record reason": {`UPDATE verification_failures SET reason='regression' WHERE verification_id=$1`, []any{refused}},
		// Another allowed reason on the record a feedback row references:
		// the feedback's foreign key blocks it from the parent side.
		"allowed record reason": {`UPDATE verification_failures SET reason='no-failing-test' WHERE verification_id=$1`, []any{refused}},
	} {
		_, e := f.Admin.Pool.ExecContext(ctx, q.query, q.args...)
		if e == nil {
			t.Fatal("constraint admitted", name)
		}
		if name == "allowed record reason" && !strings.Contains(e.Error(), "verification_repair_feedback_reason_binding") {
			t.Fatal("record reason change not blocked by the feedback's foreign key", e)
		}
	}
}
