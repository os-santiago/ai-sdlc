package verificationflow

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
)

// Issue #1303: a run the runner observed being killed, by the verification
// timeout or the out-of-memory killer, stops the verification as an
// infrastructure outcome: not a refusal, so no failure record and no repair.
// The uncertain stop names the cause (schema 74) and the log names the
// killed run.
func TestCompareRunsStopsAKilledRunAsInfrastructure(t *testing.T) {
	v := project.Verification{Repeat: 2, TestGlobs: []string{"**/src/test/**"}, Result: project.Result{ExitCode: true, JUnitPath: "target/report.xml"}}
	existing, added := strings.Repeat("a", 64), strings.Repeat("b", 64)
	changes := []repositorytests.Change{{Path: "src/main/java/Hero.java"}, {Path: "src/test/java/HeroTest.java"}}
	summary := failuresummary.Empty()
	passed := repositorytests.Run{ExitCode: 0, Tests: map[string]string{existing: repositorytests.Pass, added: repositorytests.Pass}}
	timedOut := repositorytests.Run{ExitCode: 124, TimedOut: true, Failure: &summary, Diagnostic: "[INFO] Running org.acme.HeroIT"}
	outOfMemory := repositorytests.Run{ExitCode: 137, OutOfMemory: true, Failure: &summary, Diagnostic: "[ERROR] The forked VM terminated without properly saying goodbye"}
	for name, c := range map[string]struct {
		candidate         []repositorytests.Run
		cross             repositorytests.Run
		reason, detail    string
		diagnosticPresent bool
	}{
		// The runner stopped repeating after the killed first repetition.
		"candidate timeout": {[]repositorytests.Run{timedOut}, repositorytests.Run{ExitCode: 1, Tests: map[string]string{existing: repositorytests.Pass, added: repositorytests.Fail}},
			repositorytests.VerificationTimeout, "run=candidate repetition=1", true},
		"candidate out of memory": {[]repositorytests.Run{passed, outOfMemory}, repositorytests.Run{ExitCode: 1, Tests: map[string]string{existing: repositorytests.Pass, added: repositorytests.Fail}},
			repositorytests.VerificationOutOfMemory, "run=candidate repetition=2", true},
		// The cross run carries no excerpt; the log still names it.
		"cross timeout": {[]repositorytests.Run{passed, passed}, repositorytests.Run{ExitCode: 124, TimedOut: true},
			repositorytests.VerificationTimeout, "run=cross repetition=1", false},
	} {
		lines := map[string][]repositorytests.Run{
			repositorytests.RunBaseline:  {{ExitCode: 0, Tests: map[string]string{existing: repositorytests.Pass}}},
			repositorytests.RunCross:     {c.cross},
			repositorytests.RunCandidate: c.candidate,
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
		ok, stage := func() error { return nil }, func(string) {}
		var refused DecisionError
		_, _, err := compareRunsWith(v, changes, repositorytests.Policy{}, false, collect, ok, stage)
		if !errors.As(err, &refused) || refused.Reason != c.reason || !refused.Infrastructure() {
			t.Fatal(name, err)
		}
		if refused.Failure != nil || refused.CandidateResultSHA256 != "" {
			t.Fatal(name, "an infrastructure stop carries a failure summary")
		}
		if _, ok := failureToRecord(true, true, "comparison-failed", refused, "id", "digest", "tree"); ok {
			t.Fatal(name, "an infrastructure stop records a failure record")
		}
		if got := DiagnosticStage(fmt.Errorf("wrapped: %w", err)); got != c.reason {
			t.Fatal(name, "stage", got)
		}
		if got := StopDetail(err); got != c.detail {
			t.Fatal(name, "detail", got)
		}
		if got := stopDecision("uncertain", refused); got != c.reason {
			t.Fatal(name, "the uncertain stop does not name its cause", got)
		}
		if got := stopDecision("comparison-failed", refused); got != "" {
			t.Fatal(name, "an infrastructure reason names a refusal", got)
		}
		if diagnostics := OperatorDiagnostics(err); (len(diagnostics) != 0) != c.diagnosticPresent {
			t.Fatal(name, "operator diagnostics", diagnostics)
		}
		if err.Error() != "verification stopped: "+c.reason {
			t.Fatal(name, err.Error())
		}
	}
}

// The kill detail names only a known run with a bounded repetition, and
// only for the kill stops.
func TestKillDetailIsBounded(t *testing.T) {
	for _, refused := range []DecisionError{
		{Reason: repositorytests.VerificationTimeout, Run: "other", Repetition: 1},
		{Reason: repositorytests.VerificationTimeout, Run: repositorytests.RunCandidate, Repetition: 4},
		{Reason: repositorytests.VerificationTimeout, Run: repositorytests.RunCandidate},
		{Reason: repositorytests.CandidateDependenciesUnavailable, Run: repositorytests.RunCandidate, Repetition: 1},
		{Reason: "candidate-failed", Run: repositorytests.RunCandidate, Repetition: 1},
	} {
		if got := killDetail(refused); got != "" {
			t.Fatal(refused, got)
		}
	}
	if got := killDetail(DecisionError{Reason: repositorytests.VerificationOutOfMemory, Run: repositorytests.RunBaseline, Repetition: 1}); got != "run=baseline repetition=1" {
		t.Fatal(got)
	}
}
