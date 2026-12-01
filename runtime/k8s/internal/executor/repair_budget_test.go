package executor

import "testing"

// The quarkus installation's profile: 900 s, 32 steps, 300 s calls and four
// 240 s CI tool runs.
func quarkusRepairProfile() Profile {
	return Profile{Version: ProfileVersion, Model: "m", MaxSteps: 32, MaxSeconds: 900, MaxTokens: 8192, CallSeconds: 300, Tools: &ToolProfile{Calls: 4, Seconds: 240}}
}

// A repair with CI tools needs an edit, one tool run and the final answer;
// without tools one call, as before.
func TestMinRepairCalls(t *testing.T) {
	p := quarkusRepairProfile()
	if MinRepairCalls(p) != RepairToolCalls || RepairToolCalls != 3 {
		t.Fatal("tool repair floor", MinRepairCalls(p))
	}
	p.Tools = nil
	if MinRepairCalls(p) != 1 {
		t.Fatal("tool-less repair floor changed", MinRepairCalls(p))
	}
}

// A repair window fits when, after the launcher's cut, SCC keeps one whole CI
// run beyond the reserve for reading, editing and the final answer.
func TestRepairRoom(t *testing.T) {
	p := quarkusRepairProfile()
	// 240 s run + 180 s reserve = 420 s of SCC time; below 600 s the cut
	// profile keeps no margin, so 420 s is the boundary.
	for seconds, want := range map[int]bool{-5: false, 0: false, 1: false, 419: false, 420: true, 600: true, 899: true, 900: true, 5000: true} {
		if got := RepairRoom(p, seconds); got != want {
			t.Fatal("room", seconds, got, want)
		}
	}
	// The installation sized the uncut budget for its tools: it always fits.
	wide := p
	wide.Tools = &ToolProfile{Calls: 1, Seconds: 900}
	if !RepairRoom(wide, 900) || RepairRoom(wide, 899) {
		t.Fatal("uncut budget")
	}
	// Without a tool budget the room check adds no refusal.
	p.Tools = nil
	if !RepairRoom(p, 0) || !RepairRoom(p, -1) {
		t.Fatal("tool-less room")
	}
}
