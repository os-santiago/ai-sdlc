package flowconsole

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

// effCounts are an attempt's counts as engineOf reads them: without a valid
// run only the runs (the other counts unknown).
func effCounts(runs, valid, model, failed, calls, ok, errs, refused int64) *FactoryEngineCounts {
	if valid == 0 {
		return &FactoryEngineCounts{Runs: runs}
	}
	return &FactoryEngineCounts{Runs: runs, ValidRuns: valid, Iterations: n64(model), ModelCalls: n64(model), FailedModelCalls: n64(failed), ToolCalls: n64(calls), ToolOK: n64(ok),
		ToolErrors: n64(errs), ToolRefused: n64(refused), MCPCalls: n64(0), RefusedWrites: n64(0), FilesWritten: n64(0)}
}

func n64(v int64) *int64 { return &v }

func effRate(unit string, n, d int64, unavailable int) FactoryEngineRate {
	r := FactoryEngineRate{Unit: unit, Numerator: n, Denominator: d, Unavailable: unavailable}
	if d > 0 {
		v := float64(n) / float64(d)
		r.Value = &v
	}
	return r
}

func float(v float64) *float64 { return &v }

// The panel's rates have exact numerators, denominators and unavailable
// counts. An attempt without counts, with self-contradictory counts or
// without a valid run is not counted for tool calls; usage over only some
// runs, or absent, makes the flow's usage unknown (a lower bound); a time
// split without a run or whose wait exceeds the run has no share. The
// figures are compared with literal expectations, not recomputed.
func TestEngineEfficiencyRatesAreExact(t *testing.T) {
	rev := "0123456789ab"
	flows := []FactoryFlow{
		// Delivered: two attempts, both with usage over every run.
		{Lane: "a", Outcome: OutcomeDelivered, Engine: []FactoryEngine{
			{Attempt: 1, Status: "valid", Revision: rev, ExitKind: "budget_exceeded", LauncherBudget: "steps", Counts: effCounts(1, 1, 10, 1, 20, 15, 3, 2),
				Usage: &FactoryEngineUsage{Input: 1000, Output: 100}, Time: &FactoryEngineTime{ModelWaitMs: 500, RunMs: 1000, TotalMs: 1100}},
			{Attempt: 2, Status: "valid", Revision: rev, ExitKind: "success", LauncherBudget: "none", Counts: effCounts(1, 1, 5, 0, 10, 10, 0, 0),
				Usage: &FactoryEngineUsage{Input: 400, Output: 40}, Time: &FactoryEngineTime{ModelWaitMs: 250, RunMs: 1000, TotalMs: 1000}},
		}},
		// Failed: a partial attempt (usage over one run of two), a no-change
		// exit on the seconds budget.
		{Lane: "b", Outcome: OutcomeFailed, Engine: []FactoryEngine{
			{Attempt: 1, Status: "partial", Revision: rev, ExitKind: "no_changes", LauncherBudget: "seconds", Counts: effCounts(2, 1, 4, 0, 4, 1, 3, 0),
				Usage: &FactoryEngineUsage{Input: 60, Output: 6}, Time: &FactoryEngineTime{ModelWaitMs: 750, RunMs: 1000, TotalMs: 1000}},
		}},
		// In progress: self-contradictory counts (ok+err+refused != calls), a
		// wait longer than the run, no exit kind, no launcher budget.
		{Lane: "c", Outcome: OutcomeInProgress, Engine: []FactoryEngine{
			{Attempt: 1, Status: "valid", Revision: rev, Counts: effCounts(1, 1, 1, 0, 1000000, 1000000, 0, 1),
				Usage: &FactoryEngineUsage{Input: 7, Output: 0}, Time: &FactoryEngineTime{ModelWaitMs: 2000, RunMs: 1000, TotalMs: 2000}},
			// No valid run: its zeros (and any usage or time) are not counted.
			{Attempt: 2, Status: "tampered", Reason: "exit-mismatch", Revision: rev, LauncherBudget: "none", Counts: effCounts(1, 0, 0, 0, 0, 0, 0, 0),
				Usage: &FactoryEngineUsage{Input: 999, Output: 999}, Time: &FactoryEngineTime{ModelWaitMs: 1, RunMs: 2, TotalMs: 3}},
			// A run of 0 ms has no share.
			{Attempt: 3, Status: "valid", Revision: rev, Counts: effCounts(1, 1, 1, 2, 0, 0, 0, 0), Time: &FactoryEngineTime{ModelWaitMs: 0, RunMs: 0, TotalMs: 0}},
		}},
	}
	got := engineEfficiency(flows)
	want := FactoryEngineMetrics{
		Flows: 3, Delivered: 1, Attempts: 6,
		// c2 has no valid run: the one attempt without telemetry (c1 and c3
		// have a valid run whose counts contradict themselves).
		WithoutTelemetry: 1,
		// Counted: a1 (15/20), a2 (10/10), b1 (1/4). c1 contradicts itself,
		// c2 has no valid run, c3 has more failed than model calls.
		ToolCallEfficiency: effRate("tool call", 26, 34, 3),
		BudgetExhaustionRate: FactoryEngineBudget{
			FactoryEngineRate: effRate("attempt", 2, 4, 2),
			ByKind:            FactoryEngineBudgetKinds{Steps: effRate("attempt", 1, 4, 2), Seconds: effRate("attempt", 1, 4, 2)},
		},
		NoChangeRate: effRate("attempt", 1, 3, 3),
		// 1100 + 440 + 66 + 7 over 1 delivered flow; b (partial) and c
		// (attempts without usage) are unknown.
		UsagePerDeliveredChange: effRate("input+output units per delivered flow", 1613, 1, 2),
		// Shares 0.5, 0.25, 0.75 (c1 and c3 have none, c2 has no valid run).
		ModelWaitShare: FactoryEngineShare{Unit: "attempt", Median: float(0.5), Samples: 3, Unavailable: 3},
	}
	if !reflect.DeepEqual(got.Metrics, want) {
		a, _ := json.Marshal(got.Metrics)
		b, _ := json.Marshal(want)
		t.Fatalf("metrics\n got %s\nwant %s", a, b)
	}
	if len(got.ByRevision) != 1 || got.ByRevision[0].Revision != rev || !reflect.DeepEqual(got.ByRevision[0].Metrics, want) {
		t.Fatalf("by revision %+v", got.ByRevision)
	}
	if got.Version != "ai-sdlc.flow-factory.engine-efficiency/v1" || !got.SelfReported {
		t.Fatalf("version %q self-reported %v", got.Version, got.SelfReported)
	}
}

// Each consistency clause on its own makes an attempt's counts unavailable,
// and the engine's saturated sum is consistent.
func TestEngineEfficiencyRefusesEachContradiction(t *testing.T) {
	top := int64(1<<53 - 1)
	for name, c := range map[string]*FactoryEngineCounts{
		"calls above the parts":       effCounts(1, 1, 1, 0, 3, 1, 1, 0),
		"calls below the parts":       effCounts(1, 1, 1, 0, 1, 1, 1, 0),
		"refused not in the calls":    effCounts(1, 1, 1, 0, 2, 1, 1, 1),
		"more valid runs than runs":   effCounts(1, 2, 1, 0, 2, 1, 1, 0),
		"more failed than model call": effCounts(1, 1, 1, 2, 2, 1, 1, 0),
	} {
		got := engineEfficiency([]FactoryFlow{{Engine: []FactoryEngine{{Status: "valid", Counts: c}}}}).Metrics.ToolCallEfficiency
		if got.Denominator != 0 || got.Unavailable != 1 || got.Value != nil {
			t.Errorf("%s: counted %+v", name, got)
		}
	}
	saturated := effCounts(1, 1, 1, 0, top, top, top, 0)
	if got := engineEfficiency([]FactoryFlow{{Engine: []FactoryEngine{{Status: "valid", Counts: saturated}}}}).Metrics.ToolCallEfficiency; got.Denominator != top || got.Unavailable != 0 {
		t.Errorf("saturated counts not counted: %+v", got)
	}
}

// The median is the nearest-rank one: the middle value for an odd count, the
// lower middle for an even count.
func TestEngineEfficiencyMedianShare(t *testing.T) {
	flow := func(waits ...int64) FactoryFlow {
		var f FactoryFlow
		for _, w := range waits {
			f.Engine = append(f.Engine, FactoryEngine{Status: "valid", Time: &FactoryEngineTime{ModelWaitMs: w, RunMs: 100}})
		}
		return f
	}
	for _, c := range []struct {
		waits []int64
		want  float64
	}{{[]int64{80, 20, 40, 60}, 0.4}, {[]int64{100}, 1}, {[]int64{0, 90, 10}, 0.1}, {[]int64{30, 10}, 0.1}} {
		got := engineEfficiency([]FactoryFlow{flow(c.waits...)}).Metrics.ModelWaitShare
		if got.Median == nil || *got.Median != c.want || got.Samples != len(c.waits) {
			t.Errorf("%v: %+v", c.waits, got)
		}
	}
}

// Without engine data the panel is still served, empty: no flows gives an
// empty breakdown, and flows without a block are one none group whose usage
// rate is unknown (null), not zero, although flows were delivered.
func TestEngineEfficiencyIsEmptySafe(t *testing.T) {
	empty := engineEfficiency(nil)
	raw, err := json.Marshal(empty)
	if err != nil || !strings.Contains(string(raw), `"byRevision":[]`) || empty.Metrics.ModelWaitShare.Median != nil || empty.Metrics.ToolCallEfficiency.Value != nil ||
		empty.Metrics.UsagePerDeliveredChange.Value != nil || empty.Metrics.NoChangeRate.Value != nil || empty.Metrics.BudgetExhaustionRate.Value != nil {
		t.Fatalf("empty panel %s %v", raw, err)
	}
	if totals := newEngineTotals(); !reflect.DeepEqual(totals.Efficiency, empty) {
		t.Fatalf("fresh totals %+v", totals.Efficiency)
	}
	plain := engineEfficiency([]FactoryFlow{{Outcome: OutcomeDelivered, Path: []string{"intake", "admission", "generation", "merge"}}, {Outcome: OutcomeFailed, Path: []string{"intake", "generation"}}})
	m := plain.Metrics
	if m.Flows != 2 || m.Delivered != 1 || m.Attempts != 0 || m.UsagePerDeliveredChange.Value != nil || m.UsagePerDeliveredChange.Denominator != 1 || m.UsagePerDeliveredChange.Unavailable != 2 ||
		m.ToolCallEfficiency.Value != nil || m.ModelWaitShare.Median != nil {
		t.Fatalf("no-block metrics %+v", m)
	}
	if len(plain.ByRevision) != 1 || plain.ByRevision[0].Revision != "none" || !reflect.DeepEqual(plain.ByRevision[0].Metrics, m) {
		t.Fatalf("no-block breakdown %+v", plain.ByRevision)
	}
	// A console fixture without any engine event serves the empty panel.
	doc := Factory(Synthetic(5, time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)), Status{}, time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC))
	e := doc.Engine.Efficiency
	if e.Version != EngineEfficiencyVersion || e.Metrics.Attempts != 0 || e.Metrics.Flows != doc.Yield.Flows || len(e.ByRevision) != 1 || e.ByRevision[0].Revision != "none" {
		t.Fatalf("synthetic panel %+v", e)
	}
}

// Revision groups: named revisions by flow count then name, at most
// MaxEngineRevisions, the rest merged into other; then mixed, unknown and
// none. Group figures add up to the total.
func TestEngineEfficiencyRevisionGroups(t *testing.T) {
	var flows []FactoryFlow
	block := func(rev string) FactoryEngine {
		return FactoryEngine{Status: "valid", Revision: rev, LauncherBudget: "none", Counts: effCounts(1, 1, 1, 0, 2, 1, 1, 0), Time: &FactoryEngineTime{ModelWaitMs: 1, RunMs: 4},
			Usage: &FactoryEngineUsage{Input: 3, Output: 2}}
	}
	// Revisions 0x00..0x11 have one flow each, except 0x03 and 0x11 with
	// two, and a flow reporting cccccccccccc beside an empty revision counts
	// for cccccccccccc: 19 named revisions.
	for i := range 18 {
		rev := fmt.Sprintf("%012x", i)
		n := 1
		if i == 17 || i == 3 {
			n = 2
		}
		for range n {
			flows = append(flows, FactoryFlow{Engine: []FactoryEngine{block(rev)}})
		}
	}
	flows = append(flows,
		FactoryFlow{Engine: []FactoryEngine{block("aaaaaaaaaaaa"), block("bbbbbbbbbbbb")}},
		FactoryFlow{Engine: []FactoryEngine{block(""), block("")}},
		FactoryFlow{Engine: []FactoryEngine{block(""), block("cccccccccccc")}},
		FactoryFlow{},
	)
	got := engineEfficiency(flows)
	var names []string
	for _, g := range got.ByRevision {
		names = append(names, g.Revision)
	}
	want := []string{"000000000003", "000000000011"}
	for i := range 16 {
		if i != 3 {
			want = append(want, fmt.Sprintf("%012x", i))
		}
	}
	// The 16 slots: 03 and 11 (two flows), then 00..0e without 03 by name;
	// 0f, 10 and cccccccccccc are merged into other.
	want = append(want[:16], "other", "mixed", "unknown", "none")
	if !slices.Equal(names, want) {
		t.Fatalf("groups %v\nwant %v", names, want)
	}
	other := got.ByRevision[16].Metrics
	// The cccccccccccc flow has two attempts.
	if other.Flows != 3 || other.Attempts != 4 || other.ToolCallEfficiency.Denominator != 8 || other.ToolCallEfficiency.Numerator != 4 || other.ModelWaitShare.Samples != 4 ||
		other.UsagePerDeliveredChange.Numerator != 20 || other.UsagePerDeliveredChange.Unavailable != 0 {
		t.Fatalf("other %+v", other)
	}
	var flowsSum, attempts int
	var calls int64
	for _, g := range got.ByRevision {
		flowsSum += g.Metrics.Flows
		attempts += g.Metrics.Attempts
		calls += g.Metrics.ToolCallEfficiency.Denominator
	}
	if flowsSum != got.Metrics.Flows || attempts != got.Metrics.Attempts || calls != got.Metrics.ToolCallEfficiency.Denominator || got.Metrics.Flows != len(flows) {
		t.Fatalf("groups do not add up: %d %d %d vs %+v", flowsSum, attempts, calls, got.Metrics)
	}
}

// A flow without a block leaves its usage unknown when it started an
// execution (a station at or past generation on its path, also on a lane the
// hub truncated) or when its path is empty (unknown); only a flow whose path
// shows it never ran the engine (refused at admission, already satisfied,
// still in intake) has no usage to miss (issues #1698, #1702).
func TestEngineEfficiencyUsageUnknownOnlyForFlowsThatRan(t *testing.T) {
	ran := FactoryEngine{Status: "valid", Counts: effCounts(1, 1, 1, 0, 0, 0, 0, 0), Usage: &FactoryEngineUsage{Input: 10, Output: 1}}
	flows := []FactoryFlow{
		{Outcome: OutcomeDelivered, Path: []string{"intake", "admission", "generation", "merge"}, Engine: []FactoryEngine{ran}},
		// Never ran: not counted.
		{Outcome: OutcomeFailed, Path: []string{"intake", "admission"}},
		{Outcome: OutcomeInProgress, Path: []string{"intake"}},
		// Ran, or unknown: counted.
		{Outcome: OutcomeDelivered, Path: []string{"intake", "admission", "merge"}},
		{Outcome: OutcomeInProgress},
		{Outcome: OutcomeFailed, Path: []string{"intake", "admission", "generation"}},
		{Outcome: OutcomeFailed, Path: []string{"repair", "generation", "verification"}},
		{Outcome: OutcomeFailed, Path: []string{"verification", "review"}},
	}
	got := engineEfficiency(flows).Metrics.UsagePerDeliveredChange
	want := effRate("input+output units per delivered flow", 11, 2, 5)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v want %+v", got, want)
	}
	for station, ran := range map[string]bool{"": false, "intake": false, "admission": false, "generation": true, "repair": true, "verification": true,
		"review": true, "publication": true, "external-review": true, "merge": true} {
		if ranEngineStation(station) != ran {
			t.Errorf("station %q ran %v", station, !ran)
		}
	}
}

// Usage sums saturate at the self-report bound.
func TestEngineEfficiencyUsageSaturates(t *testing.T) {
	top := int64(1<<53 - 1)
	f := FactoryFlow{Outcome: OutcomeDelivered, Engine: []FactoryEngine{
		{Status: "valid", Usage: &FactoryEngineUsage{Input: top, Output: top}},
		{Status: "valid", Usage: &FactoryEngineUsage{Input: top, Output: 1}},
	}}
	if got := engineEfficiency([]FactoryFlow{f}).Metrics.UsagePerDeliveredChange; got.Numerator != top || got.Denominator != 1 {
		t.Fatalf("%+v", got)
	}
}

// jsonKeys lists every object key path of a JSON value, sorted.
func jsonKeys(prefix string, v any, out *[]string) {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			*out = append(*out, prefix+k)
			jsonKeys(prefix+k+".", val, out)
		}
	case []any:
		for _, val := range x {
			jsonKeys(prefix+"[].", val, out)
		}
	}
}

// Through /api/factory: the panel is served in engine.efficiency over every
// flow of the window (before the flow list is bounded), with exactly the
// reviewed fields (a frozen literal list, so a new field, raw per-run or
// per-step data included, fails here until reviewed), and no flow figure
// depends on it (TestNoDerivedFigureDependsOnTheEngineSelfReports blanks
// the whole engine block).
func TestEngineEfficiencyIsServedWithTheReviewedFieldsOnly(t *testing.T) {
	end := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	events := withEngineEvents(t, Synthetic(400, end))
	doc := FactoryFor(events, Status{}, end.Add(time.Minute), DeriveOptions{})
	e := doc.Engine.Efficiency
	if e.Metrics.Flows != doc.Yield.Flows || e.Metrics.Delivered != doc.Yield.Delivered || e.Metrics.Attempts != doc.Engine.Attempts || e.Metrics.Attempts == 0 {
		t.Fatalf("panel %+v yield %+v attempts %d", e.Metrics, doc.Yield, doc.Engine.Attempts)
	}
	// withEngineEvents writes t4.o2.e1.r1 and w1.r2 on every attempt.
	if m := e.Metrics; m.ToolCallEfficiency.Numerator != int64(2*m.Attempts) || m.ToolCallEfficiency.Denominator != int64(4*m.Attempts) || m.ModelWaitShare.Median == nil || *m.ModelWaitShare.Median != 0.5 ||
		m.BudgetExhaustionRate.Denominator != int64(m.Attempts) || m.BudgetExhaustionRate.Numerator != 0 || m.NoChangeRate.Unavailable != m.Attempts || m.UsagePerDeliveredChange.Value != nil {
		t.Fatalf("panel metrics %+v", m)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var served struct {
		Engine struct {
			Efficiency map[string]any `json:"efficiency"`
		} `json:"engine"`
	}
	if err := json.Unmarshal(raw, &served); err != nil {
		t.Fatal(err)
	}
	var keys []string
	jsonKeys("", map[string]any(served.Engine.Efficiency), &keys)
	sort.Strings(keys)
	keys = slices.Compact(keys)
	rate := func(p string) []string {
		return []string{p, p + ".denominator", p + ".numerator", p + ".unavailable", p + ".unit", p + ".value"}
	}
	metrics := func(p string) []string {
		out := []string{p, p + ".attempts", p + ".delivered", p + ".flows", p + ".withoutTelemetry",
			p + ".modelWaitShare", p + ".modelWaitShare.median", p + ".modelWaitShare.samples", p + ".modelWaitShare.unavailable", p + ".modelWaitShare.unit"}
		out = append(out, rate(p+".budgetExhaustionRate")...)
		out = append(out, p+".budgetExhaustionRate.byKind")
		out = append(out, rate(p+".budgetExhaustionRate.byKind.seconds")...)
		out = append(out, rate(p+".budgetExhaustionRate.byKind.steps")...)
		out = append(out, rate(p+".noChangeRate")...)
		out = append(out, rate(p+".toolCallEfficiency")...)
		out = append(out, rate(p+".usagePerDeliveredChange")...)
		return out
	}
	want := []string{"byRevision", "byRevision.[].revision", "selfReported", "version"}
	want = append(want, metrics("byRevision.[].metrics")...)
	want = append(want, metrics("metrics")...)
	sort.Strings(want)
	if !slices.Equal(keys, want) {
		t.Fatalf("served panel fields\n got %v\nwant %v", keys, want)
	}
}

// Like the funnel, the panel counts every flow of the window, not only the
// MaxFactoryFlows the document lists.
func TestEngineEfficiencyCountsEveryFlowBeforeTheBound(t *testing.T) {
	end := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	events := withEngineEvents(t, Synthetic(MaxFactoryFlows+20, end))
	doc := FactoryFor(events, Status{}, end.Add(time.Minute), DeriveOptions{})
	if len(doc.Flows) != MaxFactoryFlows || doc.Yield.Flows <= MaxFactoryFlows {
		t.Fatalf("fixture lists %d of %d flows", len(doc.Flows), doc.Yield.Flows)
	}
	if m := doc.Engine.Efficiency.Metrics; m.Flows != doc.Yield.Flows || m.Attempts != doc.Engine.Attempts {
		t.Fatalf("panel counted %d flows, %d attempts; window %d flows, %d attempts", m.Flows, m.Attempts, doc.Yield.Flows, doc.Engine.Attempts)
	}
}
