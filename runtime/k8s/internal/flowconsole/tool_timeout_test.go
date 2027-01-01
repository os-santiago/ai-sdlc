package flowconsole

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// A tool run cancelled at its deadline carries status timeout and is also
// degraded (tool-timeout), an andon signal: the tool window may be too short
// for the platform (#1194).
func TestToolCallTimeoutIsDistinctAndDegraded(t *testing.T) {
	base := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	j := workJournal(base)
	created, finished := base.Add(70*time.Second), base.Add(310*time.Second)
	j.ToolCalls = []store.FlowToolCall{{Parent: "execution-1", Sequence: 1, State: "timeout", CreatedAt: created, FinishedAt: &finished}}
	steps := byStep(Derive(j, DeriveOptions{}))
	runs := steps["execution/tool-call/progressed"]
	if len(runs) != 1 || runs[0].Attributes["status"] != "timeout" || runs[0].DurationMs != 240000 {
		t.Fatal("tool run", runs)
	}
	degraded := steps["execution/tool-call/degraded"]
	if len(degraded) != 1 || degraded[0].Diagnostic != "tool-timeout" || degraded[0].Attributes["status"] != "timeout" || !andon(degraded[0]) {
		t.Fatal("degraded", degraded)
	}
	if andon(flowevent.Event{Stage: "execution", Step: "tool-call", Kind: flowevent.KindProgressed, Attributes: map[string]string{"status": "timeout"}}) {
		t.Fatal("the progressed event is not itself an incident")
	}
}
