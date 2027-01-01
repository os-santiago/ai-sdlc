package repositorytests

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

var maintenance = Policy{DependencyMaintenance: true}

// bump is an accepted property version update of rest-villains/pom.xml.
func bump() Change {
	c := versionChange("rest-villains/pom.xml", "2.24.0", "2.25.0")
	c.GroupID, c.ArtifactID, c.Property = "io.quarkiverse.openapi.generator", "quarkus-openapi-generator-server", "quarkus-openapi-generator.version"
	return Change{Path: "rest-villains/pom.xml", VersionOnly: true, DependencyVersions: []project.DependencyVersionChange{c}}
}

// unchanged is a routine upgrade's evidence: the candidate changes only the
// version, and every run passes the same, unchanged suite.
func unchanged() Evidence {
	same := Run{ExitCode: 0, Tests: map[string]string{id("a"): Pass, id("b"): Pass}}
	return Evidence{Baseline: same, Cross: same, Candidate: runs(2, same), Changes: []Change{bump()}, Overlay: true}
}

func TestDependencyMaintenancePassesARoutineUpgrade(t *testing.T) {
	v := dependencyDecision()
	d := DecideWith(v, unchanged(), maintenance)
	if !d.Passed || d.Reason != DependencyMaintenance || !d.Summary.DependencyMaintenance || d.Summary.FailToPass != 0 ||
		len(d.Summary.DependencyVersionChanges) != 1 || len(d.Summary.ChangedTestFiles) != 0 {
		t.Fatal("routine upgrade", d)
	}
	raw, _ := json.Marshal(d)
	if !strings.Contains(string(raw), `"reason":"dependency-maintenance"`) || !strings.Contains(string(raw), `"dependencyMaintenance":true`) {
		t.Fatal("decision encoding", string(raw))
	}
	// A whitespace-only POM next to the update is still version only.
	e := unchanged()
	e.Changes = append(e.Changes, Change{Path: "rest-heroes/pom.xml", VersionOnly: true, DependencyVersions: []project.DependencyVersionChange{}})
	if d := DecideWith(v, e, maintenance); !d.Passed || d.Reason != DependencyMaintenance {
		t.Fatal("whitespace POM", d)
	}
	if !PassedReason("") || !PassedReason(DependencyMaintenance) || PassedReason("no-failing-test") {
		t.Fatal("passed reasons")
	}
}

func TestUpgradeAcceptsOnlyStrictlyNewerReleases(t *testing.T) {
	for _, c := range [][2]string{{"2.24.0", "2.25.0"}, {"1.9", "1.10.0"}, {"2.25", "2.25.1"}, {"3.2.0.Final", "3.2.1.Final"}, {"32.1.2-jre", "33.0.0-jre"}, {"9", "10"}} {
		if !Upgrade(versionChange("pom.xml", c[0], c[1])) {
			t.Fatal("upgrade refused", c)
		}
	}
	for _, c := range [][2]string{{"2.17.1", "2.14.1"}, {"2.25.0", "2.25.0"}, {"2.25", "2.25.0"}, {"1.9", ""}, {"3.2.0.Final", "3.3.0"},
		{"3.2.0", "3.3.0.CR1"}, {"1.0-SNAPSHOT", "1.1"}, {"abc", "1.0"}, {"1.0", "x1.1"}, {"10", "9"}} {
		if Upgrade(versionChange("pom.xml", c[0], c[1])) {
			t.Fatal("not an upgrade accepted", c)
		}
	}
}

func TestDependencyMaintenanceIsOffByDefault(t *testing.T) {
	v := dependencyDecision()
	e := unchanged()
	for _, d := range []Decision{Decide(v, e), DecideWith(v, e, Policy{})} {
		raw, _ := json.Marshal(d)
		if d.Passed || d.Reason != "no-test-change" || strings.Contains(string(raw), "dependencyMaintenance") {
			t.Fatal("default policy", string(raw))
		}
	}
	// A real fail-to-pass decision is unchanged by the policy: same reason,
	// same summary bytes, same digest.
	real := Evidence{Baseline: baseline, Cross: cross, Candidate: runs(2, candidate), Changes: append(append([]Change{}, changes...), bump()), Overlay: true}
	if a, b := Decide(v, real), DecideWith(v, real, maintenance); !a.Passed || a.Reason != "" || a.Digest() != b.Digest() {
		t.Fatal("fail-to-pass decision changed", a, b)
	}
	e = unchanged()
	e.Changes = append(e.Changes, Change{Path: "rest-villains/upgrade_test.go", Added: true})
	if d := Decide(v, e); d.Reason != "no-failing-test" {
		t.Fatal("default policy with a test", d.Reason)
	}
}

func TestDependencyMaintenanceRefusesEachMissingCondition(t *testing.T) {
	failing := Run{ExitCode: 1, Tests: map[string]string{id("a"): Pass, id("b"): Fail}}
	downgrade := bump()
	downgrade.DependencyVersions = []project.DependencyVersionChange{versionChange("rest-villains/pom.xml", "2.17.1", "2.14.1")}
	removal := bump()
	removal.DependencyVersions = []project.DependencyVersionChange{versionChange("rest-villains/pom.xml", "2.17.1", "")}
	mixed := bump()
	mixed.DependencyVersions = append(mixed.DependencyVersions, versionChange("rest-villains/pom.xml", "1.10.0", "1.9"))
	for name, c := range map[string]struct {
		edit func(*Evidence, *project.Verification)
		want string
	}{
		// The suite is the only evidence: any changed test file refuses.
		"added test": {func(e *Evidence, _ *project.Verification) {
			e.Changes = append(e.Changes, Change{Path: "rest-villains/upgrade_test.go", Added: true})
		}, "no-failing-test"},
		"modified existing test": {func(e *Evidence, _ *project.Verification) {
			e.Changes = append(e.Changes, Change{Path: "rest-villains/villain_test.go"})
		}, "no-failing-test"},
		"test resource": {func(e *Evidence, v *project.Verification) {
			v.TestGlobs = append(v.TestGlobs, "**/src/test/**")
			e.Changes = append(e.Changes, Change{Path: "rest-villains/src/test/resources/junit-platform.properties", Added: true})
		}, "no-failing-test"},
		"test service extension": {func(e *Evidence, v *project.Verification) {
			v.TestGlobs = append(v.TestGlobs, "**/src/test/**")
			e.Changes = append(e.Changes, Change{Path: "rest-villains/src/test/resources/META-INF/services/org.junit.jupiter.api.extension.Extension", Added: true})
		}, "no-failing-test"},
		"downgrade with a modified test": {func(e *Evidence, _ *project.Verification) {
			e.Changes = []Change{downgrade, {Path: "rest-villains/villain_test.go"}}
		}, "no-failing-test"},
		"downgrade":                   {func(e *Evidence, _ *project.Verification) { e.Changes = []Change{downgrade} }, "no-test-change"},
		"removed version":             {func(e *Evidence, _ *project.Verification) { e.Changes = []Change{removal} }, "no-test-change"},
		"upgrade next to a downgrade": {func(e *Evidence, _ *project.Verification) { e.Changes = []Change{mixed} }, "no-test-change"},
		"source change": {func(e *Evidence, _ *project.Verification) {
			e.Changes = append(e.Changes, Change{Path: "rest-villains/Villain.java"})
		}, "no-test-change"},
		"added non-test file": {func(e *Evidence, _ *project.Verification) {
			e.Changes = append(e.Changes, Change{Path: "rest-villains/new.properties", Added: true})
		}, "no-test-change"},
		"deleted non-test file": {func(e *Evidence, _ *project.Verification) {
			e.Changes = append(e.Changes, Change{Path: "rest-villains/old.properties", Deleted: true})
		}, "no-test-change"},
		"no version change": {func(e *Evidence, _ *project.Verification) {
			e.Changes = []Change{{Path: "pom.xml", VersionOnly: true, DependencyVersions: []project.DependencyVersionChange{}}}
		}, "no-test-change"},
		"no overlay": {func(e *Evidence, _ *project.Verification) { e.Overlay = false }, "no-test-change"},
		"no report": {func(e *Evidence, v *project.Verification) {
			v.Result.JUnitPath = ""
			e.Baseline, e.Cross, e.Candidate = Run{}, Run{}, runs(2, Run{})
		}, "no-test-change"},
		"baseline failing": {func(e *Evidence, _ *project.Verification) {
			e.Baseline = Run{ExitCode: 1, Tests: map[string]string{id("a"): Pass}}
		}, "no-test-change"},
		"cross failing": {func(e *Evidence, _ *project.Verification) {
			e.Cross = Run{ExitCode: 1, Tests: map[string]string{id("a"): Pass}}
		}, "no-test-change"},
		"empty report": {func(e *Evidence, _ *project.Verification) {
			skipped := Run{ExitCode: 0, Tests: map[string]string{id("a"): Skip}}
			e.Baseline, e.Cross, e.Candidate = Run{ExitCode: 0, Tests: map[string]string{}}, skipped, runs(2, skipped)
		}, "no-test-change"},
		"a base failure the update fixes": {func(e *Evidence, _ *project.Verification) {
			e.Baseline, e.Cross = failing, failing
		}, "no-test-change"},
		"candidate failed": {func(e *Evidence, _ *project.Verification) {
			e.Candidate = runs(2, Run{ExitCode: 1, Tests: map[string]string{id("a"): Pass, id("b"): Fail}})
		}, "candidate-failed"},
		"regression": {func(e *Evidence, _ *project.Verification) {
			e.Baseline = Run{ExitCode: 0, Tests: map[string]string{id("a"): Pass, id("c"): Pass}}
		}, "regression"},
		"uncertain": {func(e *Evidence, _ *project.Verification) {
			e.Candidate[1] = Run{ExitCode: 0, Tests: map[string]string{id("a"): Pass}}
		}, "uncertain"},
		"incomplete": {func(e *Evidence, _ *project.Verification) { e.Candidate = e.Candidate[:1] }, "incomplete-evidence"},
		"harness change": {func(e *Evidence, _ *project.Verification) {
			e.Changes = append(e.Changes, Change{Path: "Makefile"})
		}, "harness-changed"},
		"deleted test": {func(e *Evidence, _ *project.Verification) {
			e.Changes = append(e.Changes, Change{Path: "old_test.go", Deleted: true})
		}, "test-deleted"},
	} {
		e, settings := unchanged(), dependencyDecision()
		e.Candidate = append([]Run{}, e.Candidate...)
		c.edit(&e, &settings)
		d := DecideWith(settings, e, maintenance)
		if d.Passed || d.Reason != c.want || d.Summary.DependencyMaintenance {
			t.Fatal(name, d.Reason, d.Passed, d.Summary.DependencyMaintenance)
		}
	}
}

func TestDependencyMaintenanceKeepsTheAnalysisRule(t *testing.T) {
	v := withAnalysis(dependencyDecision(), 1)
	e := unchanged()
	e.Baseline = analysed(e.Baseline, 0)
	e.Candidate = append([]Run{}, e.Candidate...)
	e.Candidate[0] = analysed(e.Candidate[0], 1)
	if d := DecideWith(v, e, maintenance); d.Passed || d.Reason != "candidate-analysis" || !d.Summary.DependencyMaintenance {
		t.Fatal("new analysis failure", d)
	}
	e.Candidate[0] = analysed(e.Candidate[0], 0)
	if d := DecideWith(v, e, maintenance); !d.Passed || d.Reason != DependencyMaintenance {
		t.Fatal("clean analysis", d)
	}
}
