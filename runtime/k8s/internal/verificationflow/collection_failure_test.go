package verificationflow

import (
	"errors"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
)

func intPtr(n int) *int { return &n }

// Issue #1832: when baseline times out at 49%, the stop detail names the run
// and its progress (progress=49%). When every candidate repetition fails
// deterministically at collection with SyntaxError/ImportError in its own
// changed files, compareRunsWith returns a repairable candidate-failed refusal
// instead of stopping as verification-timeout.
func TestCompareRunsTimeoutProgressAndCollectionFailurePrecedence(t *testing.T) {
	v := project.Verification{
		Repeat:       2,
		TestGlobs:    []string{"tests/**/test_*.py"},
		HarnessGlobs: []string{"pyproject.toml"},
		Result:       project.Result{ExitCode: true, JUnitPath: "reports/junit.xml"},
	}
	existing := strings.Repeat("a", 64)
	changes := []repositorytests.Change{
		{Path: "src/peer.py"},
		{Path: "tests/test_peer.py", Added: true},
	}
	baselineTimedOut := repositorytests.Run{
		ExitCode:   124,
		TimedOut:   true,
		Progress:   intPtr(49),
		Diagnostic: "tests/test_a.py ..... [ 49%]",
	}
	passed := repositorytests.Run{ExitCode: 0, Tests: map[string]string{existing: repositorytests.Pass}}
	summary := failuresummary.Summary{
		FailingTests:   []string{},
		CompilerErrors: []failuresummary.Location{{Path: "src/peer.py", Line: 42, Message: "SyntaxError: invalid syntax"}},
	}
	candSyntax := repositorytests.Run{
		ExitCode:        2,
		Failure:         &summary,
		CollectionError: &repositorytests.CollectionError{Kind: repositorytests.CollectionErrorSyntax, Files: []string{"src/peer.py"}},
	}
	candUntouched := repositorytests.Run{
		ExitCode:        2,
		Failure:         &summary,
		CollectionError: &repositorytests.CollectionError{Kind: repositorytests.CollectionErrorSyntax, Files: []string{"src/other.py"}},
	}

	runCase := func(name string, baseline, cross repositorytests.Run, cand []repositorytests.Run) DecisionError {
		t.Helper()
		lines := map[string][]repositorytests.Run{
			repositorytests.RunBaseline:  {baseline},
			repositorytests.RunCross:     {cross},
			repositorytests.RunCandidate: cand,
		}
		collect := func(run string) ([]repositorytests.Run, []byte, error) {
			out, encoded := []repositorytests.Run{}, []byte{}
			for _, r := range lines[run] {
				raw := r.Encode()
				parsed, err := repositorytests.ParseRun(raw)
				if err != nil {
					t.Fatal(name, run, err)
				}
				out, encoded = append(out, parsed), append(append(encoded, raw...), '\n')
			}
			return out, encoded, nil
		}
		var refused DecisionError
		_, _, err := compareRunsWith(v, changes, repositorytests.Policy{}, false, collect, func() error { return nil }, func(string) {})
		if !errors.As(err, &refused) {
			t.Fatalf("%s: expected DecisionError, got %v", name, err)
		}
		return refused
	}

	verID := "verification-" + strings.Repeat("a", 64)
	digest := strings.Repeat("b", 64)
	tree := strings.Repeat("c", 64)

	// 1. Baseline timed out at 49%, candidate passed -> infrastructure stop with progress=49%.
	refused := runCase("baseline timeout with progress", baselineTimedOut, passed, []repositorytests.Run{passed, passed})
	if refused.Reason != repositorytests.VerificationTimeout || !refused.Infrastructure() {
		t.Fatalf("expected verification-timeout, got %+v", refused)
	}
	if got := StopDetail(refused); got != "run=baseline repetition=1 progress=49%" {
		t.Fatalf("StopDetail = %q, want %q", got, "run=baseline repetition=1 progress=49%")
	}
	if _, ok := failureToRecord(true, true, "comparison-failed", refused, verID, digest, tree); ok {
		t.Fatal("infrastructure stop must not record a failure record")
	}

	// 1b. Baseline timed out without explicit Progress field, falling back to Diagnostic excerpt.
	baselineDiagOnly := repositorytests.Run{
		ExitCode:   124,
		TimedOut:   true,
		Diagnostic: "tests/test_a.py ..... [ 49%]",
	}
	refused = runCase("baseline timeout with diagnostic fallback", baselineDiagOnly, passed, []repositorytests.Run{passed, passed})
	if got := StopDetail(refused); got != "run=baseline repetition=1 progress=49%" {
		t.Fatalf("StopDetail (diagnostic fallback) = %q, want %q", got, "run=baseline repetition=1 progress=49%")
	}

	// 2. Baseline timed out at 49%, candidate failed deterministically at collection in changed file -> repairable candidate-failed.
	refused = runCase("deterministic collection failure", baselineTimedOut, baselineTimedOut, []repositorytests.Run{candSyntax, candSyntax})
	if refused.Reason != "candidate-failed" || refused.Infrastructure() {
		t.Fatalf("expected repairable candidate-failed, got %+v", refused)
	}
	if refused.Failure == nil || refused.CandidateResultSHA256 == "" {
		t.Fatalf("expected FailureSummary and CandidateResultSHA256, got %+v", refused)
	}
	if _, ok := failureToRecord(true, true, "comparison-failed", refused, verID, digest, tree); !ok {
		t.Fatal("deterministic collection failure should be repairable (record a failure record)")
	}

	// 3. Refusal twin: collection error in untouched file stays verification-timeout with progress=49%.
	refused = runCase("untouched file collection error", baselineTimedOut, baselineTimedOut, []repositorytests.Run{candUntouched, candUntouched})
	if refused.Reason != repositorytests.VerificationTimeout || !refused.Infrastructure() {
		t.Fatalf("expected verification-timeout for untouched file, got %+v", refused)
	}
	if got := StopDetail(refused); got != "run=baseline repetition=1 progress=49%" {
		t.Fatalf("StopDetail = %q, want %q", got, "run=baseline repetition=1 progress=49%")
	}
}
