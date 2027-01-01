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

// Issue #982: a publication scope refusal ("out-of-publication-scope" or
// "delta-too-large", decided by the verifier before any pod) derives exactly
// one child through the same ledger as a missing-tests refusal. The child's
// feedback row holds only the reason and the empty summary; its assignment
// carries the reviewed manifest's publication scope, and its prompt the fixed
// feedback the reason selects followed by that scope: nothing derived from
// the candidate. A refusal of the repaired candidate is terminal.
func TestConnectedVerificationRepairPublicationScopeDerivesOneChildWithFixedFeedback(t *testing.T) {
	for _, reason := range repair.PublicationScopeRefusals {
		t.Run(reason, func(t *testing.T) {
			f, refused := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{Reason: reason})
			ctx := context.Background()
			var recorded, decision string
			if e := f.Admin.Pool.QueryRow(`SELECT f.reason,s.decision FROM verification_failures f JOIN verification_stops s USING(verification_id) WHERE f.verification_id=$1`, refused).Scan(&recorded, &decision); e != nil ||
				recorded != reason || decision != reason {
				t.Fatal("refusal record", recorded, decision, e)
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
			var child, stored string
			var summary []byte
			if e := f.Admin.Pool.QueryRow(`SELECT r.child_request_id,f.reason,f.summary FROM execution_repairs r JOIN verification_repair_feedback f USING(child_request_id) WHERE r.parent_review_id IS NULL`).Scan(&child, &stored, &summary); e != nil {
				t.Fatal("lineage", e)
			}
			empty, _ := json.Marshal(failuresummary.Empty())
			if stored != reason || string(summary) != string(empty) {
				t.Fatal("feedback", stored, string(summary))
			}
			if _, e := relayRepair(t, f, "execute-work", nil); e != nil {
				t.Fatal("child inbox", e)
			}
			p, l := f.Prepare(t, child)
			a, e := executor.ParseAssignment(p.Assignment(), authority.Digest(p.Assignment()), time.Now())
			if e != nil || a.Repair == nil || a.Repair.Refusal != reason || a.Repair.VerificationFailure != nil || a.Publication == nil ||
				strings.Join(a.Publication.Allow, ",") != "**" || a.Publication.MaxChangedFiles != 8 {
				t.Fatal("repair assignment", e, a.Publication)
			}
			prompt := executor.BuildPrompt(a, "reviewed-policy")
			section, e := executor.RefusalSection(reason, a.Publication)
			if e != nil || !strings.HasSuffix(prompt, section) || !strings.Contains(section, executor.PublicationScopeFeedback[reason]) ||
				strings.Contains(prompt, executor.VerificationFailureTag) || strings.Contains(prompt, "untrusted-repair-feedback") {
				t.Fatal("prompt", prompt)
			}
			captureRepairChild(t, f, child, p, l)
			var second string
			if e = f.Admin.Pool.QueryRow(`SELECT id FROM verification_requests WHERE candidate_id=$1`, child).Scan(&second); e != nil {
				t.Fatal(e)
			}
			execution.RefuseMissingTestsForTest(t, f, second, reason)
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

// Without the verification repair opt-in a publication scope refusal stays
// terminal: no record is exposed and no child is derived.
func TestConnectedVerificationRepairPublicationScopeIneligible(t *testing.T) {
	f, refused := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{Reason: "out-of-publication-scope", Disabled: true})
	if sent, e := repairflow.VerificationHandoff(context.Background(), f.Verifier, repairLoad(f, "verifier")); e != nil || sent {
		t.Fatal("terminal handoff", sent, e)
	}
	if got := verificationOutcome(t, f, refused); got != "not-authorized" {
		t.Fatal("outcome", got)
	}
	if _, e := relayRepair(t, f, "stop-rejected-work", nil); e != nil {
		t.Fatal("closure", e)
	}
	if status, children := workStatus(t, f); status != "failed" || children != 0 {
		t.Fatal("ineligible refusal", status, children)
	}
}
