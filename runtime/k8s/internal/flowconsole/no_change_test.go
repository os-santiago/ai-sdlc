package flowconsole

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/nochange"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

func noChangeJournal(attempt int, cause, counts string) (store.FlowJournal, time.Time) {
	base := time.Date(2026, 12, 16, 8, 20, 0, 0, time.UTC)
	ten := candidate.NoChangeExitCode
	return store.FlowJournal{
		ObservedAt: base.Add(time.Hour),
		Executions: []store.FlowExecution{{ID: "execution-original", FlowLink: store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a31", Attempt: attempt, Repository: "example/app"},
			State: "stopped", StopReason: "uncertain", ExitCode: &ten, CreatedAt: base, UpdatedAt: base.Add(5 * time.Minute),
			NoChangeCause: cause, NoChangeCounts: counts}},
	}, base
}

func stopEvent(t *testing.T, events []flowevent.Event) flowevent.Event {
	t.Helper()
	for _, e := range events {
		if e.Stage == "execution" && e.Step == "stop" {
			if err := e.Validate(); err != nil {
				t.Fatal(err)
			}
			return e
		}
	}
	t.Fatal("no stop event")
	return flowevent.Event{}
}

func failedFlow(t *testing.T, doc FactoryDocument) FactoryFlow {
	t.Helper()
	for _, f := range doc.Flows {
		if f.Outcome == OutcomeFailed {
			return f
		}
	}
	t.Fatalf("no failed flow: %+v", doc.Flows)
	return FactoryFlow{}
}

// A generation-no-change stop carries its stored no-change diagnostic
// (issue #1331) as the noChange and noChangeCounts attributes, and
// /api/factory shows it on the failed flow and its generating milestone;
// the failure group stays category generation-stopped, cause
// generation-no-change.
func TestFactoryShowsTheNoChangeDiagnostic(t *testing.T) {
	j, base := noChangeJournal(1, nochange.ModelGaveUp, "t7.p0.f0.n12.r8.l2.s2.q0.e0.b0.h0.o0.x0.d0")
	events := Derive(j, DeriveOptions{})
	stop := stopEvent(t, events)
	if stop.Diagnostic != candidate.GenerationNoChangeStage || stop.Attributes["noChange"] != nochange.ModelGaveUp || stop.Attributes["noChangeCounts"] != "t7.p0.f0.n12.r8.l2.s2.q0.e0.b0.h0.o0.x0.d0" {
		t.Fatalf("stop %+v", stop)
	}
	doc := Factory(events, Status{}, base.Add(time.Hour))
	f := failedFlow(t, doc)
	if f.Category != "generation-stopped" || f.Cause != candidate.GenerationNoChangeStage || f.NoChange == nil {
		t.Fatalf("flow %+v", f)
	}
	want := FactoryNoChange{Cause: nochange.ModelGaveUp, Counts: "t7.p0.f0.n12.r8.l2.s2.q0.e0.b0.h0.o0.x0.d0",
		Summary: "model-gave-up: 7 turns, 12 tool calls (8 read_file, 2 list_dir, 2 search_text), 0 writes"}
	if *f.NoChange != want {
		t.Fatalf("no-change %+v", *f.NoChange)
	}
	if m := milestoneOf(t, f, MilestoneGenerating); m.Trace != "no change, "+want.Summary {
		t.Fatalf("milestone %+v", m)
	}
	if len(doc.Failures) != 1 || doc.Failures[0] != (FactoryFailure{Category: "generation-stopped", Station: "generation", Cause: candidate.GenerationNoChangeStage, Count: 1}) {
		t.Fatalf("failures %+v", doc.Failures)
	}
	raw, err := json.Marshal(f)
	if err != nil || !strings.Contains(string(raw), `"noChange":{"cause":"model-gave-up","counts":"t7.p0.f0.n12.r8.l2.s2.q0.e0.b0.h0.o0.x0.d0","summary":`) {
		t.Fatal("factory JSON", string(raw), err)
	}
}

// Each cause reaches the factory unchanged.
func TestFactoryShowsEveryNoChangeCause(t *testing.T) {
	for _, cause := range nochange.Causes {
		j, base := noChangeJournal(1, cause, "t3.p0.f0.n-")
		f := failedFlow(t, Factory(Derive(j, DeriveOptions{}), Status{}, base.Add(time.Hour)))
		if f.NoChange == nil || f.NoChange.Cause != cause || f.NoChange.Summary != cause+": 3 turns, tool calls unknown" {
			t.Fatalf("%s: %+v", cause, f.NoChange)
		}
	}
}

// A requirement the baseline's tests already pass (quarkus-super-heroes#87)
// reads as such in the factory, with its tool runs.
func TestFactoryShowsABaselineTestsPassDiagnostic(t *testing.T) {
	j, base := noChangeJournal(1, nochange.BaselineTestsPass, "t9.p1.f0.n4.r2.l0.s1.q0.e0.b1.h0.o0.x0.d0")
	f := failedFlow(t, Factory(Derive(j, DeriveOptions{}), Status{}, base.Add(time.Hour)))
	want := "baseline-tests-pass: 9 turns, 1 passed on baseline, 0 not passed, 4 tool calls (2 read_file, 1 search_text, 1 build tools), 0 writes"
	if f.NoChange == nil || f.NoChange.Cause != nochange.BaselineTestsPass || f.NoChange.Summary != want {
		t.Fatalf("%+v", f.NoChange)
	}
}

// No diagnostic is shown for a stop without one (an older journal), with an
// unknown cause or malformed counts, or for an exit 10 that is not an
// initial generation's; the stop itself reads as before.
func TestFactoryOmitsAMissingOrInvalidNoChangeDiagnostic(t *testing.T) {
	for name, c := range map[string]struct {
		attempt       int
		cause, counts string
	}{
		"older journal":         {1, "", ""},
		"unknown cause":         {1, "gave-up", "t3.p0.f0.n-"},
		"model text cause":      {1, "the model refused", "t3.p0.f0.n-"},
		"malformed counts":      {1, nochange.Other, "t3.p0.f0.n2.r1"},
		"cause without counts":  {1, nochange.Other, ""},
		"later attempt":         {2, nochange.ModelGaveUp, "t3.p0.f0.n-"},
		"counts beyond a value": {1, nochange.Other, "t3.p0.f0.n1.r1.l0.s0.q0.e0.b0.h0.o0.x0.d0" + strings.Repeat("0", 40)},
	} {
		j, base := noChangeJournal(c.attempt, c.cause, c.counts)
		events := Derive(j, DeriveOptions{})
		stop := stopEvent(t, events)
		if _, ok := stop.Attributes["noChange"]; ok {
			t.Fatalf("%s: attribute %+v", name, stop.Attributes)
		}
		if _, ok := stop.Attributes["noChangeCounts"]; ok {
			t.Fatalf("%s: attribute %+v", name, stop.Attributes)
		}
		f := failedFlow(t, Factory(events, Status{}, base.Add(time.Hour)))
		if f.NoChange != nil {
			t.Fatalf("%s: %+v", name, f.NoChange)
		}
		wantCause := candidate.GenerationNoChangeStage
		if c.attempt != 1 {
			wantCause = "worker-exit-10"
		}
		if f.Cause != wantCause {
			t.Fatalf("%s: cause %s", name, f.Cause)
		}
		if m := milestoneOf(t, f, MilestoneGenerating); strings.HasPrefix(m.Trace, "no change") {
			t.Fatalf("%s: milestone %+v", name, m)
		}
	}
	// A recorded event whose attributes were altered is not shown either.
	j, base := noChangeJournal(1, nochange.ModelGaveUp, "t3.p0.f0.n-")
	events := Derive(j, DeriveOptions{})
	for i := range events {
		if events[i].Step == "stop" {
			events[i].Attributes["noChangeCounts"] = "t3.p0.f0.n2"
		}
	}
	if f := failedFlow(t, Factory(events, Status{}, base.Add(time.Hour))); f.NoChange != nil {
		t.Fatalf("altered event shown: %+v", f.NoChange)
	}
}
