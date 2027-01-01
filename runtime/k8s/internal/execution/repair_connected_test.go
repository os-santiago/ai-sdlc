package execution_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/delivery"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repairflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verificationflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

func repairLoad(f execution.RepairFixtureForTest, role string) repairflow.Loader {
	return func(context.Context) (repairflow.Inputs, error) {
		return repairflow.Inputs{Policy: f.Policy, Identity: f.Identities[role], Intake: f.Config,
			Runtime: f.Runtime, Profile: f.Profile, ReviewProfile: f.Review.ProfileDigest, ReviewConfiguration: f.Review.ConfigurationDigest}, nil
	}
}

// Each envelope is relayed from the actual committed outbox receipt. No test
// calls the orchestrator effect with an invented receipt or bypasses its inbox.
func relayRepair(t *testing.T, f execution.RepairFixtureForTest, operation string, load repairflow.Loader) (bool, error) {
	t.Helper()
	var payload, raw []byte
	if e := f.Admin.Pool.QueryRow(`SELECT payload,receipt FROM authorized_outbox WHERE operation=$1 ORDER BY created_at DESC LIMIT 1`, operation).Scan(&payload, &raw); e != nil {
		t.Fatal(e)
	}
	var receipt authority.Receipt
	if json.Unmarshal(raw, &receipt) != nil {
		t.Fatal("receipt")
	}
	path := "/internal/" + operation
	transport, e := f.Identities["relay"].Carry(f.Policy, receipt, http.MethodPost, path, time.Now())
	if e != nil {
		t.Fatal(e)
	}
	envelope := delivery.Envelope{Receipt: receipt, Transport: transport, Payload: payload}
	target, db, effect := "orchestrator", f.Orchestrator, repairflow.Effect(load)
	if operation == "execute-work" {
		target, db, effect = "worker", f.Worker, execution.Effect(func() (authority.Policy, error) { return f.Policy, nil })
	}
	if operation == "verify-artifact" {
		target, db, effect = "verifier", f.Verifier, verificationflow.Effect(func() (authority.Policy, error) { return f.Policy, nil })
	}
	if operation == "stop-rejected-work" {
		effect = repairflow.StopEffect(func() (authority.Policy, error) { return f.Policy, nil })
	}
	_, duplicate, e := (delivery.Inbox{DB: db, Target: target}).Accept(context.Background(), f.Policy, envelope, operation, http.MethodPost, path, time.Now(), effect)
	return duplicate, e
}

func TestConnectedRepairDerivesOneChildAndPreparesRejectedTree(t *testing.T) {
	t.Run("changed", func(t *testing.T) { connectedRepairCapture(t, false) })
	t.Run("unchanged-rejected", func(t *testing.T) { connectedRepairCapture(t, true) })
}
func connectedRepairCapture(t *testing.T, unchanged bool) {
	f := execution.NewRepairFixtureForTest(t, true)
	ctx := context.Background()
	// As in a live run, the first attempt's pod claim, and with it the parent
	// budget and allocation it bounds, ended before review rejected the
	// candidate. The child must still be derived and run in its own window.
	for _, q := range []string{`UPDATE model_budgets SET expires_at=clock_timestamp() WHERE work_item_uuid=$1`,
		`UPDATE model_allocations SET expires_at=clock_timestamp() WHERE work_item_uuid=$1`,
		`UPDATE execution_requests SET claim_until=clock_timestamp() WHERE work_item_uuid=$1 AND claim_until IS NOT NULL`} {
		if _, e := f.Admin.Pool.Exec(q, f.Command.WorkItemID); e != nil {
			t.Fatal(e)
		}
	}
	var original string
	if e := f.Admin.Pool.QueryRow(`SELECT row_to_json(b)::text FROM model_budgets b WHERE work_item_uuid=$1`, f.Command.WorkItemID).Scan(&original); e != nil {
		t.Fatal(e)
	}
	if sent, e := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("handoff", sent, e)
	}
	if duplicate, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil || duplicate {
		t.Fatal("derive", duplicate, e)
	}
	if duplicate, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil || !duplicate {
		t.Fatal("duplicate derive", duplicate, e)
	}
	if sent, e := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || sent {
		t.Fatal("repeated handoff", sent, e)
	}
	var child string
	var calls int
	var input, output int64
	var expires, parentExpiry time.Time
	if e := f.Admin.Pool.QueryRow(`SELECT r.child_request_id,b.max_calls,b.max_input_bytes,b.max_output_bytes,r.expires_at,p.expires_at FROM execution_repairs r JOIN repair_model_budgets b USING(work_item_uuid) JOIN model_budgets p USING(work_item_uuid)`).Scan(&child, &calls, &input, &output, &expires, &parentExpiry); e != nil {
		t.Fatal(e)
	}
	window := execution.CommandLifetime(f.Runtime.Profile.MaxSeconds, 0)
	if calls != 3 || input != f.Runtime.Model.Limits.InputBytes-2 || output != f.Runtime.Model.Limits.OutputBytes-32 || !expires.After(parentExpiry) ||
		time.Until(expires) < window-time.Minute || time.Until(expires) > window {
		t.Fatal("remaining allowance or own window changed", calls, input, output, expires, parentExpiry, window)
	}
	if _, e := relayRepair(t, f, "execute-work", nil); e != nil {
		t.Fatal("child inbox", e)
	}
	p, l := f.Prepare(t, child)
	a, e := executor.ParseAssignment(p.Assignment(), authority.Digest(p.Assignment()), time.Now())
	if e != nil || a.Repair == nil || a.Repair.RemainingCalls != 3 || a.Repair.Reference.ParentCandidateID != f.Command.ID() {
		t.Fatal("repair assignment", e)
	}
	bundle, e := workspacebundle.Decode(p.Source())
	if e != nil {
		t.Fatal(e)
	}
	found := false
	for _, file := range bundle.Files {
		if file.Path == "candidate-fixture.txt" && string(file.Data) == "unvalidated\n" {
			found = true
		}
	}
	if !found {
		t.Fatal("rejected candidate was not imported")
	}
	pod := store.NewID()
	for _, kind := range []string{"config", "pod", "source"} {
		if e := l.RunEffect(ctx, kind, func(_ context.Context, in execution.EffectInput) (store.LifecycleResult, error) {
			r := store.LifecycleResult{UID: pod}
			if kind == "config" {
				r.UID = store.NewID()
			}
			if kind == "source" {
				r.Digest = authority.Digest(in.Source)
				r.Bytes = len(in.Source)
			}
			return r, nil
		}); e != nil {
			t.Fatal(kind, e)
		}
	}
	scope, e := l.ActivateModel(ctx, func(context.Context) (execution.ModelPolicy, error) { return f.Runtime.Model, nil })
	if e != nil || scope.Attempt != 2 || scope.ExpiresAt.After(expires) {
		t.Fatal("derived model activation", e)
	}
	if e = l.RunEffect(ctx, "start", func(context.Context, execution.EffectInput) (store.LifecycleResult, error) {
		return store.LifecycleResult{UID: pod}, nil
	}); e != nil {
		t.Fatal(e)
	}
	// The mailbox's scope is the child's own window too.
	if bound, e := f.Admin.ReadModelScope(ctx, scope.AllocationID); e != nil || !bound.ExpiresAt.Equal(scope.ExpiresAt) || !bound.ExpiresAt.After(parentExpiry) {
		t.Fatal("child model scope", bound.ExpiresAt, scope.ExpiresAt, parentExpiry, e)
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
	if !unchanged {
		bundle.Files = append(bundle.Files, workspacebundle.File{Path: "repair-fixture.txt", Mode: 0644, Data: []byte("repaired\n")})
	}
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
	captured, e := l.CaptureCandidate(ctx, exported)
	if unchanged {
		if e == nil {
			t.Fatal("unchanged candidate entered another independent review")
		}
		// The repair edited nothing net: it stops as repair-no-change, named
		// in the request's stop reason (#984).
		if reason := execution.CaptureRefusalReason(e); reason != candidate.RefusalRepairUnchangedTree {
			t.Fatal("unchanged repair refusal", reason)
		}
		var stop string
		if e := f.Admin.Pool.QueryRow(`SELECT stop_reason FROM execution_requests WHERE attempt=2`).Scan(&stop); e != nil || stop != "capture-repair-unchanged-tree" {
			t.Fatal("unchanged repair stop", stop, e)
		}
		var n int
		if e := f.Admin.Pool.QueryRow(`SELECT count(*) FROM execution_candidates`).Scan(&n); e != nil || n != 1 {
			t.Fatal("unchanged repair persisted", n, e)
		}
		return
	}

	if e != nil || captured.Changes != 2 || captured.ModelCalls != 1 || captured.SourceTreeSHA256 != a.Repair.Reference.OriginalTreeSHA256 {
		t.Fatal("cumulative capture", captured, e)
	}
	var deltaRaw []byte
	if e = f.Admin.Pool.QueryRow(`SELECT delta FROM execution_candidates WHERE request_id=$1`, child).Scan(&deltaRaw); e != nil {
		t.Fatal(e)
	}
	delta, e := candidate.Decode(deltaRaw)
	if e != nil {
		t.Fatal(e)
	}
	base, e := workspacebundle.Decode(f.OriginalSource)
	if e != nil {
		t.Fatal(e)
	}
	rebuilt, e := candidate.Apply(base, delta)
	if e != nil {
		t.Fatal(e)
	}
	rebuiltTree, _ := rebuilt.TreeDigest()
	expectedTree, _ := bundle.TreeDigest()
	if rebuiltTree != expectedTree {
		t.Fatal("repair delta lost the original candidate changes")
	}
	var after string
	if e = f.Admin.Pool.QueryRow(`SELECT row_to_json(b)::text FROM model_budgets b WHERE work_item_uuid=$1`, f.Command.WorkItemID).Scan(&after); e != nil || original != after {
		t.Fatal("parent budget changed", e)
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
	var verificationID string
	if e = f.Admin.Pool.QueryRow(`SELECT id FROM verification_requests WHERE candidate_id=$1`, child).Scan(&verificationID); e != nil {
		t.Fatal(e)
	}
	review := execution.RejectRepairReviewForTest(t, f, verificationID)
	if sent, e = repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || sent {
		t.Fatal("second rejection handoff", sent, e)
	}
	var outcome string
	if e = f.Admin.Pool.QueryRow(`SELECT outcome FROM review_repair_handoffs WHERE review_id=$1`, review.ID).Scan(&outcome); e != nil || outcome != "terminal-rejection" {
		t.Fatal("second rejection not terminal", outcome, e)
	}
	if _, e = relayRepair(t, f, "stop-rejected-work", nil); e != nil {
		t.Fatal("second rejection closure", e)
	}
	var work string
	var children int
	if e = f.Admin.Pool.QueryRow(`SELECT status,(SELECT count(*) FROM execution_repairs) FROM work_items WHERE uuid=$1`, f.Command.WorkItemID).Scan(&work, &children); e != nil || work != "failed" || children != 1 {
		t.Fatal("second rejection retried", work, children, e)
	}
}

func TestConnectedRepairObservationFailureDoesNotConsumeHandoff(t *testing.T) {
	f := execution.NewRepairFixtureForTest(t, true)
	ctx := context.Background()
	if _, e := f.Admin.Pool.Exec(`REVOKE SELECT ON model_calls FROM aisdlc_verifier`); e != nil {
		t.Fatal(e)
	}
	if sent, e := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); sent || !errors.Is(e, store.ErrObservationUnavailable) {
		t.Fatal("observation failure became terminal", sent, e)
	}
	var count int
	if e := f.Admin.Pool.QueryRow(`SELECT count(*) FROM review_repair_handoffs`).Scan(&count); e != nil || count != 0 {
		t.Fatal("failed read consumed handoff", count, e)
	}
	if _, e := f.Admin.Pool.Exec(`GRANT SELECT ON model_calls TO aisdlc_verifier`); e != nil {
		t.Fatal(e)
	}
	// The final transactional proof must work with exactly one connection.
	f.Verifier.Pool.SetMaxOpenConns(1)
	if sent, e := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("recovered single-connection handoff", sent, e)
	}
}

func TestConnectedRepairDerivationLostCommitAcknowledgement(t *testing.T) {
	f := execution.NewRepairFixtureForTest(t, true)
	if sent, e := repairflow.Handoff(context.Background(), f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal(sent, e)
	}
	fault, dropped := execution.RepairCommitFaultForTest(t, "orchestrator")
	faultFixture := f
	faultFixture.Orchestrator = fault
	if _, e := relayRepair(t, faultFixture, "repair-candidate", repairLoad(f, "orchestrator")); e == nil {
		t.Fatal("lost COMMIT reply reported success")
	}
	select {
	case <-dropped:
	default:
		t.Fatal("server COMMIT acknowledgement not dropped")
	}
	if duplicate, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil || !duplicate {
		t.Fatal("durable child could not be observed by replay", duplicate, e)
	}
	var children, allowances, commands int
	if e := f.Admin.Pool.QueryRow(`SELECT (SELECT count(*) FROM execution_repairs),(SELECT count(*) FROM repair_model_budgets),(SELECT count(*) FROM authorized_outbox WHERE operation='execute-work')`).Scan(&children, &allowances, &commands); e != nil || children != 1 || allowances != 1 || commands != 1 {
		t.Fatal("duplicate child after lost acknowledgement", children, allowances, commands, e)
	}
}

// With CI tools a repair needs an edit, one tool run and the final answer:
// two remaining calls are exhaustion, never a child that cannot finish; three
// derive one. A repository that declares no CI tools on a tool-enabled
// installation gets an assignment without tools, so one call is enough.
func TestConnectedToolRepairNeedsRoomForOneToolRun(t *testing.T) {
	for _, c := range []struct {
		name      string
		tools     bool
		remaining int
		outcome   string
	}{{"exhausted", true, 2, "exhausted"}, {"forwarded", true, 3, "forwarded"}, {"repository-without-tools", false, 1, "forwarded"}} {
		t.Run(c.name, func(t *testing.T) {
			f := execution.NewToolRepairFixtureForTest(t, c.tools)
			// The allowance is the work item budget's remaining calls (#955).
			if _, e := f.Admin.Pool.Exec(`UPDATE model_budgets SET reserved_calls=max_calls-$2 WHERE work_item_uuid=$1`, f.Command.WorkItemID, c.remaining); e != nil {
				t.Fatal(e)
			}
			if _, e := repairflow.Handoff(context.Background(), f.Verifier, repairLoad(f, "verifier")); e != nil {
				t.Fatal(e)
			}
			var outcome string
			if e := f.Admin.Pool.QueryRow(`SELECT outcome FROM review_repair_handoffs WHERE work_item_uuid=$1`, f.Command.WorkItemID).Scan(&outcome); e != nil || outcome != c.outcome {
				t.Fatal("handoff outcome", outcome, e)
			}
			if c.tools {
				return
			}
			// The orchestrator applies the same floor when it derives (the
			// verification repair's call floor test covers it with tools).
			if _, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil {
				t.Fatal("derive", e)
			}
			var calls int
			if e := f.Admin.Pool.QueryRow(`SELECT max_calls FROM repair_model_budgets WHERE work_item_uuid=$1`, f.Command.WorkItemID).Scan(&calls); e != nil || calls != c.remaining {
				t.Fatal("child allowance", calls, e)
			}
		})
	}
}

// A manifest the policy does not bind (a reload in progress) decides
// nothing: the handoff records no outcome (unavailable evidence) and the
// derivation writes no child (its inbox delivery is retried), and both
// proceed once the bound manifest is back.
func TestConnectedRepairManifestReloadRetriesInsteadOfDeciding(t *testing.T) {
	f := execution.NewRepairFixtureForTest(t, true)
	ctx := context.Background()
	other := project.Manifest{Version: project.ManifestVersion, Repository: "example/other", BaseBranch: "main",
		Publication: project.Publication{Allow: []string{"**"}, MaxChangedFiles: 8, MaxChangedBytes: 65536, MaxFileBytes: 32768}}
	t.Cleanup(func() { project.SetInstalled(nil) })
	count := func(query string) (n int) {
		if e := f.Admin.Pool.QueryRow(query).Scan(&n); e != nil {
			t.Fatal(e)
		}
		return n
	}
	project.SetInstalled(&other)
	if sent, e := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e == nil || sent {
		t.Fatal("handoff decided under an unbound manifest", sent, e)
	}
	if n := count(`SELECT count(*) FROM review_repair_handoffs`); n != 0 {
		t.Fatal("outcome recorded under an unbound manifest", n)
	}
	project.SetInstalled(nil)
	if sent, e := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("handoff after the reload", sent, e)
	}
	project.SetInstalled(&other)
	if _, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e == nil {
		t.Fatal("derived under an unbound manifest")
	}
	if n := count(`SELECT count(*) FROM execution_repairs`); n != 0 {
		t.Fatal("child written under an unbound manifest", n)
	}
	project.SetInstalled(nil)
	if _, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil {
		t.Fatal("derive after the reload", e)
	}
	if n := count(`SELECT count(*) FROM execution_repairs`); n != 1 {
		t.Fatal("child after the reload", n)
	}
}

// A derived child that has not reached the worker stays deliverable for its
// own window after the parent's budget and request expire; only once that
// window ends without an execution request is the forwarded repair expired.
func TestConnectedRepairUndeliveredChildExpiresWithItsOwnWindow(t *testing.T) {
	f := execution.NewRepairFixtureForTest(t, true)
	ctx := context.Background()
	if sent, e := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("handoff", sent, e)
	}
	if _, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil {
		t.Fatal("derive", e)
	}
	if _, e := f.Admin.Pool.Exec(`UPDATE model_budgets SET expires_at=clock_timestamp() WHERE work_item_uuid=$1`, f.Command.WorkItemID); e != nil {
		t.Fatal(e)
	}
	if _, e := f.Admin.Pool.Exec(`UPDATE execution_requests SET expires_at=clock_timestamp() WHERE id=$1`, f.Command.ID()); e != nil {
		t.Fatal(e)
	}
	time.Sleep(20 * time.Millisecond)
	if review, _, _, e := f.Verifier.NextRejectedStop(ctx, f.Policy.Repository); e != nil || review != "" {
		t.Fatal("a deliverable child was declared expired", review, e)
	}
	var child string
	for _, q := range []string{`UPDATE execution_repairs SET expires_at=clock_timestamp() WHERE work_item_uuid=$1`,
		`UPDATE repair_model_budgets SET expires_at=clock_timestamp() WHERE work_item_uuid=$1`} {
		if _, e := f.Admin.Pool.Exec(q, f.Command.WorkItemID); e != nil {
			t.Fatal(e)
		}
	}
	if e := f.Admin.Pool.QueryRow(`SELECT child_request_id FROM execution_repairs WHERE work_item_uuid=$1`, f.Command.WorkItemID).Scan(&child); e != nil {
		t.Fatal(e)
	}
	time.Sleep(20 * time.Millisecond)
	if review, reason, unstarted, e := f.Verifier.NextRejectedStop(ctx, f.Policy.Repository); e != nil || review == "" || reason != "expired" || unstarted != child {
		t.Fatal("an undeliverable child was not expired", review, reason, unstarted, e)
	}
}

// A child derived before its original expired is prepared after the original
// expired: the worker verifies the original as it was issued, and the child
// runs in its own window.
func TestConnectedRepairChildPreparesAfterOriginalExpiry(t *testing.T) {
	f := execution.NewRepairFixtureForTest(t, true, 15*time.Second)
	ctx := context.Background()
	if sent, e := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("handoff", sent, e)
	}
	if _, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil {
		t.Fatal("derive", e)
	}
	if _, e := relayRepair(t, f, "execute-work", nil); e != nil {
		t.Fatal("child inbox", e)
	}
	var child string
	if e := f.Admin.Pool.QueryRow(`SELECT child_request_id FROM execution_repairs`).Scan(&child); e != nil {
		t.Fatal(e)
	}
	if wait := time.Until(time.UnixMilli(f.Command.ExpiresAt)) + 20*time.Millisecond; wait > 0 {
		time.Sleep(wait)
	}
	p := f.PrepareOnly(t, child)
	a, e := executor.ParseAssignment(p.Assignment(), authority.Digest(p.Assignment()), time.Now())
	if e != nil || a.Repair == nil || !time.UnixMilli(a.ExpiresAt).After(time.UnixMilli(f.Command.ExpiresAt)) {
		t.Fatal("child prepared after its original expired", e)
	}
}

// The worker refuses a child allowance beyond the one-hour bound of every
// signed execution, whatever the orchestrator recorded.
func TestConnectedRepairAllowanceBeyondAnHourIsRefused(t *testing.T) {
	f := execution.NewRepairFixtureForTest(t, true)
	ctx := context.Background()
	if sent, e := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("handoff", sent, e)
	}
	if _, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil {
		t.Fatal("derive", e)
	}
	var child string
	if e := f.Admin.Pool.QueryRow(`SELECT child_request_id FROM execution_repairs`).Scan(&child); e != nil {
		t.Fatal(e)
	}
	model, _ := json.Marshal(f.Runtime.Model)
	if _, _, e := f.Worker.RepairModelReservation(ctx, child, authority.Digest(model)); e != nil {
		t.Fatal("recorded allowance refused", e)
	}
	for _, q := range []string{`UPDATE execution_repairs SET expires_at=created_at+interval '61 minutes'`,
		`UPDATE repair_model_budgets b SET expires_at=r.expires_at FROM execution_repairs r WHERE r.child_allocation_id=b.allocation_id`} {
		if _, e := f.Admin.Pool.Exec(q); e != nil {
			t.Fatal(e)
		}
	}
	if _, _, e := f.Worker.RepairModelReservation(ctx, child, authority.Digest(model)); e == nil {
		t.Fatal("an allowance beyond an hour was accepted")
	}
}

// The worker activates a child allowance only for a lineage derived before
// its original request expired (the derivation deadline): a child recorded at
// or after that instant is refused, whatever its own window.
func TestConnectedRepairChildDerivedAtOrAfterOriginalExpiryIsRefused(t *testing.T) {
	f := execution.NewRepairFixtureForTest(t, true)
	ctx := context.Background()
	if sent, e := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("handoff", sent, e)
	}
	if _, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil {
		t.Fatal("derive", e)
	}
	var child string
	if e := f.Admin.Pool.QueryRow(`SELECT child_request_id FROM execution_repairs`).Scan(&child); e != nil {
		t.Fatal(e)
	}
	model, _ := json.Marshal(f.Runtime.Model)
	for _, c := range []struct {
		name     string
		offset   string
		accepted bool
	}{{"just before", "-1 millisecond", true}, {"at", "0", false}, {"after", "1 second", false}} {
		if _, e := f.Admin.Pool.Exec(`UPDATE execution_repairs r SET created_at=o.expires_at+$2::interval FROM execution_requests o WHERE o.id=$1 AND r.parent_candidate_id=o.id`, f.Command.ID(), c.offset); e != nil {
			t.Fatal(c.name, e)
		}
		if _, _, e := f.Worker.RepairModelReservation(ctx, child, authority.Digest(model)); (e == nil) != c.accepted {
			t.Fatal("child created_at relative to original expiry", c.name, e)
		}
	}
}

// Without a child, a forwarded repair becomes unreachable when the original
// request expires (no derivation verifies after it), not when its model
// budget does: an expired budget alone stops nothing, and an expired request
// stops the repair as expired with no unstarted child, under a live budget.
func TestConnectedRepairWithoutChildExpiresWithTheOriginalRequest(t *testing.T) {
	f := execution.NewRepairFixtureForTest(t, true)
	ctx := context.Background()
	if sent, e := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("handoff", sent, e)
	}
	stops := func() (n int) {
		if e := f.Admin.Pool.QueryRow(`SELECT count(*) FROM review_repair_stops`).Scan(&n); e != nil {
			t.Fatal(e)
		}
		return n
	}
	if _, e := f.Admin.Pool.Exec(`UPDATE model_budgets SET expires_at=clock_timestamp() WHERE work_item_uuid=$1`, f.Command.WorkItemID); e != nil {
		t.Fatal(e)
	}
	time.Sleep(20 * time.Millisecond)
	if review, _, _, e := f.Verifier.NextRejectedStop(ctx, f.Policy.Repository); e != nil || review != "" {
		t.Fatal("an expired budget stopped a repair whose request is live", review, e)
	}
	if _, e := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || stops() != 0 {
		t.Fatal("stop recorded before the request expired", e, stops())
	}
	if _, e := f.Admin.Pool.Exec(`UPDATE model_budgets SET expires_at=clock_timestamp()+interval '1 hour' WHERE work_item_uuid=$1`, f.Command.WorkItemID); e != nil {
		t.Fatal(e)
	}
	if _, e := f.Admin.Pool.Exec(`UPDATE execution_requests SET expires_at=clock_timestamp() WHERE id=$1`, f.Command.ID()); e != nil {
		t.Fatal(e)
	}
	time.Sleep(20 * time.Millisecond)
	if review, reason, unstarted, e := f.Verifier.NextRejectedStop(ctx, f.Policy.Repository); e != nil || review == "" || reason != "expired" || unstarted != "" {
		t.Fatal("an expired request did not stop the repair", review, reason, unstarted, e)
	}
	if _, e := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || stops() != 1 {
		t.Fatal("expired stop not recorded", e, stops())
	}
	if _, e := relayRepair(t, f, "stop-rejected-work", nil); e != nil {
		t.Fatal("stop fact", e)
	}
	var state string
	if e := f.Admin.Pool.QueryRow(`SELECT status FROM work_items WHERE uuid=$1`, f.Command.WorkItemID).Scan(&state); e != nil || state != "failed" {
		t.Fatal("expired repair not closed", state, e)
	}
}

func TestConnectedRepairWaitPastDeadlineRollsBackChildAndOutbox(t *testing.T) {
	f := execution.NewRepairFixtureForTest(t, true)
	// The sequence survives transaction rollback, proving the INSERT trigger
	// actually ran after the prechecks and before the final deadline fence.
	_, e := f.Admin.Pool.Exec(`CREATE SEQUENCE repair_wait_seen; GRANT USAGE ON SEQUENCE repair_wait_seen TO aisdlc_orchestrator;
 CREATE FUNCTION wait_repair_insert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM nextval('repair_wait_seen');PERFORM pg_sleep(1.5);RETURN NEW;END $$;
 CREATE TRIGGER wait_repair_insert AFTER INSERT ON execution_repairs FOR EACH ROW EXECUTE FUNCTION wait_repair_insert()`)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		_, _ = f.Admin.Pool.Exec(`DROP TRIGGER IF EXISTS wait_repair_insert ON execution_repairs;DROP FUNCTION IF EXISTS wait_repair_insert();DROP SEQUENCE IF EXISTS repair_wait_seen`)
	})
	// The derivation deadline is the original request's expiry.
	if _, e = f.Admin.Pool.Exec(`UPDATE execution_requests SET expires_at=clock_timestamp()+interval '1 second' WHERE id=$1`, f.Command.ID()); e != nil {
		t.Fatal(e)
	}
	if sent, e := repairflow.Handoff(context.Background(), f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("short handoff", sent, e)
	}
	if _, e = relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e == nil {
		t.Fatal("expired derivation succeeded")
	}
	var called bool
	if e = f.Admin.Pool.QueryRow(`SELECT is_called FROM repair_wait_seen`).Scan(&called); e != nil || !called {
		t.Fatal("post-insert delay not exercised", e)
	}
	var children, allowances, commands int
	if e = f.Admin.Pool.QueryRow(`SELECT (SELECT count(*) FROM execution_repairs),(SELECT count(*) FROM repair_model_budgets),(SELECT count(*) FROM authorized_outbox WHERE operation='execute-work')`).Scan(&children, &allowances, &commands); e != nil || children != 0 || allowances != 0 || commands != 0 {
		t.Fatal("partial derivation after expiry", children, allowances, commands, e)
	}
}

func TestConnectedRepairRejectsChangedEvidenceBeforeDerivation(t *testing.T) {
	for _, mutation := range []string{
		`UPDATE work_items SET status='blocked'`,
		`UPDATE intake_heads SET generation=generation+1`,
		`UPDATE review_feedback SET digest=repeat('a',64)`,
		`UPDATE model_budgets SET reserved_calls=max_calls`,
		`UPDATE execution_requests SET stop_reason='uncertain'`,
	} {
		t.Run(mutation, func(t *testing.T) {
			f := execution.NewRepairFixtureForTest(t, true)
			if sent, e := repairflow.Handoff(context.Background(), f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
				t.Fatal(sent, e)
			}
			if _, e := f.Admin.Pool.Exec(mutation); e != nil {
				t.Fatal(e)
			}
			if _, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e == nil {
				t.Fatal("changed evidence accepted")
			}
			var n int
			if e := f.Admin.Pool.QueryRow(`SELECT count(*) FROM execution_repairs`).Scan(&n); e != nil || n != 0 {
				t.Fatal("partial child", n, e)
			}
		})
	}
}

func TestConnectedRepairRequiresOriginalOptIn(t *testing.T) {
	f := execution.NewRepairFixtureForTest(t, false)
	if sent, e := repairflow.Handoff(context.Background(), f.Verifier, repairLoad(f, "verifier")); e != nil || sent {
		t.Fatal(sent, e)
	}
	var outcome string
	if e := f.Admin.Pool.QueryRow(`SELECT outcome FROM review_repair_handoffs WHERE review_id=$1`, f.Review.ID).Scan(&outcome); e != nil || outcome != "not-authorized" {
		t.Fatal(outcome, e)
	}
	if duplicate, e := relayRepair(t, f, "stop-rejected-work", nil); e != nil || duplicate {
		t.Fatal("stop rejected work", duplicate, e)
	}
	if duplicate, e := relayRepair(t, f, "stop-rejected-work", nil); e != nil || !duplicate {
		t.Fatal("duplicate stop fact", duplicate, e)
	}
	var state string
	if e := f.Admin.Pool.QueryRow(`SELECT status FROM work_items WHERE uuid=$1`, f.Command.WorkItemID).Scan(&state); e != nil || state != "failed" {
		t.Fatal("rejected work not closed", state, e)
	}
}

func TestConnectedRepairTerminalPreservesCompletedAndSupersededWork(t *testing.T) {
	for _, state := range []string{"blocked", "completed", "failed"} {
		t.Run(state, func(t *testing.T) {
			f := execution.NewRepairFixtureForTest(t, false)
			if _, e := repairflow.Handoff(context.Background(), f.Verifier, repairLoad(f, "verifier")); e != nil {
				t.Fatal(e)
			}
			if _, e := f.Admin.Pool.Exec(`UPDATE work_items SET status=$1 WHERE uuid=$2`, state, f.Command.WorkItemID); e != nil {
				t.Fatal(e)
			}
			if _, e := relayRepair(t, f, "stop-rejected-work", nil); e != nil {
				t.Fatal(e)
			}
			var after string
			if e := f.Admin.Pool.QueryRow(`SELECT status FROM work_items WHERE uuid=$1`, f.Command.WorkItemID).Scan(&after); e != nil || after != state {
				t.Fatal("terminal state overwritten", after, e)
			}
		})
	}
}

func TestConnectedRepairTerminalCommitAcknowledgementLoss(t *testing.T) {
	f := execution.NewRepairFixtureForTest(t, false)
	if _, e := repairflow.Handoff(context.Background(), f.Verifier, repairLoad(f, "verifier")); e != nil {
		t.Fatal(e)
	}
	fault, dropped := execution.RepairCommitFaultForTest(t, "orchestrator")
	faultFixture := f
	faultFixture.Orchestrator = fault
	if _, e := relayRepair(t, faultFixture, "stop-rejected-work", nil); e == nil {
		t.Fatal("lost terminal commit reported success")
	}
	select {
	case <-dropped:
	default:
		t.Fatal("terminal server reply not dropped")
	}
	if duplicate, e := relayRepair(t, f, "stop-rejected-work", nil); e != nil || !duplicate {
		t.Fatal("terminal replay", duplicate, e)
	}
	var state string
	if e := f.Admin.Pool.QueryRow(`SELECT status FROM work_items WHERE uuid=$1`, f.Command.WorkItemID).Scan(&state); e != nil || state != "failed" {
		t.Fatal(state, e)
	}
}

func TestConnectedRepairQueuedExpiryRetiresOnlyChild(t *testing.T) {
	t.Run("direct-sweeps", func(t *testing.T) { connectedRepairQueuedExpiry(t, "") })
	t.Run("gateway-unavailable", func(t *testing.T) { connectedRepairQueuedExpiry(t, "gateway") })
	// A missing sandbox class refuses new work but never blocks expiry.
	t.Run("sandbox-runtime-class-missing", func(t *testing.T) { connectedRepairQueuedExpiry(t, "sandbox") })
}
func connectedRepairQueuedExpiry(t *testing.T, unavailable string) {
	f := execution.NewRepairFixtureForTest(t, true)
	if sent, e := repairflow.Handoff(context.Background(), f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal(sent, e)
	}
	if _, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil {
		t.Fatal(e)
	}
	if _, e := relayRepair(t, f, "execute-work", nil); e != nil {
		t.Fatal(e)
	}
	// The child's own window is a full generation lifetime; let it pass in
	// two seconds, in every row that records it.
	if _, e := f.Admin.Pool.Exec(`WITH c AS (SELECT child_request_id,child_allocation_id,clock_timestamp()+interval '2 seconds' AS t FROM execution_repairs WHERE work_item_uuid=$1),
 a AS (UPDATE execution_repairs r SET expires_at=c.t FROM c WHERE r.child_request_id=c.child_request_id RETURNING 1),
 b AS (UPDATE repair_model_budgets b SET expires_at=c.t FROM c WHERE b.allocation_id=c.child_allocation_id RETURNING 1)
 UPDATE execution_requests e SET expires_at=c.t FROM c WHERE e.id=c.child_request_id`, f.Command.WorkItemID); e != nil {
		t.Fatal(e)
	}
	var child, original string
	var expires time.Time
	if e := f.Admin.Pool.QueryRow(`SELECT child_request_id,expires_at FROM execution_repairs`).Scan(&child, &expires); e != nil {
		t.Fatal(e)
	}
	if e := f.Admin.Pool.QueryRow(`SELECT row_to_json(b)::text FROM model_budgets b`).Scan(&original); e != nil {
		t.Fatal(e)
	}
	if d := time.Until(expires) + 20*time.Millisecond; d > 0 {
		time.Sleep(d)
	}
	ctx := context.Background()
	if unavailable != "" {
		pollUnavailableGateway(t, f, unavailable == "sandbox")
	} else {
		if e := f.Worker.ExpireQueuedExecutions(ctx); e != nil {
			t.Fatal(e)
		}
		if e := f.Worker.ExpireExecutionClaims(ctx); e != nil {
			t.Fatal(e)
		}
	}
	var state, reason, work, budget, after string
	var effects int
	if e := f.Admin.Pool.QueryRow(`SELECT e.state,e.stop_reason,w.status,b.state,(SELECT count(*) FROM execution_lifecycles WHERE request_id=$1) FROM execution_requests e JOIN work_items w ON w.uuid=e.work_item_uuid JOIN repair_model_budgets b ON b.work_item_uuid=w.uuid WHERE e.id=$1`, child).Scan(&state, &reason, &work, &budget, &effects); e != nil || state != "stopped" || reason != "expired" || work != "failed" || budget != "stopped" || effects != 0 {
		t.Fatal("queued child not safely retired", state, reason, work, budget, effects, e)
	}
	if e := f.Admin.Pool.QueryRow(`SELECT row_to_json(b)::text FROM model_budgets b`).Scan(&after); e != nil || after != original {
		t.Fatal("queued child recovery changed parent", e)
	}
}

func TestConnectedRepairTerminalFactSurvivesOriginalExpiry(t *testing.T) {
	f := execution.NewRepairFixtureForTest(t, false, 5*time.Second)
	if _, e := repairflow.Handoff(context.Background(), f.Verifier, repairLoad(f, "verifier")); e != nil {
		t.Fatal(e)
	}
	if wait := time.Until(time.UnixMilli(f.Command.ExpiresAt)) + 20*time.Millisecond; wait > 0 {
		time.Sleep(wait)
	}
	if _, e := relayRepair(t, f, "stop-rejected-work", nil); e != nil {
		t.Fatal("late rejection fact", e)
	}
	var state string
	if e := f.Admin.Pool.QueryRow(`SELECT status FROM work_items WHERE uuid=$1`, f.Command.WorkItemID).Scan(&state); e != nil || state != "failed" {
		t.Fatal(state, e)
	}
}
func TestConnectedRepairTerminalPreservesNewIssueHead(t *testing.T) {
	f := execution.NewRepairFixtureForTest(t, false)
	if _, e := repairflow.Handoff(context.Background(), f.Verifier, repairLoad(f, "verifier")); e != nil {
		t.Fatal(e)
	}
	if _, e := f.Admin.Pool.Exec(`UPDATE intake_heads SET generation=generation+1`); e != nil {
		t.Fatal(e)
	}
	if _, e := relayRepair(t, f, "stop-rejected-work", nil); e != nil {
		t.Fatal(e)
	}
	var state string
	if e := f.Admin.Pool.QueryRow(`SELECT status FROM work_items WHERE uuid=$1`, f.Command.WorkItemID).Scan(&state); e != nil || state != "running" {
		t.Fatal("superseded work changed", state, e)
	}
}

// exhaustFirstAttempt spends the whole first allocation, as the first
// attempt of quarkus issue 21 did (#955): its calls and bytes are reserved in
// the allocation and, as the ledger does, in the work item budget.
func exhaustFirstAttempt(t *testing.T, f execution.RepairFixtureForTest) {
	t.Helper()
	for _, q := range []string{`UPDATE model_allocations SET reserved_calls=max_calls,reserved_input_bytes=max_input_bytes,reserved_output_bytes=max_output_bytes WHERE work_item_uuid=$1 AND attempt=1`,
		`UPDATE model_budgets b SET reserved_calls=a.max_calls,reserved_input_bytes=a.max_input_bytes,reserved_output_bytes=a.max_output_bytes FROM model_allocations a WHERE a.work_item_uuid=b.work_item_uuid AND a.attempt=1 AND b.work_item_uuid=$1`} {
		if _, e := f.Admin.Pool.Exec(q, f.Command.WorkItemID); e != nil {
			t.Fatal(e)
		}
	}
}

// requireReserveAllowance checks the child allowance is exactly the repair
// reserve: a first attempt that exhausted its allocation still leaves it, the
// child never gets more, and both attempts together equal the budget.
func requireReserveAllowance(t *testing.T, f execution.RepairFixtureForTest) {
	t.Helper()
	reserve := store.RepairReserve(f.Runtime.Model.Limits, f.Runtime.Model.ResponseLimit)
	if reserve.Calls < 1 {
		t.Fatal("fixture budget has no reserve", reserve)
	}
	var child, first, budget store.ModelLimits
	if e := f.Admin.Pool.QueryRow(`SELECT c.max_calls,c.max_input_bytes,c.max_output_bytes,a.max_calls,a.max_input_bytes,a.max_output_bytes,b.max_calls,b.max_input_bytes,b.max_output_bytes
 FROM repair_model_budgets c JOIN model_budgets b USING(work_item_uuid) JOIN model_allocations a ON a.work_item_uuid=b.work_item_uuid AND a.attempt=1 WHERE b.work_item_uuid=$1`, f.Command.WorkItemID).Scan(
		&child.Calls, &child.InputBytes, &child.OutputBytes, &first.Calls, &first.InputBytes, &first.OutputBytes, &budget.Calls, &budget.InputBytes, &budget.OutputBytes); e != nil {
		t.Fatal(e)
	}
	if child != reserve || budget != f.Runtime.Model.Limits || first != store.FirstAttemptLimits(budget, f.Runtime.Model.ResponseLimit, true) ||
		first.Calls+child.Calls != budget.Calls || first.InputBytes+child.InputBytes != budget.InputBytes || first.OutputBytes+child.OutputBytes != budget.OutputBytes {
		t.Fatal("repair reserve", child, first, budget, reserve)
	}
}

func TestConnectedRepairReserveSurvivesAnExhaustedFirstAttempt(t *testing.T) {
	f := execution.NewRepairFixtureForTest(t, true)
	ctx := context.Background()
	exhaustFirstAttempt(t, f)
	if sent, e := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("handoff", sent, e)
	}
	if _, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil {
		t.Fatal("derive", e)
	}
	requireReserveAllowance(t, f)
	var child string
	if e := f.Admin.Pool.QueryRow(`SELECT child_request_id FROM execution_repairs WHERE work_item_uuid=$1`, f.Command.WorkItemID).Scan(&child); e != nil {
		t.Fatal(e)
	}
	if _, e := relayRepair(t, f, "execute-work", nil); e != nil {
		t.Fatal("child inbox", e)
	}
	p, _ := f.Prepare(t, child)
	a, e := executor.ParseAssignment(p.Assignment(), authority.Digest(p.Assignment()), time.Now())
	if e != nil || a.Repair == nil || a.Repair.RemainingCalls != store.RepairReserve(f.Runtime.Model.Limits, f.Runtime.Model.ResponseLimit).Calls {
		t.Fatal("repair assignment", e)
	}
}

func childAllowance(t *testing.T, f execution.RepairFixtureForTest) (child, budget, used store.ModelLimits) {
	t.Helper()
	if e := f.Admin.Pool.QueryRow(`SELECT c.max_calls,c.max_input_bytes,c.max_output_bytes,b.max_calls,b.max_input_bytes,b.max_output_bytes,b.reserved_calls,b.reserved_input_bytes,b.reserved_output_bytes
 FROM repair_model_budgets c JOIN model_budgets b USING(work_item_uuid) WHERE b.work_item_uuid=$1`, f.Command.WorkItemID).Scan(
		&child.Calls, &child.InputBytes, &child.OutputBytes, &budget.Calls, &budget.InputBytes, &budget.OutputBytes, &used.Calls, &used.InputBytes, &used.OutputBytes); e != nil {
		t.Fatal(e)
	}
	return child, budget, used
}

func deriveRepairChild(t *testing.T, f execution.RepairFixtureForTest) {
	t.Helper()
	if sent, e := repairflow.Handoff(context.Background(), f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("handoff", sent, e)
	}
	if _, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil {
		t.Fatal("derive", e)
	}
}

// A first attempt that left part of its allocation unused: the child gets
// the reserve plus that leftover, which is the budget's remaining capacity,
// so the two attempts together stay within the budget.
func TestConnectedRepairGetsTheReservePlusTheFirstAttemptLeftover(t *testing.T) {
	f := execution.NewRepairFixtureForTest(t, true)
	var first store.ModelLimits
	if e := f.Admin.Pool.QueryRow(`SELECT max_calls-reserved_calls,max_input_bytes-reserved_input_bytes,max_output_bytes-reserved_output_bytes FROM model_allocations WHERE work_item_uuid=$1 AND attempt=1`, f.Command.WorkItemID).Scan(&first.Calls, &first.InputBytes, &first.OutputBytes); e != nil || first.Calls < 1 {
		t.Fatal("fixture leftover", first, e)
	}
	deriveRepairChild(t, f)
	child, budget, used := childAllowance(t, f)
	reserve := store.RepairReserve(budget, f.Runtime.Model.ResponseLimit)
	want := store.ModelLimits{Calls: reserve.Calls + first.Calls, InputBytes: reserve.InputBytes + first.InputBytes, OutputBytes: reserve.OutputBytes + first.OutputBytes}
	if child != want || used.Calls+child.Calls != budget.Calls || used.InputBytes+child.InputBytes != budget.InputBytes || used.OutputBytes+child.OutputBytes != budget.OutputBytes {
		t.Fatal("reserve plus leftover", child, want, budget, used)
	}
}

// A work item activated before the reserve (#955) has a first allocation equal
// to its budget. It keeps the allowance it had: the allocation's leftover,
// which is the budget's remaining capacity.
func TestConnectedRepairLegacyAllocationKeepsItsAllowance(t *testing.T) {
	f := execution.NewRepairFixtureForTest(t, true)
	for _, q := range []string{
		`UPDATE model_allocations a SET max_calls=b.max_calls,max_input_bytes=b.max_input_bytes,max_output_bytes=b.max_output_bytes FROM model_budgets b WHERE a.work_item_uuid=b.work_item_uuid AND a.attempt=1 AND b.work_item_uuid=$1`,
		`UPDATE model_allocations SET reserved_calls=max_calls-1 WHERE work_item_uuid=$1 AND attempt=1`,
		`UPDATE model_budgets SET reserved_calls=max_calls-1 WHERE work_item_uuid=$1`,
	} {
		if _, e := f.Admin.Pool.Exec(q, f.Command.WorkItemID); e != nil {
			t.Fatal(e)
		}
	}
	var old store.ModelLimits
	if e := f.Admin.Pool.QueryRow(`SELECT max_calls-reserved_calls,max_input_bytes-reserved_input_bytes,max_output_bytes-reserved_output_bytes FROM model_allocations WHERE work_item_uuid=$1 AND attempt=1`, f.Command.WorkItemID).Scan(&old.Calls, &old.InputBytes, &old.OutputBytes); e != nil {
		t.Fatal(e)
	}
	deriveRepairChild(t, f)
	if child, _, _ := childAllowance(t, f); child != old || child.Calls != 1 {
		t.Fatal("legacy allowance", child, old)
	}
}

// A repair child's signed remaining calls are its mailbox call limit
// (executor.CallLimit, #957). A child that spends every call ends on its
// step budget, never on a refused reservation, and its candidate is
// exported and captured with the step-budget marker.
func TestConnectedRepairChildAtItsCallAllocationIsCaptured(t *testing.T) {
	record, e := connectedRepairChildEndedOn(t, candidate.StepBudgetExitCode, true)
	if e != nil || record.GenerationEnded != candidate.GenerationEndedStepBudget {
		t.Fatal("repair child at its call allocation not captured", e, record.GenerationEnded)
	}
}

// A repair child that SCC ended on its livelock detection (exit 23, #1023)
// with a change to the refused candidate is exported and captured the same
// way, with the livelock marker, instead of losing the repair's edits.
func TestConnectedRepairChildEndedOnALivelockIsCaptured(t *testing.T) {
	record, e := connectedRepairChildEndedOn(t, candidate.LivelockExitCode, true)
	if e != nil || record.GenerationEnded != candidate.GenerationEndedLivelock {
		t.Fatal("livelocked repair child not captured", e, record.GenerationEnded)
	}
}

// A livelocked repair child that left the refused candidate unchanged stops
// as before, as the recorded worker exit 23, with no candidate.
func TestConnectedRepairChildEndedOnALivelockWithoutAChangeStops(t *testing.T) {
	record, e := connectedRepairChildEndedOn(t, candidate.LivelockExitCode, false)
	if code, recorded := execution.WorkerFailureDiagnostic(e); code != candidate.LivelockExitCode || !recorded || execution.DiagnosticStage(e) != "worker-exit" || record.RequestID != "" {
		t.Fatal("unchanged livelocked repair child continued", e, record.RequestID)
	}
}

// A repair child whose last model call failed at the provider after it
// changed the refused candidate (#1054) is stopped, exported and captured
// with the model-failure marker, its failed call counted, instead of losing
// the repair's edits.
func TestConnectedRepairChildAfterAFailedModelCallIsCaptured(t *testing.T) {
	record, e := connectedRepairChildEndedOn(t, candidate.ModelFailureExitCode, true)
	if e != nil || record.GenerationEnded != candidate.GenerationEndedModelFailure {
		t.Fatal("repair child not captured after its failed model call", e, record.GenerationEnded)
	}
}

// A repair child whose model call failed without changing the refused
// candidate stops as the model call did before, with no candidate.
func TestConnectedRepairChildAfterAFailedModelCallWithoutAChangeStops(t *testing.T) {
	record, e := connectedRepairChildEndedOn(t, candidate.ModelFailureExitCode, false)
	if _, _, _, ok := execution.ModelRequestDiagnostic(e); !ok || execution.DiagnosticStage(e) != "model-provider" || record.RequestID != "" {
		t.Fatal("unchanged repair child continued after its failed model call", e, record.RequestID)
	}
}

// connectedRepairChildEndedOn runs a repair child that spends its whole
// allowance and ends with code, its workspace changed from the
// refused candidate or not, through the controller's finishGeneration. A
// captured record must have used every call.
func connectedRepairChildEndedOn(t *testing.T, code int32, change bool) (store.CandidateRecord, error) {
	t.Helper()
	f := execution.NewRepairFixtureForTest(t, true)
	ctx := context.Background()
	exhaustFirstAttempt(t, f)
	deriveRepairChild(t, f)
	var child string
	if e := f.Admin.Pool.QueryRow(`SELECT child_request_id FROM execution_repairs WHERE work_item_uuid=$1`, f.Command.WorkItemID).Scan(&child); e != nil {
		t.Fatal(e)
	}
	if _, e := relayRepair(t, f, "execute-work", nil); e != nil {
		t.Fatal("child inbox", e)
	}
	p, l := f.Prepare(t, child)
	a, e := executor.ParseAssignment(p.Assignment(), authority.Digest(p.Assignment()), time.Now())
	if e != nil || a.Repair == nil {
		t.Fatal("repair assignment", e)
	}
	profile, e := executor.ParseProfile(f.Profile, a.ProfileSHA256)
	if e != nil {
		t.Fatal(e)
	}
	calls := a.Repair.RemainingCalls
	if calls < 2 || executor.CallLimit(a) != calls || calls > profile.MaxSteps {
		t.Fatal("repair call limit", calls, profile.MaxSteps)
	}
	pod := store.NewID()
	for _, kind := range []string{"config", "pod", "source"} {
		if e := l.RunEffect(ctx, kind, func(_ context.Context, in execution.EffectInput) (store.LifecycleResult, error) {
			r := store.LifecycleResult{UID: pod}
			if kind == "config" {
				r.UID = store.NewID()
			}
			if kind == "source" {
				r.Digest = authority.Digest(in.Source)
				r.Bytes = len(in.Source)
			}
			return r, nil
		}); e != nil {
			t.Fatal(kind, e)
		}
	}
	scope, e := l.ActivateModel(ctx, func(context.Context) (execution.ModelPolicy, error) { return f.Runtime.Model, nil })
	if e != nil {
		t.Fatal("child model activation", e)
	}
	if e = l.RunEffect(ctx, "start", func(context.Context, execution.EffectInput) (store.LifecycleResult, error) {
		return store.LifecycleResult{UID: pod}, nil
	}); e != nil {
		t.Fatal(e)
	}
	// Every step and the final answer: the child's whole allowance, each
	// reservation granted.
	for sequence := 1; sequence <= calls; sequence++ {
		request := []byte(`{"model":"fixture","messages":[{"role":"user","content":"repair step ` + strconv.Itoa(sequence) + `"}]}`)
		reserved, e := f.Worker.ReserveModelCall(ctx, scope.AllocationID, pod, sequence, request)
		if e != nil || reserved.Reason != "reserved" {
			t.Fatal("child reservation", sequence, reserved.Reason, e)
		}
		ref := reserved.Call.ModelCallRef
		if decision, e := f.Worker.ClaimModelCall(ctx, ref); e != nil || !decision.Invoke {
			t.Fatal("child dispatch", e)
		}
		if code == candidate.ModelFailureExitCode && sequence == calls {
			// The last call fails at the provider: the broker abandons it,
			// which stops the child's allowance on its uncertain outcome.
			if stopped, e := f.Worker.StopModelCall(ctx, ref); e != nil || stopped.Reason != "ambiguous" {
				t.Fatal("failed child call", stopped.Reason, e)
			}
			continue
		}
		response := []byte(`{"choices":[{"message":{"role":"assistant","content":"step"}}]}`)
		if _, e = f.Worker.FinishModelCall(ctx, ref, 200, response); e != nil {
			t.Fatal(e)
		}
		if _, e = f.Worker.AcknowledgeModelResponse(ctx, ref, authority.Digest(response), 200, len(response)); e != nil {
			t.Fatal(e)
		}
	}
	bundle, e := workspacebundle.Decode(p.Source())
	if e != nil {
		t.Fatal(e)
	}
	if change {
		bundle.Files = append(bundle.Files, workspacebundle.File{Path: "repair-fixture.txt", Mode: 0644, Data: []byte("repaired\n")})
	}
	exported, e := workspacebundle.Encode(bundle)
	if e != nil {
		t.Fatal(e)
	}
	var record store.CandidateRecord
	if code == candidate.ModelFailureExitCode {
		record, e = execution.FinishModelFailureForTest(t, l, pod, exported, uint64(calls))
	} else {
		record, e = execution.FinishExportedExitForTest(t, l, pod, exported, code)
	}
	if e == nil && record.ModelCalls != calls {
		t.Fatal("repair child calls", record.ModelCalls, calls)
	}
	return record, e
}
