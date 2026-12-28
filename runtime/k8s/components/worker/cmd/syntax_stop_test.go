package main

import (
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
)

// Issue #1831: a generation-syntax stop's log line names the stage, exit 29
// and the first unparseable file with its line, never a parser message.
func TestCandidateStoppedNamesTheSyntaxLocation(t *testing.T) {
	line := candidateStopped(execution.GenerationSyntaxStopForTest("src/context_peer/gateway.py", 1397))
	for _, want := range []string{"stopped safely: generation-syntax ", "workerExitCode=29", " syntaxFile=src/context_peer/gateway.py syntaxLine=1397"} {
		if !strings.Contains(line, want) {
			t.Fatal(want, line)
		}
	}
	if other := candidateStopped(execution.WorkerExitStopForTest(28, true, executor.SCCTermination{Label: "exit:0", SyntaxPath: "src/a.py", SyntaxLine: 3})); strings.Contains(other, "syntaxFile=") {
		t.Fatal(other)
	}
}
