package repositorytests

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

func intPtr(n int) *int { return &n }

func pythonVerificationRepeat(repeat int) project.Verification {
	return project.Verification{
		Repeat:       repeat,
		TestGlobs:    []string{"tests/**/test_*.py"},
		HarnessGlobs: []string{"pyproject.toml", "**/conftest.py"},
		Result:       project.Result{ExitCode: true, JUnitPath: "reports/junit.xml"},
	}
}

// Issue #1832 (decide/v14): when the baseline (or cross) run is killed by the
// runner's timeout or OOM killer, but every candidate repetition completes and
// fails deterministically at test collection with the same SyntaxError or
// ImportError in the candidate's own changed files, Decide returns the
// repairable "candidate-failed" instead of stopping as infrastructure.
func TestDeterministicCandidateCollectionFailurePrecedesKilledBaseline(t *testing.T) {
	v := pythonVerificationRepeat(2)
	pyChanges := []Change{
		{Path: "src/peer.py"},
		{Path: "tests/test_peer.py", Added: true},
	}
	baselineKilled := Run{ExitCode: 124, TimedOut: true, Progress: intPtr(49)}
	baselineOOM := Run{ExitCode: 137, OutOfMemory: true}
	crossKilled := Run{ExitCode: 124, TimedOut: true, Progress: intPtr(49)}

	syntaxCand := Run{
		ExitCode:        2,
		CollectionError: &CollectionError{Kind: CollectionErrorSyntax, Files: []string{"src/peer.py"}},
	}
	importCand := Run{
		ExitCode:        2,
		CollectionError: &CollectionError{Kind: CollectionErrorImport, Files: []string{"tests/test_peer.py"}},
	}
	// Pytest can also write a JUnit report containing only collection error
	// cases (status fail, no passing tests).
	importCandWithFailReport := Run{
		ExitCode:        2,
		Tests:           map[string]string{id("collect"): Fail},
		CollectionError: &CollectionError{Kind: CollectionErrorImport, Files: []string{"tests/test_peer.py"}},
	}

	for name, e := range map[string]Evidence{
		"baseline timeout, candidate SyntaxError in changed source": {
			Baseline: baselineKilled, Cross: crossKilled, Candidate: runs(2, syntaxCand), Changes: pyChanges,
		},
		"baseline timeout, candidate ImportError in added test": {
			Baseline: baselineKilled, Cross: importCand, Candidate: runs(2, importCand), Changes: pyChanges,
		},
		"baseline timeout, candidate ImportError with collection-error junit": {
			Baseline: baselineKilled, Cross: importCandWithFailReport, Candidate: runs(2, importCandWithFailReport), Changes: pyChanges,
		},
		"baseline OOM, candidate SyntaxError in changed source": {
			Baseline: baselineOOM, Cross: crossKilled, Candidate: runs(2, syntaxCand), Changes: pyChanges,
		},
		"cross timeout only, candidate SyntaxError in changed source": {
			Baseline: baseline, Cross: crossKilled, Candidate: runs(2, syntaxCand), Changes: pyChanges,
		},
		"gaming: candidate fakes SyntaxError in its own changed file": {
			Baseline: baselineKilled, Cross: crossKilled, Candidate: runs(2, syntaxCand), Changes: pyChanges,
		},
	} {
		d := Decide(v, e)
		if d.Passed || d.Reason != "candidate-failed" || InfrastructureReason(d.Reason) {
			t.Fatalf("%s: got %+v, want Passed=false Reason=candidate-failed", name, d)
		}
	}
}

// Named mutants for the decide/v14 deterministic collection failure precedence
// rule: every guard must keep the infrastructure stop (or earlier refusal) and
// must never pass the candidate.
func TestDeterministicCollectionFailureNamedMutants(t *testing.T) {
	v := pythonVerificationRepeat(2)
	pyChanges := []Change{
		{Path: "src/peer.py"},
		{Path: "src/removed.py", Deleted: true},
		{Path: "tests/test_peer.py", Added: true},
	}
	baselineKilled := Run{ExitCode: 124, TimedOut: true, Progress: intPtr(49)}
	crossKilled := Run{ExitCode: 124, TimedOut: true, Progress: intPtr(49)}
	goodSyntax := Run{
		ExitCode:        2,
		CollectionError: &CollectionError{Kind: CollectionErrorSyntax, Files: []string{"src/peer.py"}},
	}

	mutants := map[string]struct {
		e    Evidence
		want string
	}{
		"untouched-file": {
			e: Evidence{
				Baseline: baselineKilled, Cross: crossKilled, Changes: pyChanges,
				Candidate: runs(2, Run{ExitCode: 2, CollectionError: &CollectionError{Kind: CollectionErrorSyntax, Files: []string{"src/other.py"}}}),
			},
			want: VerificationTimeout,
		},
		"mixed-changed-and-untouched-file": {
			e: Evidence{
				Baseline: baselineKilled, Cross: crossKilled, Changes: pyChanges,
				Candidate: runs(2, Run{ExitCode: 2, CollectionError: &CollectionError{Kind: CollectionErrorSyntax, Files: []string{"src/other.py", "src/peer.py"}}}),
			},
			want: VerificationTimeout,
		},
		"deleted-file": {
			e: Evidence{
				Baseline: baselineKilled, Cross: crossKilled, Changes: pyChanges,
				Candidate: runs(2, Run{ExitCode: 2, CollectionError: &CollectionError{Kind: CollectionErrorSyntax, Files: []string{"src/removed.py"}}}),
			},
			want: VerificationTimeout,
		},
		"truncated-collection-error": {
			e: Evidence{
				Baseline: baselineKilled, Cross: crossKilled, Changes: pyChanges,
				Candidate: runs(2, Run{ExitCode: 2, CollectionError: &CollectionError{Kind: CollectionErrorSyntax, Files: []string{"src/peer.py"}, Truncated: true}}),
			},
			want: VerificationTimeout,
		},
		"empty-collection-error-files": {
			e: Evidence{
				Baseline: baselineKilled, Cross: crossKilled, Changes: pyChanges,
				Candidate: runs(2, Run{ExitCode: 2, CollectionError: &CollectionError{Kind: CollectionErrorSyntax, Files: []string{}}}),
			},
			want: VerificationTimeout,
		},
		"unknown-collection-error-kind": {
			e: Evidence{
				Baseline: baselineKilled, Cross: crossKilled, Changes: pyChanges,
				Candidate: runs(2, Run{ExitCode: 2, CollectionError: &CollectionError{Kind: "RuntimeError", Files: []string{"src/peer.py"}}}),
			},
			want: VerificationTimeout,
		},
		"repetitions-disagree-kind": {
			e: Evidence{
				Baseline: baselineKilled, Cross: crossKilled, Changes: pyChanges,
				Candidate: []Run{
					goodSyntax,
					{ExitCode: 2, CollectionError: &CollectionError{Kind: CollectionErrorImport, Files: []string{"src/peer.py"}}},
				},
			},
			want: VerificationTimeout,
		},
		"repetitions-disagree-files": {
			e: Evidence{
				Baseline: baselineKilled, Cross: crossKilled, Changes: pyChanges,
				Candidate: []Run{
					goodSyntax,
					{ExitCode: 2, CollectionError: &CollectionError{Kind: CollectionErrorSyntax, Files: []string{"tests/test_peer.py"}}},
				},
			},
			want: VerificationTimeout,
		},
		"repetitions-disagree-exit-code": {
			e: Evidence{
				Baseline: baselineKilled, Cross: crossKilled, Changes: pyChanges,
				Candidate: []Run{
					goodSyntax,
					{ExitCode: 1, CollectionError: &CollectionError{Kind: CollectionErrorSyntax, Files: []string{"src/peer.py"}}},
				},
			},
			want: VerificationTimeout,
		},
		"only-one-repetition-has-collection-error": {
			e: Evidence{
				Baseline: baselineKilled, Cross: crossKilled, Changes: pyChanges,
				Candidate: []Run{goodSyntax, {ExitCode: 2}},
			},
			want: VerificationTimeout,
		},
		"candidate-repetition-timed-out": {
			e: Evidence{
				Baseline: baselineKilled, Cross: crossKilled, Changes: pyChanges,
				Candidate: []Run{goodSyntax, {ExitCode: 124, TimedOut: true, CollectionError: goodSyntax.CollectionError}},
			},
			want: VerificationTimeout,
		},
		"candidate-repetition-oom": {
			e: Evidence{
				Baseline: baselineKilled, Cross: crossKilled, Changes: pyChanges,
				Candidate: []Run{goodSyntax, {ExitCode: 137, OutOfMemory: true, CollectionError: goodSyntax.CollectionError}},
			},
			want: VerificationOutOfMemory,
		},
		"stopped-repeating-short-candidate-list": {
			e: Evidence{
				Baseline: baselineKilled, Cross: crossKilled, Changes: pyChanges,
				Candidate: []Run{{ExitCode: 124, TimedOut: true, CollectionError: goodSyntax.CollectionError}},
			},
			want: VerificationTimeout,
		},
		"candidate-exit-124-unmarked": {
			e: Evidence{
				Baseline: baselineKilled, Cross: crossKilled, Changes: pyChanges,
				Candidate: runs(2, Run{ExitCode: 124, CollectionError: goodSyntax.CollectionError}),
			},
			want: VerificationTimeout,
		},
		"candidate-exit-125": {
			e: Evidence{
				Baseline: baselineKilled, Cross: crossKilled, Changes: pyChanges,
				Candidate: runs(2, Run{ExitCode: 125, CollectionError: goodSyntax.CollectionError}),
			},
			want: VerificationTimeout,
		},
		"candidate-exit-signal-137": {
			e: Evidence{
				Baseline: baselineKilled, Cross: crossKilled, Changes: pyChanges,
				Candidate: runs(2, Run{ExitCode: 137, CollectionError: goodSyntax.CollectionError}),
			},
			want: VerificationTimeout,
		},
		"candidate-had-passing-test": {
			e: Evidence{
				Baseline: baselineKilled, Cross: crossKilled, Changes: pyChanges,
				Candidate: runs(2, Run{
					ExitCode:        1,
					Tests:           map[string]string{id("a"): Pass, id("b"): Fail},
					CollectionError: goodSyntax.CollectionError,
				}),
			},
			want: VerificationTimeout,
		},
		"candidate-passed-zero-exit": {
			e: Evidence{
				Baseline: baselineKilled, Cross: crossKilled, Changes: pyChanges,
				Candidate: runs(2, Run{ExitCode: 0, Tests: map[string]string{id("a"): Pass}}),
			},
			want: VerificationTimeout,
		},
		"delta-refusal-harness-changed-first": {
			e: Evidence{
				Baseline: baselineKilled, Cross: crossKilled,
				Changes:   append(append([]Change{}, pyChanges...), Change{Path: "pyproject.toml"}),
				Candidate: runs(2, goodSyntax),
			},
			want: "harness-changed",
		},
		"delta-refusal-test-deleted-first": {
			e: Evidence{
				Baseline: baselineKilled, Cross: crossKilled,
				Changes:   append(append([]Change{}, pyChanges...), Change{Path: "tests/test_old.py", Deleted: true}),
				Candidate: runs(2, goodSyntax),
			},
			want: "test-deleted",
		},
	}

	for name, tc := range mutants {
		d := Decide(v, tc.e)
		if d.Passed || d.Reason != tc.want {
			t.Fatalf("mutant %s: got %+v, want Passed=false Reason=%q", name, d, tc.want)
		}
	}
}

func TestCollectionFailureChangesRulesVersion(t *testing.T) {
	if RulesVersion != "decide/v14" {
		t.Fatalf("RulesVersion = %q, want decide/v14", RulesVersion)
	}
}

func TestParseRunBoundsCollectionErrorAndProgress(t *testing.T) {
	for _, bad := range []string{
		`{"exitCode":0,"progress":49}`,
		`{"exitCode":124,"timedOut":true,"progress":-1}`,
		`{"exitCode":124,"timedOut":true,"progress":101}`,
		`{"exitCode":0,"collectionError":{"kind":"SyntaxError","files":["src/a.py"]}}`,
		`{"exitCode":2,"collectionError":{"kind":"RuntimeError","files":["src/a.py"]}}`,
		`{"exitCode":2,"collectionError":{"kind":"SyntaxError","files":[]}}`,
		`{"exitCode":2,"collectionError":{"kind":"SyntaxError","files":["src/b.py","src/a.py"]}}`,
		`{"exitCode":2,"collectionError":{"kind":"SyntaxError","files":["src/a.py","src/a.py"]}}`,
		`{"exitCode":2,"collectionError":{"kind":"SyntaxError","files":["../escape.py"]}}`,
	} {
		if _, err := ParseRun([]byte(bad)); err == nil {
			t.Fatalf("ParseRun accepted invalid run: %s", bad)
		}
	}
	for _, good := range []string{
		`{"exitCode":124,"timedOut":true,"progress":0}`,
		`{"exitCode":124,"timedOut":true,"progress":49}`,
		`{"exitCode":124,"timedOut":true,"progress":100}`,
		`{"exitCode":2,"collectionError":{"kind":"SyntaxError","files":["src/a.py"]}}`,
		`{"exitCode":2,"collectionError":{"kind":"ImportError","files":["src/a.py","tests/test_a.py"]}}`,
		`{"exitCode":2,"collectionError":{"kind":"SyntaxError","files":[],"truncated":true}}`,
	} {
		r, err := ParseRun([]byte(good))
		if err != nil {
			t.Fatalf("ParseRun rejected valid run %s: %v", good, err)
		}
		if _, err := ParseRun(r.Encode()); err != nil {
			t.Fatalf("round-trip failed for %s: %v", good, err)
		}
	}
}

func TestRunnerExtractsPythonCollectionErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		output    string
		wantKind  string
		wantFiles []string
		wantTrunc bool
	}{
		"pytest SyntaxError": {
			output: `__________________ ERROR collecting tests/test_peer.py ___________________
/usr/local/lib/python3.12/site-packages/_pytest/python.py:493: in importtestmodule
    mod = import_path(
E     File "WORKSPACE/src/peer.py", line 42
E       def broken(
E                 ^
E   SyntaxError: '(' was never closed
!!!!!!!!!!!!!!!!!!!! Interrupted: 1 error during collection !!!!!!!!!!!!!!!!!!!!`,
			wantKind:  CollectionErrorSyntax,
			wantFiles: []string{"src/peer.py"},
		},
		"pytest IndentationError normalized to SyntaxError": {
			output: `E     File "WORKSPACE/src/peer.py", line 12
E       return 1
E   IndentationError: unexpected indent`,
			wantKind:  CollectionErrorSyntax,
			wantFiles: []string{"src/peer.py"},
		},
		"pytest ImportError with stdlib frame first": {
			output: `__________________ ERROR collecting tests/test_peer.py ___________________
ImportError while importing test module 'WORKSPACE/tests/test_peer.py'.
Traceback:
/usr/lib/python3.12/importlib/__init__.py:90: in import_module
    return _bootstrap._gcd_import(name[level:], package, level)
tests/test_peer.py:3: in <module>
    from src.peer import missing_symbol
E   ImportError: cannot import name 'missing_symbol' from 'src.peer' (WORKSPACE/src/peer.py)`,
			wantKind:  CollectionErrorImport,
			wantFiles: []string{"tests/test_peer.py"},
		},
		"pytest ModuleNotFoundError normalized to ImportError": {
			output: `tests/test_peer.py:4: in <module>
    import nonexistent_pkg
E   ModuleNotFoundError: No module named 'nonexistent_pkg'`,
			wantKind:  CollectionErrorImport,
			wantFiles: []string{"tests/test_peer.py"},
		},
		"unittest SyntaxError": {
			output: `Traceback (most recent call last):
  File "WORKSPACE/src/peer.py", line 9
    x = [
         ^
SyntaxError: '[' was never closed`,
			wantKind:  CollectionErrorSyntax,
			wantFiles: []string{"src/peer.py"},
		},
		"outside workspace file marks truncated": {
			output: `  File "/usr/lib/python3.12/site-packages/pkg.py", line 10
    bad(
SyntaxError: invalid syntax`,
			wantKind:  CollectionErrorSyntax,
			wantFiles: []string{},
			wantTrunc: true,
		},
		"mixed SyntaxError and ImportError marks truncated": {
			output: `  File "WORKSPACE/src/a.py", line 1
SyntaxError: invalid syntax
tests/test_b.py:2: in <module>
E   ImportError: cannot import name 'x'`,
			wantKind:  CollectionErrorSyntax,
			wantFiles: []string{"src/a.py", "tests/test_b.py"},
			wantTrunc: true,
		},
	} {
		r, ws := runner(t, []string{"/bin/sh", "-c", "cat <<'EOF'\n" + strings.ReplaceAll(tc.output, "WORKSPACE", "REPLACE_WS") + "\nEOF\nexit 2"}, "")
		script := "cat <<'EOF'\n" + strings.ReplaceAll(tc.output, "WORKSPACE", filepath.Clean(ws)) + "\nEOF\nexit 2"
		r.Verification.Command = []string{"/bin/sh", "-c", script}
		r.Locate = true
		r.Summarize = true
		got, err := r.Run(context.Background())
		if err != nil {
			t.Fatalf("%s: Run error %v", name, err)
		}
		if got.CollectionError == nil {
			t.Fatalf("%s: expected CollectionError, got nil", name)
		}
		if got.CollectionError.Kind != tc.wantKind || got.CollectionError.Truncated != tc.wantTrunc || !reflect.DeepEqual(got.CollectionError.Files, tc.wantFiles) {
			t.Fatalf("%s: got %+v, want kind=%q files=%v trunc=%v", name, got.CollectionError, tc.wantKind, tc.wantFiles, tc.wantTrunc)
		}
		if _, err := ParseRun(got.Encode()); err != nil {
			t.Fatalf("%s: ParseRun failed: %v", name, err)
		}
	}
}

func TestRunnerPythonCollectionErrorEdgeCases(t *testing.T) {
	cases := map[string]struct {
		output    string
		wantKind  string
		wantFiles []string
		wantTrunc bool
	}{
		"unittest-discovery-syntax-error": {
			output: "ERROR: test_app (unittest.loader._FailedTest.test_app)\n" +
				"----------------------------------------------------------------------\n" +
				"ImportError: Failed to import test module: test_app\n" +
				"Traceback (most recent call last):\n" +
				"  File \"/usr/lib/python3.12/unittest/loader.py\", line 394, in _find_test_path\n" +
				"    module = self._get_module_from_name(name)\n" +
				"  File \"WORKSPACE/src/app.py\", line 3, in <module>\n" +
				"    def broken(\n" +
				"SyntaxError: '(' was never closed\n" +
				"Ran 1 test in 0.000s\n" +
				"FAILED (errors=1)\n",
			wantKind:  CollectionErrorSyntax,
			wantFiles: []string{"src/app.py"},
			wantTrunc: false,
		},
		"unittest-runtime-import-error-marked-truncated": {
			output: "ERROR: test_runs (tests.test_app.AppTest)\n" +
				"----------------------------------------------------------------------\n" +
				"Traceback (most recent call last):\n" +
				"  File \"WORKSPACE/tests/test_app.py\", line 10, in test_runs\n" +
				"    import missing_runtime_dep\n" +
				"ModuleNotFoundError: No module named 'missing_runtime_dep'\n" +
				"Ran 1 test in 0.001s\n" +
				"FAILED (errors=1)\n",
			wantKind:  CollectionErrorImport,
			wantFiles: []string{"tests/test_app.py"},
			wantTrunc: true,
		},
		"pytest-syntax-error-plus-runtime-error-in-unchanged-file": {
			output: "____ ERROR collecting tests/test_app.py ____\n" +
				"  File \"WORKSPACE/src/app.py\", line 4\n" +
				"    def broken(\n" +
				"SyntaxError: '(' was never closed\n" +
				"____ ERROR collecting tests/test_other.py ____\n" +
				"  File \"WORKSPACE/src/unchanged.py\", line 12, in <module>\n" +
				"    raise RuntimeError('bad env')\n" +
				"RuntimeError: bad env\n",
			wantKind:  CollectionErrorSyntax,
			wantFiles: []string{"src/app.py"},
			wantTrunc: true,
		},
		"discovery-error-log-line-does-not-truncate": {
			output: "ERROR: Plugin unavailable\n" +
				"  File \"WORKSPACE/src/app.py\", line 4\n" +
				"    def broken(\n" +
				"SyntaxError: '(' was never closed\n",
			wantKind:  CollectionErrorSyntax,
			wantFiles: []string{"src/app.py"},
			wantTrunc: false,
		},
		"unittest-subtest-runtime-import-error-marked-truncated": {
			output: "ERROR: test_runs (tests.test_app.AppTest) [case] (i=1)\n" +
				"----------------------------------------------------------------------\n" +
				"Traceback (most recent call last):\n" +
				"  File \"WORKSPACE/tests/test_app.py\", line 10, in test_runs\n" +
				"    import missing_runtime_dep\n" +
				"ModuleNotFoundError: No module named 'missing_runtime_dep'\n" +
				"Ran 1 test in 0.001s\n" +
				"FAILED (errors=1)\n",
			wantKind:  CollectionErrorImport,
			wantFiles: []string{"tests/test_app.py"},
			wantTrunc: true,
		},
	}

	for name, tc := range cases {
		r, ws := runner(t, []string{"/bin/sh", "-c", "exit 1"}, "")
		script := "cat <<'EOF'\n" + strings.ReplaceAll(tc.output, "WORKSPACE", filepath.Clean(ws)) + "\nEOF\nexit 1"
		r.Verification.Command = []string{"/bin/sh", "-c", script}
		r.Locate = true
		r.Summarize = true
		got, err := r.Run(context.Background())
		if err != nil {
			t.Fatalf("%s: Run error %v", name, err)
		}
		if got.CollectionError == nil {
			t.Fatalf("%s: expected CollectionError, got nil", name)
		}
		if got.CollectionError.Kind != tc.wantKind || got.CollectionError.Truncated != tc.wantTrunc || !reflect.DeepEqual(got.CollectionError.Files, tc.wantFiles) {
			t.Fatalf("%s: got %+v, want kind=%q files=%v trunc=%v", name, got.CollectionError, tc.wantKind, tc.wantFiles, tc.wantTrunc)
		}
	}
}

func TestRunnerExtractsTimeoutProgress(t *testing.T) {
	script := `printf 'tests/test_a.py .... [ 12%%]\ntests/test_b.py ..... [ 49%%]\n'; sleep 60`
	r, _ := runner(t, []string{"/bin/sh", "-c", script}, "")
	r.Verification.TimeoutSeconds = 1
	r.Diagnose = true
	got, err := r.Run(context.Background())
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !got.TimedOut || got.ExitCode != 124 {
		t.Fatalf("expected timeout, got %+v", got)
	}
	if got.Progress == nil || *got.Progress != 49 {
		t.Fatalf("expected Progress=49, got %+v", got.Progress)
	}
	if parsed, err := ParseRun(got.Encode()); err != nil || parsed.Progress == nil || *parsed.Progress != 49 {
		t.Fatalf("ParseRun round-trip: %+v %v", parsed, err)
	}
}
