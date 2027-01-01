package executor

import (
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/generatortools"
)

// The quarkus installation's profile: 900 s, 32 steps, 300 s calls and four
// 240 s CI tool runs.
func quarkusRepairProfile() Profile {
	return Profile{Version: ProfileVersion, Model: "m", MaxSteps: 32, MaxSeconds: 900, MaxTokens: 8192, CallSeconds: 300, Tools: &ToolProfile{Calls: 4, Seconds: 240}}
}

func repairToolSpec() *generatortools.Spec {
	return &generatortools.Spec{Tools: []generatortools.Tool{{Name: "build_test", Kind: "maven-build-test", Targets: []string{"rest-villains"}}}}
}

// A repair offered CI tools needs an edit, one tool run and the final answer;
// without a tool budget, or when the repository's assignment carries no tools
// on a tool-enabled installation, one call, as before.
func TestMinRepairCalls(t *testing.T) {
	p := quarkusRepairProfile()
	if MinRepairCalls(p, repairToolSpec()) != RepairToolCalls || RepairToolCalls != 3 {
		t.Fatal("tool repair floor", MinRepairCalls(p, repairToolSpec()))
	}
	if MinRepairCalls(p, nil) != 1 {
		t.Fatal("repository without CI tools held to the tool floor", MinRepairCalls(p, nil))
	}
	p.Tools = nil
	if MinRepairCalls(p, repairToolSpec()) != 1 || MinRepairCalls(p, nil) != 1 {
		t.Fatal("tool-less repair floor changed")
	}
}

// A repair window fits when, after the launcher's cut, SCC keeps one whole CI
// run beyond the reserve for reading, editing and the final answer.
func TestRepairRoom(t *testing.T) {
	p := quarkusRepairProfile()
	tools := repairToolSpec()
	// 240 s run + 180 s reserve = 420 s of SCC time; below 600 s the cut
	// profile keeps no margin, so 420 s is the boundary.
	for seconds, want := range map[int]bool{-5: false, 0: false, 1: false, 419: false, 420: true, 600: true, 899: true, 900: true, 5000: true} {
		if got := RepairRoom(p, tools, seconds); got != want {
			t.Fatal("room", seconds, got, want)
		}
	}
	// The installation sized the uncut budget for its tools: it always fits.
	wide := p
	wide.Tools = &ToolProfile{Calls: 1, Seconds: 900}
	if !RepairRoom(wide, tools, 900) || RepairRoom(wide, tools, 899) {
		t.Fatal("uncut budget")
	}
	// A repository whose assignment carries no tools keeps no tool room on a
	// tool-enabled installation.
	if !RepairRoom(p, nil, 1) || !RepairRoom(p, nil, 419) {
		t.Fatal("room kept for a repository without CI tools")
	}
	// Without a tool budget the room check adds no refusal.
	p.Tools = nil
	if !RepairRoom(p, tools, 0) || !RepairRoom(p, tools, -1) {
		t.Fatal("tool-less room")
	}
}
