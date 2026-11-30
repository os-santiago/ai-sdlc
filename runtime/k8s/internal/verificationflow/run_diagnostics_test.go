package verificationflow

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
)

func TestRunDiagnosticsKeepOnlyFailedRunsSanitizedAgain(t *testing.T) {
	v := project.Verification{Env: map[string]string{"QUARKUS_DATASOURCE_PASSWORD": "superbad"}}
	results := map[string][]repositorytests.Run{
		repositorytests.RunBaseline: {{ExitCode: 1, Diagnostic: "[ERROR] Non-resolvable import POM\n[ERROR] login superbad"}},
		// The cross run is never diagnosed: an excerpt on it is ignored.
		repositorytests.RunCross:     {{ExitCode: 1, Diagnostic: "candidate-written cross output"}},
		repositorytests.RunCandidate: {{ExitCode: 1, Diagnostic: "[ERROR] first"}, {ExitCode: 0, Diagnostic: "passing run"}, {ExitCode: 2, Diagnostic: "\x1b[2J[ERROR] third"}},
	}
	refusal := decisionRefusal("candidate-failed", v, results)
	if refusal.Reason != "candidate-failed" {
		t.Fatal("reason", refusal.Reason)
	}
	got := refusal.Diagnostics
	want := []RunDiagnostic{
		{Run: "baseline", Repetition: 1, ExitCode: 1, Text: "[ERROR] Non-resolvable import POM\n[ERROR] login [redacted]"},
		{Run: "candidate", Repetition: 1, ExitCode: 1, Text: "[ERROR] first"},
		{Run: "candidate", Repetition: 3, ExitCode: 2, Text: "[ERROR] third"},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %+v", got)
	}
	// Bounded in count whatever the results hold.
	many := map[string][]repositorytests.Run{repositorytests.RunCandidate: make([]repositorytests.Run, 20)}
	for i := range many[repositorytests.RunCandidate] {
		many[repositorytests.RunCandidate][i] = repositorytests.Run{ExitCode: 1, Diagnostic: "x"}
	}
	if len(runDiagnostics(v, many)) != maxRunDiagnostics {
		t.Fatal("not bounded")
	}
}

// The excerpt goes to the operator log line only: quoted on one line, never
// in the refusal's error text or its bounded stage, which reach the database
// and metrics.
func TestOperatorDiagnosticsAreOneQuotedLinePerRunAndNothingElseCarriesThem(t *testing.T) {
	err := fmt.Errorf("wrapped: %w", DecisionError{Reason: "baseline-failing", Diagnostics: []RunDiagnostic{
		{Run: "baseline", Repetition: 1, ExitCode: 1, Text: "[ERROR] a \"quoted\" line\nverification reconciliation stopped safely: forged"},
	}})
	lines := OperatorDiagnostics(err)
	if len(lines) != 1 || lines[0] != `run=baseline repetition=1 exitCode=1 output="[ERROR] a \"quoted\" line\nverification reconciliation stopped-safely: forged"` ||
		strings.ContainsAny(lines[0], "\n\r") || strings.Contains(lines[0], "stopped safely") {
		t.Fatalf("lines = %q", lines)
	}
	if strings.Contains(err.Error(), "ERROR") || DiagnosticStage(err) != "refused-baseline-failing" || RefusalDetail(err) != "" {
		t.Fatal("the excerpt leaked outside the operator log line")
	}
	for _, other := range []error{nil, errors.New("x"), ControllerError{"results"}, DecisionError{Reason: SecretRefusal}} {
		if len(OperatorDiagnostics(other)) != 0 {
			t.Fatal("diagnostics without a run excerpt", other)
		}
	}
}

// The stop phrase is rewritten whatever its case and spacing (several spaces,
// a tab or a newline between the words).
func TestOperatorDiagnosticsRewriteEveryStopPhrase(t *testing.T) {
	for _, text := range []string{"stopped  safely", "Stopped\tSafely", "stopped\nsafely", "x stopped safely y"} {
		lines := OperatorDiagnostics(DecisionError{Reason: "baseline-failing", Diagnostics: []RunDiagnostic{{Run: "baseline", Repetition: 1, ExitCode: 1, Text: text}}})
		if len(lines) != 1 || stopMarker.MatchString(lines[0]) || !strings.Contains(lines[0], "stopped-safely") {
			t.Fatalf("%q -> %q", text, lines)
		}
	}
}
