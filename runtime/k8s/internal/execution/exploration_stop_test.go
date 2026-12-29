package execution

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/steptrace"
)

// explorationEnd is a fakeEnd that also reads the exploration form of its
// trace (sessionEnd.ExplorationTrace): rereads is its count, and ok false
// stands for a helper that refuses the operation (an earlier release).
type explorationEnd struct {
	*fakeEnd
	rereads, reads int
	ok, guardStop  bool
	// deadline and bounded record the context the read was given.
	deadline time.Time
	bounded  bool
}

func (e *explorationEnd) ExplorationTrace(ctx context.Context) (steptrace.Trace, bool) {
	e.reads++
	e.deadline, e.bounded = ctx.Deadline()
	if !e.ok {
		return steptrace.Trace{}, false
	}
	return steptrace.Trace{RepeatReads: e.rereads, GuardStop: e.guardStop}, true
}

// readingTrace is an exploration-only trace like #1845's: reads, lists,
// searches and shell steps, no edit.
func readingTrace() *steptrace.Trace {
	steps := []steptrace.Step{}
	for _, class := range strings.Repeat("r", 43) + "ll" + "sssss" + strings.Repeat("h", 10) {
		steps = append(steps, steptrace.Step{Class: byte(class), OK: true, In: 1, Out: 2})
	}
	return &steptrace.Trace{Total: len(steps), Steps: steps}
}

func explorationStop(t *testing.T, code int32, trace *steptrace.Trace, rereads int, helperOK bool, guardStop ...bool) (error, *explorationEnd) {
	t.Helper()
	f, l, _, _, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &explorationEnd{fakeEnd: &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: code, raw: l.prepared.Source(), trace: trace}, rereads: rereads, ok: helperOK, guardStop: len(guardStop) > 0 && guardStop[0]}
	stage := "execution"
	_, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{code}, &stage)
	return err, end
}

// Issue #1845: a step-budget run (25) that left no change after reading only,
// and an SCC exit 23 whose audit log holds the exploration guard's stop event,
// are named exploration-budget with their repeated reads; the stage stays
// worker-exit, so nothing decides differently.
func TestUnchangedExplorationStopIsNamed(t *testing.T) {
	for _, code := range []int32{candidate.StepBudgetExitCode, candidate.LivelockExitCode} {
		err, end := explorationStop(t, code, readingTrace(), 17, true, code == candidate.LivelockExitCode)
		if c, recorded := WorkerFailureDiagnostic(err); c != code || !recorded {
			t.Fatal("unchanged run continued", code, err)
		}
		if DiagnosticStage(err) != "worker-exit" {
			t.Fatal("stage changed", DiagnosticStage(err))
		}
		if GenerationTraceDiagnostic(err) != "n60.r43.l2.s5.q0.e0t0.b0.h10.o0.x0" {
			t.Fatal("trace", GenerationTraceDiagnostic(err))
		}
		if rereads, ok := GenerationExplorationDiagnostic(err); !ok || rereads != 17 || end.reads != 1 {
			t.Fatal("exploration", code, rereads, ok, end.reads)
		}
	}
	// The guard's stop names an exit 23 even when its trace is short.
	err, _ := explorationStop(t, candidate.LivelockExitCode, fixtureTrace(), 0, true, true)
	if rereads, ok := GenerationExplorationDiagnostic(err); !ok || rereads != 0 {
		t.Fatal("guard stop with a short trace", rereads, ok)
	}
	if ExplorationBudgetStop != "exploration-budget" {
		t.Fatal(ExplorationBudgetStop)
	}
}

// Audit P2: SCC's tool livelock (exit 23, no guard stop event) is never
// named, however read-heavy its trace; neither is an exit 23 whose
// exploration form cannot be read.
func TestToolLivelockIsNotNamedExploration(t *testing.T) {
	for name, helperOK := range map[string]bool{"livelock": true, "unreadable": false} {
		err, end := explorationStop(t, candidate.LivelockExitCode, readingTrace(), 9, helperOK, false)
		if _, ok := GenerationExplorationDiagnostic(err); ok || end.reads != 1 {
			t.Fatal(name, err, end.reads)
		}
		if GenerationTraceDiagnostic(err) != "n60.r43.l2.s5.q0.e0t0.b0.h10.o0.x0" {
			t.Fatal("trace kept", name)
		}
	}
}

// A step-budget run whose exploration form cannot be read keeps the name
// with an unknown count.
func TestExplorationStopWithoutTheCount(t *testing.T) {
	err, _ := explorationStop(t, candidate.StepBudgetExitCode, readingTrace(), 0, false)
	if rereads, ok := GenerationExplorationDiagnostic(err); !ok || rereads != -1 {
		t.Fatal("unknown count", rereads, ok)
	}
}

// A step-budget run with an edit step or a trace that is not
// exploration-only, an unbuilt-final-edit exit and a missing trace are never
// named, and the exploration helper is not asked.
func TestOtherStopsAreNotExploration(t *testing.T) {
	edited := readingTrace()
	edited.Steps[3] = steptrace.Step{Class: steptrace.ClassEdit, OK: false, In: 1}
	cases := map[string]struct {
		code  int32
		trace *steptrace.Trace
	}{
		"edit attempt":       {candidate.StepBudgetExitCode, edited},
		"unbuilt final edit": {candidate.UnbuiltFinalEditExitCode, readingTrace()},
		"no trace":           {candidate.StepBudgetExitCode, nil},
		"few reads":          {candidate.StepBudgetExitCode, fixtureTrace()},
		"no trace, exit 23":  {candidate.LivelockExitCode, nil},
	}
	for name, c := range cases {
		err, end := explorationStop(t, c.code, c.trace, 5, true, true)
		if _, ok := GenerationExplorationDiagnostic(err); ok || end.reads != 0 {
			t.Fatal(name, err, end.reads)
		}
	}
	if _, ok := GenerationExplorationDiagnostic(ControllerError{"export"}); ok {
		t.Fatal("other stop named")
	}
}

// The exploration form is read only within the reserve the trace had, and
// never with a second or less of it left.
func TestExplorationDetailKeepsTheReserve(t *testing.T) {
	end := &explorationEnd{fakeEnd: &fakeEnd{}, rereads: 4, ok: true, guardStop: true}
	if got, stopped := explorationDetail(context.Background(), end, time.Now().Add(time.Second)); got != -1 || stopped || end.reads != 0 {
		t.Fatal("read without room", got, stopped, end.reads)
	}
	reserve := time.Now().Add(3 * time.Second)
	if got, stopped := explorationDetail(context.Background(), end, reserve); got != 4 || !stopped || end.reads != 1 {
		t.Fatal("read with room", got, stopped, end.reads)
	}
	if !end.bounded || end.deadline.After(reserve) {
		t.Fatal("read not bounded by the reserve", end.bounded, end.deadline, reserve)
	}
	if got, stopped := explorationDetail(context.Background(), &fakeEnd{}, time.Now().Add(3*time.Second)); got != -1 || stopped {
		t.Fatal("end without the reader", got)
	}
}

// ExplorationStopForTest is used by the worker's log line test.
func TestExplorationStopForTest(t *testing.T) {
	if rereads, ok := GenerationExplorationDiagnostic(ExplorationStopForTest(candidate.StepBudgetExitCode, "n60.r43.l2.s5.q0.e0t0.b0.h10.o0.x0", 9)); !ok || rereads != 9 {
		t.Fatal(rereads, ok)
	}
}
