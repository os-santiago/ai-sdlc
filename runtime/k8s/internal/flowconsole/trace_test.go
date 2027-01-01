package flowconsole

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// A captured candidate's stored step trace becomes its event's trace
// attribute (enumerated counts only); a missing or malformed trace is
// omitted.
func TestCandidateEventCarriesTheStepTraceCounts(t *testing.T) {
	base := time.Date(2026, 12, 3, 4, 0, 0, 0, time.UTC)
	item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b"
	changes, calls := 1, 3
	captured := base.Add(time.Minute)
	execution := func(id, trace string) store.FlowExecution {
		return store.FlowExecution{ID: id, FlowLink: store.FlowLink{WorkItem: item, Attempt: 1, Repository: "example/app"}, State: "stopped", StopReason: "candidate-captured",
			CreatedAt: base, UpdatedAt: captured, ExpiresAt: base.Add(time.Hour), Changes: &changes, ModelCalls: &calls, CandidateAt: &captured, Trace: trace}
	}
	j := store.FlowJournal{ObservedAt: base.Add(time.Hour), Executions: []store.FlowExecution{
		execution("execution-1", "3:1:rk12ef10ek11"), execution("execution-2", ""), execution("execution-3", "3:1:src/Private.java"),
	}}
	seen := map[string]string{}
	for _, e := range Derive(j, DeriveOptions{}) {
		if e.Stage == "execution" && e.Step == "candidate" {
			if err := e.Validate(); err != nil {
				t.Fatal(err)
			}
			seen[e.ID] = e.Attributes["trace"]
		}
	}
	traced := 0
	for _, trace := range seen {
		switch trace {
		case "n3.r1.l0.s0.q0.e2t1.b0.h0.o0.x1":
			traced++
		case "":
		default:
			t.Fatal("trace attribute", trace)
		}
	}
	if len(seen) != 3 || traced != 1 {
		t.Fatal("candidate events", seen)
	}
}

// The generating milestone shows the summary line of the lineage head's
// newest candidate trace; a later attempt without one shows none.
func TestGeneratingMilestoneShowsTheTraceSummary(t *testing.T) {
	b := newFB(t, 974).admitted().stage(1, "execution", C(), "", "changes", "1", "trace", "n35.r22.l0.s6.q0.e5t0.b0.h0.o2.x2")
	f := flowWith(t, b.events, false)
	if m := milestoneOf(t, f, MilestoneGenerating); m.Trace != "35 steps: 22 read, 6 search, 5 edit (0 test files), 0 build_test, 2 other, 2 errors" {
		t.Fatalf("%+v", m)
	}
	for _, m := range f.Milestones {
		if m.Name != MilestoneGenerating && m.Trace != "" {
			t.Fatalf("trace on %+v", m)
		}
	}
	b.stage(1, "verification", flowevent.KindFailed, "comparison-failed", "decision", "no-test-change").
		add(time.Minute, 1, "verification", "repair", flowevent.KindProgressed, "", "repair", "verification", "status", "forwarded").
		add(time.Second, 2, "execution", "attempt", flowevent.KindRetried, "", "previousAttempt", "1", "repair", "verification").
		stage(2, "execution", C(), "", "changes", "2")
	if m := milestoneOf(t, flowWith(t, b.events, false), MilestoneGenerating); m.Trace != "" || m.Attempt != 2 {
		t.Fatalf("%+v", m)
	}
	// An attribute outside the grammar shows nothing.
	c := newFB(t, 975).admitted().stage(1, "execution", C(), "", "trace", "n1.r2.l0.s0.q0.e0t0.b0.h0.o0.x0")
	if m := milestoneOf(t, flowWith(t, c.events, false), MilestoneGenerating); m.Trace != "" {
		t.Fatalf("%+v", m)
	}
}

// A captured candidate whose generation was exported after a nonzero exit
// names how it ended (#1023): generationEnded=livelock for SCC's exit 23,
// step-budget for 25, time-budget for 26, and model-failure for 27, a
// generation the launcher stopped after a failed model call (#1054). A clean
// exit carries none.
func TestCandidateEventNamesHowItsGenerationEnded(t *testing.T) {
	base := time.Date(2026, 12, 6, 4, 0, 0, 0, time.UTC)
	item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b"
	changes, calls := 1, 3
	captured := base.Add(time.Minute)
	execution := func(id string, code *int) store.FlowExecution {
		return store.FlowExecution{ID: id, FlowLink: store.FlowLink{WorkItem: item, Attempt: 1, Repository: "example/app"}, State: "stopped", StopReason: "candidate-captured",
			CreatedAt: base, UpdatedAt: captured, ExpiresAt: base.Add(time.Hour), Changes: &changes, ModelCalls: &calls, CandidateAt: &captured, ExitCode: code}
	}
	codes := map[string]int{"execution-livelock": 23, "execution-step": 25, "execution-time": 26, "execution-model-failure": 27}
	j := store.FlowJournal{ObservedAt: base.Add(time.Hour), Executions: []store.FlowExecution{execution("execution-clean", nil)}}
	for id := range codes {
		code := codes[id]
		j.Executions = append(j.Executions, execution(id, &code))
	}
	want := map[string]string{"23": "livelock", "25": "step-budget", "26": "time-budget", "27": "model-failure", "": ""}
	seen := 0
	for _, e := range Derive(j, DeriveOptions{}) {
		if e.Stage == "execution" && e.Step == "candidate" {
			if err := e.Validate(); err != nil {
				t.Fatal(err)
			}
			if got := e.Attributes["generationEnded"]; got != want[e.Attributes["exitCode"]] {
				t.Fatal("generationEnded", e.Attributes)
			}
			seen++
		}
	}
	if seen != 5 {
		t.Fatal("candidate events", seen)
	}
}
