package repairflow

import (
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// With CI tools a review repair needs three calls; without, one, as before.
func TestEnoughCalls(t *testing.T) {
	tools := executor.Profile{Tools: &executor.ToolProfile{Calls: 4, Seconds: 240}}
	for calls, want := range map[int]bool{0: false, 1: false, 2: false, 3: true, 13: true} {
		if got := enoughCalls(tools, store.RepairAllowance{Limits: store.ModelLimits{Calls: calls}}); got != want {
			t.Fatal("tools", calls, got)
		}
	}
	for calls, want := range map[int]bool{0: false, 1: true, 2: true} {
		if got := enoughCalls(executor.Profile{}, store.RepairAllowance{Limits: store.ModelLimits{Calls: calls}}); got != want {
			t.Fatal("tool-less", calls, got)
		}
	}
}
