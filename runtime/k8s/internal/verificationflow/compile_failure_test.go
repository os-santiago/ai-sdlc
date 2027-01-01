package verificationflow

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
)

// End to end through the controller's comparison (issue 972): result lines
// as the runner encodes them, a cross run that could not compile the new test
// class and a candidate run that maps the test to that class, decide a pass
// marked as compile evidence, whose decision binds into a valid v2 proof.
func TestCompareRunsPassesACompileFailureOnTheBaseIntoTheProof(t *testing.T) {
	v := project.Verification{Repeat: 1, TestGlobs: []string{"src/test/java/**"}, Result: project.Result{ExitCode: true, JUnitPath: "target/report.xml"}}
	existing, count := strings.Repeat("a", 64), strings.Repeat("c", 64)
	heroTest := "src/test/java/org/acme/HeroServiceTest.java"
	changes := []repositorytests.Change{{Path: "src/main/java/org/acme/HeroService.java"}, {Path: heroTest, Added: true}}
	lines := map[string]repositorytests.Run{
		repositorytests.RunBaseline: {ExitCode: 0, Tests: map[string]string{existing: repositorytests.Pass}},
		repositorytests.RunCross:    {ExitCode: 1, CompileErrors: &repositorytests.CompileErrors{Files: []string{heroTest}}},
		repositorytests.RunCandidate: {ExitCode: 0, Tests: map[string]string{existing: repositorytests.Pass, count: repositorytests.Pass},
			Classes: map[string]string{existing: repositorytests.ClassKey("org.acme.ExistingTest"), count: repositorytests.ClassKey("org.acme.HeroServiceTest")}},
	}
	collect := func(run string) ([]repositorytests.Run, []byte, error) {
		raw := lines[run].Encode()
		parsed, err := repositorytests.ParseRun(raw)
		if err != nil {
			t.Fatal(run, err)
		}
		return []repositorytests.Run{parsed}, append(raw, '\n'), nil
	}
	decision, logs, err := compareRuns(v, changes, collect, func() error { return nil }, func(string) {})
	if err != nil || !decision.Passed || decision.Summary.FailToPass != 1 || decision.Summary.CompileFailToPass != 1 ||
		len(decision.Summary.CompileErrorFiles) != 1 || decision.Summary.CompileErrorFiles[0] != heroTest {
		t.Fatalf("decision %+v %v", decision, err)
	}
	if logs["tests"] != authority.Digest(append(lines[repositorytests.RunCross].Encode(), '\n')) {
		t.Fatal("cross result digest", logs)
	}
	raw, _ := json.Marshal(decision)
	command := verification.Command{Recipe: repositorytests.Recipe, SourceSHA: strings.Repeat("a", 40)}
	proof := BehaviorProof{Version: BehaviorProofV2, Command: command, ToolchainImage: "registry.example/java@sha256:" + strings.Repeat("d", 64),
		BaselineResultSHA256: logs["baseline"], CandidateResultSHA256: logs["candidate"], CrossResultSHA256: logs["tests"], Decision: raw,
		ResourceUIDs: uidsFor("config", "baseline", "tests", "candidate"), BehaviorVerified: true}
	encoded, _ := json.Marshal(proof)
	var stored BehaviorProof
	if authority.DecodeStrict(encoded, &stored) != nil || !ValidBehaviorProof(stored, command) {
		t.Fatal("proof refused")
	}
	var bound repositorytests.Decision
	if authority.DecodeStrict(stored.Decision, &bound) != nil || bound.Digest() != decision.Digest() || bound.Summary.CompileFailToPass != 1 {
		t.Fatalf("decision not bound: %+v", bound)
	}
	// Without the candidate's classes the same cross run proves nothing.
	candidate := lines[repositorytests.RunCandidate]
	candidate.Classes = nil
	lines[repositorytests.RunCandidate] = candidate
	if _, _, err := compareRuns(v, changes, collect, func() error { return nil }, func(string) {}); err == nil {
		t.Fatal("an unmapped test passed")
	}
}
