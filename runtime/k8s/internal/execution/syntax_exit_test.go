package execution

import (
	"context"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
)

// Issue #1831: the launcher's syntax-invalid exit (29) is never exported or
// captured, so the candidate never reaches verification. It stops as
// generation-syntax and keeps the first unparseable file's location, from
// the termination record, with the observation. A worker role provisioned
// before the column grant still records the observation, without it; a
// record without a location keeps none.
func TestSyntaxInvalidExitStopsBeforeVerificationWithItsLocation(t *testing.T) {
	for _, scenario := range []struct {
		name, path string
		line       int
		revoke     bool
		want       string
	}{
		{"location", "src/context_peer/gateway.py", 1397, false, "src/context_peer/gateway.py:1397"},
		{"no-location", "", 0, false, ":-1"},
		{"grant-predates-column", "src/context_peer/gateway.py", 1397, true, ":-1"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f, l, _, raw, pod := exitedWorkerFixture(t)
			candidatePrivileges(t, f.preparationFixture.fixture)
			if scenario.revoke {
				if _, err := f.Admin.Pool.Exec(`REVOKE INSERT(syntax_path,syntax_line) ON execution_failures FROM aisdlc_worker`); err != nil {
					t.Fatal(err)
				}
			}
			end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.SyntaxInvalidExitCode, raw: raw,
				scc: executor.SCCTermination{Label: "exit:0", SyntaxPath: scenario.path, SyntaxLine: scenario.line}}
			stage := "execution"
			record, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.SyntaxInvalidExitCode}, &stage)
			if code, recorded := WorkerFailureDiagnostic(err); record.RequestID != "" || code != candidate.SyntaxInvalidExitCode || !recorded || DiagnosticStage(err) != GenerationSyntaxStage {
				t.Fatal("syntax-invalid exit continued", err, DiagnosticStage(err))
			}
			if end.exports != 0 || f.Count(t, `SELECT count(*) FROM execution_candidates`) != 0 || f.Count(t, `SELECT count(*) FROM verification_requests`) != 0 {
				t.Fatal("syntax-invalid exit exported or reached verification")
			}
			var got string
			if err := f.Admin.Pool.QueryRow(`SELECT COALESCE(syntax_path,'')||':'||COALESCE(syntax_line,-1) FROM execution_failures WHERE exit_code=29`).Scan(&got); err != nil || got != scenario.want {
				t.Fatalf("location %q, want %q (%v)", got, scenario.want, err)
			}
			path, line, ok := GenerationSyntaxDiagnostic(err)
			if (scenario.path != "") != ok || path != scenario.path || line != scenario.line {
				t.Fatal("diagnostic", path, line, ok)
			}
		})
	}
}

func TestGenerationSyntaxStageAndDiagnostic(t *testing.T) {
	for _, assignment := range []string{`{"attempt":1}`, `{"attempt":2,"repair":null}`, `not json`} {
		if workerExitStage([]byte(assignment), candidate.SyntaxInvalidExitCode) != GenerationSyntaxStage {
			t.Fatal("stage", assignment)
		}
	}
	// Twins: the neighbouring codes keep their stages.
	if workerExitStage([]byte(`{"attempt":1}`), candidate.UnbuiltFinalEditExitCode) != "" || workerExitStage([]byte(`{"attempt":1}`), 30) != "" {
		t.Fatal("other exits")
	}
	err := GenerationSyntaxStopForTest("src/a.py", 3)
	if DiagnosticStage(err) != "generation-syntax" {
		t.Fatal(DiagnosticStage(err))
	}
	if path, line, ok := GenerationSyntaxDiagnostic(err); !ok || path != "src/a.py" || line != 3 {
		t.Fatal(path, line, ok)
	}
	// A location on any other stop, or an unclean one, is not named.
	other := workerFailure{code: 1, stage: "", scc: executor.SCCTermination{Label: "exit:1", SyntaxPath: "src/a.py", SyntaxLine: 3}}
	if _, _, ok := GenerationSyntaxDiagnostic(other); ok {
		t.Fatal("location on another stop")
	}
	if _, _, ok := GenerationSyntaxDiagnostic(GenerationSyntaxStopForTest("../a.py", 3)); ok {
		t.Fatal("unclean path named")
	}
}
