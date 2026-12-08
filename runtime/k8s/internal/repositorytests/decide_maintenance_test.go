package repositorytests

import (
	"encoding/json"
	"strconv"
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

// unchanged is a routine upgrade's evidence: every run passes the same
// tests, the candidate's added test included, so nothing fails on the base.
func unchanged() Evidence {
	same := Run{ExitCode: 0, Tests: map[string]string{id("a"): Pass, id("b"): Pass}}
	return Evidence{Baseline: baseline, Cross: same, Candidate: runs(2, same), Changes: []Change{bump(), {Path: "rest-villains/upgrade_test.go", Added: true}}, Overlay: true}
}

func TestDependencyMaintenancePassesARoutineUpgrade(t *testing.T) {
	v := dependencyDecision()
	d := DecideWith(v, unchanged(), maintenance)
	if !d.Passed || d.Reason != DependencyMaintenance || !d.Summary.DependencyMaintenance || d.Summary.FailToPass != 0 ||
		len(d.Summary.DependencyVersionChanges) != 1 || len(d.Summary.ChangedTestFiles) != 1 {
		t.Fatal("routine upgrade", d)
	}
	raw, _ := json.Marshal(d)
	if !strings.Contains(string(raw), `"reason":"dependency-maintenance"`) || !strings.Contains(string(raw), `"dependencyMaintenance":true`) {
		t.Fatal("decision encoding", string(raw))
	}
	// Without any changed test file too: the whole suite is the evidence.
	e := unchanged()
	e.Changes = []Change{bump()}
	if d := DecideWith(v, e, maintenance); !d.Passed || d.Reason != DependencyMaintenance || len(d.Summary.ChangedTestFiles) != 0 {
		t.Fatal("upgrade without a test", d)
	}
	// A whitespace-only POM next to the update is still version only.
	e.Changes = append(e.Changes, Change{Path: "rest-heroes/pom.xml", VersionOnly: true, DependencyVersions: []project.DependencyVersionChange{}})
	if d := DecideWith(v, e, maintenance); !d.Passed || d.Reason != DependencyMaintenance {
		t.Fatal("whitespace POM", d)
	}
	if !PassedReason("") || !PassedReason(DependencyMaintenance) || PassedReason("no-failing-test") {
		t.Fatal("passed reasons")
	}
}

func TestDependencyMaintenanceIsOffByDefault(t *testing.T) {
	v := dependencyDecision()
	e := unchanged()
	for _, d := range []Decision{Decide(v, e), DecideWith(v, e, Policy{})} {
		raw, _ := json.Marshal(d)
		if d.Passed || d.Reason != "no-failing-test" || strings.Contains(string(raw), "dependencyMaintenance") {
			t.Fatal("default policy", string(raw))
		}
	}
	e.Changes = []Change{bump()}
	if d := Decide(v, e); d.Reason != "no-test-change" {
		t.Fatal("default policy without a test", d.Reason)
	}
	// A real fail-to-pass decision is unchanged by the policy: same reason,
	// same summary bytes, same digest.
	real := Evidence{Baseline: baseline, Cross: cross, Candidate: runs(2, candidate), Changes: append(append([]Change{}, changes...), bump()), Overlay: true}
	if a, b := Decide(v, real), DecideWith(v, real, maintenance); !a.Passed || a.Reason != "" || a.Digest() != b.Digest() {
		t.Fatal("fail-to-pass decision changed", a, b)
	}
}

func TestDependencyMaintenanceRefusesEachMissingCondition(t *testing.T) {
	failing := Run{ExitCode: 1, Tests: map[string]string{id("a"): Pass, id("b"): Fail}}
	many := make([]Change, 0, MaxSummaryPaths+2)
	many = append(many, bump())
	for i := 0; i <= MaxSummaryPaths; i++ {
		many = append(many, Change{Path: "t" + strconv.Itoa(i) + "_test.go", Added: true})
	}
	for name, c := range map[string]struct {
		edit func(*Evidence, *project.Verification)
		want string
	}{
		"source change": {func(e *Evidence, _ *project.Verification) {
			e.Changes = append(e.Changes, Change{Path: "rest-villains/Villain.java"})
		}, "no-failing-test"},
		"added non-test file": {func(e *Evidence, _ *project.Verification) {
			e.Changes = append(e.Changes, Change{Path: "rest-villains/new.properties", Added: true})
		}, "no-failing-test"},
		"deleted non-test file": {func(e *Evidence, _ *project.Verification) {
			e.Changes = append(e.Changes, Change{Path: "rest-villains/old.properties", Deleted: true})
		}, "no-failing-test"},
		"no version change": {func(e *Evidence, _ *project.Verification) {
			e.Changes = []Change{{Path: "pom.xml", VersionOnly: true, DependencyVersions: []project.DependencyVersionChange{}}, {Path: "a_test.go", Added: true}}
		}, "no-failing-test"},
		"no overlay": {func(e *Evidence, _ *project.Verification) { e.Overlay = false }, "no-failing-test"},
		"no report": {func(e *Evidence, v *project.Verification) {
			v.Result.JUnitPath = ""
			e.Baseline, e.Cross, e.Candidate = Run{}, Run{}, runs(2, Run{})
		}, "no-failing-test"},
		"baseline failing": {func(e *Evidence, _ *project.Verification) {
			e.Baseline = Run{ExitCode: 1, Tests: map[string]string{id("a"): Pass}}
		}, "no-failing-test"},
		"changed test fails on the base code without a report entry": {func(e *Evidence, _ *project.Verification) {
			e.Cross = Run{ExitCode: 1, Tests: map[string]string{id("a"): Pass}}
		}, "no-failing-test"},
		"empty report": {func(e *Evidence, _ *project.Verification) {
			skipped := Run{ExitCode: 0, Tests: map[string]string{id("a"): Skip}}
			e.Baseline, e.Cross, e.Candidate = Run{ExitCode: 0, Tests: map[string]string{}}, skipped, runs(2, skipped)
		}, "no-failing-test"},
		"too many changed tests": {func(e *Evidence, _ *project.Verification) { e.Changes = many }, "no-failing-test"},
		"no test and a source change": {func(e *Evidence, _ *project.Verification) {
			e.Changes = []Change{bump(), {Path: "Fix.java"}}
		}, "no-test-change"},
		"no test and a base failure the update fixes": {func(e *Evidence, _ *project.Verification) {
			e.Changes = []Change{bump()}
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
