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

// The failed= line lists at most maxListedFailures digests, then how many
// more, without changing the diagnostic itself.
func TestOperatorDiagnosticsCapTheFailedList(t *testing.T) {
	ids := make([]string, 20)
	for i := range ids {
		ids[i] = fmt.Sprintf("d%02d", i)
	}

	lines := OperatorDiagnostics(DecisionError{Reason: "x", Diagnostics: []RunDiagnostic{{Run: "cross", Repetition: 1, ExitCode: 1, Failed: ids}}})
	if len(lines) != 1 {
		t.Fatalf("expected 1 line, got %d", len(lines))
	}

	expectedFailed := strings.Join(ids[:16], " ") + " (+4 more)"
	expectedLine := `run=cross repetition=1 exitCode=1 failed="` + expectedFailed + `"`
	if lines[0] != expectedLine {
		t.Fatalf("expected %q, got %q", expectedLine, lines[0])
	}

	if len(ids) != 20 {
		t.Fatalf("input slice was modified, expected 20, got %d", len(ids))
	}

	ids16 := ids[:16]
	lines16 := OperatorDiagnostics(DecisionError{Reason: "x", Diagnostics: []RunDiagnostic{{Run: "cross", Repetition: 1, ExitCode: 1, Failed: ids16}}})
	if len(lines16) != 1 {
		t.Fatalf("expected 1 line, got %d", len(lines16))
	}

	expectedLine16 := `run=cross repetition=1 exitCode=1 failed="` + strings.Join(ids16, " ") + `"`
	if lines16[0] != expectedLine16 {
		t.Fatalf("expected %q, got %q", expectedLine16, lines16[0])
	}
}

// The cross run never carries an excerpt (its result line stays free of
// candidate-written text): its failed test digests are logged instead, so
// an operator can confirm which tests failed on the base code with the
// candidate's test files — the evidence a "no-failing-test" refusal
// discarded as baseline or cross noise (issues #1317, #1321).
func TestTheCrossRunsFailedTestDigestsAreLogged(t *testing.T) {
	v := project.Verification{}
	failed, other := strings.Repeat("f", 64), strings.Repeat("a", 64)
	results := map[string][]repositorytests.Run{
		repositorytests.RunBaseline: {{ExitCode: 0, Tests: map[string]string{other: repositorytests.Pass}}},
		repositorytests.RunCross: {{ExitCode: 1,
			Tests:      map[string]string{other: repositorytests.Pass, failed: repositorytests.Fail},
			Diagnostic: "candidate-written cross output"}},
		repositorytests.RunCandidate: {{ExitCode: 1, Diagnostic: "[ERROR] boom"}},
	}
	got := runDiagnostics(v, results)
	want := []RunDiagnostic{
		{Run: "cross", Repetition: 1, ExitCode: 1, Failed: []string{failed}},
		{Run: "candidate", Repetition: 1, ExitCode: 1, Text: "[ERROR] boom"},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %+v", got)
	}
	lines := OperatorDiagnostics(decisionRefusal("no-failing-test", v, results))
	if len(lines) != 2 || lines[0] != `run=cross repetition=1 exitCode=1 failed="`+failed+`"` ||
		lines[1] != `run=candidate repetition=1 exitCode=1 output="[ERROR] boom"` {
		t.Fatalf("lines = %q", lines)
	}
	// A cross run without failed tests — whatever an excerpt it carries —
	// adds no line.
	results[repositorytests.RunCross] = []repositorytests.Run{{ExitCode: 1, Diagnostic: "candidate-written cross output"}}
	if got := runDiagnostics(v, results); len(got) != 1 || got[0].Run != "candidate" {
		t.Fatalf("a cross run without failed tests: %+v", got)
	}
}

// A cross run's pytest collection errors are counted on its failed= line
// (issue #1870), by count, never by name; a run without them reads as before.
func TestTheCrossRunsCollectionErrorsAreCounted(t *testing.T) {
	v := project.Verification{}
	module, other := strings.Repeat("c", 64), strings.Repeat("a", 64)
	results := map[string][]repositorytests.Run{
		repositorytests.RunBaseline: {{ExitCode: 0, Tests: map[string]string{other: repositorytests.Pass}}},
		repositorytests.RunCross: {{ExitCode: 2, Tests: map[string]string{module: repositorytests.Fail},
			CollectionErrorModules: map[string]string{module: strings.Repeat("1", 16)}}},
		repositorytests.RunCandidate: {{ExitCode: 0, Tests: map[string]string{other: repositorytests.Pass}}},
	}
	got := runDiagnostics(v, results)
	if want := []RunDiagnostic{{Run: "cross", Repetition: 1, ExitCode: 2, Failed: []string{module}, CollectionErrors: 1}}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %+v", got)
	}
	lines := OperatorDiagnostics(decisionRefusal("no-failing-test", v, results))
	if len(lines) != 1 || lines[0] != `run=cross repetition=1 exitCode=2 failed="`+module+`" collectionErrors=1` {
		t.Fatalf("lines = %q", lines)
	}
	results[repositorytests.RunCross][0].CollectionErrorModules = nil
	if lines := OperatorDiagnostics(decisionRefusal("no-failing-test", v, results)); len(lines) != 1 || lines[0] != `run=cross repetition=1 exitCode=2 failed="`+module+`"` {
		t.Fatalf("lines = %q", lines)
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

// The controller's results and comparison stages, driven with result lines
// as the runner writes them and Collect parses them: a refusal carries the
// baseline and candidate excerpts into the operator log lines, a refusal
// without current authority or a collect failure carries none, and a pass
// returns every run's result digest.
func TestCompareRunsCarriesTheExcerptsIntoTheOperatorLog(t *testing.T) {
	v := project.Verification{Repeat: 1, Env: map[string]string{"DB_PASSWORD": "superbad"}}
	line := func(r repositorytests.Run) repositorytests.Run {
		parsed, err := repositorytests.ParseRun(r.Encode())
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	lines := map[string]repositorytests.Run{
		repositorytests.RunBaseline:  line(repositorytests.Run{ExitCode: 1, Diagnostic: "[ERROR] Non-resolvable import POM\n[ERROR] login superbad"}),
		repositorytests.RunCross:     line(repositorytests.Run{ExitCode: 1}),
		repositorytests.RunCandidate: line(repositorytests.Run{ExitCode: 1, Diagnostic: "[ERROR] candidate"}),
	}
	collect := func(run string) ([]repositorytests.Run, []byte, error) {
		return []repositorytests.Run{lines[run]}, lines[run].Encode(), nil
	}
	changes := []repositorytests.Change{{Path: "src/test/A.java"}}
	v.TestGlobs = []string{"src/test/**"}
	var stages []string
	stage := func(s string) { stages = append(stages, s) }
	_, _, err := compareRuns(v, changes, collect, func() error { return nil }, stage)
	var refused DecisionError
	if !errors.As(err, &refused) || refused.Reason == "" || strings.Join(stages, ",") != "results,comparison" {
		t.Fatalf("refusal: %v, stages %v", err, stages)
	}
	got := OperatorDiagnostics(err)
	want := []string{
		`run=baseline repetition=1 exitCode=1 output="[ERROR] Non-resolvable import POM\n[ERROR] login [redacted]"`,
		`run=candidate repetition=1 exitCode=1 output="[ERROR] candidate"`,
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("operator lines = %q", got)
	}
	if _, _, err := compareRuns(v, changes, collect, func() error { return errors.New("stale") }, stage); err != (ControllerError{"authority"}) || len(OperatorDiagnostics(err)) != 0 {
		t.Fatal("a refusal without current authority", err)
	}
	lines[repositorytests.RunBaseline], lines[repositorytests.RunCandidate] = line(repositorytests.Run{ExitCode: 0}), line(repositorytests.Run{ExitCode: 0})
	decision, logs, err := compareRuns(v, changes, collect, func() error { return nil }, stage)
	if err != nil || !decision.Passed || len(logs) != 3 || logs["tests"] == "" || logs["baseline"] == "" || logs["candidate"] == "" {
		t.Fatalf("pass: %+v %v %v", decision, logs, err)
	}
	failing := func(string) ([]repositorytests.Run, []byte, error) { return nil, nil, errors.New("transport") }
	if _, _, err := compareRuns(v, changes, failing, func() error { return nil }, stage); err != (ControllerError{"results"}) {
		t.Fatal("a collect failure", err)
	}
}

// A cross run at the case bound, every test failed, still logs one short
// line (issue #1868): the digest list stays capped at maxListedFailures
// whatever repositorytests.MaxTests allows.
func TestTheCrossRunsFailedListStaysShortAtTheCaseBound(t *testing.T) {
	tests := make(map[string]string, repositorytests.MaxTests)
	for i := 0; i < repositorytests.MaxTests; i++ {
		tests[fmt.Sprintf("%064x", i)] = repositorytests.Fail
	}
	results := map[string][]repositorytests.Run{
		repositorytests.RunBaseline:  {{ExitCode: 0}},
		repositorytests.RunCross:     {{ExitCode: 1, Tests: tests}},
		repositorytests.RunCandidate: {{ExitCode: 0}},
	}
	lines := OperatorDiagnostics(decisionRefusal("no-failing-test", project.Verification{}, results))
	want := fmt.Sprintf(" (+%d more)\"", repositorytests.MaxTests-maxListedFailures)
	if len(lines) != 1 {
		t.Fatal("lines", len(lines))
	}
	if !strings.HasSuffix(lines[0], want) || len(lines[0]) > 64+maxListedFailures*65+len(want) {
		t.Fatalf("a line of %d bytes: %.120q", len(lines[0]), lines[0])
	}
}
