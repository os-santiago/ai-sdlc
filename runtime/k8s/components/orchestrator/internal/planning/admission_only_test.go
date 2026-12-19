package planning

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/delivery"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/testsupport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// candidatePlanning returns the fixture's orchestrator under candidate
// autonomy (auto-pr, low-risk) and a helper that delivers one signed
// plan-admission, so an accepted dispatchable revision plans a ready work
// item and emits execute-work while an admission-only one never does.
func candidatePlanning(t *testing.T) (testsupport.Fixture, func(intake.Snapshot) []byte) {
	t.Helper()
	f := testsupport.New(t)
	t.Setenv("AI_SDLC_RUNTIME_MODE", "candidate")
	f.Material.Policy.Autonomy = "auto-pr"
	var grants []authority.Grant
	for _, g := range f.Material.Policy.Grants {
		if g.Operation == "admit-issue" || g.Operation == "plan-admission" || g.Operation == "execute-work" {
			grants = append(grants, g)
		}
	}
	f.Material.Policy.Grants = grants
	component := f.Components["orchestrator"]
	raw, _ := json.Marshal(f.Material.Policy)
	if e := os.WriteFile(component.PolicyPath, raw, 0600); e != nil {
		t.Fatal(e)
	}
	c := execution.RuntimeConfig{Version: "ai-sdlc.candidate-runtime/v1", ADev: "doctrine", Profile: executor.Profile{Version: executor.ProfileVersion, Model: "codex-cli", MaxSteps: 4, MaxSeconds: 60, MaxTokens: 1024, ADevSHA256: workspacebundle.Digest([]byte("doctrine"))}, Placement: execution.Placement{Namespace: "ai-sdlc-executors", WorkerImage: "example/worker@sha256:" + strings.Repeat("a", 64), MailboxImage: "example/mailbox@sha256:" + strings.Repeat("b", 64)}, Model: execution.ModelPolicy{Limits: store.ModelLimits{Calls: 4, InputBytes: 131072, OutputBytes: 1048576}, ResponseLimit: 262144}}
	path := filepath.Join(t.TempDir(), "runtime.json")
	raw, _ = json.Marshal(c)
	if e := os.WriteFile(path, raw, 0600); e != nil {
		t.Fatal(e)
	}
	t.Setenv("AI_SDLC_EXECUTION_CONFIG_PATH", path)
	in := delivery.Inbox{DB: component.DB, Target: "orchestrator"}
	plan := func(snapshot intake.Snapshot) []byte {
		admission := intake.Admission{Snapshot: snapshot, Decision: "accepted", Risk: "low", Reasons: []string{"fixture"}, RequiredGates: []string{"tests"}, PolicyVersion: "1.0.0"}
		envelope := f.Envelope(t, "admission-controller", admission.ID(), "plan-admission", "/internal/plan-admission", admission)
		result, _, e := in.Accept(context.Background(), f.Material.Policy, envelope, "plan-admission", http.MethodPost, "/internal/plan-admission", time.Now(), signedEffect(component, f.Config))
		if e != nil {
			t.Fatal(e)
		}
		return result
	}
	return f, plan
}

// An accepted admission-only revision (issue #1355: the intake holds the
// issue for another issue's lane) is recorded by planning but never planned
// into work or dispatched; the dispatchable revision the intake records once
// the lane ends is.
func TestAcceptedAdmissionOnlyRevisionIsNeverDispatched(t *testing.T) {
	f, plan := candidatePlanning(t)
	queued := f.Snapshot(1, true)
	queued.AdmissionOnly = true
	if result := plan(queued); !strings.Contains(string(result), `"waitingForLane":true`) {
		t.Fatalf("admission-only planning result %s", result)
	}
	if f.Count(t, `SELECT count(*) FROM work_items`) != 0 || f.Count(t, `SELECT count(*) FROM authorized_outbox WHERE operation='execute-work'`) != 0 || f.Count(t, `SELECT generation FROM planning_heads`) != 1 {
		t.Fatal("an admission-only revision was planned into work")
	}
	plan(f.Snapshot(2, true))
	if f.Count(t, `SELECT count(*) FROM work_items WHERE status='ready'`) != 1 || f.Count(t, `SELECT count(*) FROM authorized_outbox WHERE operation='execute-work'`) != 1 || f.Count(t, `SELECT generation FROM planning_heads`) != 2 {
		t.Fatal("the dispatchable revision was not dispatched once")
	}
}

// An admission-only revision is decided while the intake holds the issue
// (a lane hold, or a readiness hold over an issue whose own lane is still
// mid-generation, issue #1384): it can never dispatch, so it must not
// supersede the issue's in-flight work — blocking it would lose progress
// the held revision can never replace. The work keeps its lane until the
// gate opens; the dispatchable revision the intake then records supersedes
// it at once, exactly as an edit on a free lane does.
func TestAdmissionOnlyRevisionKeepsInFlightWorkUntilTheDispatchRevision(t *testing.T) {
	f, plan := candidatePlanning(t)
	// Generation 1 dispatched: its work item is in flight.
	plan(f.Snapshot(1, true))
	if f.Count(t, `SELECT count(*) FROM work_items WHERE status='ready'`) != 1 || f.Count(t, `SELECT count(*) FROM authorized_outbox WHERE operation='execute-work'`) != 1 {
		t.Fatal("the first revision was not dispatched")
	}
	// The issue is held and its edited revision is decided admission-only:
	// recorded, but the running work is not blocked.
	queued := f.Snapshot(2, true)
	queued.AdmissionOnly = true
	if result := plan(queued); !strings.Contains(string(result), `"waitingForLane":true`) {
		t.Fatalf("admission-only planning result %s", result)
	}
	if f.Count(t, `SELECT count(*) FROM work_items`) != 1 || f.Count(t, `SELECT count(*) FROM work_items WHERE status='ready'`) != 1 ||
		f.Count(t, `SELECT count(*) FROM authorized_outbox WHERE operation='execute-work'`) != 1 {
		t.Fatal("an admission-only revision superseded or planned work")
	}
	// The gate opened: the dispatchable revision supersedes the old item
	// (blocked) and dispatches its own.
	plan(f.Snapshot(3, true))
	if f.Count(t, `SELECT count(*) FROM work_items WHERE status='blocked'`) != 1 || f.Count(t, `SELECT count(*) FROM work_items WHERE status='ready'`) != 1 ||
		f.Count(t, `SELECT count(*) FROM authorized_outbox WHERE operation='execute-work'`) != 2 {
		t.Fatal("the dispatchable revision did not supersede the in-flight work")
	}
}

// The relay may deliver the held revision's admission after the dispatchable
// revision was already planned (the intake records it once the gate opens,
// before the earlier hand-off lands). That stale admission-only delivery is
// ignored: it plans nothing and blocks nothing (issue #1384).
func TestStaleAdmissionOnlyDeliveryAfterTheDispatchRevisionIsIgnored(t *testing.T) {
	f, plan := candidatePlanning(t)
	held := f.Snapshot(1, true)
	held.AdmissionOnly = true
	plan(f.Snapshot(2, true))
	if f.Count(t, `SELECT count(*) FROM work_items WHERE status='ready'`) != 1 || f.Count(t, `SELECT count(*) FROM authorized_outbox WHERE operation='execute-work'`) != 1 {
		t.Fatal("the dispatchable revision was not planned")
	}
	if result := plan(held); !strings.Contains(string(result), `"ignored":"superseded"`) {
		t.Fatalf("stale admission-only delivery %s", result)
	}
	if f.Count(t, `SELECT count(*) FROM work_items`) != 1 || f.Count(t, `SELECT count(*) FROM work_items WHERE status='ready'`) != 1 ||
		f.Count(t, `SELECT count(*) FROM authorized_outbox WHERE operation='execute-work'`) != 1 || f.Count(t, `SELECT generation FROM planning_heads`) != 2 {
		t.Fatal("a stale admission-only delivery changed planned work")
	}
}
