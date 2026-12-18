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

// Issue #1082: a candidate whose runs fail only because the offline overlay
// lacks an artifact its dependency version update needs is stopped as an
// infrastructure outcome: not a refusal, so no stop decision, no failure
// record and no repair, and the operator log names the reason and keeps the
// run's excerpt.
func TestCompareRunsStopsAMissingDependencyAsInfrastructure(t *testing.T) {
	v := project.Verification{Repeat: 2, TestGlobs: []string{"**/src/test/**"}, Result: project.Result{ExitCode: true, JUnitPath: "target/report.xml"},
		Dependencies: &project.Dependencies{CachePath: "/deps", KeyGlobs: []string{"**/pom.xml"}}}
	existing, added := strings.Repeat("a", 64), strings.Repeat("b", 64)
	bump := project.DependencyVersionChange{Path: "rest-villains/pom.xml", GroupID: "io.quarkiverse.openapi.generator", ArtifactID: "quarkus-openapi-generator-server",
		Property: "quarkus-openapi-generator.version", From: "2.24.0", To: "2.25.0"}
	changes := []repositorytests.Change{{Path: "rest-villains/pom.xml", VersionOnly: true, DependencyVersions: []project.DependencyVersionChange{bump}},
		{Path: "rest-villains/src/test/java/VillainTest.java"}}
	summary := failuresummary.Empty()
	summary.MissingDependencies = true
	failed := repositorytests.Run{ExitCode: 1, MissingDependencies: true, Failure: &summary,
		Diagnostic: "[ERROR] Failed to collect dependencies of io.quarkiverse.openapi.generator:quarkus-openapi-generator-server-deployment:jar:2.25.0"}
	lines := map[string]repositorytests.Run{
		repositorytests.RunBaseline:  {ExitCode: 0, Tests: map[string]string{existing: repositorytests.Pass}},
		repositorytests.RunCross:     {ExitCode: 1, Tests: map[string]string{existing: repositorytests.Pass, added: repositorytests.Fail}},
		repositorytests.RunCandidate: failed,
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
	_, _, err := compareRunsWith(v, changes, repositorytests.Policy{}, true, collect, ok, stage)
	if !errors.As(err, &refused) || refused.Reason != repositorytests.CandidateDependenciesUnavailable || !refused.Infrastructure() {
		t.Fatal("missing dependency", err)
	}
	if refused.Failure != nil || refused.CandidateResultSHA256 != "" {
		t.Fatal("an infrastructure stop carries a failure summary")
	}
	if _, ok := failureToRecord(true, true, "comparison-failed", refused, "id", "digest", "tree"); ok {
		t.Fatal("an infrastructure stop records a failure record")
	}
	if got := DiagnosticStage(fmt.Errorf("wrapped: %w", err)); got != repositorytests.CandidateDependenciesUnavailable {
		t.Fatal("stage", got)
	}
	// Issue #1092 (schema 69): the uncertain stop names the reason, so the
	// flow console can; it is never recorded as a refusal's decision.
	if got := stopDecision("uncertain", refused); got != repositorytests.CandidateDependenciesUnavailable {
		t.Fatal("the uncertain stop does not name its reason", got)
	}
	if got := stopDecision("comparison-failed", refused); got != "" {
		t.Fatal("an infrastructure reason names a refusal", got)
	}
	// The cross run's failed test digests come first (run order), then the
	// failed candidate repetitions' excerpts.
	if lines := OperatorDiagnostics(err); len(lines) != 3 || lines[0] != `run=cross repetition=1 exitCode=1 failed="`+added+`"` ||
		!strings.Contains(lines[1], "run=candidate") || !strings.Contains(lines[1], "Failed to collect dependencies") {
		t.Fatal("operator diagnostics", lines)
	}
	if err.Error() != "verification stopped: candidate-dependencies-unavailable" {
		t.Fatal(err.Error())
	}
	// A real failure next to the same output stays a repairable refusal
	// with its summary.
	failed.Tests = map[string]string{added: repositorytests.Fail}
	lines[repositorytests.RunCandidate] = failed
	if _, _, err := compareRunsWith(v, changes, repositorytests.Policy{}, true, collect, ok, stage); !errors.As(err, &refused) ||
		refused.Reason != "candidate-failed" || refused.Infrastructure() || refused.Failure == nil {
		t.Fatal("a failing test escaped", err)
	}
	if got := DiagnosticStage(refused); got != "refused-candidate-failed" {
		t.Fatal(got)
	}
}
