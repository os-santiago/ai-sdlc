package store

import (
	"regexp"
	"slices"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
)

// Migration 0059 admits exactly the named capture refusals as execution stop
// reasons (candidate.CaptureStopReason), so a new reason needs a migration.
func TestCaptureRefusalMigrationAdmitsExactlyTheNamedReasons(t *testing.T) {
	raw, err := migrationsFS.ReadFile("migrations/0059_capture_refusal_reasons.sql")
	if err != nil {
		t.Fatal(err)
	}
	// Only the statements, not the comment that names one reason.
	statements := regexp.MustCompile(`(?m)^--.*$`).ReplaceAllString(string(raw), "")
	var admitted []string
	for _, m := range regexp.MustCompile(`'(capture-[a-z-]+)'`).FindAllStringSubmatch(statements, -1) {
		admitted = append(admitted, m[1])
	}
	var want []string
	for _, reason := range candidate.CaptureRefusals {
		want = append(want, candidate.CaptureStopReason(reason))
	}
	slices.Sort(admitted)
	slices.Sort(want)
	if !slices.Equal(admitted, want) {
		t.Fatalf("0059 admits %v, want %v", admitted, want)
	}
}
