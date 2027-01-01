package store

import (
	"regexp"
	"slices"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
)

// admittedCaptureReasons returns the capture stop reasons one migration's
// statements name (not its comments).
func admittedCaptureReasons(t *testing.T, name string) []string {
	t.Helper()
	raw, err := migrationsFS.ReadFile("migrations/" + name)
	if err != nil {
		t.Fatal(err)
	}
	statements := regexp.MustCompile(`(?m)^--.*$`).ReplaceAllString(string(raw), "")
	var admitted []string
	for _, m := range regexp.MustCompile(`'(capture-[a-z-]+)'`).FindAllStringSubmatch(statements, -1) {
		admitted = append(admitted, m[1])
	}
	slices.Sort(admitted)
	return slices.Compact(admitted)
}

// The latest migration that redefines execution_requests_stop_reason_check
// (0106) admits exactly the named capture refusals as execution stop reasons
// (candidate.CaptureStopReason), so a new reason needs a migration. 0059
// admitted all of them except capture-format-failed, which 0106 added
// (issue #1831).
func TestCaptureRefusalMigrationAdmitsExactlyTheNamedReasons(t *testing.T) {
	var want []string
	for _, reason := range candidate.CaptureRefusals {
		want = append(want, candidate.CaptureStopReason(reason))
	}
	slices.Sort(want)
	if got := admittedCaptureReasons(t, "0106_generation_syntax_gate.sql"); !slices.Equal(got, want) {
		t.Fatalf("0106 admits %v, want %v", got, want)
	}
	formatFailed := candidate.CaptureStopReason(candidate.RefusalFormatFailed)
	want059 := slices.DeleteFunc(slices.Clone(want), func(s string) bool { return s == formatFailed })
	if got := admittedCaptureReasons(t, "0059_capture_refusal_reasons.sql"); !slices.Equal(got, want059) {
		t.Fatalf("0059 admits %v, want %v", got, want059)
	}
}
