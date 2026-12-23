package flowconsole

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/enginetelemetry"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// engineJournal is a two-attempt lane: the first attempt's worker exited on
// its step budget with a self-report naming another budget, the second
// captured a candidate with a valid self-report (issue #1670).
func engineJournal(withEngine bool) (store.FlowJournal, time.Time) {
	base := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	first := store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a70", Attempt: 1, Repository: "example/app"}
	second := first
	second.Attempt = 2
	exit, step := 0, 25
	rows := []store.FlowExecution{
		{ID: "execution-1", FlowLink: first, State: "stopped", StopReason: "worker-failed", Phase: "start-ready", ExitCode: &step, CreatedAt: base, UpdatedAt: base.Add(time.Minute)},
		{ID: "execution-2", FlowLink: second, State: "stopped", StopReason: "candidate-captured", ExitCode: &exit, CreatedAt: base.Add(2 * time.Minute), UpdatedAt: base.Add(4 * time.Minute)},
	}
	if withEngine {
		rows[0].Engine = &store.FlowEngine{WorkerExitCode: 25, Status: "valid", Runs: 1, ValidRuns: 1, EngineVersion: "0.4.2", EngineRevision: strings.Repeat("ab", 20),
			ExitKind: "budget_exceeded", BudgetKind: "seconds", LauncherBudget: "steps", BudgetAgreement: "disagree", Iterations: 40, ModelCalls: 40, ToolCalls: 60, ToolOK: 55, ToolErrors: 3, ToolRefused: 2, MCPCalls: 9,
			PromptTokens: 120000, CompletionTokens: 4000, Cached: 1000, ModelWaitMs: 50000, RunMs: 58000, TotalMs: 59000, MaxRequestBytes: 30000, Files: 2, ObservedAt: base.Add(50 * time.Second)}
		rows[1].Engine = &store.FlowEngine{Status: "tampered", Reason: "exit-mismatch", Runs: 1, LauncherBudget: "none", BudgetAgreement: "unknown", ObservedAt: base.Add(3 * time.Minute)}
	}
	return store.FlowJournal{ObservedAt: base.Add(time.Hour), Executions: rows}, base
}

// Each attempt's self-report reaches the flow contract as one bounded
// execution/engine event and /api/factory as a per-attempt block and window
// totals, all marked self-reported; the launcher's budget stays beside the
// reported one.
func TestEngineSelfReportReachesTheFactoryMarkedSelfReported(t *testing.T) {
	j, base := engineJournal(true)
	events := Derive(j, DeriveOptions{})
	var engines []flowevent.Event
	for _, e := range events {
		if e.Step == "engine" {
			if err := e.Validate(); err != nil {
				t.Fatal(err)
			}
			engines = append(engines, e)
		}
	}
	if len(engines) != 2 {
		t.Fatalf("engine events %+v", engines)
	}
	want := map[string]string{"status": "valid", "revision": "abababababab", "engineExit": "budget-exceeded", "engineBudget": "seconds.steps.disagree",
		"engineCounts": "u1.v1.i40.m40.f0.t60.o55.e3.r2.c9.w0.n2", "engineUsage": "p120000.c4000.x1000.b30000", "engineTime": "w50000.r58000.t59000"}
	if !reflect.DeepEqual(engines[0].Attributes, want) || engines[0].Kind != flowevent.KindProgressed || engines[0].Diagnostic != "" || engines[0].Stage != "execution" {
		t.Fatalf("engine event %+v", engines[0])
	}
	if engines[1].Attributes["status"] != "tampered" || engines[1].Attributes["reason"] != "exit-mismatch" || engines[1].Attributes["engineBudget"] != "unreported.none.unknown" {
		t.Fatalf("tampered event %+v", engines[1])
	}
	doc := Factory(events, Status{}, base.Add(time.Hour))
	if len(doc.Flows) != 1 || len(doc.Flows[0].Engine) != 2 {
		t.Fatalf("flows %+v", doc.Flows)
	}
	a, b := doc.Flows[0].Engine[0], doc.Flows[0].Engine[1]
	if !a.SelfReported || a.Attempt != 1 || a.Status != "valid" || a.ExitKind != "budget_exceeded" || a.BudgetKind != "seconds" || a.LauncherBudget != "steps" || a.BudgetAgreement != "disagree" ||
		a.Counts == nil || a.Counts.MCPCalls != 9 || a.Counts.ModelCalls != 40 || a.Usage == nil || a.Usage.Input != 120000 || a.Time == nil || a.Time.ModelWaitMs != 50000 || a.Revision != "abababababab" {
		t.Fatalf("attempt 1 %+v", a)
	}
	if !b.SelfReported || b.Attempt != 2 || b.Status != "tampered" || b.Reason != "exit-mismatch" || b.BudgetKind != "" || b.LauncherBudget != "none" {
		t.Fatalf("attempt 2 %+v", b)
	}
	totals := doc.Engine
	if !totals.SelfReported || totals.Attempts != 2 || totals.ByStatus["valid"] != 1 || totals.ByStatus["tampered"] != 1 || totals.Agreement["disagree"] != 1 || totals.Agreement["unknown"] != 1 ||
		totals.ModelCalls != 40 || totals.MCPCalls != 9 || totals.UsageInput != 120000 || totals.TotalMs != 59000 {
		t.Fatalf("totals %+v", totals)
	}
	raw, err := json.Marshal(doc)
	if err != nil || !strings.Contains(string(raw), `"engine":[{"selfReported":true,"attempt":1,`) || !strings.Contains(string(raw), `"engine":{"selfReported":true,"attempts":2,`) {
		t.Fatal("engine blocks not served marked self-reported", err)
	}
	for _, forbidden := range []string{"prompt", "token", "0.4.2"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatal("factory document mentions", forbidden)
		}
	}
}

// The self-report never decides: the flow, its stations, yield and every
// other figure are the same with or without the engine events.
func TestEngineSelfReportNeverChangesTheFlow(t *testing.T) {
	with, base := engineJournal(true)
	without, _ := engineJournal(false)
	a := Factory(Derive(with, DeriveOptions{}), Status{}, base.Add(time.Hour))
	b := Factory(Derive(without, DeriveOptions{}), Status{}, base.Add(time.Hour))
	if len(b.Flows) != 1 || b.Flows[0].Engine != nil || b.Engine.Attempts != 0 || !b.Engine.SelfReported {
		t.Fatalf("without engine %+v", b.Engine)
	}
	a.Flows[0].Engine, a.Engine, b.Engine = nil, FactoryEngineTotals{}, FactoryEngineTotals{}
	a.Window, b.Window = FactoryWindow{}, FactoryWindow{}
	if !reflect.DeepEqual(a, b) {
		ra, _ := json.Marshal(a)
		rb, _ := json.Marshal(b)
		t.Fatalf("the self-report changed the factory:\n%s\n%s", ra, rb)
	}
}

// An engine event attribute outside its form is left out on its own; a
// status outside the closed set drops the whole block; a value longer than
// an attribute admits is omitted from the event.
func TestEngineAttributesAreReadStrictly(t *testing.T) {
	ok := flowevent.Event{Stage: "execution", Step: "engine", Attempt: 1, Attributes: map[string]string{"status": "partial", "reason": "no-line",
		"revision": "ABABABABABAB", "engineExit": "done", "engineBudget": "steps.steps", "engineCounts": "u1.v1.i1.m1.f0.t0.o0.e0.r0.c0.w0", "engineUsage": "p1.c1.x1.b01", "engineTime": "w1.r2.t3"}}
	got, read := engineOf(ok)
	if !read || got.Status != "partial" || got.Reason != "no-line" || got.Revision != "" || got.ExitKind != "" || got.LauncherBudget != "" || got.Counts != nil || got.Usage != nil ||
		got.Time == nil || got.Time.TotalMs != 3 {
		t.Fatalf("%+v", got)
	}
	for _, status := range []string{"", "ok", "VALID"} {
		bad := ok
		bad.Attributes = map[string]string{"status": status}
		if _, read := engineOf(bad); read {
			t.Error("read status", status)
		}
	}
	other := ok
	other.Step = "tool-call"
	if _, read := engineOf(other); read {
		t.Error("read a non-engine event")
	}
	if _, read := parseCounts(engineTimeKeys, "w1.r2.t9007199254740992"); read {
		t.Error("read a count beyond the bound")
	}
	huge := &store.FlowEngine{Status: enginetelemetry.AttemptValid, LauncherBudget: "none", BudgetAgreement: "agree", ModelWaitMs: 1<<53 - 1, RunMs: 1<<53 - 1, TotalMs: 1<<53 - 1,
		Iterations: 1<<53 - 1, ModelCalls: 1<<53 - 1}
	a := engineAttributes(huge)
	if _, present := a["engineCounts"]; present {
		t.Error("an oversize counts value was kept")
	}
	if a["engineTime"] != "w9007199254740991.r9007199254740991.t9007199254740991" || a["engineBudget"] != "unreported.none.agree" {
		t.Errorf("%+v", a)
	}
}
