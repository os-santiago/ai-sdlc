package verificationflow

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
)

// A routine dependency upgrade (a property bump, the suite unchanged)
// through the controller's comparison: refused by default, without an
// overlay or with a changed test file, passed by the dependency maintenance
// rule only with the installation policy and a mounted overlay, into a v2
// proof that is valid only while the installation enables the rule and
// whose PassMode names it.
func TestCompareRunsPassesADependencyMaintenanceCandidateOnlyWithThePolicy(t *testing.T) {
	v := project.Verification{Repeat: 2, TestGlobs: []string{"**/src/test/**"}, Result: project.Result{ExitCode: true, JUnitPath: "target/report.xml"},
		Dependencies: &project.Dependencies{CachePath: "/deps", KeyGlobs: []string{"**/pom.xml"}}}
	existing, added := strings.Repeat("a", 64), strings.Repeat("b", 64)
	bump := project.DependencyVersionChange{Path: "rest-villains/pom.xml", GroupID: "io.quarkiverse.openapi.generator", ArtifactID: "quarkus-openapi-generator-server",
		Property: "quarkus-openapi-generator.version", From: "2.24.0", To: "2.25.0"}
	changes := []repositorytests.Change{{Path: "rest-villains/pom.xml", VersionOnly: true, DependencyVersions: []project.DependencyVersionChange{bump}}}
	withTest := append(append([]repositorytests.Change{}, changes...), repositorytests.Change{Path: "rest-villains/src/test/java/VillainTest.java"})
	both := repositorytests.Run{ExitCode: 0, Tests: map[string]string{existing: repositorytests.Pass, added: repositorytests.Pass}}
	lines := map[string]repositorytests.Run{
		repositorytests.RunBaseline:  both,
		repositorytests.RunCross:     both,
		repositorytests.RunCandidate: both,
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
	if _, _, err := compareRuns(v, changes, collect, ok, stage); !errors.As(err, &refused) || refused.Reason != "no-test-change" {
		t.Fatal("default policy", err)
	}
	policy := repositorytests.Policy{DependencyMaintenance: true}
	if _, _, err := compareRunsWith(v, changes, policy, false, collect, ok, stage); !errors.As(err, &refused) || refused.Reason != "no-test-change" {
		t.Fatal("without an overlay", err)
	}
	if _, _, err := compareRunsWith(v, withTest, policy, true, collect, ok, stage); !errors.As(err, &refused) || refused.Reason != "no-failing-test" {
		t.Fatal("with a changed test", err)
	}
	decision, logs, err := compareRunsWith(v, changes, policy, true, collect, ok, stage)
	if err != nil || !decision.Passed || decision.Reason != repositorytests.DependencyMaintenance || !decision.Summary.DependencyMaintenance {
		t.Fatalf("maintenance pass %+v %v", decision, err)
	}
	raw, _ := json.Marshal(decision)
	command := verification.Command{Recipe: repositorytests.Recipe, SourceSHA: strings.Repeat("a", 40)}
	proof := BehaviorProof{Version: BehaviorProofV2, Command: command, ToolchainImage: "registry.example/java@sha256:" + strings.Repeat("d", 64),
		BaselineResultSHA256: logs["baseline"], CandidateResultSHA256: logs["candidate"], CrossResultSHA256: logs["tests"], Decision: raw,
		ResourceUIDs: uidsFor("config", "baseline", "tests", "candidate"), BehaviorVerified: true}
	encoded, _ := json.Marshal(proof)
	var stored BehaviorProof
	if authority.DecodeStrict(encoded, &stored) != nil || ValidBehaviorProof(stored, command) {
		t.Fatal("maintenance proof accepted without the installation policy")
	}
	t.Setenv("AI_SDLC_VERIFICATION_DEPENDENCY_MAINTENANCE", "true")
	if !ValidBehaviorProof(stored, command) || PassMode(stored) != repositorytests.DependencyMaintenance {
		t.Fatal("maintenance proof refused")
	}
	// The reason and the summary flag must agree, and no other reason passes.
	for _, d := range []repositorytests.Decision{
		{Passed: true, Reason: repositorytests.DependencyMaintenance},
		{Passed: true, Summary: repositorytests.Summary{DependencyMaintenance: true}},
		{Passed: true, Reason: "no-failing-test"},
		{Passed: false, Reason: repositorytests.DependencyMaintenance, Summary: repositorytests.Summary{DependencyMaintenance: true}},
	} {
		bad := proof
		bad.Decision, _ = json.Marshal(d)
		if ValidBehaviorProof(bad, command) || PassMode(bad) != "" {
			t.Fatalf("inconsistent decision accepted %+v", d)
		}
	}
	plain := proof
	plain.Decision, _ = json.Marshal(repositorytests.Decision{Passed: true, Summary: repositorytests.Summary{FailToPass: 1}})
	if !ValidBehaviorProof(plain, command) || PassMode(plain) != "" {
		t.Fatal("a fail-to-pass proof changed")
	}
	// Turning the policy off later invalidates the pass, not other proofs.
	for _, off := range []string{"false", "", "yes"} {
		t.Setenv("AI_SDLC_VERIFICATION_DEPENDENCY_MAINTENANCE", off)
		if ValidBehaviorProof(stored, command) || !ValidBehaviorProof(plain, command) {
			t.Fatal("policy off", off)
		}
	}
}

func TestParseDependencyMaintenanceIsStrict(t *testing.T) {
	for value, want := range map[string]bool{"": false, "false": false, "true": true} {
		got, err := ParseDependencyMaintenance(func(string) string { return value })
		if err != nil || got != want {
			t.Fatal(value, got, err)
		}
	}
	for _, value := range []string{"TRUE", "1", "yes", "true "} {
		if got, err := ParseDependencyMaintenance(func(string) string { return value }); err == nil || got {
			t.Fatal("accepted", value)
		}
	}
}
