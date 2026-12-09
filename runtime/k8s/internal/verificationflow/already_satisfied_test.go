package verificationflow

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
)

// Issue #1100 (quarkus-super-heroes #43): a candidate that only adds tests
// passing on the base code is refused already-satisfied: recorded as a
// refusal with its decision (so the flow console names it), with no failure
// record (so it is never repaired), and logged as a stop that names the
// outcome rather than a refused candidate.
func TestCompareRunsNamesAnAlreadySatisfiedCandidate(t *testing.T) {
	v := project.Verification{Repeat: 2, TestGlobs: []string{"**/src/test/**"}, Result: project.Result{ExitCode: true, JUnitPath: "target/report.xml"}}
	existing, added := strings.Repeat("a", 64), strings.Repeat("b", 64)
	changes := []repositorytests.Change{{Path: "rest-heroes/src/test/java/HeroCountTest.java", Added: true}}
	passing := repositorytests.Run{ExitCode: 0, Tests: map[string]string{existing: repositorytests.Pass, added: repositorytests.Pass}}
	lines := map[string]repositorytests.Run{
		repositorytests.RunBaseline:  {ExitCode: 0, Tests: map[string]string{existing: repositorytests.Pass}},
		repositorytests.RunCross:     passing,
		repositorytests.RunCandidate: passing,
	}
	collect := func(run string) ([]repositorytests.Run, []byte, error) {
		raw := lines[run].Encode()
		parsed, err := repositorytests.ParseRun(raw)
		if err != nil {
			t.Fatal(run, err)
		}
		n := 1
		if run == repositorytests.RunCandidate {
			n = 2
		}
		out, encoded := []repositorytests.Run{}, []byte{}
		for i := 0; i < n; i++ {
			out, encoded = append(out, parsed), append(append(encoded, raw...), '\n')
		}
		return out, encoded, nil
	}
	ok, stage := func() error { return nil }, func(string) {}
	var refused DecisionError
	_, _, err := compareRunsWith(v, changes, repositorytests.Policy{}, false, collect, ok, stage)
	if !errors.As(err, &refused) || refused.Reason != repositorytests.AlreadySatisfied || !refused.AlreadySatisfied() || refused.Infrastructure() {
		t.Fatal("already satisfied", err)
	}
	// No failure summary; the candidate result digest is kept for the
	// reviewer's disagreement (issue #1102).
	if refused.Failure != nil || refused.CandidateResultSHA256 == "" {
		t.Fatal("an already-satisfied refusal carries a failure summary or lacks its result digest")
	}
	// Never repairable, whatever the installation enables.
	if _, ok := failureToRecord(true, true, "comparison-failed", refused, "id", "digest", "tree"); ok {
		t.Fatal("an already-satisfied refusal records a failure record")
	}
	if got := stopDecision("comparison-failed", refused); got != "already-satisfied" {
		t.Fatal("stop decision", got)
	}
	if got := DiagnosticStage(fmt.Errorf("wrapped: %w", err)); got != "already-satisfied" {
		t.Fatal("stage", got)
	}
	if err.Error() != "verification stopped: already-satisfied" {
		t.Fatal(err.Error())
	}
	// The same tests next to a non-test change keep the repairable
	// missing-tests refusal.
	changes = append(changes, repositorytests.Change{Path: "rest-heroes/src/main/java/HeroResource.java"})
	if _, _, err := compareRunsWith(v, changes, repositorytests.Policy{}, false, collect, ok, stage); !errors.As(err, &refused) ||
		refused.Reason != "no-failing-test" || refused.AlreadySatisfied() || refused.Failure == nil {
		t.Fatal("a non-test change escaped the repair", err)
	}
	if got := DiagnosticStage(refused); got != "refused-no-failing-test" {
		t.Fatal(got)
	}
}
