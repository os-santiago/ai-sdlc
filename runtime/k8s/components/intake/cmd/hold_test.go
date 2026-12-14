package main

import (
	"slices"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
)

// A hold is logged once, when it begins, with the fixed reason and issue
// numbers only; an unavailable lane check is logged too.
func TestHoldLinesNameNewHoldsOnly(t *testing.T) {
	lines := holdLines(intake.ScanResult{Holds: []intake.Hold{{Issue: 65, Blocker: 64, Fresh: true}, {Issue: 66, Blocker: 64}}, LaneCheckUnavailable: 1})
	want := []string{
		"intake held issue #65: repository-busy (lane of issue #64 is not terminal)",
		"warning: intake repository lane check unavailable, one lane per repository not enforced; recorded 1 issue transitions without it",
	}
	if !slices.Equal(lines, want) {
		t.Fatalf("hold lines %q", lines)
	}
	if lines := holdLines(intake.ScanResult{HoldReleaseFailed: true}); !slices.Equal(lines, []string{"warning: intake could not release repository lane holds it no longer renews; the next complete scan retries"}) {
		t.Fatalf("release failure lines %q", lines)
	}
	if lines := holdLines(intake.ScanResult{Holds: []intake.Hold{{Issue: 66, Blocker: 64}}}); len(lines) != 0 {
		t.Fatalf("renewed hold logged again %q", lines)
	}
}

func TestConcurrentLanesIsOffByDefault(t *testing.T) {
	t.Setenv("AI_SDLC_INTAKE_CONCURRENT_LANES", "")
	if concurrentLanes() {
		t.Fatal("one lane per repository is off by default")
	}
	t.Setenv("AI_SDLC_INTAKE_CONCURRENT_LANES", "true")
	if !concurrentLanes() {
		t.Fatal("the opt-out was ignored")
	}
}
