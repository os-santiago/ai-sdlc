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
	ok             bool
}

func (e *explorationEnd) ExplorationTrace(context.Context) (steptrace.Trace, bool) {
	e.reads++
	if !e.ok {
		return steptrace.Trace{}, false
	}
	return steptrace.Trace{RepeatReads: e.rereads}, true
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

func explorationStop(t *testing.T, code int32, trace *steptrace.Trace, rereads int, helperOK bool) (error, *explorationEnd) {
	t.Helper()
	f, l, _, _, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &explorationEnd{fakeEnd: &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: code, raw: l.prepared.Source(), trace: trace}, rereads: rereads, ok: helperOK}
	stage := "execution"
	_, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{code}, &stage)
	return err, end
}

// Issue #1845: a step-budget run (25) or an SCC loop abort (23) that left no
// change after reading only is named exploration-budget with its repeated
// reads; the stage stays worker-exit, so nothing decides differently.
func TestUnchangedExplorationStopIsNamed(t *testing.T) {
	for _, code := range []int32{candidate.StepBudgetExitCode, candidate.LivelockExitCode} {
		err, end := explorationStop(t, code, readingTrace(), 17, true)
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
	if ExplorationBudgetStop != "exploration-budget" {
		t.Fatal(ExplorationBudgetStop)
	}
}

// A helper that cannot give the count (an earlier release) leaves the name
// with an unknown count.
func TestExplorationStopWithoutTheCount(t *testing.T) {
	err, _ := explorationStop(t, candidate.StepBudgetExitCode, readingTrace(), 0, false)
	if rereads, ok := GenerationExplorationDiagnostic(err); !ok || rereads != -1 {
		t.Fatal("unknown count", rereads, ok)
	}
}

// A run with an edit step, an unbuilt-final-edit exit, a missing trace or a
// trace that is not exploration-only is never named, and the exploration
// helper is not asked.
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
		"few reads":          {candidate.LivelockExitCode, fixtureTrace()},
	}
	for name, c := range cases {
		err, end := explorationStop(t, c.code, c.trace, 5, true)
		if _, ok := GenerationExplorationDiagnostic(err); ok || end.reads != 0 {
			t.Fatal(name, err, end.reads)
		}
	}
	if _, ok := GenerationExplorationDiagnostic(ControllerError{"export"}); ok {
		t.Fatal("other stop named")
	}
}

// The count is read only within the reserve the trace had, and never with
// a second or less of it left.
func TestExplorationRereadsKeepTheReserve(t *testing.T) {
	end := &explorationEnd{fakeEnd: &fakeEnd{}, rereads: 4, ok: true}
	if got := explorationRereads(context.Background(), end, time.Now().Add(time.Second)); got != -1 || end.reads != 0 {
		t.Fatal("read without room", got, end.reads)
	}
	if got := explorationRereads(context.Background(), end, time.Now().Add(3*time.Second)); got != 4 || end.reads != 1 {
		t.Fatal("read with room", got, end.reads)
	}
	if got := explorationRereads(context.Background(), &fakeEnd{}, time.Now().Add(3*time.Second)); got != -1 {
		t.Fatal("end without the reader", got)
	}
}

// ExplorationStopForTest is used by the worker's log line test.
func TestExplorationStopForTest(t *testing.T) {
	if rereads, ok := GenerationExplorationDiagnostic(ExplorationStopForTest(candidate.StepBudgetExitCode, "n60.r43.l2.s5.q0.e0t0.b0.h10.o0.x0", 9)); !ok || rereads != 9 {
		t.Fatal(rereads, ok)
	}
}
