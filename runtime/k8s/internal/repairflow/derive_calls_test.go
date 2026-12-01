package repairflow

import (
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/generatortools"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// A review repair offered CI tools needs three calls; without a tool budget,
// or for a repository whose assignment carries no tools, one, as before.
func TestEnoughCalls(t *testing.T) {
	tools := executor.Profile{Version: executor.ProfileVersion, Tools: &executor.ToolProfile{Calls: 4, Seconds: 240}}
	spec := &generatortools.Spec{Tools: []generatortools.Tool{{Name: "build_test", Kind: "maven-build-test", Targets: []string{"m"}}}}
	for calls, want := range map[int]bool{0: false, 1: false, 2: false, 3: true, 13: true} {
		if got := enoughCalls(tools, spec, store.RepairAllowance{Limits: store.ModelLimits{Calls: calls}}); got != want {
			t.Fatal("tools", calls, got)
		}
	}
	for calls, want := range map[int]bool{0: false, 1: true, 2: true} {
		if got := enoughCalls(executor.Profile{}, spec, store.RepairAllowance{Limits: store.ModelLimits{Calls: calls}}); got != want {
			t.Fatal("tool-less", calls, got)
		}
		if got := enoughCalls(tools, nil, store.RepairAllowance{Limits: store.ModelLimits{Calls: calls}}); got != want {
			t.Fatal("repository without CI tools", calls, got)
		}
	}
}
