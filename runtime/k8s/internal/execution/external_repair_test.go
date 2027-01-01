package execution_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/delivery"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// The publication scope of the built-in reference fixture repository.
const externalAllowedPath = "quarkus-app/src/main/resources/META-INF/resources/js/utils.js"

type externalChild struct {
	command  execution.Command
	payload  []byte
	lineage  externalreview.Lineage
	expires  time.Time
	maxCalls int
}

// deriveExternalChild stands in for the orchestrator derivation (not under
// test here): it records a planned, handed-off round and commits the child
// lineage and allowance exactly as the derivation contract describes. The
// round's publication is synthetic, so the admin fixture skips that foreign
// key; every other row is real.
// enableExternalReviewGrants provisions the component roles as an
// installation that enables external review repair (the fixture's roles are
// provisioned without it).
func enableExternalReviewGrants(t *testing.T, f execution.RepairFixtureForTest) {
	t.Helper()
	passwords := map[string]string{}
	for role := range f.Identities {
		passwords[role] = strings.ReplaceAll(role, "-", "_") + strings.Repeat("q", 40)
	}
	if e := f.Admin.ProvisionRolesForExternalReview(context.Background(), passwords, "verification", true, true, true, false, false, false, false, true); e != nil {
		t.Fatal(e)
	}
}

func deriveExternalChild(t *testing.T, f execution.RepairFixtureForTest, ttl time.Duration, mutate func(*execution.Command)) externalChild {
	t.Helper()
	return deriveExternalChildItems(t, f, ttl, mutate, []externalreview.Item{{Thread: "PRRT_fixture1", Path: externalAllowedPath, Line: 3, Text: "The assertion is vacuous."}})
}

// deriveExternalChildItems is deriveExternalChild for a round of the given
// items: review threads, or the CI-failure check items of a check round.
func deriveExternalChildItems(t *testing.T, f execution.RepairFixtureForTest, ttl time.Duration, mutate func(*execution.Command), items []externalreview.Item) externalChild {
	t.Helper()
	ctx := context.Background()
	enableExternalReviewGrants(t, f)
	var sourceTree, startTree string
	if e := f.Admin.Pool.QueryRow(`SELECT source_tree_sha256,candidate_tree_sha256 FROM execution_candidates WHERE request_id=$1`, f.Command.ID()).Scan(&sourceTree, &startTree); e != nil {
		t.Fatal(e)
	}
	digest, e := externalreview.FeedbackDigest(items)
	if e != nil {
		t.Fatal(e)
	}
	now := time.Now()
	l := externalreview.Lineage{Version: externalreview.LineageVersion, PublicationID: "publication-" + strings.Repeat("e", 64), ParentCandidateID: f.Command.ID(),
		Round: 1, BaseSHA: f.Command.SourceSHA, ParentHeadSHA: strings.Repeat("d", 40), FeedbackSHA256: digest,
		StartedAt: now.UnixMilli(), DeadlineAt: now.Add(45 * time.Minute).UnixMilli()}
	expires := time.UnixMilli(now.Add(ttl).UnixMilli())
	child := f.Command
	child.Attempt = 2
	child.Repair = nil
	child.ExpiresAt = expires.UnixMilli()
	child.ExternalReview = &externalreview.Reference{RoundID: l.ID(), PublicationID: l.PublicationID, Round: 1, StartCandidateID: f.Command.ID(),
		ParentHeadSHA: l.ParentHeadSHA, BaseSHA: l.BaseSHA, FeedbackSHA256: digest, StartTreeSHA256: startTree, OriginalTreeSHA256: sourceTree, DeadlineAt: l.DeadlineAt}
	if mutate != nil {
		mutate(&child)
	}
	payload, _ := json.Marshal(child)
	lineage, _ := json.Marshal(l)
	rawItems, _ := json.Marshal(items)
	tx, e := f.Admin.Pool.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	if _, e = tx.Exec(`SET LOCAL session_replication_role = replica`); e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(`INSERT INTO external_review_rounds(id,publication_id,round,lineage,lineage_sha256,items,feedback_sha256,deadline_at,handoff_id)
 VALUES($1,$2,1,$3,$4,$5,$6,$7,$8)`, l.ID(), l.PublicationID, lineage, authority.Digest(lineage), rawItems, digest, time.UnixMilli(l.DeadlineAt), "external-repair-command-"+strings.Repeat("c", 64)); e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(`SET LOCAL session_replication_role = origin`); e != nil {
		t.Fatal(e)
	}
	allocation := store.NewID()
	maxCalls := 2
	if _, e = tx.Exec(`INSERT INTO external_repair_executions(child_request_id,round_id,work_item_uuid,start_candidate_id,child_allocation_id,attempt,handoff_digest,child_payload,expires_at)
 VALUES($1,$2,$3,$4,$5,2,$6,$7,$8)`, child.ID(), l.ID(), child.WorkItemID, f.Command.ID(), allocation, strings.Repeat("a", 64), payload, expires); e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(`INSERT INTO external_repair_model_budgets(allocation_id,work_item_uuid,max_calls,max_input_bytes,max_output_bytes,response_limit,expires_at) VALUES($1,$2,$3,$4,$5,$6,$7)`,
		allocation, child.WorkItemID, maxCalls, f.Runtime.Model.Limits.InputBytes, f.Runtime.Model.Limits.OutputBytes, f.Runtime.Model.ResponseLimit, expires); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	return externalChild{command: child, payload: payload, lineage: l, expires: expires, maxCalls: maxCalls}
}

// deliverExecution relays a freshly signed execute-work envelope to the
// worker inbox (the orchestrator outbox is not part of this fixture).
func deliverExecution(t *testing.T, f execution.RepairFixtureForTest, c execution.Command) error {
	t.Helper()
	payload, _ := json.Marshal(c)
	receipt, e := f.Identities["orchestrator"].Seal(f.Policy, c.ID(), "execute-work", payload)
	if e != nil {
		t.Fatal(e)
	}
	path := "/internal/execute-work"
	transport, e := f.Identities["relay"].Carry(f.Policy, receipt, http.MethodPost, path, time.Now())
	if e != nil {
		t.Fatal(e)
	}
	_, _, e = (delivery.Inbox{DB: f.Worker, Target: "worker"}).Accept(context.Background(), f.Policy, delivery.Envelope{Receipt: receipt, Transport: transport, Payload: payload},
		"execute-work", http.MethodPost, path, time.Now(), execution.Effect(func() (authority.Policy, error) { return f.Policy, nil }))
	return e
}

// startExternalChild prepares the child, runs the synthetic lifecycle
// effects and activates its model allowance.
func startExternalChild(t *testing.T, f execution.RepairFixtureForTest, child externalChild) (*execution.Lifecycle, workspacebundle.Bundle, store.ModelScope, string) {
	t.Helper()
	ctx := context.Background()
	p, l := f.Prepare(t, child.command.ID())
	a, e := executor.ParseAssignment(p.Assignment(), authority.Digest(p.Assignment()), time.Now())
	if e != nil || a.ExternalReview == nil || a.Repair != nil || a.ExternalReview.Lineage.ID() != child.lineage.ID() || a.TreeSHA256 != child.command.ExternalReview.StartTreeSHA256 ||
		len(a.ExternalReview.Items) != 1 || a.Attempt != 2 {
		t.Fatal("external assignment", e)
	}
	bundle, e := workspacebundle.Decode(p.Source())
	if e != nil {
		t.Fatal(e)
	}
	if tree, _ := bundle.TreeDigest(); tree != child.command.ExternalReview.StartTreeSHA256 {
		t.Fatal("child does not start from the start candidate's tree")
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
	if e != nil || scope.Attempt != 2 || scope.ExpiresAt.After(child.expires) {
		t.Fatal("external model activation", e, scope)
	}
	if e = l.RunEffect(ctx, "start", func(context.Context, execution.EffectInput) (store.LifecycleResult, error) {
		return store.LifecycleResult{UID: pod}, nil
	}); e != nil {
		t.Fatal(e)
	}
	return l, bundle, scope, pod
}

func externalModelCall(t *testing.T, f execution.RepairFixtureForTest, scope store.ModelScope, pod string, sequence int) string {
	t.Helper()
	ctx := context.Background()
	request := []byte(`{"model":"fixture","messages":[{"role":"user","content":"external repair fixture"}]}`)
	reserved, e := f.Worker.ReserveModelCall(ctx, scope.AllocationID, pod, sequence, request)
	if e != nil {
		t.Fatal(e)
	}
	if reserved.Reason != "reserved" {
		return reserved.Reason
	}
	ref := reserved.Call.ModelCallRef
	if decision, e := f.Worker.ClaimModelCall(ctx, ref); e != nil || !decision.Invoke {
		t.Fatal("external dispatch", e)
	}
	response := []byte(`{"choices":[{"message":{"role":"assistant","content":"fixture"}}]}`)
	if _, e = f.Worker.FinishModelCall(ctx, ref, 200, response); e != nil {
		t.Fatal(e)
	}
	if _, e = f.Worker.AcknowledgeModelResponse(ctx, ref, authority.Digest(response), 200, len(response)); e != nil {
		t.Fatal(e)
	}
	return "reserved"
}

func exportExternal(t *testing.T, l *execution.Lifecycle, pod string, bundle workspacebundle.Bundle) []byte {
	t.Helper()
	exported, e := workspacebundle.Encode(bundle)
	if e != nil {
		t.Fatal(e)
	}
	zero := int32(0)
	if e = l.RunEffect(context.Background(), "export", func(context.Context, execution.EffectInput) (store.LifecycleResult, error) {
		return store.LifecycleResult{UID: pod, Digest: authority.Digest(exported), Bytes: len(exported), ExitCode: &zero}, nil
	}); e != nil {
		t.Fatal(e)
	}
	return exported
}

// An external review repair child is accepted only with its committed
// lineage, starts from the published candidate's tree with the round's
// sanitized items, spends only its own bounded allowance (the sealed original
// budget is unchanged), captures a cumulative delta, and is accepted by
// verification; its rejected review never enters the review repair queue.
func TestExternalRepairChildRunsOnItsOwnAllowance(t *testing.T) {
	f := execution.NewRepairFixtureForTest(t, false)
	ctx := context.Background()
	var original string
	if e := f.Admin.Pool.QueryRow(`SELECT row_to_json(b)::text FROM model_budgets b WHERE work_item_uuid=$1`, f.Command.WorkItemID).Scan(&original); e != nil {
		t.Fatal(e)
	}
	child := deriveExternalChild(t, f, 15*time.Minute, nil)
	// An earlier round's stopped allowance of the same work item: every
	// write must address only the live child's own row.
	history := store.NewID()
	tx, e := f.Admin.Pool.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(`SET LOCAL session_replication_role = replica`); e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(`INSERT INTO external_repair_executions(child_request_id,round_id,work_item_uuid,start_candidate_id,child_allocation_id,attempt,handoff_digest,child_payload,expires_at)
 VALUES('execution-'||repeat('7',64),'external-repair-'||repeat('7',64),$1,$2,$3,5,repeat('a',64),'{}',clock_timestamp()+interval '1 hour')`, f.Command.WorkItemID, f.Command.ID(), history); e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(`INSERT INTO external_repair_model_budgets(allocation_id,work_item_uuid,max_calls,max_input_bytes,max_output_bytes,response_limit,expires_at,state,stop_reason)
 VALUES($1,$2,2,1024,1024,1,clock_timestamp()+interval '1 hour','stopped','execution-expired')`, history, f.Command.WorkItemID); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	if e := deliverExecution(t, f, child.command); e != nil {
		t.Fatal("external child inbox", e)
	}
	l, bundle, scope, pod := startExternalChild(t, f, child)
	for sequence := 1; sequence <= child.maxCalls; sequence++ {
		if reason := externalModelCall(t, f, scope, pod, sequence); reason != "reserved" {
			t.Fatal("external call", sequence, reason)
		}
	}
	if reason := externalModelCall(t, f, scope, pod, child.maxCalls+1); reason != "budget-exhausted" {
		t.Fatal("external allowance not enforced", reason)
	}
	bundle.Files = append(bundle.Files, workspacebundle.File{Path: externalAllowedPath, Mode: 0644, Data: []byte("export const repaired = true;\n")},
		workspacebundle.File{Path: externalreview.DeclarationPath, Mode: 0644, Data: []byte(`{"addressed":["PRRT_fixture1"]}`)})
	exported := exportExternal(t, l, pod, bundle)
	captured, e := l.CaptureCandidate(ctx, exported)
	if e != nil || captured.ModelCalls != child.maxCalls || captured.SourceTreeSHA256 != child.command.ExternalReview.OriginalTreeSHA256 || captured.Changes != 2 {
		t.Fatal("external capture", captured, e)
	}
	// The declaration left the candidate and was journaled with it, with
	// the round's items.
	var deltaRaw, itemsRaw []byte
	var addressed string
	if e = f.Admin.Pool.QueryRow(`SELECT delta,external_review_items,external_review_addressed FROM execution_candidates WHERE request_id=$1`, child.command.ID()).Scan(&deltaRaw, &itemsRaw, &addressed); e != nil || addressed != `["PRRT_fixture1"]` {
		t.Fatal("declaration journal", addressed, e)
	}
	if digest, e := externalreview.FeedbackDigest(mustDecodeItems(t, itemsRaw)); e != nil || digest != child.command.ExternalReview.FeedbackSHA256 {
		t.Fatal("journaled items are not the round's", e)
	}
	if strings.Contains(string(deltaRaw), externalreview.DeclarationPath) {
		t.Fatal("the declaration entered the candidate delta")
	}
	// The columns repeat the bounds: a malformed declaration, or one
	// without items, cannot be stored.
	for _, update := range []string{`external_review_addressed='["src/a.js"]'`, `external_review_addressed='["PRRT_a","PRRT_a" ]'`, `external_review_items=NULL`, `external_review_addressed=NULL`} {
		if _, e = f.Admin.Pool.Exec(`UPDATE execution_candidates SET `+update+` WHERE request_id=$1`, child.command.ID()); e == nil {
			t.Fatal("constraint accepted", update)
		}
	}
	var state, reason string
	if e = f.Admin.Pool.QueryRow(`SELECT state,stop_reason FROM external_repair_model_budgets WHERE allocation_id=$1`, scope.AllocationID).Scan(&state, &reason); e != nil || state != "stopped" || reason != "candidate-captured" {
		t.Fatal("external allowance not sealed", state, reason, e)
	}
	var used int
	if e = f.Admin.Pool.QueryRow(`SELECT reserved_calls,stop_reason FROM external_repair_model_budgets WHERE allocation_id=$1`, history).Scan(&used, &reason); e != nil || used != 0 || reason != "execution-expired" {
		t.Fatal("another round's allowance changed", used, reason, e)
	}
	if s, e := f.Admin.ReadModelScope(ctx, scope.AllocationID); e != nil || s.Attempt != 2 || s.ExpiresAt.After(child.expires) {
		t.Fatal("external model scope", s, e)
	}
	if _, e = f.Admin.Pool.Exec(`UPDATE model_allocations SET attempt=4 WHERE id=$1`, scope.AllocationID); e != nil {
		t.Fatal(e)
	}
	if _, e := f.Admin.ReadModelScope(ctx, scope.AllocationID); e == nil {
		t.Fatal("external model scope ignored the attempt")
	}
	if _, e = f.Admin.Pool.Exec(`UPDATE model_allocations SET attempt=2 WHERE id=$1`, scope.AllocationID); e != nil {
		t.Fatal(e)
	}
	var after string
	if e = f.Admin.Pool.QueryRow(`SELECT row_to_json(b)::text FROM model_budgets b WHERE work_item_uuid=$1`, f.Command.WorkItemID).Scan(&after); e != nil || after != original {
		t.Fatal("original budget changed", e)
	}
	execution.CleanupRepairForTest(t, f, l, child.command.ID())
	if read, e := f.Verifier.ReadVerificationCandidate(ctx, child.command.ID()); e != nil || read.ExternalReview == nil || read.ExternalReview.Addressed != `["PRRT_fixture1"]` || string(read.ExternalReview.Items) != string(itemsRaw) {
		t.Fatal("verification refused the external candidate or its declaration", e)
	}
	sent, e := execution.HandoffCandidate(ctx, f.Worker, func() (authority.Policy, authority.Identity, intake.Config, string, error) {
		return f.Policy, f.Identities["worker"], f.Config, authority.Digest(f.Profile), nil
	})
	if e != nil || !sent {
		t.Fatal("external verification handoff", sent, e)
	}
	if _, e = relayRepair(t, f, "verify-artifact", nil); e != nil {
		t.Fatal("verification inbox", e)
	}
	var verificationID string
	if e = f.Admin.Pool.QueryRow(`SELECT id FROM verification_requests WHERE candidate_id=$1`, child.command.ID()).Scan(&verificationID); e != nil {
		t.Fatal(e)
	}
	rejected := execution.RejectRepairReviewForTest(t, f, verificationID)
	next, e := f.Verifier.NextRepairFeedback(ctx, f.Policy.Repository)
	if e != nil || next == rejected.ID || next != f.Review.ID {
		t.Fatal("external rejection entered the review repair queue", next, e)
	}
	if _, e = f.Admin.Pool.Exec(`INSERT INTO review_repair_handoffs(review_id,work_item_uuid,outcome) VALUES($1,$2,'not-authorized')`, f.Review.ID, f.Command.WorkItemID); e != nil {
		t.Fatal(e)
	}
	if next, e = f.Verifier.NextRepairFeedback(ctx, f.Policy.Repository); e != nil || next != "" {
		t.Fatal("external rejection selected for review repair", next, e)
	}
	var work string
	if e = f.Admin.Pool.QueryRow(`SELECT status FROM work_items WHERE uuid=$1`, f.Command.WorkItemID).Scan(&work); e != nil || work != "running" {
		t.Fatal("work item changed", work, e)
	}
}

// Capture refuses an export that leaves the start tree unchanged, or that
// changes a file outside the publication scope, before anything persists.
func TestExternalRepairCaptureEnforcesScope(t *testing.T) {
	// Each refusal is named (#984): an unchanged start tree is the repair
	// that addressed nothing, a file outside the scope the scope refusal,
	// and every bad declaration the declaration refusal.
	refusals := map[string]string{"unchanged": candidate.RefusalRepairUnchangedTree, "declaration-only": candidate.RefusalRepairUnchangedTree,
		"outside-scope": candidate.RefusalExternalReviewScope, "unknown-item": candidate.RefusalExternalReviewDeclaration,
		"repeated-item": candidate.RefusalExternalReviewDeclaration, "malformed": candidate.RefusalExternalReviewDeclaration,
		"extra-field": candidate.RefusalExternalReviewDeclaration, "oversized": candidate.RefusalExternalReviewDeclaration}
	declare := func(b *workspacebundle.Bundle, body string) {
		b.Files = append(b.Files, workspacebundle.File{Path: externalAllowedPath, Mode: 0644, Data: []byte("export const repaired = true;\n")},
			workspacebundle.File{Path: externalreview.DeclarationPath, Mode: 0644, Data: []byte(body)})
	}
	for name, edit := range map[string]func(*workspacebundle.Bundle){
		"unchanged": func(*workspacebundle.Bundle) {},
		"outside-scope": func(b *workspacebundle.Bundle) {
			b.Files = append(b.Files, workspacebundle.File{Path: "repair-fixture.txt", Mode: 0644, Data: []byte("x\n")})
		},
		// A declaration alone changes nothing once it is taken out.
		"declaration-only": func(b *workspacebundle.Bundle) {
			b.Files = append(b.Files, workspacebundle.File{Path: externalreview.DeclarationPath, Mode: 0644, Data: []byte(`{"addressed":["PRRT_fixture1"]}`)})
		},
		"unknown-item":  func(b *workspacebundle.Bundle) { declare(b, `{"addressed":["PRRT_other"]}`) },
		"repeated-item": func(b *workspacebundle.Bundle) { declare(b, `{"addressed":["PRRT_fixture1","PRRT_fixture1"]}`) },
		"malformed":     func(b *workspacebundle.Bundle) { declare(b, `{"addressed":"PRRT_fixture1"}`) },
		"extra-field":   func(b *workspacebundle.Bundle) { declare(b, `{"addressed":[],"resolve":true}`) },
		"oversized": func(b *workspacebundle.Bundle) {
			declare(b, `{"addressed":[]}`+strings.Repeat(" ", externalreview.MaxDeclarationBytes))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := execution.NewRepairFixtureForTest(t, false)
			child := deriveExternalChild(t, f, 15*time.Minute, nil)
			if e := deliverExecution(t, f, child.command); e != nil {
				t.Fatal(e)
			}
			l, bundle, scope, pod := startExternalChild(t, f, child)
			if reason := externalModelCall(t, f, scope, pod, 1); reason != "reserved" {
				t.Fatal(reason)
			}
			edit(&bundle)
			exported := exportExternal(t, l, pod, bundle)
			// A declaration alone is no change for the step-budget outcome
			// either.
			if l.Unchanged(exported) != (name == "unchanged" || name == "declaration-only") {
				t.Fatal("unchanged export misclassified", name)
			}
			_, e := l.CaptureCandidate(context.Background(), exported)
			if e == nil {
				t.Fatal("external capture accepted", name)
			}
			if reason := execution.CaptureRefusalReason(e); reason != refusals[name] {
				t.Fatalf("%s: refusal %q, want %q", name, reason, refusals[name])
			}
			var n int
			if e := f.Admin.Pool.QueryRow(`SELECT count(*) FROM execution_candidates WHERE request_id=$1`, child.command.ID()).Scan(&n); e != nil || n != 0 {
				t.Fatal("refused external candidate persisted", n, e)
			}
		})
	}
}

// The worker inbox accepts an external child only with the exact committed
// payload, a reserved allowance and a matching attempt.
func TestExternalRepairInboxRequiresCommittedLineage(t *testing.T) {
	f := execution.NewRepairFixtureForTest(t, false)
	child := deriveExternalChild(t, f, 15*time.Minute, nil)
	changed := child.command
	changed.ExpiresAt -= 1000
	if e := deliverExecution(t, f, changed); e == nil {
		t.Fatal("an external child without its committed payload was accepted")
	}
	unbound := child.command
	unbound.Attempt = 3
	if e := deliverExecution(t, f, unbound); e == nil {
		t.Fatal("an external child with another attempt was accepted")
	}
	if _, e := f.Admin.Pool.Exec(`UPDATE external_repair_model_budgets SET state='stopped',stop_reason='fixture'`); e != nil {
		t.Fatal(e)
	}
	if e := deliverExecution(t, f, child.command); e == nil {
		t.Fatal("an external child without a reserved allowance was accepted")
	}
	if _, e := f.Admin.Pool.Exec(`UPDATE external_repair_model_budgets SET state='reserved',stop_reason=''`); e != nil {
		t.Fatal(e)
	}
	if e := deliverExecution(t, f, child.command); e != nil {
		t.Fatal("committed external child refused", e)
	}
}

// An expired external child stops only its own allowance: the published
// work item keeps running, and its sealed original budget is unchanged.
func TestExternalRepairExpiryKeepsPublishedWorkItem(t *testing.T) {
	f := execution.NewRepairFixtureForTest(t, false)
	ctx := context.Background()
	child := deriveExternalChild(t, f, 6*time.Second, nil)
	if e := deliverExecution(t, f, child.command); e != nil {
		t.Fatal(e)
	}
	f.Prepare(t, child.command.ID())
	time.Sleep(time.Until(child.expires) + 500*time.Millisecond)
	if e := f.Worker.ExpireExecutionClaims(ctx); e != nil {
		t.Fatal(e)
	}
	var work, state, reason, request string
	if e := f.Admin.Pool.QueryRow(`SELECT w.status,b.state,b.stop_reason,r.state FROM work_items w, external_repair_model_budgets b, execution_requests r WHERE w.uuid=$1 AND r.id=$2`, f.Command.WorkItemID, child.command.ID()).Scan(&work, &state, &reason, &request); e != nil {
		t.Fatal(e)
	}
	if work != "running" || state != "stopped" || reason != "execution-expired" || request != "stopped" {
		t.Fatal("external expiry", work, state, reason, request)
	}
	// A stopped external child without a candidate is not reselected.
	if e := f.Worker.ExpireExecutionClaims(ctx); e != nil {
		t.Fatal(e)
	}
	if e := f.Admin.Pool.QueryRow(`SELECT status FROM work_items WHERE uuid=$1`, f.Command.WorkItemID).Scan(&work); e != nil || work != "running" {
		t.Fatal("work item failed", work, e)
	}
}

// The ledger tables back up the store: one child per round and attempt, one
// live allowance per work item, and only the orchestrator inserts lineage.
func TestExternalRepairLedgerConstraints(t *testing.T) {
	f := execution.NewRepairFixtureForTest(t, false)
	child := deriveExternalChild(t, f, 15*time.Minute, nil)
	var round string
	if e := f.Admin.Pool.QueryRow(`SELECT round_id FROM external_repair_executions`).Scan(&round); e != nil {
		t.Fatal(e)
	}
	for name, statement := range map[string]string{
		"second child of the round": `INSERT INTO external_repair_executions(child_request_id,round_id,work_item_uuid,start_candidate_id,child_allocation_id,attempt,handoff_digest,child_payload,expires_at)
 SELECT 'execution-'||repeat('f',64),round_id,work_item_uuid,start_candidate_id,gen_random_uuid(),3,handoff_digest,child_payload,expires_at FROM external_repair_executions`,
		"attempt out of range": `UPDATE external_repair_executions SET attempt=7`,
		"second live allowance": `INSERT INTO external_repair_model_budgets(allocation_id,work_item_uuid,max_calls,max_input_bytes,max_output_bytes,response_limit,expires_at)
 SELECT child_allocation_id,work_item_uuid,1,1,1,1,expires_at FROM external_repair_executions`,
		"allowance over bound":  `UPDATE external_repair_model_budgets SET max_calls=65`,
		"output below response": `UPDATE external_repair_model_budgets SET max_output_bytes=1`,
	} {
		if _, e := f.Admin.Pool.Exec(statement); e == nil {
			t.Fatal("constraint missing:", name)
		}
	}
	// The last external round after two per-kind repairs (attempt 6, issue
	// #1876) is admitted.
	tx, e := f.Admin.Pool.Begin()
	if e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(`UPDATE external_repair_executions SET attempt=6`); e != nil {
		t.Fatal("attempt 6 refused", e)
	}
	if e = tx.Rollback(); e != nil {
		t.Fatal(e)
	}
	if _, e := f.Worker.Pool.Exec(`INSERT INTO external_repair_executions(child_request_id,round_id,work_item_uuid,start_candidate_id,child_allocation_id,attempt,handoff_digest,child_payload,expires_at)
 VALUES('execution-'||repeat('b',64),$1,$2,$3,gen_random_uuid(),3,repeat('a',64),'{}',clock_timestamp()+interval '1 hour')`, round, child.command.WorkItemID, f.Command.ID()); e == nil {
		t.Fatal("the worker inserted external lineage")
	}
	if _, e := f.Worker.Pool.Exec(`UPDATE external_review_rounds SET state='stopped',finished_at=clock_timestamp()`); e == nil {
		t.Fatal("the worker changed a round")
	}
}

// Preparation refuses a child whose reference does not bind its recorded
// round (a different parent head) or whose start tree is not the start
// candidate's, even when the orchestrator committed that exact payload.
func TestExternalRepairPreparationRequiresBoundRound(t *testing.T) {
	for name, mutate := range map[string]func(*execution.Command){
		"parent-head": func(c *execution.Command) { c.ExternalReview.ParentHeadSHA = strings.Repeat("9", 40) },
		"start-tree":  func(c *execution.Command) { c.ExternalReview.StartTreeSHA256 = strings.Repeat("8", 64) },
	} {
		t.Run(name, func(t *testing.T) {
			f := execution.NewRepairFixtureForTest(t, false)
			child := deriveExternalChild(t, f, 15*time.Minute, mutate)
			if e := deliverExecution(t, f, child.command); e != nil {
				t.Fatal(e)
			}
			if e := f.TryPrepare(child.command.ID()); e == nil {
				t.Fatal("an unbound external child was prepared", name)
			}
		})
	}
}

func mustDecodeItems(t *testing.T, raw []byte) []externalreview.Item {
	t.Helper()
	items, e := externalreview.DecodeItems(raw)
	if e != nil {
		t.Fatal(e)
	}
	return items
}

// The store records a capture of an external repair child only with a
// declaration, and only with the items its own round binds: a child
// captured without one, or with another round's items, persists nothing.
func TestExternalRepairCaptureRequiresTheRoundsDeclaration(t *testing.T) {
	f := execution.NewRepairFixtureForTest(t, false)
	child := deriveExternalChild(t, f, 15*time.Minute, nil)
	if e := deliverExecution(t, f, child.command); e != nil {
		t.Fatal(e)
	}
	l, bundle, scope, pod := startExternalChild(t, f, child)
	if reason := externalModelCall(t, f, scope, pod, 1); reason != "reserved" {
		t.Fatal(reason)
	}
	bundle.Files = append(bundle.Files, workspacebundle.File{Path: externalAllowedPath, Mode: 0644, Data: []byte("export const repaired = true;\n")})
	exported := exportExternal(t, l, pod, bundle)
	other, _ := externalreview.EncodeItems([]externalreview.Item{{Thread: "PRRT_other", Path: externalAllowedPath, Text: "another round"}})
	own, _ := externalreview.EncodeItems([]externalreview.Item{{Thread: "PRRT_fixture1", Path: externalAllowedPath, Line: 3, Text: "The assertion is vacuous."}})
	for name, declaration := range map[string]*store.ExternalReviewDeclaration{
		"no declaration":  nil,
		"another round's": {Items: other, Addressed: `[]`},
	} {
		if e := execution.CaptureDeclaredForTest(t, l, exported, declaration); e == nil {
			t.Fatal("external capture accepted:", name)
		}
	}
	var n int
	if e := f.Admin.Pool.QueryRow(`SELECT count(*) FROM execution_candidates WHERE request_id=$1`, child.command.ID()).Scan(&n); e != nil || n != 0 {
		t.Fatal("refused capture persisted", n, e)
	}
	// Control: the round's own items are accepted.
	if e := execution.CaptureDeclaredForTest(t, l, exported, &store.ExternalReviewDeclaration{Items: own, Addressed: `["PRRT_fixture1"]`}); e != nil {
		t.Fatal("the round's own declaration was refused", e)
	}
}
