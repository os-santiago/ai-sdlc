package externalreviewflow

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
)

// A child gets a full generation lifetime cut by its round's deadline; with a
// CI tool budget a window too short for one tool run and the final answer is
// refused, and without one only an ended window is.
func TestChildExpiry(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	tools := executor.Profile{Version: executor.ProfileVersion, MaxSeconds: 900, CallSeconds: 300, Tools: &executor.ToolProfile{Calls: 4, Seconds: 240}}
	plain := tools
	plain.Tools = nil
	full := execution.RepairExpiry(now, 900, 0)
	at := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }
	// The claim's 260 s overhead (readiness, launcher start and the capture
	// margin) plus 420 s for one 240 s run and the 180 s reserve.
	room := 680 * time.Second
	for _, c := range []struct {
		name     string
		profile  executor.Profile
		deadline int64
		want     int64
		ok       bool
	}{
		{"far deadline", tools, at(2 * time.Hour), full, true},
		{"deadline cuts", tools, at(20 * time.Minute), at(20 * time.Minute), true},
		{"room exactly", tools, at(room), at(room), true},
		{"no room", tools, at(room - time.Second), 0, false},
		{"ended", tools, at(0), 0, false},
		{"tool-less short", plain, at(time.Second), at(time.Second), true},
		{"tool-less ended", plain, at(-time.Second), 0, false},
	} {
		got, ok := childExpiry(now, c.deadline, c.profile, 0)
		if got != c.want || ok != c.ok {
			t.Fatal(c.name, got, ok, c.want, c.ok)
		}
	}
}
