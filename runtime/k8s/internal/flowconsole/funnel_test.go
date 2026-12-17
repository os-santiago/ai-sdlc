package flowconsole

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/nochange"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// The evaluation battery's reports (tools/evaluation/funnel.py) read the
// same stages, early stations, already-satisfied signals and class table
// from tools/evaluation/funnel_classes.json, and both map its shared
// examples alike (test_funnel.py runs them in Python): the two never drift.
func TestFunnelClassTableParity(t *testing.T) {
	raw, err := os.ReadFile("../../../../tools/evaluation/funnel_classes.json")
	if err != nil {
		t.Fatal(err)
	}
	var table struct {
		Stages              []string      `json:"stages"`
		EarlyStations       []string      `json:"earlyStations"`
		SatisfiedCauses     []string      `json:"satisfiedCauses"`
		SatisfiedStations   []string      `json:"satisfiedStations"`
		UnconfirmedNoChange []string      `json:"unconfirmedNoChange"`
		AuthorDecisions     []string      `json:"authorDecisions"`
		Classes             []FunnelClass `json:"classes"`
		Examples            []struct {
			Category, Station, Cause, NoChange string
			GenerationStarted                  bool
			Class, Phase                       string
		} `json:"examples"`
	}
	if err := json.Unmarshal(raw, &table); err != nil {
		t.Fatal(err)
	}
	for name, pair := range map[string][2]any{
		"stages":              {table.Stages, FunnelStages},
		"earlyStations":       {table.EarlyStations, FunnelEarlyStations},
		"satisfiedCauses":     {table.SatisfiedCauses, FunnelSatisfiedCauses},
		"satisfiedStations":   {table.SatisfiedStations, FunnelSatisfiedStations},
		"unconfirmedNoChange": {table.UnconfirmedNoChange, FunnelUnconfirmedNoChange},
		"authorDecisions":     {table.AuthorDecisions, FunnelAuthorDecisions},
		"classes":             {table.Classes, FunnelClasses},
	} {
		if !reflect.DeepEqual(pair[0], pair[1]) {
			t.Errorf("funnel_classes.json %s %v, console %v", name, pair[0], pair[1])
		}
	}
	// The shared examples map the same way here and in funnel.py.
	if len(table.Examples) == 0 {
		t.Fatal("no shared examples")
	}
	for _, x := range table.Examples {
		if class, phase := funnelClassOf(x.Category, x.Station, x.Cause, x.NoChange, x.GenerationStarted); class != x.Class || phase != x.Phase {
			t.Errorf("example %+v: %s %s", x, class, phase)
		}
	}
	seen := map[string]bool{}
	for _, c := range FunnelClasses {
		if seen[c.Class] || !flowevent.IsName(c.Class) || (c.Phase != PhaseEarly && c.Phase != PhaseLate && c.Phase != PhaseEither) {
			t.Errorf("class %+v", c)
		}
		seen[c.Class] = true
	}
	if FunnelClasses[len(FunnelClasses)-1].Class != StopOther {
		t.Error("other is not the last class")
	}
}

// The mapping is a closed table: every station and signal, early against
// late, the explicit already-satisfied signals and the explicit other.
func TestFunnelClassOfMapping(t *testing.T) {
	cases := []struct {
		category, station, cause, noChange string
		started                            bool
		class, phase                       string
	}{
		{"admission-refused", "admission", "rejected", "", false, StopAdmissionRefused, PhaseEarly},
		{"intake-refused", "intake", "unknown", "", false, StopAdmissionRefused, PhaseEarly},
		// An admission refusal is early even when an earlier revision of the
		// same cycle generated.
		{"admission-refused", "admission", "rejected", "", true, StopAdmissionRefused, PhaseEarly},
		// A future criteria probe (#1337) slots in without a schema change.
		{"probe-refused", "probe", "unmet", "", false, StopProbeRefused, PhaseEarly},
		// Until a criteria probe joins FunnelSatisfiedStations, its stop is
		// a refusal whatever its cause says.
		{"probe-stopped", "probe", "already-satisfied", "", false, StopProbeRefused, PhaseEarly},
		// already-satisfied is a signal only where verification decides it.
		{"review-refused", "review", "already-satisfied", "", true, StopReviewRejected, PhaseLate},
		{"admission-refused", "admission", "already-satisfied", "", false, StopAdmissionRefused, PhaseEarly},
		{"publication-refused", "publication", "already-satisfied", "", true, StopPublicationRefused, PhaseLate},
		{"repair-stopped", "repair", "already-satisfied", "", true, StopRepairStopped, PhaseLate},
		{"generation-stopped", "generation", "already-satisfied", "", true, StopGenerationStopped, PhaseLate},
		{"merge-refused", "merge", "generation-no-change", "baseline-tests-pass", true, StopMergeRefused, PhaseLate},
		{"generation-stopped", "generation", "expired", "", false, StopNotStarted, PhaseEarly},
		// Verification acts on a candidate: generation ran, even when the
		// window no longer retains the execution.
		{"verification-stopped", "verification", "expired", "", false, StopVerificationRefused, PhaseLate},
		{"verification-stopped", "verification", "already-satisfied", "", false, StopAlreadySatisfied, PhaseLate},
		{"generation-stopped", "generation", "generation-no-change", "model-gave-up", true, StopGenerationNoChange, PhaseLate},
		{"generation-stopped", "generation", "generation-no-change", "", true, StopGenerationNoChange, PhaseLate},
		// Baseline tests passing does not show the requirement is met: an
		// unresolved late stop of its own, never already-satisfied.
		{"generation-stopped", "generation", "generation-no-change", "baseline-tests-pass", true, StopBaselineUnconfirmed, PhaseLate},
		{"generation-stopped", "generation", "repair-no-change", "baseline-tests-pass", true, StopGenerationStopped, PhaseLate},
		{"generation-refused", "generation", "capture-denied-path", "", true, StopGenerationStopped, PhaseLate},
		{"verification-refused", "verification", "regression", "", true, StopVerificationRefused, PhaseLate},
		{"verification-stopped", "verification", "already-satisfied", "", true, StopAlreadySatisfied, PhaseLate},
		// Issue #1337: an unconfirmed already-satisfied stop (the reviewer
		// disputed, was uncertain or was not asked) with new-tests evidence
		// stops at verification as no-failing-test, without repair:
		// unresolved, never already-satisfied. With modified-files evidence
		// it keeps its repair, as before decide/v12, and is counted where
		// repair ends.
		{"verification-refused", "verification", "no-failing-test", "", true, StopVerificationRefused, PhaseLate},
		{"repair-refused", "repair", "terminal-rejection", "", true, StopRepairStopped, PhaseLate},
		{"repair-stopped", "repair", "exhausted", "", true, StopRepairStopped, PhaseLate},
		{"review-refused", "review", "request-changes", "", true, StopReviewRejected, PhaseLate},
		{"review-refused", "review", "criterion-conflict", "", true, StopCriterionConflict, PhaseLate},
		{"publication-refused", "publication", "delta-too-large", "", true, StopPublicationRefused, PhaseLate},
		{"external-review-stopped", "external-review", "expired", "", true, StopMergeRefused, PhaseLate},
		{"merge-refused", "merge", "required-check-failed", "", true, StopMergeRefused, PhaseLate},
		// Issue #1358: a platform stop after the infrastructure re-run.
		{"merge-stopped", "merge", "required-check-infra", "", true, StopRequiredCheckInfra, PhaseLate},
		{"external-review-stopped", "external-review", "required-check-infra", "", true, StopMergeRefused, PhaseLate},
		{CategoryQuarantined, "publication", "unresolved-effect", "", true, StopQuarantined, PhaseLate},
		{CategoryQuarantined, "admission", "unresolved-effect", "", false, StopQuarantined, PhaseEarly},
		{CategoryUnclassified, "verification", "unknown", "", true, StopOther, PhaseLate},
		{"build-refused", "build", "unknown", "", true, StopOther, PhaseLate},
	}
	for _, c := range cases {
		class, phase := funnelClassOf(c.category, c.station, c.cause, c.noChange, c.started)
		if class != c.class || phase != c.phase {
			t.Errorf("%+v: %s %s", c, class, phase)
		}
	}
}

// withNoChange sets the no-change diagnostic attribute (issue #1331) on the
// builder's newest event; the event contract admits it from that change on.
func withNoChange(b *fb, cause string) *fb {
	e := &b.events[len(b.events)-1]
	attributes := map[string]string{}
	for k, v := range e.Attributes {
		attributes[k] = v
	}
	attributes[AttributeNoChange] = cause
	e.Attributes = attributes
	return b
}

// funnelFixture is one flow per class the events can produce, plus a
// delivered and an in-progress flow, each 30 minutes after the previous.
func funnelFixture(t *testing.T) []flowevent.Event {
	F, S, C := flowevent.KindFailed, flowevent.KindStoppedSafely, flowevent.KindCompleted
	builds := []func(b *fb){
		// 1 delivered
		func(b *fb) { b.admitted().stage(1, "execution", C, "").delivered(1) },
		// 2 admission-refused (early)
		func(b *fb) {
			b.add(0, 0, "intake", "observed", C, "").add(time.Second, 0, "admission", "decision", F, "rejected", "decision", "rejected", "risk", "critical")
		},
		// 3 not-started (early): the queued execution expired unclaimed
		func(b *fb) {
			b.admitted().add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "").
				add(time.Hour, 1, "execution", "stop", S, "expired", "reason", "expired")
		},
		// 4 generation-no-change, the generator gave up
		func(b *fb) {
			withNoChange(b.admitted().stage(1, "execution", S, "generation-no-change", "reason", "worker-exit", "exitCode", "10"), "model-gave-up")
		},
		// 5 baseline-passes-unconfirmed: baseline tests pass at the source
		// revision, the requirement is not shown to be met
		func(b *fb) {
			withNoChange(b.admitted().stage(1, "execution", S, "generation-no-change", "reason", "worker-exit", "exitCode", "10"), "baseline-tests-pass")
		},
		// 6 generation-stopped
		func(b *fb) {
			b.admitted().stage(1, "execution", S, "worker-exit-22", "reason", "uncertain", "exitCode", "22")
		},
		// 7 verification-refused
		func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", F, "comparison-failed", "reason", "comparison-failed", "decision", "regression")
		},
		// 8 already-satisfied: verification decision (#1100)
		func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", S, "comparison-failed", "decision", project.AlreadySatisfied)
		},
		// 9 repair-stopped
		func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", F, "comparison-failed", "decision", "candidate-failed").
				add(time.Minute, 1, "verification", "repair", S, "exhausted", "repair", "verification", "status", "exhausted")
		},
		// 10 review-rejected
		func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", C, "").stage(1, "review", F, "request-changes", "reason", "request-changes")
		},
		// 11 criterion-conflict (#1022)
		func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", C, "").stage(1, "review", F, "criterion-conflict", "reason", "criterion-conflict")
		},
		// 12 publication-refused
		func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", C, "").stage(1, "review", C, "").stage(1, "publication", F, "delta-too-large", "reason", "delta-too-large")
		},
		// 13 merge-refused
		func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", C, "").stage(1, "review", C, "").stage(1, "publication", C, "").
				stage(1, "merge", F, "required-check-failed", "reason", "required-check-failed")
		},
		// 14 quarantined
		func(b *fb) {
			b.admitted().stage(1, "execution", C, "").stage(1, "verification", C, "").stage(1, "review", C, "").stage(1, "publication", S, "uncertain", "reason", "uncertain").
				add(0, 1, "publication", "pull-request", flowevent.KindQuarantined, "unresolved-effect", "reason", "uncertain")
		},
		// 15 other: a stop at a step that is no stage's terminal step
		func(b *fb) {
			b.admitted().stage(1, "execution", C, "").add(time.Minute, 1, "verification", "tests", F, "")
		},
		// 16 in progress
		func(b *fb) {
			b.admitted().add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "").add(time.Second, 1, "execution", "claim", flowevent.KindStarted, "")
		},
	}
	var events []flowevent.Event
	for i, build := range builds {
		b := newFB(t, i+1)
		b.at = b.at.Add(time.Duration(i) * 30 * time.Minute)
		build(b)
		events = append(events, b.events...)
	}
	return events
}

func funnelStop(t *testing.T, f FactoryFunnel, class string) FunnelStopSummary {
	t.Helper()
	for _, s := range f.Stops {
		if s.Class == class {
			return s
		}
	}
	t.Fatal("no class", class)
	return FunnelStopSummary{}
}

func TestFunnelClassifiesEveryStopFromEvents(t *testing.T) {
	events := funnelFixture(t)
	doc := Factory(events, Status{}, time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC))
	want := map[int][3]string{
		1: {"", "", FunnelDelivered}, 2: {StopAdmissionRefused, PhaseEarly, ""}, 3: {StopNotStarted, PhaseEarly, FunnelAdmitted},
		4: {StopGenerationNoChange, PhaseLate, FunnelAdmitted}, 5: {StopBaselineUnconfirmed, PhaseLate, FunnelAdmitted},
		6: {StopGenerationStopped, PhaseLate, FunnelAdmitted}, 7: {StopVerificationRefused, PhaseLate, FunnelGenerated},
		8: {StopAlreadySatisfied, PhaseLate, FunnelGenerated}, 9: {StopRepairStopped, PhaseLate, FunnelGenerated},
		10: {StopReviewRejected, PhaseLate, FunnelVerified}, 11: {StopCriterionConflict, PhaseLate, FunnelVerified},
		12: {StopPublicationRefused, PhaseLate, FunnelReviewed}, 13: {StopMergeRefused, PhaseLate, FunnelReviewed},
		14: {StopQuarantined, PhaseLate, FunnelReviewed}, 15: {StopOther, PhaseLate, FunnelGenerated}, 16: {"", "", FunnelAdmitted},
	}
	for issue, w := range want {
		f := flowOf(t, doc, issue)
		v := f.Funnel
		if v == nil || v.Class != w[0] || v.Phase != w[1] || v.Reached != w[2] {
			t.Errorf("#%d %s/%s: %+v", issue, f.Category, f.Cause, v)
			continue
		}
		if v.Resolved != (issue == 1 || issue == 8) {
			t.Errorf("#%d resolved %v", issue, v.Resolved)
		}
		// The cost is the wall time from dispatch (the flow's first event)
		// to the event that decided it; a flow in progress has none.
		if issue == 16 {
			if v.CostMs != nil {
				t.Errorf("#%d in progress has a cost", issue)
			}
		} else if v.CostMs == nil || *v.CostMs != f.Decided.Time.Sub(f.First).Milliseconds() || !v.Dispatched.Equal(f.First) {
			t.Errorf("#%d cost %v dispatched %v first %v decided %v", issue, v.CostMs, v.Dispatched, f.First, f.Decided.Time)
		}
	}
	if d := flowOf(t, doc, 4).Funnel.Detail; d != "model-gave-up" {
		t.Error("no-change detail", d)
	}

	total := doc.Funnel.Total
	if total.Dispatched != 16 || total.Delivered != 1 || total.AlreadySatisfied != 1 || total.InProgress != 1 || total.Decided != 15 || total.Stopped != 13 {
		t.Fatalf("totals %+v", total)
	}
	if *total.Rate != 2.0/16 || *total.DecidedRate != 2.0/15 || total.EarlyStops != 2 || total.LateStops != 11 || *total.EarlyShare != 2.0/13 {
		t.Fatalf("rates %+v", total)
	}
	if len(total.Stops) != len(FunnelClasses) {
		t.Fatal("every class is listed", total.Stops)
	}
	for _, s := range total.Stops {
		n := 1
		switch s.Class {
		case StopProbeRefused, StopRepositoryNotReady, StopRequiredCheckInfra:
			n = 0
		}
		if s.Count != n || s.Early+s.Late != n {
			t.Errorf("class %+v", s)
		}
	}
	satisfied := funnelStop(t, total, StopAlreadySatisfied)
	if len(satisfied.Causes) != 1 || satisfied.Causes[0] != (FunnelCause{Cause: "already-satisfied", Count: 1}) {
		t.Fatal("already-satisfied causes", satisfied.Causes)
	}
	if u := funnelStop(t, total, StopBaselineUnconfirmed); u.Resolved || len(u.Causes) != 1 ||
		u.Causes[0] != (FunnelCause{Cause: "generation-no-change", Detail: "baseline-tests-pass", Count: 1}) {
		t.Fatal("baseline-passes-unconfirmed", u)
	}
	notStarted := funnelStop(t, total, StopNotStarted)
	if notStarted.Early != 1 || notStarted.CostP50Ms == nil || *notStarted.CostP50Ms != notStarted.CostTotalMs || total.EarlyCostMs == 0 {
		t.Fatalf("not-started %+v early cost %d", notStarted, total.EarlyCostMs)
	}
	if p := funnelStop(t, total, StopProbeRefused); p.CostP50Ms != nil || p.CostP90Ms != nil || len(p.Causes) != 0 {
		t.Fatalf("an empty class has no percentiles: %+v", p)
	}
	stages := map[string]int{}
	for _, s := range total.Stages {
		stages[s.Stage] = s.Reached
	}
	// 15 admitted (every flow but the admission refusal), no probe ran, 10
	// generated (7 to 15 and the delivery), 6 verified (10 to 14 and 1), 4
	// reviewed (12, 13, 14 and 1), 1 merged and delivered.
	if !reflect.DeepEqual(stages, map[string]int{FunnelAdmitted: 15, FunnelProbed: 0, FunnelGenerated: 10, FunnelVerified: 6, FunnelReviewed: 4, FunnelMerged: 1, FunnelDelivered: 1}) {
		t.Fatal("stages", stages)
	}
	if len(doc.Funnel.Repositories) != 1 || doc.Funnel.Repositories[0].Repository != "example-org/service" || doc.Funnel.Repositories[0].Dispatched != 16 {
		t.Fatalf("repositories %+v", doc.Funnel.Repositories)
	}
}

// The window admits flows by their dispatch time, from inclusive and to
// exclusive, and a repository filter keeps only that repository's flows.
func TestFunnelWindowBounds(t *testing.T) {
	events := funnelFixture(t)
	other := newFB(t, 99)
	other.admitted().stage(1, "execution", C(), "").delivered(1)
	for _, e := range other.events {
		e.Repository = "example-org/other"
		e.ID = flowevent.NewID("funnel-other", e.ID)
		events = append(events, e)
	}
	now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { t := base.Add(d); return &t }
	cases := []struct {
		filter                FunnelFilter
		dispatched, delivered int
	}{
		{FunnelFilter{}, 17, 2},
		{FunnelFilter{Repository: "example-org/service"}, 16, 1},
		{FunnelFilter{Repository: "example-org/other"}, 1, 1},
		{FunnelFilter{Repository: "example-org/none"}, 0, 0},
		// Flows 1 and 99 are dispatched at base, flow n at base+(n-1)*30m.
		{FunnelFilter{From: at(0), To: at(30 * time.Minute)}, 2, 2},
		{FunnelFilter{From: at(30 * time.Minute), To: at(time.Hour)}, 1, 0},
		{FunnelFilter{From: at(time.Nanosecond)}, 15, 0},
		{FunnelFilter{To: at(time.Nanosecond)}, 2, 2},
		{FunnelFilter{From: at(15 * 30 * time.Minute)}, 1, 0},
		{FunnelFilter{From: at(16 * 30 * time.Minute)}, 0, 0},
	}
	for _, c := range cases {
		doc := Funnel(events, Status{Source: "fixture"}, now, c.filter)
		if doc.Version != FunnelVersion || doc.Funnel.Dispatched != c.dispatched || doc.Funnel.Delivered != c.delivered || doc.Funnel.Repository != c.filter.Repository {
			t.Errorf("%+v: %+v", c.filter, doc.Funnel)
		}
		if doc.Window.Events != len(events) || doc.Window.Source != "fixture" {
			t.Errorf("window %+v", doc.Window)
		}
	}
	empty := Funnel(events, Status{}, now, FunnelFilter{Repository: "example-org/none"})
	if empty.Funnel.Rate != nil || empty.Funnel.DecidedRate != nil || empty.Funnel.EarlyShare != nil {
		t.Fatalf("an empty funnel has no rates: %+v", empty.Funnel)
	}
	// The funnel of /api/funnel without a filter is /api/factory's total.
	all := Funnel(events, Status{}, now, FunnelFilter{})
	if !reflect.DeepEqual(all.Funnel, Factory(events, Status{}, now).Funnel.Total) {
		t.Fatal("the unfiltered funnel differs from the factory's total")
	}
}

// A reopened issue starts a new cycle: its funnel counts from the work that
// started again, not from the first delivery.
func TestFunnelCountsTheCurrentCycle(t *testing.T) {
	b := newFB(t, 7).admitted().stage(1, "execution", C(), "").delivered(1)
	b.add(time.Hour, 0, "intake", "observed", C(), "").add(time.Second, 0, "admission", "decision", flowevent.KindFailed, "rejected", "decision", "rejected", "risk", "critical")
	f := classifyOne(t, b)
	v := f.Funnel
	if f.Outcome != OutcomeFailed || v.Class != StopAdmissionRefused || v.Phase != PhaseEarly || v.Reached != "" || *v.CostMs != time.Second.Milliseconds() {
		t.Fatalf("%+v %+v", f, v)
	}
}

// From the journal: the console derives the events of an admission
// refusal, a verification already satisfied and an execution expired before
// its claim from store rows, and the funnel classes them.
func TestFunnelFromJournalRows(t *testing.T) {
	base := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	stopped := base.Add(4 * time.Minute)
	done := base.Add(6 * time.Second)
	satisfied := store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 1, Repository: "example/app"}
	j := store.FlowJournal{ObservedAt: base.Add(time.Hour),
		Admissions: []store.FlowAdmission{{Repository: "example/app", Issue: 5, Decision: "rejected", Risk: "high", CreatedAt: base, UpdatedAt: base.Add(2 * time.Second)}},
		Verifications: []store.FlowVerdict{{ID: "satisfied", FlowLink: satisfied, State: "failed", Reason: "comparison-failed", Cleanup: "complete", CreatedAt: base,
			ExpiresAt: base.Add(30 * time.Minute), Candidate: "execution-satisfied", StoppedAt: &stopped, Decision: project.AlreadySatisfied}},
		VerificationEffects: []store.FlowEffect{{Parent: "satisfied", Kind: "tests", CreatedAt: base.Add(time.Second), CompletedAt: &done}},
	}
	events := Derive(j, DeriveOptions{})
	doc := Factory(events, Status{Source: "journal"}, j.ObservedAt)
	classes := map[string]FactoryFlowFunnel{}
	for _, f := range doc.Flows {
		if f.Funnel != nil {
			classes[f.Lane] = *f.Funnel
		}
	}
	if v := classes["example/app#5"]; v.Class != StopAdmissionRefused || v.Phase != PhaseEarly || v.Resolved {
		t.Fatalf("admission refusal %+v (%+v)", v, classes)
	}
	var found bool
	for lane, v := range classes {
		if lane != "example/app#5" {
			found = true
			// No execution of the work item is retained, but verification
			// acts on a generated candidate: late.
			if v.Class != StopAlreadySatisfied || !v.Resolved || v.Phase != PhaseLate {
				t.Fatalf("%s %+v", lane, v)
			}
		}
	}
	if !found || doc.Funnel.Total.AlreadySatisfied != 1 || doc.Funnel.Total.EarlyStops != 1 {
		t.Fatalf("%+v", doc.Funnel.Total)
	}
}

// The committed live fixture: every flow has a funnel view, the funnel's
// counts match the factory yield, and its two verification refusals are
// late.
func TestFunnelLiveFixture(t *testing.T) {
	doc := Factory(loadFactoryFixture(t), Status{Source: "journal"}, liveFactoryNow)
	total := doc.Funnel.Total
	if total.Dispatched != doc.Yield.Flows || total.Delivered != doc.Yield.Delivered || total.Decided != doc.Yield.Terminal ||
		total.Stopped+total.AlreadySatisfied != doc.Yield.Failed {
		t.Fatalf("funnel %+v yield %+v", total, doc.Yield)
	}
	for _, f := range doc.Flows {
		if f.Funnel == nil || (f.Outcome == OutcomeFailed && f.Funnel.Phase != PhaseLate) {
			t.Fatalf("%s %+v", f.Lane, f.Funnel)
		}
	}
	if total.LateStops != 2 || total.EarlyStops != 0 || *total.EarlyShare != 0 {
		t.Fatalf("%+v", total)
	}
}

func TestFunnelEndpoint(t *testing.T) {
	hub := NewHub(1000, "fixture")
	hub.Publish(funnelFixture(t))
	hub.SetStatus(Status{Source: "fixture", Healthy: true, ObservedAt: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)})
	server := httptest.NewServer((&Server{Hub: hub}).Handler())
	defer server.Close()
	get := func(query string) (int, string) {
		resp, err := http.Get(server.URL + "/api/funnel" + query)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	code, body := get("?repository=example-org/service&from=" + url.QueryEscape("2026-12-01T00:30:00Z") + "&to=" + url.QueryEscape("2026-12-01T01:30:00+00:00"))
	var doc FunnelDocument
	if code != http.StatusOK || json.Unmarshal([]byte(body), &doc) != nil {
		t.Fatal(code, body)
	}
	if doc.Version != FunnelVersion || doc.Funnel.Dispatched != 2 || doc.Filter.Repository != "example-org/service" || doc.Filter.From == nil || doc.Filter.To == nil {
		t.Fatalf("%+v", doc)
	}
	if code, _ := get(""); code != http.StatusOK {
		t.Fatal("unfiltered", code)
	}
	for _, query := range []string{"?repository=Example/App", "?repository=a", "?from=yesterday", "?to=2026-12-01", "?from=2026-12-02T00:00:00Z&to=2026-12-01T00:00:00Z",
		"?from=2026-12-01T00:00:00Z&to=2026-12-01T00:00:00Z", "?repository=a/b&repository=c/d", "?lane=x"} {
		if code, _ := get(query); code != http.StatusBadRequest {
			t.Errorf("%s: %d", query, code)
		}
	}
}

// A late generation failure whose claim fell out of the retained window is
// never classed early: the stop's own event shows generation ran (model
// calls, exit code, worker exit), and a cycle that does not open with
// intake, admission or planning began before the window.
func TestFunnelTruncatedClaimIsLate(t *testing.T) {
	S := flowevent.KindStoppedSafely
	only := newFB(t, 61).add(0, 1, "execution", "stop", S, "worker-exit-22", "reason", "uncertain", "exitCode", "22", "modelCalls", "17")
	if v := classifyOne(t, only).Funnel; v.Class != StopGenerationStopped || v.Phase != PhaseLate {
		t.Fatalf("only the stop retained: %+v", v)
	}
	// The cycle opened in the window and no claim is retained, but the stop
	// made model calls.
	calls := newFB(t, 62).admitted().add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "").
		add(time.Hour, 1, "execution", "stop", S, "uncertain", "reason", "uncertain", "modelCalls", "3")
	if v := classifyOne(t, calls).Funnel; v.Class != StopGenerationStopped || v.Phase != PhaseLate {
		t.Fatalf("model calls: %+v", v)
	}
	// A stop without evidence in a cycle that began before the window.
	truncated := newFB(t, 63).add(0, 1, "execution", "queued", flowevent.KindWaiting, "").
		add(time.Hour, 1, "execution", "stop", S, "expired", "reason", "expired")
	if v := classifyOne(t, truncated).Funnel; v.Class != StopGenerationStopped || v.Phase != PhaseLate {
		t.Fatalf("truncated cycle: %+v", v)
	}
	// Admitted in the window, queued and expired unclaimed: not started.
	unclaimed := newFB(t, 64).admitted().add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "").
		add(time.Hour, 1, "execution", "stop", S, "expired", "reason", "expired", "modelCalls", "0")
	if v := classifyOne(t, unclaimed).Funnel; v.Class != StopNotStarted || v.Phase != PhaseEarly {
		t.Fatalf("unclaimed: %+v", v)
	}
}

// A revision dispatched again after an earlier attempt stopped is a new
// dispatch: a review refusal followed 72 h later by an admission refusal
// is an early admission refusal costing the second dispatch's time only,
// with none of the first attempt's stages.
func TestFunnelRedispatchAfterAStop(t *testing.T) {
	b := newFB(t, 71).admitted().stage(1, "execution", C(), "").stage(1, "verification", C(), "").
		stage(1, "review", flowevent.KindFailed, "request-changes", "reason", "request-changes")
	b.add(72*time.Hour, 0, "intake", "observed", C(), "")
	intake := b.at
	b.add(time.Second, 0, "admission", "decision", flowevent.KindFailed, "rejected", "decision", "rejected", "risk", "high")
	f := classifyOne(t, b)
	v := f.Funnel
	if f.Station != "admission" || v.Class != StopAdmissionRefused || v.Phase != PhaseEarly || v.Reached != "" ||
		!v.Dispatched.Equal(intake) || *v.CostMs != time.Second.Milliseconds() {
		t.Fatalf("%+v %+v", f, v)
	}
}

// The journal's real no-change diagnostic (#1331): an initial generation
// that proposed no change while the baseline tests pass at its source
// revision is baseline-passes-unconfirmed, late and unresolved; another
// cause stays
// generation-no-change with its cause as detail.
func TestFunnelReadsTheJournalNoChangeDiagnostic(t *testing.T) {
	counts := "t7.p1.f0.n12.r8.l2.s2.q0.e0.b0.h0.o0.x0.d0"
	for cause, class := range map[string]string{nochange.BaselineTestsPass: StopBaselineUnconfirmed, nochange.ModelGaveUp: StopGenerationNoChange} {
		j, _ := noChangeJournal(1, cause, counts)
		doc := Factory(Derive(j, DeriveOptions{}), Status{Source: "journal"}, j.ObservedAt)
		f := failedFlow(t, doc)
		if v := f.Funnel; v == nil || v.Class != class || v.Phase != PhaseLate || v.Detail != cause || v.Resolved != (class == StopAlreadySatisfied) {
			t.Fatalf("%s: %+v %+v", cause, f, f.Funnel)
		}
	}
}

// N2: an admission decision between a work item's claim and its stop opens
// a new cycle, but the stop's own work item was claimed before it: the stop
// is late, never not-started, even without an exit code.
func TestFunnelClaimBeforeANewAdmissionIsStarted(t *testing.T) {
	b := newFB(t, 81).admitted().add(time.Second, 1, "execution", "queued", flowevent.KindWaiting, "").
		add(10*time.Second, 1, "execution", "claim", flowevent.KindStarted, "").
		add(time.Minute, 0, "admission", "decision", C(), "", "decision", "accepted").
		add(time.Minute, 1, "execution", "stop", flowevent.KindStoppedSafely, "uncertain", "reason", "uncertain")
	if v := classifyOne(t, b).Funnel; v.Class != StopGenerationStopped || v.Phase != PhaseLate {
		t.Fatalf("%+v", v)
	}
}

// N3: a revision dispatched again through planning only, without a new
// admission decision, joins the earlier attempt: its dispatch, stages and
// cost include the first attempt (errs toward late and costlier).
func TestFunnelRedispatchThroughPlanningJoinsTheAttempts(t *testing.T) {
	b := newFB(t, 82).admitted()
	first := b.events[0].Time
	b.stage(1, "execution", C(), "").stage(1, "verification", C(), "").
		stage(1, "review", flowevent.KindFailed, "request-changes", "reason", "request-changes").
		add(72*time.Hour, 2, "planning", "work-item", C(), "").
		stage(2, "execution", flowevent.KindStoppedSafely, "worker-exit-22", "reason", "uncertain", "exitCode", "22")
	f := classifyOne(t, b)
	v := f.Funnel
	if v.Class != StopGenerationStopped || v.Phase != PhaseLate || !v.Dispatched.Equal(first) || v.Reached != FunnelVerified ||
		*v.CostMs != f.Decided.Time.Sub(first).Milliseconds() {
		t.Fatalf("%+v %+v", f, v)
	}
}

// Issue #1337: the verifier records the already-satisfied decision only on
// the independent reviewer's explicit confirmation; an unconfirmed one
// (disagreed, uncertain, or no reviewer) is recorded as the
// "no-failing-test" refusal. The funnel therefore counts a confirmed stop
// as resolved and an unconfirmed one as an unresolved verification refusal,
// from the same journal rows it reads for every verification stop.
func TestFunnelCountsOnlyAConfirmedAlreadySatisfiedAsResolved(t *testing.T) {
	base := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	stopped := base.Add(4 * time.Minute)
	for decision, want := range map[string]struct {
		class    string
		resolved bool
	}{
		project.AlreadySatisfied: {StopAlreadySatisfied, true},
		"no-failing-test":        {StopVerificationRefused, false},
	} {
		link := store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 1, Repository: "example/app"}
		j := store.FlowJournal{ObservedAt: base.Add(time.Hour),
			Verifications: []store.FlowVerdict{{ID: "v", FlowLink: link, State: "failed", Reason: "comparison-failed", Cleanup: "complete", CreatedAt: base,
				ExpiresAt: base.Add(30 * time.Minute), Candidate: "execution-v", StoppedAt: &stopped, Decision: decision}},
		}
		doc := Factory(Derive(j, DeriveOptions{}), Status{Source: "journal"}, j.ObservedAt)
		var got *FactoryFlowFunnel
		for _, f := range doc.Flows {
			if f.Funnel != nil {
				got = f.Funnel
			}
		}
		if got == nil || got.Class != want.class || got.Resolved != want.resolved || got.Phase != PhaseLate {
			t.Fatalf("%s: %+v", decision, got)
		}
		if (doc.Funnel.Total.AlreadySatisfied == 1) != want.resolved {
			t.Fatalf("%s: %+v", decision, doc.Funnel.Total)
		}
	}
}
