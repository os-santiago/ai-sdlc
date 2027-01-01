package execution_test

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repairflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

func verificationOutcome(t *testing.T, f execution.RepairFixtureForTest, id string) string {
	t.Helper()
	var outcome string
	if e := f.Admin.Pool.QueryRow(`SELECT outcome FROM verification_repair_handoffs WHERE verification_id=$1`, id).Scan(&outcome); e != nil {
		t.Fatal("decision", e)
	}
	return outcome
}

func workStatus(t *testing.T, f execution.RepairFixtureForTest) (string, int) {
	t.Helper()
	var status string
	var children int
	if e := f.Admin.Pool.QueryRow(`SELECT status,(SELECT count(*) FROM execution_repairs) FROM work_items WHERE uuid=$1`, f.Command.WorkItemID).Scan(&status, &children); e != nil {
		t.Fatal(e)
	}
	return status, children
}

// A "candidate-failed" refusal derives exactly one child through the signed
// verifier and orchestrator inboxes; the child reads only the orchestrator's
// re-parsed, re-filtered summary inside the fenced prompt block; the repaired
// candidate goes through full verification and independent review again;
// and a later rejection (here an independent request for changes) cannot
// derive a second repair of either kind, failing the work closed.
func TestConnectedVerificationRepairDerivesOneChildThenEndsTheRoute(t *testing.T) {
	f, refused := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{})
	ctx := context.Background()
	var parentBudget string
	if e := f.Admin.Pool.QueryRow(`SELECT row_to_json(b)::text FROM model_budgets b WHERE work_item_uuid=$1`, f.Command.WorkItemID).Scan(&parentBudget); e != nil {
		t.Fatal(e)
	}
	// No role reads a failure record before the verifier forwards it, the
	// verifier never reads one, and the worker never does.
	var n int
	if e := f.Orchestrator.Pool.QueryRow(`SELECT count(*) FROM verification_failures`).Scan(&n); e != nil || n != 0 {
		t.Fatal("orchestrator read an unforwarded record", n, e)
	}
	for name, db := range map[string]*store.DB{"verifier": f.Verifier, "worker": f.Worker} {
		if e := db.Pool.QueryRow(`SELECT count(*) FROM verification_failures`).Scan(&n); e == nil {
			t.Fatal(name, "read failure records")
		}
	}
	if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("handoff", sent, e)
	}
	if verificationOutcome(t, f, refused) != "forwarded" {
		t.Fatal("not forwarded")
	}
	if e := f.Orchestrator.Pool.QueryRow(`SELECT count(*) FROM verification_failures`).Scan(&n); e != nil || n != 1 {
		t.Fatal("orchestrator cannot read the forwarded record", n, e)
	}
	if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || sent {
		t.Fatal("repeated handoff", sent, e)
	}
	if duplicate, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil || duplicate {
		t.Fatal("derive", duplicate, e)
	}
	if duplicate, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil || !duplicate {
		t.Fatal("duplicate derive", duplicate, e)
	}
	var child, parent string
	var summary []byte
	var calls int
	if e := f.Admin.Pool.QueryRow(`SELECT r.child_request_id,r.parent_verification_id,f.summary,b.max_calls FROM execution_repairs r JOIN verification_repair_feedback f USING(child_request_id)
 JOIN repair_model_budgets b ON b.allocation_id=r.child_allocation_id WHERE r.parent_review_id IS NULL`).Scan(&child, &parent, &summary, &calls); e != nil {
		t.Fatal("lineage", e)
	}
	if parent != refused || calls != 3 {
		t.Fatal("lineage or remaining allowance", parent, calls)
	}
	// The shared budget (maxRepairs 1) records today's lineage: attempt 2,
	// budget 1, no chain (issue #1876).
	var attempt, budget int
	var chained *string
	if e := f.Admin.Pool.QueryRow(`SELECT attempt,repair_budget,parent_repair_child FROM execution_repairs WHERE child_request_id=$1`, child).Scan(&attempt, &budget, &chained); e != nil ||
		attempt != 2 || budget != 1 || chained != nil {
		t.Fatal("shared lineage", attempt, budget, chained, e)
	}
	// The secret-bearing location was dropped (never rewritten) before the
	// child could read it.
	if strings.Contains(string(summary), execution.VerificationRepairSecretForTest) || !strings.Contains(string(summary), `"truncated":true`) {
		t.Fatal("unfiltered summary", string(summary))
	}
	if _, e := relayRepair(t, f, "execute-work", nil); e != nil {
		t.Fatal("child inbox", e)
	}
	p, l := f.Prepare(t, child)
	a, e := executor.ParseAssignment(p.Assignment(), authority.Digest(p.Assignment()), time.Now())
	if e != nil || a.Repair == nil || !a.Repair.Reference.Verification() || a.Repair.Reference.VerificationID != refused || a.Repair.VerificationFailure == nil ||
		len(a.Repair.VerificationFailure.FailingTests) != 1 || len(a.Repair.VerificationFailure.CompilerErrors) != 0 || a.Repair.RemainingCalls != 3 {
		t.Fatal("repair assignment", e)
	}
	prompt := executor.BuildPrompt(a, "reviewed-policy")
	if !strings.Contains(prompt, "<untrusted-verification-failure>\nfailing-test \"tests.test_words.test_count_words_longer\"\nmissing-dependencies false\ntruncated true\n</untrusted-verification-failure>") {
		t.Fatal("prompt block", prompt)
	}
	var after string
	if e = f.Admin.Pool.QueryRow(`SELECT row_to_json(b)::text FROM model_budgets b WHERE work_item_uuid=$1`, f.Command.WorkItemID).Scan(&after); e != nil || after != parentBudget {
		t.Fatal("parent budget changed", e)
	}
	captureRepairChild(t, f, child, p, l)
	var verificationID string
	if e = f.Admin.Pool.QueryRow(`SELECT id FROM verification_requests WHERE candidate_id=$1`, child).Scan(&verificationID); e != nil {
		t.Fatal(e)
	}
	// The repaired candidate passes verification and gets a fresh
	// independent review; its rejection is terminal (one repair, shared).
	review := execution.RejectRepairReviewForTest(t, f, verificationID)
	if sent, e := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || sent {
		t.Fatal("review handoff of the repaired candidate", sent, e)
	}
	var outcome string
	if e = f.Admin.Pool.QueryRow(`SELECT outcome FROM review_repair_handoffs WHERE review_id=$1`, review.ID).Scan(&outcome); e != nil || outcome != "terminal-rejection" {
		t.Fatal("second repair allowed", outcome, e)
	}
	if _, e = relayRepair(t, f, "stop-rejected-work", nil); e != nil {
		t.Fatal("closure", e)
	}
	if status, children := workStatus(t, f); status != "failed" || children != 1 {
		t.Fatal("route did not end", status, children)
	}
}

// captureRepairChild runs the prepared child with synthetic Kubernetes UIDs,
// captures a changed cumulative candidate, cleans up and hands it to
// verification through the signed verifier inbox.
func captureRepairChild(t *testing.T, f execution.RepairFixtureForTest, child string, p execution.Prepared, l *execution.Lifecycle) {
	t.Helper()
	captureRepairChildAt(t, f, child, p, l, 2)
}

// repairFixturePath is the file a repair child at attempt adds: today's
// name for attempt 2, its own for the second repair (a cumulative bundle
// holds each path once).
func repairFixturePath(attempt int) string {
	if attempt == 2 {
		return "repair-fixture.txt"
	}
	return "repair-fixture-" + strconv.Itoa(attempt) + ".txt"
}

// captureRepairChildAt is captureRepairChild for a child at attempt (3 for
// the second repair of the per-kind budget, issue #1876).
func captureRepairChildAt(t *testing.T, f execution.RepairFixtureForTest, child string, p execution.Prepared, l *execution.Lifecycle, attempt int) {
	t.Helper()
	ctx := context.Background()
	bundle, e := workspacebundle.Decode(p.Source())
	if e != nil {
		t.Fatal(e)
	}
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
	if e != nil || scope.Attempt != attempt {
		t.Fatal("derived model activation", scope.Attempt, e)
	}
	if e = l.RunEffect(ctx, "start", func(context.Context, execution.EffectInput) (store.LifecycleResult, error) {
		return store.LifecycleResult{UID: pod}, nil
	}); e != nil {
		t.Fatal(e)
	}
	request := []byte(`{"model":"fixture","messages":[{"role":"user","content":"repair fixture"}]}`)
	reserved, e := f.Worker.ReserveModelCall(ctx, scope.AllocationID, pod, 1, request)
	if e != nil || reserved.Reason != "reserved" {
		t.Fatal("child reservation", e)
	}
	ref := reserved.Call.ModelCallRef
	if decision, e := f.Worker.ClaimModelCall(ctx, ref); e != nil || !decision.Invoke {
		t.Fatal("child dispatch", e)
	}
	response := []byte(`{"choices":[{"message":{"role":"assistant","content":"fixture repaired"}}]}`)
	if _, e = f.Worker.FinishModelCall(ctx, ref, 200, response); e != nil {
		t.Fatal(e)
	}
	if _, e = f.Worker.AcknowledgeModelResponse(ctx, ref, authority.Digest(response), 200, len(response)); e != nil {
		t.Fatal(e)
	}
	bundle.Files = append(bundle.Files, workspacebundle.File{Path: repairFixturePath(attempt), Mode: 0644, Data: []byte("repaired\n")})
	exported, e := workspacebundle.Encode(bundle)
	if e != nil {
		t.Fatal(e)
	}
	zero := int32(0)
	if e = l.RunEffect(ctx, "export", func(context.Context, execution.EffectInput) (store.LifecycleResult, error) {
		return store.LifecycleResult{UID: pod, Digest: authority.Digest(exported), Bytes: len(exported), ExitCode: &zero}, nil
	}); e != nil {
		t.Fatal(e)
	}
	if _, e = l.CaptureCandidate(ctx, exported); e != nil {
		t.Fatal("capture", e)
	}
	execution.CleanupRepairForTest(t, f, l, child)
	sent, e := execution.HandoffCandidate(ctx, f.Worker, func() (authority.Policy, authority.Identity, intake.Config, string, error) {
		return f.Policy, f.Identities["worker"], f.Config, authority.Digest(f.Profile), nil
	})
	if e != nil || !sent {
		t.Fatal("child verification handoff", sent, e)
	}
	if _, e = relayRepair(t, f, "verify-artifact", nil); e != nil {
		t.Fatal("verification inbox", e)
	}
}

// A v2 record's compiler messages reach the child only re-filtered by the
// orchestrator (a message with a manifest secret is dropped, its location
// kept) and only as the second quoted value of its line in the fenced block.
func TestConnectedVerificationRepairCarriesFilteredCompilerMessages(t *testing.T) {
	summary := failuresummary.Summary{FailingTests: []string{}, CompilerErrors: []failuresummary.Location{
		{Path: "src/words.py", Line: 3, Message: "expected " + execution.VerificationRepairSecretForTest},
		{Path: "src/words.py", Line: 7, Column: 2, Message: "NameError: name 'x' is not defined"},
	}}
	f, _ := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{Summary: &summary})
	ctx := context.Background()
	if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("handoff", sent, e)
	}
	if _, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil {
		t.Fatal("derive", e)
	}
	var child string
	var stored []byte
	if e := f.Admin.Pool.QueryRow(`SELECT r.child_request_id,f.summary FROM execution_repairs r JOIN verification_repair_feedback f USING(child_request_id)`).Scan(&child, &stored); e != nil {
		t.Fatal(e)
	}
	if want := `{"failingTests":[],"compilerErrors":[{"path":"src/words.py","line":3,"column":0},{"path":"src/words.py","line":7,"column":2,"message":"NameError: name 'x' is not defined"}],"missingDependencies":false,"truncated":true}`; string(stored) != want {
		t.Fatal("stored repair summary", string(stored))
	}
	if _, e := relayRepair(t, f, "execute-work", nil); e != nil {
		t.Fatal(e)
	}
	p, _ := f.Prepare(t, child)
	a, e := executor.ParseAssignment(p.Assignment(), authority.Digest(p.Assignment()), time.Now())
	if e != nil || a.Repair == nil || a.Repair.VerificationFailure == nil {
		t.Fatal("repair assignment", e)
	}
	prompt := executor.BuildPrompt(a, "reviewed-policy")
	if !strings.Contains(prompt, "<untrusted-verification-failure>\ncompiler-error \"src/words.py:3:0\"\ncompiler-error \"src/words.py:7:2\" \"NameError: name 'x' is not defined\"\nmissing-dependencies false\ntruncated true\n</untrusted-verification-failure>") ||
		strings.Contains(prompt, execution.VerificationRepairSecretForTest) {
		t.Fatal("prompt block", prompt)
	}
}

// A refusal of the repaired candidate itself is terminal: a second
// verification repair is never derived.
func TestConnectedVerificationRepairSecondRefusalIsTerminal(t *testing.T) {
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
	captureRepairChild(t, f, child, p, l)
	var second string
	if e := f.Admin.Pool.QueryRow(`SELECT id FROM verification_requests WHERE candidate_id=$1`, child).Scan(&second); e != nil {
		t.Fatal(e)
	}
	execution.RefuseRepairableForTest(t, f, second)
	if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || sent {
		t.Fatal("second handoff", sent, e)
	}
	if verificationOutcome(t, f, second) != "terminal-rejection" {
		t.Fatal("second refusal not terminal")
	}
	if _, e := relayRepair(t, f, "stop-rejected-work", nil); e != nil {
		t.Fatal("closure", e)
	}
	if status, children := workStatus(t, f); status != "failed" || children != 1 {
		t.Fatal("second refusal retried", status, children)
	}
}

// Each ineligible refusal records one explicit terminal outcome, never a
// child, and the orchestrator closes the work only through the signed stop.
func TestConnectedVerificationRepairIneligibleOutcomes(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		options execution.VerificationRepairOptionsForTest
		setup   func(*testing.T, execution.RepairFixtureForTest)
		outcome string
	}{
		"profile not opted in": {options: execution.VerificationRepairOptionsForTest{Disabled: true}, outcome: "not-authorized"},
		"no test report":       {options: execution.VerificationRepairOptionsForTest{NoTestReport: true}, outcome: "no-test-report"},
		"exhausted": {setup: func(t *testing.T, f execution.RepairFixtureForTest) {
			if _, e := f.Admin.Pool.Exec(`UPDATE model_budgets SET reserved_calls=max_calls WHERE work_item_uuid=$1`, f.Command.WorkItemID); e != nil {
				t.Fatal(e)
			}
		}, outcome: "exhausted"},
		"expired": {setup: func(t *testing.T, f execution.RepairFixtureForTest) {
			// The original request's expiry is the derivation deadline.
			if _, e := f.Admin.Pool.Exec(`UPDATE execution_requests SET expires_at=clock_timestamp()-interval '1 second' WHERE work_item_uuid=$1 AND attempt=1`, f.Command.WorkItemID); e != nil {
				t.Fatal(e)
			}
		}, outcome: "expired"},
	} {
		t.Run(name, func(t *testing.T) {
			f, refused := execution.NewVerificationRepairFixtureForTest(t, c.options)
			if c.setup != nil {
				c.setup(t, f)
			}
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

var _ = failuresummary.Valid

// A forwarded repair whose deadline passes before its child reaches the
// worker gets a signed "expired" stop naming the unstarted child, and the
// orchestrator closes the work without manufacturing an execution.
func TestConnectedVerificationRepairUnstartedChildExpires(t *testing.T) {
	f, refused := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{})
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
	// The child's own window ends (execution.RepairExpiry) before it reaches
	// the worker.
	for _, q := range []string{`UPDATE execution_repairs SET expires_at=created_at+interval '1 millisecond' WHERE work_item_uuid=$1`,
		`UPDATE repair_model_budgets b SET expires_at=r.expires_at FROM execution_repairs r WHERE r.work_item_uuid=b.work_item_uuid AND b.work_item_uuid=$1`} {
		if _, e := f.Admin.Pool.Exec(q, f.Command.WorkItemID); e != nil {
			t.Fatal(e)
		}
	}
	time.Sleep(10 * time.Millisecond)
	if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || sent {
		t.Fatal("expired stop", sent, e)
	}
	var stop []byte
	if e := f.Admin.Pool.QueryRow(`SELECT payload FROM verification_repair_stops WHERE verification_id=$1`, refused).Scan(&stop); e != nil ||
		!strings.Contains(string(stop), `"reason":"expired"`) || !strings.Contains(string(stop), `"unstartedChildID":"`+child+`"`) {
		t.Fatal("expired stop fact", string(stop), e)
	}
	if _, e := relayRepair(t, f, "stop-rejected-work", nil); e != nil {
		t.Fatal("closure", e)
	}
	var executions int
	if e := f.Admin.Pool.QueryRow(`SELECT count(*) FROM execution_requests WHERE id=$1`, child).Scan(&executions); e != nil || executions != 0 {
		t.Fatal("child manufactured", executions, e)
	}
	if status, _ := workStatus(t, f); status != "failed" {
		t.Fatal("expired repair not closed", status)
	}
}

// The worker filters the child's summary again with the bound manifest's
// secret literals (dropping, never rewriting), even if the stored summary
// carried a secret-bearing entry.
func TestConnectedVerificationRepairWorkerFiltersAgain(t *testing.T) {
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
	leaked := `{"failingTests":["tests.T.` + execution.VerificationRepairSecretForTest + `","tests.T.ok"],"compilerErrors":[],"missingDependencies":false,"truncated":false}`
	if _, e := f.Admin.Pool.Exec(`UPDATE verification_repair_feedback SET summary=$2::bytea,summary_digest=$3 WHERE child_request_id=$1`, child, []byte(leaked), authority.Digest([]byte(leaked))); e != nil {
		t.Fatal(e)
	}
	if _, e := relayRepair(t, f, "execute-work", nil); e != nil {
		t.Fatal(e)
	}
	p := f.PrepareOnly(t, child)
	a, e := executor.ParseAssignment(p.Assignment(), authority.Digest(p.Assignment()), time.Now())
	if e != nil || a.Repair == nil || a.Repair.VerificationFailure == nil || len(a.Repair.VerificationFailure.FailingTests) != 1 ||
		a.Repair.VerificationFailure.FailingTests[0] != "tests.T.ok" || !a.Repair.VerificationFailure.Truncated {
		t.Fatal("worker did not filter", e)
	}
	if strings.Contains(string(p.Assignment()), execution.VerificationRepairSecretForTest) {
		t.Fatal("secret reached the assignment")
	}
}

// The orchestrator requires the original signed generation's own profile:
// an installation whose profile changed after the refusal (even to another
// opted-in profile) derives nothing.
func TestConnectedVerificationRepairRequiresTheOriginalProfile(t *testing.T) {
	f, _ := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{})
	ctx := context.Background()
	if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("handoff", sent, e)
	}
	changed := f
	changed.Runtime.Profile.MaxSteps++
	changed.Profile, _ = json.Marshal(changed.Runtime.Profile)
	if _, e := relayRepair(t, f, "repair-candidate", repairLoad(changed, "orchestrator")); e == nil {
		t.Fatal("a changed profile derived a child")
	}
	if _, children := workStatus(t, f); children != 0 {
		t.Fatal("child reserved")
	}
}

// The child runs in its own window (execution.RepairExpiry): it ends after
// the original request's expiry and within MaxRepairWindow of derivation.
func TestConnectedVerificationRepairChildHasItsOwnWindow(t *testing.T) {
	f, _ := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{})
	ctx := context.Background()
	if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("handoff", sent, e)
	}
	if _, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil {
		t.Fatal("derive", e)
	}
	var later, bounded bool
	if e := f.Admin.Pool.QueryRow(`SELECT r.expires_at>o.expires_at,r.expires_at<=r.created_at+$2::interval FROM execution_repairs r JOIN execution_requests o ON o.id=r.parent_candidate_id WHERE r.work_item_uuid=$1`,
		f.Command.WorkItemID, execution.MaxRepairWindow.String()).Scan(&later, &bounded); e != nil || !later || !bounded {
		t.Fatal("child window", later, bounded, e)
	}
}

// The worker reads a child's filtered summary only while that child's
// execution request is live (queued or claimed and unexpired).
func TestConnectedVerificationRepairFeedbackIsReadOnlyForALiveChild(t *testing.T) {
	f, _ := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{})
	ctx := context.Background()
	if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("handoff", sent, e)
	}
	if _, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil {
		t.Fatal("derive", e)
	}
	visible := func() (n int) {
		if e := f.Worker.Pool.QueryRow(`SELECT count(*) FROM verification_repair_feedback`).Scan(&n); e != nil {
			t.Fatal(e)
		}
		return n
	}
	if visible() != 0 {
		t.Fatal("summary visible before the child request exists")
	}
	if _, e := relayRepair(t, f, "execute-work", nil); e != nil {
		t.Fatal(e)
	}
	if visible() != 1 {
		t.Fatal("summary hidden from the live child")
	}
	if _, e := f.Admin.Pool.Exec(`UPDATE execution_requests SET state='stopped',stop_reason='aborted' WHERE work_item_uuid=$1 AND attempt=2`, f.Command.WorkItemID); e != nil {
		t.Fatal(e)
	}
	if visible() != 0 {
		t.Fatal("summary visible after the child stopped")
	}
}

// The preparation read requires a running work item.
func TestConnectedVerificationRepairPreparationNeedsRunningWork(t *testing.T) {
	f, _ := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{})
	ctx := context.Background()
	if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("handoff", sent, e)
	}
	if _, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil {
		t.Fatal("derive", e)
	}
	if _, e := relayRepair(t, f, "execute-work", nil); e != nil {
		t.Fatal(e)
	}
	var child string
	var payload []byte
	if e := f.Admin.Pool.QueryRow(`SELECT child_request_id,child_payload FROM execution_repairs`).Scan(&child, &payload); e != nil {
		t.Fatal(e)
	}
	if _, _, e := f.Worker.ReadVerificationRepairPreparation(ctx, child, payload); e != nil {
		t.Fatal("live preparation", e)
	}
	if _, e := f.Admin.Pool.Exec(`UPDATE work_items SET status='failed' WHERE uuid=$1`, f.Command.WorkItemID); e != nil {
		t.Fatal(e)
	}
	if _, _, e := f.Worker.ReadVerificationRepairPreparation(ctx, child, payload); e == nil {
		t.Fatal("preparation of a closed work item")
	}
}

// With CI tools a repair needs three remaining calls: fewer is exhausted at
// the verifier, and the orchestrator refuses a derivation whose remaining
// calls fell below the floor after the handoff.
func TestConnectedVerificationRepairCallFloor(t *testing.T) {
	ctx := context.Background()
	t.Run("handoff", func(t *testing.T) {
		f, refused := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{Tools: true})
		if _, e := f.Admin.Pool.Exec(`UPDATE model_budgets SET reserved_calls=max_calls-2 WHERE work_item_uuid=$1`, f.Command.WorkItemID); e != nil {
			t.Fatal(e)
		}
		if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || sent {
			t.Fatal("handoff below the floor", sent, e)
		}
		if got := verificationOutcome(t, f, refused); got != "exhausted" {
			t.Fatal("outcome", got)
		}
	})
	t.Run("derivation", func(t *testing.T) {
		f, _ := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{Tools: true})
		if _, e := f.Admin.Pool.Exec(`UPDATE model_budgets SET reserved_calls=max_calls-3 WHERE work_item_uuid=$1`, f.Command.WorkItemID); e != nil {
			t.Fatal(e)
		}
		if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
			t.Fatal("handoff at the floor", sent, e)
		}
		if _, e := f.Admin.Pool.Exec(`UPDATE model_budgets SET reserved_calls=max_calls-2 WHERE work_item_uuid=$1`, f.Command.WorkItemID); e != nil {
			t.Fatal(e)
		}
		if _, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e == nil {
			t.Fatal("derived below the floor")
		}
		if _, children := workStatus(t, f); children != 0 {
			t.Fatal("child reserved")
		}
	})
	// A repository that declares no CI tools gets an assignment without
	// tools on a tool-enabled installation: one remaining call derives.
	t.Run("repository-without-tools", func(t *testing.T) {
		f, _ := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{Tools: true, NoRepositoryTools: true})
		if _, e := f.Admin.Pool.Exec(`UPDATE model_budgets SET reserved_calls=max_calls-1 WHERE work_item_uuid=$1`, f.Command.WorkItemID); e != nil {
			t.Fatal(e)
		}
		if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
			t.Fatal("handoff with one call and no repository tools", sent, e)
		}
		if _, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil {
			t.Fatal("derive", e)
		}
		if _, children := workStatus(t, f); children != 1 {
			t.Fatal("child not reserved")
		}
	})
}

// A refused child whose work already has a publication is left to the
// publication flow: its verification repair stop is a no-op, not a closure
// the outbox would retry.
func TestConnectedVerificationRepairStopLeavesPublishedWork(t *testing.T) {
	f, refused := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{Disabled: true})
	ctx := context.Background()
	if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || sent {
		t.Fatal("terminal handoff", sent, e)
	}
	if got := verificationOutcome(t, f, refused); got != "not-authorized" {
		t.Fatal("outcome", got)
	}
	review := "review-" + strings.Repeat("e", 64)
	for _, q := range []string{
		`INSERT INTO review_runs(id,verification_id,candidate_id,work_item_uuid,behavior_digest,profile_digest,configuration_digest,assignment_digest,expires_at,state,cleanup_state,claim_token,claim_until,proof)
 SELECT $2,v.id,v.candidate_id,$1,repeat('a',64),repeat('b',64),repeat('c',64),repeat('d',64),clock_timestamp()+interval '1 hour','passed','complete',gen_random_uuid(),clock_timestamp()+interval '1 minute','{}'::bytea FROM verification_requests v WHERE v.id=$3`,
	} {
		if _, e := f.Admin.Pool.Exec(q, f.Command.WorkItemID, review, refused); e != nil {
			t.Fatal(e)
		}
	}
	if _, e := f.Admin.Pool.Exec(`INSERT INTO publication_handoffs(review_id,command_id,payload_digest) VALUES($1,'publication-'||repeat('f',64),repeat('a',64))`, review); e != nil {
		t.Fatal(e)
	}
	if _, e := relayRepair(t, f, "stop-rejected-work", nil); e != nil {
		t.Fatal("stop of published work", e)
	}
	if status, _ := workStatus(t, f); status != "running" {
		t.Fatal("published work closed", status)
	}
}

// A verification repair derives its allowance the same way (#955).
func TestConnectedVerificationRepairReserveSurvivesAnExhaustedFirstAttempt(t *testing.T) {
	ctx := context.Background()
	f, _ := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{})
	exhaustFirstAttempt(t, f)
	if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("handoff", sent, e)
	}
	if _, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil {
		t.Fatal("derive", e)
	}
	requireReserveAllowance(t, f)
}

// Unobservable capacity is never exhaustion (#1015): when the allowance read
// cannot prove the parent's ledger (here an in-flight model call still
// "started" on the parent allocation), the handoff stops at the bounded
// "repair-allowance-unavailable" stage, consumes NO terminal outcome — the
// refusal is not forwarded, not stopped, not marked — and the next cycle
// forwards the same refusal once the ledger is observable again.
func TestConnectedVerificationRepairAllowanceReadFailureRetriesNextCycle(t *testing.T) {
	ctx := context.Background()
	f, refused := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{})
	var alloc string
	if e := f.Admin.Pool.QueryRow(`SELECT allocation_id FROM execution_candidates WHERE request_id=$1`, f.Command.ID()).Scan(&alloc); e != nil {
		t.Fatal(e)
	}
	if _, e := f.Admin.Pool.Exec(`INSERT INTO model_calls(allocation_id,sequence,request_sha256,input_bytes,response_limit,expires_at,state) VALUES($1,63,repeat('f',64),10,1024,clock_timestamp()+interval '5 minutes','started')`, alloc); e != nil {
		t.Fatal(e)
	}
	sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier"))
	if e == nil || sent || repairflow.FailureStage(e) != "repair-allowance-unavailable" {
		t.Fatal("unobservable allowance not staged as repair-allowance-unavailable", sent, e)
	}
	var n int
	if e := f.Admin.Pool.QueryRow(`SELECT count(*) FROM verification_repair_handoffs WHERE verification_id=$1`, refused).Scan(&n); e != nil || n != 0 {
		t.Fatal("failed allowance read consumed the terminal outcome", n, e)
	}
	if _, e := f.Admin.Pool.Exec(`DELETE FROM model_calls WHERE allocation_id=$1 AND sequence=63`, alloc); e != nil {
		t.Fatal(e)
	}
	if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("handoff after restored ledger", sent, e)
	}
	if verificationOutcome(t, f, refused) != "forwarded" {
		t.Fatal("refusal not forwarded on the retry")
	}
}
