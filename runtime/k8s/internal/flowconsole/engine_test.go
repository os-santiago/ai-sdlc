package flowconsole

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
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
	if engines[1].Attributes["status"] != "tampered" || engines[1].Attributes["reason"] != "exit-mismatch" || engines[1].Attributes["engineBudget"] != "unreported.none.unknown" ||
		engines[1].Attributes["engineCounts"] != "u1.v0" || engines[1].Attributes["generationEnded"] != "" || engines[1].Attributes["engineUsage"] != "" || engines[1].Attributes["engineTime"] != "" {
		t.Fatalf("tampered event %+v", engines[1])
	}
	doc := Factory(events, Status{}, base.Add(time.Hour))
	if len(doc.Flows) != 1 || len(doc.Flows[0].Engine) != 2 {
		t.Fatalf("flows %+v", doc.Flows)
	}
	a, b := doc.Flows[0].Engine[0], doc.Flows[0].Engine[1]
	if !a.SelfReported || a.WorkItem == "" || a.WorkItem != b.WorkItem || a.Attempt != 1 || a.Status != "valid" || a.ExitKind != "budget_exceeded" || a.BudgetKind != "seconds" || a.LauncherBudget != "steps" || a.BudgetAgreement != "disagree" ||
		!a.Counts.known() || *a.Counts.MCPCalls != 9 || *a.Counts.ModelCalls != 40 || a.Usage == nil || a.Usage.Input != 120000 || a.Time == nil || a.Time.ModelWaitMs != 50000 || a.Revision != "abababababab" {
		t.Fatalf("attempt 1 %+v", a)
	}
	if !b.SelfReported || b.Attempt != 2 || b.Status != "tampered" || b.Reason != "exit-mismatch" || b.BudgetKind != "" || b.LauncherBudget != "none" ||
		b.Counts == nil || b.Counts.Runs != 1 || b.Counts.ModelCalls != nil || b.Counts.known() || b.Usage != nil || b.Time != nil {
		t.Fatalf("attempt 2 %+v", b)
	}
	totals := doc.Engine
	if !totals.SelfReported || totals.Attempts != 2 || totals.WithoutTelemetry != 1 || totals.ByStatus["valid"] != 1 || totals.ByStatus["tampered"] != 1 || totals.Agreement["disagree"] != 1 || totals.Agreement["unknown"] != 1 ||
		*totals.ModelCalls != 40 || *totals.MCPCalls != 9 || *totals.UsageInput != 120000 || *totals.TotalMs != 59000 {
		t.Fatalf("totals %+v", totals)
	}
	raw, err := json.Marshal(doc)
	if err != nil || !strings.Contains(string(raw), `"engine":[{"selfReported":true,"workItem":"`+a.WorkItem+`","attempt":1,`) || !strings.Contains(string(raw), `"engine":{"selfReported":true,"attempts":2,`) {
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
	ok := flowevent.Event{Stage: "execution", Step: "engine", WorkItem: "w-1", Attempt: 1, Attributes: map[string]string{"status": "partial", "reason": "no-line",
		"revision": "ABABABABABAB", "engineExit": "done", "engineBudget": "steps.steps", "engineCounts": "u1.v1.i1.m1.f0.t0.o0.e0.r0.c0.w0", "engineUsage": "p1.c1.x1.b01", "engineTime": "w1.r2.t3"}}
	got, read := engineOf(ok)
	if !read || got.WorkItem != "w-1" || got.Status != "partial" || got.Reason != "no-line" || got.Revision != "" || got.ExitKind != "" || got.LauncherBudget != "" || got.Counts != nil || got.Usage != nil ||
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
	huge := &store.FlowEngine{Status: enginetelemetry.AttemptValid, Runs: 1, ValidRuns: 1, LauncherBudget: "none", BudgetAgreement: "agree", ModelWaitMs: 1<<53 - 1, RunMs: 1<<53 - 1, TotalMs: 1<<53 - 1,
		Iterations: 1<<53 - 1, ModelCalls: 1<<53 - 1}
	a := engineAttributes(huge)
	if _, present := a["engineCounts"]; present {
		t.Error("an oversize counts value was kept")
	}
	if a["engineTime"] != "w9007199254740991.r9007199254740991.t9007199254740991" || a["engineBudget"] != "unreported.none.agree" {
		t.Errorf("%+v", a)
	}
}

// withEngineEvents adds one execution/engine event per execution attempt of
// events: just before the attempt's last execution event (where the
// controller writes it, before the stop or capture), and also one after the
// whole history for an attempt still in flight.
func withEngineEvents(t *testing.T, events []flowevent.Event) []flowevent.Event {
	t.Helper()
	type key struct {
		item    string
		attempt int
	}
	last := map[key]flowevent.Event{}
	var newest time.Time
	for _, e := range events {
		if e.Time.After(newest) {
			newest = e.Time
		}
		if e.Stage == "execution" {
			k := key{e.WorkItem, e.Attempt}
			if prev, ok := last[k]; !ok || !e.Time.Before(prev.Time) {
				last[k] = e
			}
		}
	}
	out := append([]flowevent.Event(nil), events...)
	n := 0
	for k, e := range last {
		at := e.Time.Add(-time.Millisecond)
		if e.Kind != flowevent.KindStoppedSafely && e.Kind != flowevent.KindCompleted && e.Kind != flowevent.KindFailed {
			at = newest.Add(time.Second)
		}
		v := flowevent.Event{Version: flowevent.Version, ID: flowevent.NewID("execution", flowevent.KindProgressed, "engine", k.item, strconv.Itoa(k.attempt)), Time: at,
			Component: flowevent.ComponentOf("execution"), Repository: e.Repository, Issue: e.Issue, WorkItem: k.item, Attempt: k.attempt,
			Stage: "execution", Step: "engine", Kind: flowevent.KindProgressed, Work: flowevent.Classify("execution", "engine"),
			Attributes: map[string]string{"status": "valid", "engineBudget": "steps.none.disagree", "engineCounts": "u1.v1.i3.m3.f1.t4.o2.e1.r1.c1.w0.n1", "engineTime": "w1.r2.t3"}}
		if err := v.Validate(); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
		n++
	}
	if n == 0 {
		t.Fatal("no execution attempt")
	}
	return out
}

// No figure derived from the flow depends on the engine self-reports: the
// factory (outcomes, stations, incidents, lots, funnel, window), the work
// split and the funnel are the same with one engine event per attempt,
// placed before the terminal event or after an attempt still in flight,
// once the engine blocks themselves are blanked.
func TestNoDerivedFigureDependsOnTheEngineSelfReports(t *testing.T) {
	end := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	plain := Synthetic(400, end)
	with := withEngineEvents(t, plain)
	now := end.Add(time.Minute)
	for _, outer := range []bool{false, true} {
		a := FactoryFor(with, Status{}, now, DeriveOptions{OuterLoop: outer})
		b := FactoryFor(plain, Status{}, now, DeriveOptions{OuterLoop: outer})
		if a.Engine.Attempts == 0 {
			t.Fatal("no engine block read")
		}
		a.Engine = FactoryEngineTotals{}
		b.Engine = FactoryEngineTotals{}
		for i := range a.Flows {
			a.Flows[i].Engine = nil
		}
		ra, _ := json.Marshal(a)
		rb, _ := json.Marshal(b)
		if string(ra) != string(rb) {
			t.Fatalf("the factory (outer loop %v) depends on the engine self-reports", outer)
		}
	}
	if wa, wb := Work(with), Work(plain); !reflect.DeepEqual(wa, wb) {
		t.Fatalf("the work split depends on the engine self-reports: %+v vs %+v", wa.Overall, wb.Overall)
	}
	fa, _ := json.Marshal(Funnel(with, Status{}, now, FunnelFilter{}))
	fb, _ := json.Marshal(Funnel(plain, Status{}, now, FunnelFilter{}))
	if string(fa) != string(fb) {
		t.Fatal("the funnel depends on the engine self-reports")
	}
}

// Totals saturate at the self-report bound rather than wrap.
func TestEngineTotalsSaturate(t *testing.T) {
	top := int64(1<<53 - 1)
	totals := newEngineTotals()
	for range 2 {
		totals.add(FactoryEngine{Status: "valid", Counts: &FactoryEngineCounts{Runs: 1, ValidRuns: 1, Iterations: &top, ModelCalls: &top, FailedModelCalls: &top, ToolCalls: &top, ToolOK: &top, ToolErrors: &top,
			ToolRefused: &top, MCPCalls: &top, RefusedWrites: &top, FilesWritten: &top},
			Usage: &FactoryEngineUsage{Input: top, Output: top}, Time: &FactoryEngineTime{ModelWaitMs: top, TotalMs: top}})
	}
	if *totals.ModelCalls != top || *totals.ToolCalls != top || *totals.MCPCalls != top || *totals.UsageInput != top || *totals.UsageOutput != top || *totals.ModelWaitMs != top || *totals.TotalMs != top {
		t.Fatalf("%+v", totals)
	}
}

// A lane whose only retained events are engine self-reports (the hub evicted
// the rest) has no flow: FactoryLane reports it not found, and
// /api/factory?lane= answers 404 instead of failing; the lane with its other
// events still reads, with its engine block.
func TestAnEngineOnlyLaneIsNotFound(t *testing.T) {
	j, base := engineJournal(true)
	events := Derive(j, DeriveOptions{})
	var engines []flowevent.Event
	for _, e := range events {
		if engineEvent(e) {
			engines = append(engines, e)
		}
	}
	if len(engines) == 0 {
		t.Fatal("no engine event")
	}
	lane := engines[0].Lane()
	now := base.Add(time.Hour)
	if _, found := FactoryLane(engines, lane, Status{}, now, DeriveOptions{}); found {
		t.Fatal("an engine-only lane has a flow")
	}
	flow, found := FactoryLane(events, lane, Status{}, now, DeriveOptions{})
	if !found || len(flow.Flow.Engine) != 2 {
		t.Fatalf("the lane did not read: %v %+v", found, flow.Flow.Engine)
	}
	hub := NewHub(1000, "journal")
	hub.Publish(engines)
	hub.SetStatus(Status{Source: "journal", Healthy: true, ObservedAt: now, Window: "24h0m0s"})
	server := httptest.NewServer((&Server{Hub: hub}).Handler())
	defer server.Close()
	resp, err := http.Get(server.URL + "/api/factory?lane=" + url.QueryEscape(lane))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

// launcherStoppedJournal is the first D1 run's lane (issue #1702): attempt 1
// stopped by the launcher after a failed model call (exit 27, no line on
// the pipe), and attempt 2 stopped by the controller before its worker
// exited (stopped-before-exit).
func launcherStoppedJournal() (store.FlowJournal, time.Time) {
	base := time.Date(2026, 12, 24, 6, 19, 0, 0, time.UTC)
	first := store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a71", Attempt: 1, Repository: "example/app"}
	second := first
	second.Attempt = 2
	stopped := 27
	rows := []store.FlowExecution{
		{ID: "execution-1", FlowLink: first, State: "stopped", StopReason: "worker-failed", Phase: "start-ready", ExitCode: &stopped, CreatedAt: base, UpdatedAt: base.Add(7 * time.Minute),
			Engine: &store.FlowEngine{WorkerExitCode: 27, Status: "unavailable", Reason: "no-line", Runs: 1, LauncherBudget: "none", BudgetAgreement: "unknown", ObservedAt: base.Add(7 * time.Minute)}},
		{ID: "execution-2", FlowLink: second, State: "stopped", StopReason: "execution-tool-publish", Phase: "start-ready", CreatedAt: base.Add(8 * time.Minute), UpdatedAt: base.Add(34 * time.Minute),
			Engine: &store.FlowEngine{Status: "unavailable", Reason: store.EngineMetricsStoppedBeforeExit, LauncherBudget: "none", BudgetAgreement: "unknown", ObservedAt: base.Add(34 * time.Minute)}},
	}
	return store.FlowJournal{ObservedAt: base.Add(time.Hour), Executions: rows}, base
}

// Attempts without telemetry are counted as such, never as zeros (issue
// #1702): a launcher-stopped attempt shows its runs, null counts and the
// launcher's own end; an attempt stopped before its worker exited shows no
// counts and no launcher budget; the totals count both as attempts without
// telemetry, by launcher end, and their sums are null, not zero.
func TestAttemptsWithoutTelemetryAreUnknownNeverZero(t *testing.T) {
	j, base := launcherStoppedJournal()
	events := Derive(j, DeriveOptions{})
	var engines []flowevent.Event
	for _, e := range events {
		if engineEvent(e) {
			if err := e.Validate(); err != nil {
				t.Fatal(err)
			}
			engines = append(engines, e)
		}
	}
	if len(engines) != 2 {
		t.Fatalf("engine events %+v", engines)
	}
	if want := map[string]string{"status": "unavailable", "reason": "no-line", "engineBudget": "unreported.none.unknown", "engineCounts": "u1.v0", "generationEnded": "model-failure"}; !reflect.DeepEqual(engines[0].Attributes, want) {
		t.Fatalf("launcher-stopped event %+v", engines[0].Attributes)
	}
	if want := map[string]string{"status": "unavailable", "reason": "stopped-before-exit"}; !reflect.DeepEqual(engines[1].Attributes, want) {
		t.Fatalf("stopped-before-exit event %+v", engines[1].Attributes)
	}
	doc := Factory(events, Status{}, base.Add(time.Hour))
	if len(doc.Flows) != 1 || len(doc.Flows[0].Engine) != 2 {
		t.Fatalf("flows %+v", doc.Flows)
	}
	a, b := doc.Flows[0].Engine[0], doc.Flows[0].Engine[1]
	if a.Counts == nil || a.Counts.Runs != 1 || a.Counts.ValidRuns != 0 || a.Counts.ModelCalls != nil || a.Counts.ToolCalls != nil || a.LauncherEnd != "model-failure" ||
		a.LauncherBudget != "none" || a.Usage != nil || a.Time != nil {
		t.Fatalf("attempt 1 %+v", a)
	}
	if b.Counts != nil || b.Reason != "stopped-before-exit" || b.LauncherBudget != "" || b.BudgetAgreement != "" || b.LauncherEnd != "" || b.Usage != nil || b.Time != nil {
		t.Fatalf("attempt 2 %+v", b)
	}
	totals := doc.Engine
	if totals.Attempts != 2 || totals.WithoutTelemetry != 2 || totals.ByStatus["unavailable"] != 2 || totals.ByLauncherEnd["model-failure"] != 1 || totals.ByLauncherEnd["stopped-before-exit"] != 1 ||
		totals.ModelCalls != nil || totals.ToolCalls != nil || totals.MCPCalls != nil || totals.UsageInput != nil || totals.UsageOutput != nil || totals.ModelWaitMs != nil || totals.TotalMs != nil {
		t.Fatalf("totals %+v", totals)
	}
	m := totals.Efficiency.Metrics
	if m.Attempts != 2 || m.WithoutTelemetry != 2 || m.ToolCallEfficiency.Denominator != 0 || m.ToolCallEfficiency.Unavailable != 2 ||
		m.BudgetExhaustionRate.Denominator != 1 || m.BudgetExhaustionRate.Unavailable != 1 || m.UsagePerDeliveredChange.Value != nil {
		t.Fatalf("efficiency %+v", m)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"counts":{"runs":1,"validRuns":0,"iterations":null,"modelCalls":null,`, `"launcherEnd":"model-failure"`, `"withoutTelemetry":2,`, `"modelCalls":null,"toolCalls":null`} {
		if !strings.Contains(string(raw), want) {
			t.Fatal("factory document lacks", want)
		}
	}
	for _, forbidden := range []string{`"modelCalls":0`, `"toolCalls":0`, `"iterations":0`, `"usageInput":0`} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatal("factory document shows a zero for unknown counts:", forbidden)
		}
	}
	// With one valid attempt beside them, the sums are that attempt's alone.
	valid, _ := engineJournal(true)
	j.Executions = append(j.Executions, valid.Executions[0])
	j.Executions[2].FlowLink.Attempt = 3
	j.Executions[2].FlowLink.WorkItem = j.Executions[0].FlowLink.WorkItem
	doc = Factory(Derive(j, DeriveOptions{}), Status{}, base.Add(time.Hour))
	if totals := doc.Engine; totals.Attempts != 3 || totals.WithoutTelemetry != 2 || totals.ModelCalls == nil || *totals.ModelCalls != 40 || *totals.UsageInput != 120000 {
		t.Fatalf("mixed totals %+v", totals)
	}
}

// A recorded event in the full counts form without a valid run (written
// before #1702) reads as runs only: its zeros are not data. A partial
// attempt keeps all eight attributes and never gets a ninth.
func TestRecordedZeroCountsReadAsUnknown(t *testing.T) {
	old := flowevent.Event{Stage: "execution", Step: "engine", WorkItem: "w-1", Attempt: 1, Attributes: map[string]string{"status": "unavailable", "reason": "no-line",
		"engineBudget": "unreported.none.unknown", "engineCounts": "u1.v0.i0.m0.f0.t0.o0.e0.r0.c0.w0.n0", "engineUsage": "p0.c0.x0.b0", "engineTime": "w0.r0.t0"}}
	got, read := engineOf(old)
	if !read || got.Counts == nil || got.Counts.Runs != 1 || got.Counts.ModelCalls != nil || got.Usage != nil || got.Time != nil || got.telemetryKnown() {
		t.Fatalf("%+v", got)
	}
	for _, raw := range []string{"u1.v1", "u1.v0.i0", "u1", "v0", "u1.v00"} {
		bad := old
		bad.Attributes = map[string]string{"status": "unavailable", "engineCounts": raw}
		if got, _ := engineOf(bad); got.Counts != nil {
			t.Errorf("read counts %q as %+v", raw, got.Counts)
		}
	}
	partial := &store.FlowEngine{WorkerExitCode: 25, Status: enginetelemetry.AttemptPartial, Reason: "no-line", Runs: 2, ValidRuns: 1, EngineRevision: strings.Repeat("ab", 20), ExitKind: "success",
		BudgetKind: "none", LauncherBudget: "steps", BudgetAgreement: "disagree", Iterations: 1, ModelCalls: 1, ModelWaitMs: 1, RunMs: 2, TotalMs: 3}
	if a := engineAttributes(partial); len(a) != flowevent.MaxAttributes || a["generationEnded"] != "" || a["engineCounts"] == "" {
		t.Fatalf("partial attributes %+v", a)
	}
	for code, want := range map[int]string{0: "", 10: "", 22: "", 25: "step-budget", 26: "time-budget", 23: "livelock", 27: "model-failure", 28: "unbuilt-final-edit"} {
		e := &store.FlowEngine{WorkerExitCode: code, Status: "unavailable", Reason: "no-line", Runs: 1, LauncherBudget: "none", BudgetAgreement: "unknown"}
		a := engineAttributes(e)
		if a["generationEnded"] != want || a["engineCounts"] != "u1.v0" {
			t.Errorf("exit %d: %+v", code, a)
		}
		ev := flowevent.Event{Stage: "execution", Step: "engine", WorkItem: "w-1", Attempt: 1, Attributes: a}
		if got, _ := engineOf(ev); got.LauncherEnd != want {
			t.Errorf("exit %d read as %q", code, got.LauncherEnd)
		}
	}
}

// An attempt whose counts are absent (malformed, or stopped before its
// worker exited) adds nothing to any total, its usage and time included: it
// is one attempt without telemetry.
func TestAnAttemptWithoutCountsAddsNothing(t *testing.T) {
	totals := newEngineTotals()
	totals.add(FactoryEngine{Status: "valid", Usage: &FactoryEngineUsage{Input: 5, Output: 5}, Time: &FactoryEngineTime{ModelWaitMs: 1, TotalMs: 2}})
	totals.add(FactoryEngine{Status: "unavailable", Counts: &FactoryEngineCounts{Runs: 1}, LauncherEnd: "time-budget"})
	if totals.Attempts != 2 || totals.WithoutTelemetry != 2 || totals.ByLauncherEnd["time-budget"] != 1 || len(totals.ByLauncherEnd) != 1 ||
		totals.UsageInput != nil || totals.ModelWaitMs != nil || totals.ModelCalls != nil {
		t.Fatalf("%+v", totals)
	}
}
