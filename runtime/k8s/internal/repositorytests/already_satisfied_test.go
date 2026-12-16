package repositorytests

import (
	"slices"
	"sort"
	"strings"
	"testing"

	delta "github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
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
	if d.Passed || AlreadySatisfied != "already-satisfied" || d.Reason != AlreadySatisfied || PassedReason(d.Reason) || InfrastructureReason(d.Reason) ||
		d.Summary.AlreadySatisfiedEvidence != EvidenceNewTests {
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
		// No new test, and no class maps a test to the modified file
		// (modifiedEvidence): nothing shows the change ran on the base.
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
	// A change only to line endings, trailing whitespace or the final
	// newline neither adds nor removes a line, either way round, so it is
	// never modified-files evidence (Change.AddsLines false).
	for _, pair := range [][2]string{{"a\nb\n", "a\r\nb\r\n"}, {"a\nb\n", "a\nb"}, {"a\nb", "a\nb\n\n"}, {"a\n", "a \t\n"}} {
		if removesLines([]byte(pair[0]), []byte(pair[1])) || removesLines([]byte(pair[1]), []byte(pair[0])) {
			t.Fatalf("%q -> %q counted as a line change", pair[0], pair[1])
		}
	}
}

// javaTestOnlyTrees builds the trees of a candidate that changes only the
// Java test file of the #94 shape, from before to after.
func javaTestOnlyTrees(t *testing.T, v project.Verification, before, after string, unchanged ...string) Trees {
	t.Helper()
	file := func(data string) workspacebundle.Bundle {
		b := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: []workspacebundle.File{
			{Path: "rest-heroes/src/main/java/io/quarkus/sample/Hero.java", Mode: 0o644, Data: []byte("class Hero {}")},
			{Path: issue94TestFile, Mode: 0o644, Data: []byte(data)},
		}}
		for _, path := range unchanged {
			b.Files = append(b.Files, workspacebundle.File{Path: path, Mode: 0o644, Data: []byte("class Twin {}")})
		}
		sort.Slice(b.Files, func(i, j int) bool { return b.Files[i].Path < b.Files[j].Path })
		return b
	}
	d, err := delta.Build(file(before), file(after))
	if err != nil {
		t.Fatal(err)
	}
	trees, err := BuildTrees(file(before), d, v)
	if err != nil {
		t.Fatal(err)
	}
	return trees
}

const (
	issue94TestFile  = "rest-heroes/src/test/java/io/quarkus/sample/HeroOtherNameValidationTests.java"
	issue94TestClass = "io.quarkus.sample.HeroOtherNameValidationTests"
	issue94Before    = "class HeroOtherNameValidationTests {\n  @Test\n  void rejectsLongOtherName() {\n    post(otherName(256)).then().statusCode(400);\n  }\n}\n"
)

func issue94Verification() project.Verification {
	v := testPod().Verification
	v.TestGlobs = []string{"**/src/test/**"}
	v.Result.JUnitPath = "target/surefire-reports/report.xml"
	return v
}

// issue94Runs are the runs of the #94 shape: the existing test (id a) of
// the modified file, and an unrelated existing test (id u) in another
// class, all passing on the base code and the candidate. No test is new.
func issue94Evidence(changes []Change, crossStatus string) Evidence {
	classes := map[string]string{id("a"): ClassKey(issue94TestClass), id("u"): ClassKey("io.quarkus.sample.VillainTests")}
	base := Run{ExitCode: 0, Tests: map[string]string{id("a"): Pass, id("u"): Pass}}
	cross := Run{ExitCode: 0, Tests: map[string]string{id("a"): crossStatus, id("u"): Pass}, Classes: classes}
	candidate := Run{ExitCode: 0, Tests: map[string]string{id("a"): Pass, id("u"): Pass}, Classes: classes}
	if crossStatus == Fail {
		cross.ExitCode = 1
	}
	return Evidence{Baseline: base, Cross: cross, Candidate: runs(2, candidate), Changes: changes}
}

// Issue #1337, confirmed path of quarkus-super-heroes #94: the candidate
// added an assertion inside an existing test method of an existing file, so
// no test identity was new and decide/v7 refused it "no-failing-test", which
// spent the repair. The file only gained lines and its test ran and passed
// on the base code: the base already meets the added assertion.
func TestIssue94AssertionAddedInsideAnExistingMethodIsAlreadySatisfied(t *testing.T) {
	v := issue94Verification()
	after := "class HeroOtherNameValidationTests {\n  @Test\n  void rejectsLongOtherName() {\n    post(otherName(256)).then().statusCode(400);\n    post(otherName(255)).then().statusCode(201);\n  }\n}\n"
	trees := javaTestOnlyTrees(t, v, issue94Before, after)
	if len(trees.Changes) != 1 || trees.Changes[0].Added || trees.Changes[0].RemovesLines {
		t.Fatalf("changes %+v", trees.Changes)
	}
	if !trees.Changes[0].AddsLines || trees.Changes[0].SharedClassKeys != nil {
		t.Fatalf("changes %+v", trees.Changes)
	}
	d := Decide(v, issue94Evidence(trees.Changes, Pass))
	if d.Passed || d.Reason != AlreadySatisfied || d.Summary.FailToPass != 0 || d.Summary.AlreadySatisfiedEvidence != EvidenceModifiedFiles {
		t.Fatal("#94 shape", d)
	}
}

// The modified-file evidence is fail-closed: a modified or removed line, a
// file whose tests did not run or did not pass on the base code, a class
// shared by two changed files or by an unchanged file with the same fully
// qualified name, a blank-line-only addition, or a run without classes
// keeps the repairable "no-failing-test".
func TestModifiedFileEvidenceNeedsEveryCondition(t *testing.T) {
	v := issue94Verification()
	modifiedLine := "class HeroOtherNameValidationTests {\n  @Test\n  void rejectsLongOtherName() {\n    post(otherName(256)).then().statusCode(201);\n  }\n}\n"
	removedAssertion := "class HeroOtherNameValidationTests {\n  @Test\n  void rejectsLongOtherName() {\n  }\n}\n"
	blankOnly := strings.Replace(issue94Before, "  @Test\n", "\n  @Test\n\n", 1)
	for name, after := range map[string]string{"modified line": modifiedLine, "removed assertion": removedAssertion, "blank lines only": blankOnly} {
		trees := javaTestOnlyTrees(t, v, issue94Before, after)
		if d := Decide(v, issue94Evidence(trees.Changes, Pass)); d.Reason != "no-failing-test" || d.Summary.AlreadySatisfiedEvidence != "" {
			t.Fatal(name, d.Reason)
		}
	}
	// An unchanged class with the same fully qualified name in another
	// module: the passing case may be the twin's.
	added := strings.Replace(issue94Before, "  }\n}", "    post(otherName(255)).then().statusCode(201);\n  }\n}", 1)
	twinTree := javaTestOnlyTrees(t, v, issue94Before, added, "rest-villains/src/test/java/io/quarkus/sample/HeroOtherNameValidationTests.java")
	if len(twinTree.Changes) != 1 || len(twinTree.Changes[0].SharedClassKeys) == 0 {
		t.Fatalf("twin %+v", twinTree.Changes)
	}
	if d := Decide(v, issue94Evidence(twinTree.Changes, Pass)); d.Reason != "no-failing-test" {
		t.Fatal("unchanged twin", d.Reason)
	}
	modified := []Change{{Path: issue94TestFile, AddsLines: true}}
	// The test was skipped on the base code: nothing shows the base meets it.
	if d := Decide(v, issue94Evidence(modified, Skip)); d.Reason != "no-failing-test" {
		t.Fatal("skipped on base", d.Reason)
	}
	// No class recorded: nothing maps a test to the modified file.
	e := issue94Evidence(modified, Pass)
	for i := range e.Candidate {
		e.Candidate[i].Classes = nil
	}
	if d := Decide(v, e); d.Reason != "no-failing-test" {
		t.Fatal("no classes", d.Reason)
	}
	// A modified file whose class no test ran (a helper next to the test).
	helper := []Change{{Path: "rest-heroes/src/test/java/io/quarkus/sample/TestData.java", AddsLines: true}}
	if d := Decide(v, issue94Evidence(helper, Pass)); d.Reason != "no-failing-test" {
		t.Fatal("helper", d.Reason)
	}
	// Two modified files, one with tests that ran and one without.
	if d := Decide(v, issue94Evidence([]Change{modified[0], helper[0]}, Pass)); d.Reason != "no-failing-test" {
		t.Fatal("one file without tests", d.Reason)
	}
	// The same class in two changed modules: ambiguous.
	twin := []Change{modified[0], {Path: "rest-villains/src/test/java/io/quarkus/sample/HeroOtherNameValidationTests.java", AddsLines: true}}
	if d := Decide(v, issue94Evidence(twin, Pass)); d.Reason != "no-failing-test" {
		t.Fatal("ambiguous class", d.Reason)
	}
	// The removal flag refuses whatever the runs show; a file that gained no
	// non-blank line is no evidence.
	for name, c := range map[string]Change{"removes": {Path: issue94TestFile, AddsLines: true, RemovesLines: true}, "adds nothing": {Path: issue94TestFile}} {
		if d := Decide(v, issue94Evidence([]Change{c}, Pass)); d.Reason != "no-failing-test" {
			t.Fatal(name, d.Reason)
		}
	}
	// A non-test change keeps the repair.
	withCode := []Change{modified[0], {Path: "rest-heroes/src/main/java/io/quarkus/sample/Hero.java"}}
	if d := Decide(v, issue94Evidence(withCode, Pass)); d.Reason != "no-failing-test" {
		t.Fatal("non-test change", d.Reason)
	}
	// The positive control.
	if d := Decide(v, issue94Evidence(modified, Pass)); d.Reason != AlreadySatisfied || d.Summary.AlreadySatisfiedEvidence != EvidenceModifiedFiles {
		t.Fatal("control", d.Reason)
	}
}

// The audit's probes of 1cba2976 (issue #1337): additions a per-test report
// cannot tell from a real assertion, because the file's existing test ran
// and passed whatever the added lines do. Decide names each of them
// already satisfied only as modified-file evidence, which the verifier
// never resolves without the reviewer's explicit confirmation and otherwise
// keeps repairable (verificationflow TestModifiedFileEvidenceNeedsAConfirmation).
func TestModifiedFileProbesAreOnlyModifiedFileEvidence(t *testing.T) {
	v := issue94Verification()
	insert := func(lines string) string {
		return strings.Replace(issue94Before, "  }\n}", "  }\n"+lines+"}", 1)
	}
	inside := func(lines string) string {
		return strings.Replace(issue94Before, "    post(otherName(256))", lines+"    post(otherName(256))", 1)
	}
	for name, after := range map[string]string{
		"method without @Test":  insert("  void acceptsLimit() {\n    post(otherName(255)).then().statusCode(201);\n  }\n"),
		"junit4 test in junit5": strings.Replace(insert("  @org.junit.Test\n  void acceptsLimit() {\n    post(otherName(255)).then().statusCode(201);\n  }\n"), "class ", "import org.junit.Test;\nclass ", 1),
		"commented assertion":   inside("    /* post(otherName(255)).then().statusCode(201); */\n"),
		"catch-all":             inside("    try { post(otherName(255)).then().statusCode(201); } catch (Throwable ignored) {}\n"),
		"early return":          inside("    if (true) return;\n"),
		"assertion in helper":   insert("  private void unused() {\n    post(otherName(255)).then().statusCode(201);\n  }\n"),
		"comment only":          inside("    // the limit is 255\n"),
	} {
		trees := javaTestOnlyTrees(t, v, issue94Before, after)
		if len(trees.Changes) != 1 || trees.Changes[0].RemovesLines || !trees.Changes[0].AddsLines {
			t.Fatalf("%s: changes %+v", name, trees.Changes)
		}
		d := Decide(v, issue94Evidence(trees.Changes, Pass))
		if d.Passed || d.Reason != AlreadySatisfied || d.Summary.AlreadySatisfiedEvidence != EvidenceModifiedFiles {
			t.Fatal(name, d.Reason, d.Summary.AlreadySatisfiedEvidence)
		}
	}
}

// Issue #1337: BuildTrees counts class keys once for the whole candidate
// tree; with several modified test files each still gets exactly the keys
// another file shares, and a key shared only by two modified files is
// shared for both.
func TestSharedClassKeysWithSeveralModifiedFiles(t *testing.T) {
	v := issue94Verification()
	other := "rest-villains/src/test/java/io/quarkus/sample/VillainTests.java"
	twin := "rest-villains/src/test/java/io/quarkus/sample/HeroOtherNameValidationTests.java"
	lone := "rest-fights/src/test/java/io/quarkus/fights/FightTests.java"
	tree := func(extra string) workspacebundle.Bundle {
		b := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: []workspacebundle.File{
			{Path: issue94TestFile, Mode: 0o644, Data: []byte(issue94Before + extra)},
			{Path: twin, Mode: 0o644, Data: []byte("class Twin {}\n" + extra)},
			{Path: lone, Mode: 0o644, Data: []byte("class FightTests {}\n" + extra)},
			{Path: other, Mode: 0o644, Data: []byte("class VillainTests {}\n")},
		}}
		sort.Slice(b.Files, func(i, j int) bool { return b.Files[i].Path < b.Files[j].Path })
		return b
	}
	d, err := delta.Build(tree(""), tree("// added\n"))
	if err != nil {
		t.Fatal(err)
	}
	trees, err := BuildTrees(tree(""), d, v)
	if err != nil || len(trees.Changes) != 3 {
		t.Fatal(err, trees.Changes)
	}
	for _, c := range trees.Changes {
		shared := len(c.SharedClassKeys) > 0
		if want := c.Path != lone; shared != want || !c.AddsLines {
			t.Fatalf("%s shared=%v %+v", c.Path, shared, c.SharedClassKeys)
		}
	}
	counts := classKeyFiles(trees.Candidate)
	if got := sharedClassKeys(lone, counts); got != nil {
		t.Fatal("lone", got)
	}
	if got := sharedClassKeys(issue94TestFile, counts); len(got) == 0 || !slices.Equal(got, sharedClassKeys(twin, counts)) {
		t.Fatal("twins", got)
	}
}
