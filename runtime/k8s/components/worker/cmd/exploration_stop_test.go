package main

import (
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
)

// Issue #1845: an exploration-budget stop's log line keeps the worker-exit
// stage and adds the name and the repeated reads, never a path.
func TestCandidateStoppedNamesAnExplorationBudget(t *testing.T) {
	line := candidateStopped(execution.ExplorationStopForTest(25, "n60.r43.l2.s5.q0.e0t0.b0.h10.o0.x0", 17))
	for _, want := range []string{"stopped safely: worker-exit ", "workerExitCode=25", " trace=n60.r43.l2.s5.q0.e0t0.b0.h10.o0.x0 noProgress=exploration-budget rereads=17"} {
		if !strings.Contains(line, want) {
			t.Fatal(want, line)
		}
	}
	unknown := candidateStopped(execution.ExplorationStopForTest(23, "n60.r43.l2.s5.q0.e0t0.b0.h10.o0.x0", -1))
	if !strings.Contains(unknown, " noProgress=exploration-budget") || strings.Contains(unknown, "rereads=") {
		t.Fatal(unknown)
	}
	// A known count of zero stays on the line (G6).
	if zero := candidateStopped(execution.ExplorationStopForTest(25, "n60.r43.l2.s5.q0.e0t0.b0.h10.o0.x0", 0)); !strings.Contains(zero, " noProgress=exploration-budget rereads=0") {
		t.Fatal(zero)
	}
	if other := candidateStopped(execution.WorkerExitStopForTest(25, true, executor.SCCTermination{Label: "exit:22"})); strings.Contains(other, "noProgress=") {
		t.Fatal(other)
	}
}
