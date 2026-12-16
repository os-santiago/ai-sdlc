package repositorytests

import (
	"testing"

	delta "github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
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

// buildTestOnlyTrees builds the trees of a candidate that changes only
// textutil/textutil_test.go, from before to after.
func buildTestOnlyTrees(t *testing.T, v project.Verification, before, after string) Trees {
	t.Helper()
	base := bundle(map[string]string{"go.mod": "module x\n", "textutil/textutil.go": "code", "textutil/textutil_test.go": before})
	result := bundle(map[string]string{"go.mod": "module x\n", "textutil/textutil.go": "code", "textutil/textutil_test.go": after})
	d, err := delta.Build(base, result)
	if err != nil {
		t.Fatal(err)
	}
	trees, err := BuildTrees(base, d, v)
	if err != nil {
		t.Fatal(err)
	}
	return trees
}

// Issue #1337 (quarkus-super-heroes #94): the issue asked for a limit the
// base already enforced after #88, whose test file existed. The candidate
// only added test methods to that file, and they pass on the base code. That
// shape is already satisfied: no repair can add a behaviour the base already
// has. The file only gained lines, so BuildTrees marks nothing removed.
func TestIssue94AddedTestsInAnExistingFileAreAlreadySatisfied(t *testing.T) {
	v := testPod().Verification
	v.Result.JUnitPath = "report.xml"
	before := "package textutil\n\nfunc TestOtherNameTooLong(t *testing.T) {\n\tassertStatus(t, 256, 400)\n}\n"
	after := before + "\nfunc TestOtherNameAtTheLimit(t *testing.T) {\n\tassertStatus(t, 255, 201)\n}\n\nfunc TestOtherNameAbsent(t *testing.T) {\n\tassertStatus(t, 0, 201)\n}\n"
	trees := buildTestOnlyTrees(t, v, before, after)
	if len(trees.Changes) != 1 || trees.Changes[0].Added || trees.Changes[0].RemovesLines {
		t.Fatalf("changes %+v", trees.Changes)
	}
	existing := map[string]string{id("a"): Pass}
	passing := Run{ExitCode: 0, Tests: map[string]string{id("a"): Pass, id("b"): Pass, id("c"): Pass}}
	d := Decide(v, Evidence{Baseline: Run{ExitCode: 0, Tests: existing}, Cross: passing, Candidate: runs(v.Repeat, passing), Changes: trees.Changes})
	if d.Passed || d.Reason != AlreadySatisfied || d.Summary.FailToPass != 0 {
		t.Fatal("issue #94 shape", d)
	}
}

// Weakened or deleted tests are never evidence (decide/v12, issue #1337): a
// test-only candidate whose remaining tests pass on the base code only
// because it rewrote, deleted or disabled a test keeps the repairable
// "no-failing-test", exactly as a candidate with a non-test change.
func TestAWeakenedTestIsNeverAlreadySatisfied(t *testing.T) {
	v := testPod().Verification
	v.Result.JUnitPath = "report.xml"
	before := "package textutil\n\nfunc TestOtherNameTooLong(t *testing.T) {\n\tassertStatus(t, 256, 400)\n}\n"
	// The assertion is rewritten in place (it no longer checks the limit)
	// and a passing test is added: the base content lost a line.
	after := "package textutil\n\nfunc TestOtherNameTooLong(t *testing.T) {\n\tassertStatus(t, 256, 201)\n}\n\nfunc TestOtherNameAtTheLimit(t *testing.T) {\n\tassertStatus(t, 255, 201)\n}\n"
	trees := buildTestOnlyTrees(t, v, before, after)
	if len(trees.Changes) != 1 || !trees.Changes[0].RemovesLines {
		t.Fatalf("changes %+v", trees.Changes)
	}
	passing := Run{ExitCode: 0, Tests: map[string]string{id("a"): Pass, id("b"): Pass}}
	base := Run{ExitCode: 0, Tests: map[string]string{id("a"): Pass}}
	if d := Decide(v, Evidence{Baseline: base, Cross: passing, Candidate: runs(v.Repeat, passing), Changes: trees.Changes}); d.Reason != "no-failing-test" {
		t.Fatal("rewritten assertion", d.Reason)
	}
	// An added file never removes a line, whatever the flag says.
	added := []Change{{Path: "textutil/extra_test.go", Added: true, RemovesLines: true}}
	if d := Decide(v, Evidence{Baseline: base, Cross: passing, Candidate: runs(v.Repeat, passing), Changes: added}); d.Reason != AlreadySatisfied {
		t.Fatal("added file", d.Reason)
	}

	testOnly := []Change{{Path: "textutil/textutil_test.go"}}
	for name, c := range map[string]struct {
		baseline, candidate map[string]string
		want                string
	}{
		// A test failing on the base code is removed and a passing one added.
		"failing test deleted": {map[string]string{id("a"): Pass, id("x"): Fail}, map[string]string{id("a"): Pass, id("b"): Pass}, "no-failing-test"},
		// A skipped test is removed (it might have been enabled to fail).
		"skipped test deleted": {map[string]string{id("a"): Pass, id("x"): Skip}, map[string]string{id("a"): Pass, id("b"): Pass}, "no-failing-test"},
		// A test failing on the base code is disabled.
		"failing test disabled": {map[string]string{id("a"): Pass, id("x"): Fail}, map[string]string{id("a"): Pass, id("x"): Skip, id("b"): Pass}, "no-failing-test"},
		// A passing test removed or disabled is a regression, as before.
		"passing test deleted":  {map[string]string{id("a"): Pass, id("x"): Pass}, map[string]string{id("a"): Pass, id("b"): Pass}, "regression"},
		"passing test disabled": {map[string]string{id("a"): Pass, id("x"): Pass}, map[string]string{id("a"): Pass, id("x"): Skip, id("b"): Pass}, "regression"},
		// A test skipped on the base code and still skipped proves nothing
		// either way: the new passing test stands.
		"skipped test kept": {map[string]string{id("a"): Pass, id("x"): Skip}, map[string]string{id("a"): Pass, id("x"): Skip, id("b"): Pass}, AlreadySatisfied},
	} {
		run := Run{ExitCode: 0, Tests: c.candidate}
		d := Decide(v, Evidence{Baseline: Run{ExitCode: 0, Tests: c.baseline}, Cross: run, Candidate: runs(v.Repeat, run), Changes: testOnly})
		if d.Passed || d.Reason != c.want {
			t.Fatal(name, "want", c.want, "got", d.Reason)
		}
	}
}

func TestRemovesLines(t *testing.T) {
	for name, c := range map[string]struct {
		before, after string
		want          bool
	}{
		"appended":            {"a\nb\n", "a\nb\nc\n", false},
		"inserted":            {"a\nb\n", "a\nx\nb\n", false},
		"moved":               {"a\nb\n", "b\na\n", false},
		"line endings":        {"a\r\nb  \n", "a\nb\n", false},
		"blank line removed":  {"a\n\n\nb\n", "a\nb\n", false},
		"edited in place":     {"a\nb\n", "a\nB\n", true},
		"removed":             {"a\nb\n", "a\n", true},
		"duplicate removed":   {"a\na\n", "a\n", true},
		"indentation changed": {"\ta\n", "a\n", true},
	} {
		if got := removesLines([]byte(c.before), []byte(c.after)); got != c.want {
			t.Fatal(name, got)
		}
	}
}
