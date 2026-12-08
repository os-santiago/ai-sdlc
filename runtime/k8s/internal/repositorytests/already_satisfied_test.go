package repositorytests

import (
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

// Issue #1100 (quarkus-super-heroes #43): the requested endpoint already
// existed, so the candidate only added tests that pass on the base code. It
// was refused "no-failing-test" and the repair failed the same way. A
// test-only candidate whose new tests pass on the base code is now named
// already-satisfied; anything else keeps "no-failing-test".
func TestATestOnlyCandidatePassingOnTheBaseIsAlreadySatisfied(t *testing.T) {
	v := verification(true, 2)
	passing := Run{ExitCode: 0, Tests: map[string]string{id("a"): Pass, id("b"): Pass}}
	testOnly := []Change{{Path: "count_test.go", Added: true}}
	e := Evidence{Baseline: baseline, Cross: passing, Candidate: runs(2, passing), Changes: testOnly}
	d := Decide(v, e)
	if d.Passed || AlreadySatisfied != "already-satisfied" || d.Reason != AlreadySatisfied || PassedReason(d.Reason) || InfrastructureReason(d.Reason) {
		t.Fatal("test-only candidate passing on the base", d)
	}
	if d.Summary.FailToPass != 0 || d.Summary.Regressions != 0 || len(d.Summary.ChangedTestFiles) != 1 {
		t.Fatal("summary", d.Summary)
	}
	// A modified existing test file counts as a test change too.
	if d := Decide(v, Evidence{Baseline: baseline, Cross: passing, Candidate: runs(2, passing), Changes: []Change{{Path: "count_test.go"}}}); d.Reason != AlreadySatisfied {
		t.Fatal("modified test file", d.Reason)
	}
	// The dependency maintenance policy changes nothing: it needs no test change.
	if d := DecideWith(v, e, Policy{DependencyMaintenance: true}); d.Reason != AlreadySatisfied {
		t.Fatal("maintenance policy", d.Reason)
	}
}

func TestAlreadySatisfiedNeedsEveryCondition(t *testing.T) {
	v := verification(true, 2)
	passing := Run{ExitCode: 0, Tests: map[string]string{id("a"): Pass, id("b"): Pass}}
	testOnly := []Change{{Path: "count_test.go", Added: true}}
	for name, c := range map[string]struct {
		v    project.Verification
		e    Evidence
		want string
	}{
		// A non-test change did something the tests do not show: the
		// repair's fixed feedback asks for the missing failing test.
		"non-test change": {v, Evidence{Baseline: baseline, Cross: passing, Candidate: runs(2, passing), Changes: changes}, "no-failing-test"},
		// No new test: an existing test changed in place proves nothing new.
		"no new test": {v, Evidence{Baseline: Run{ExitCode: 0, Tests: passing.Tests}, Cross: passing, Candidate: runs(2, passing), Changes: testOnly}, "no-failing-test"},
		// The new test was skipped on the base code.
		"skipped on base": {v, Evidence{Baseline: baseline, Cross: Run{ExitCode: 0, Tests: map[string]string{id("a"): Pass, id("b"): Skip}}, Candidate: runs(2, passing),
			Changes: testOnly}, "no-failing-test"},
		// The new test is missing from the cross report.
		"missing on base": {v, Evidence{Baseline: baseline, Cross: Run{ExitCode: 0, Tests: map[string]string{id("a"): Pass}}, Candidate: runs(2, passing),
			Changes: testOnly}, "no-failing-test"},
		// One new test passes on the base code, another is missing there.
		"partly on base": {v, Evidence{Baseline: baseline, Cross: passing, Candidate: runs(2, Run{ExitCode: 0, Tests: map[string]string{id("a"): Pass, id("b"): Pass, id("c"): Pass}}),
			Changes: testOnly}, "no-failing-test"},
		// The cross run did not pass (for example a timeout after the report).
		"cross not zero": {v, Evidence{Baseline: baseline, Cross: Run{ExitCode: 124, Tests: passing.Tests}, Candidate: runs(2, passing), Changes: testOnly}, "no-failing-test"},
		// The baseline did not pass.
		"baseline not zero": {v, Evidence{Baseline: Run{ExitCode: 1, Tests: baseline.Tests}, Cross: passing, Candidate: runs(2, passing), Changes: testOnly}, "no-failing-test"},
		// A test that fails on the base code is real evidence: it passes.
		"fail to pass": {v, Evidence{Baseline: baseline, Cross: cross, Candidate: runs(2, passing), Changes: testOnly}, ""},
		// Earlier refusals keep their order.
		"regression": {v, Evidence{Baseline: Run{ExitCode: 0, Tests: map[string]string{id("a"): Pass, id("c"): Pass}}, Cross: passing, Candidate: runs(2, passing),
			Changes: testOnly}, "regression"},
		"candidate failed": {v, Evidence{Baseline: baseline, Cross: passing, Candidate: runs(2, Run{ExitCode: 1, Tests: passing.Tests}), Changes: testOnly}, "candidate-failed"},
		// Without a report nothing tells a new test from an existing one.
		"no report": {verification(false, 1), Evidence{Baseline: Run{ExitCode: 0}, Cross: Run{ExitCode: 0}, Candidate: []Run{{ExitCode: 0}}, Changes: testOnly}, "no-failing-test"},
	} {
		d := Decide(c.v, c.e)
		if d.Reason != c.want || d.Passed != (c.want == "") {
			t.Fatal(name, "want", c.want, "got", d.Reason, d.Passed)
		}
	}
}

// An accepted dependency version update is a non-test change: a candidate
// with one is never already satisfied.
func TestAVersionUpdateIsNeverAlreadySatisfied(t *testing.T) {
	v := project.Verification{Repeat: 1, TestGlobs: []string{"**/src/test/**"}, Result: project.Result{ExitCode: true, JUnitPath: "target/report.xml"},
		Dependencies: &project.Dependencies{CachePath: "/deps", KeyGlobs: []string{"**/pom.xml"}}}
	bump := project.DependencyVersionChange{Path: "pom.xml", GroupID: "io.quarkus", ArtifactID: "quarkus-bom", From: "3.1.0", To: "3.2.0"}
	passing := Run{ExitCode: 0, Tests: map[string]string{id("a"): Pass, id("b"): Pass}}
	e := Evidence{Baseline: baseline, Cross: passing, Candidate: runs(1, passing), Overlay: true,
		Changes: []Change{{Path: "pom.xml", VersionOnly: true, DependencyVersions: []project.DependencyVersionChange{bump}}, {Path: "src/test/java/CountTest.java", Added: true}}}
	if d := Decide(v, e); d.Reason != "no-failing-test" {
		t.Fatal("version update", d.Reason)
	}
	e.Changes = e.Changes[1:]
	if d := Decide(v, e); d.Reason != AlreadySatisfied {
		t.Fatal("test only", d.Reason)
	}
}
