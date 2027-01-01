package main

import (
	"slices"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
)

// A deferred issue (#1811 audit LOW-6) is logged with its number only, and
// is not counted unavailable: it does not start a streak.
func TestAuthorizationLinesNameDeferredIssues(t *testing.T) {
	var streaks intake.AuthorizationStreaks
	lines := authorizationLines(intake.ScanResult{AuthorizationDeferred: []int{180}}, &streaks, true)
	want := []string{"intake deferred issue #180: its head changed after the snapshot skipped its authorization reads; the next scan reads them"}
	if !slices.Equal(lines, want) {
		t.Fatalf("deferred lines %q", lines)
	}
	for range intake.AuthorizationAlertScans {
		if lines := authorizationLines(intake.ScanResult{AuthorizationDeferred: []int{180}}, &streaks, true); len(lines) != 1 {
			t.Fatalf("a deferred issue raised an alert %q", lines)
		}
	}
}
