package repositorytests

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	delta "github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// The collection-failure rule (issue #1870). The reports below are what
// pytest 9.2.0 (the version context-peer's verification image pins) wrote
// for a small fixture with --junitxml: tests/test_old.py exists at the base,
// and the candidate adds pkg.new_thing and tests/test_autoupdate.py, which
// imports it. Only the hostname, the timestamp and the paths in the error
// body were shortened; none is part of a test identity.
const (
	pytestBaseline = `<?xml version="1.0" encoding="utf-8"?><testsuites name="pytest tests"><testsuite name="pytest" errors="0" failures="0" skipped="0" tests="1" time="0.014" timestamp="2026-12-29T00:00:00" hostname="h"><testcase classname="tests.test_old" name="test_old" time="0.000" /></testsuite></testsuites>`
	// On the base code the new module does not import: one error case
	// named after the module, and the session is interrupted (exit 2).
	pytestCross = `<?xml version="1.0" encoding="utf-8"?><testsuites name="pytest tests"><testsuite name="pytest" errors="1" failures="0" skipped="0" tests="1" time="0.072" timestamp="2026-12-29T00:00:00" hostname="h"><testcase classname="" name="tests.test_autoupdate" time="0.000"><error message="collection failure">ImportError while importing test module '/w/tests/test_autoupdate.py'.
Hint: make sure your test modules/packages have valid Python names.
Traceback:
tests/test_autoupdate.py:1: in &lt;module&gt;
    from pkg import new_thing
E   ImportError: cannot import name 'new_thing' from 'pkg' (/w/src/pkg/__init__.py)</error></testcase></testsuite></testsuites>`
	pytestCandidate = `<?xml version="1.0" encoding="utf-8"?><testsuites name="pytest tests"><testsuite name="pytest" errors="0" failures="0" skipped="0" tests="3" time="0.012" timestamp="2026-12-29T00:00:00" hostname="h"><testcase classname="tests.test_autoupdate" name="test_new_a" time="0.000" /><testcase classname="tests.test_autoupdate" name="test_new_b" time="0.000" /><testcase classname="tests.test_old" name="test_old" time="0.000" /></testsuite></testsuites>`

	// run12CollectionError is the identity of the cross run's only failed
	// case in run 12 (context-peer#47): the collection error above.
	run12CollectionError = "cb88b72d3ac60ee2d4ff521f9970abc5be4a0579e846b5a3c30907b4a66168c5"

	pyCode    = "src/pkg/__init__.py"
	pyNewTest = "tests/test_autoupdate.py"
	pyOldTest = "tests/test_old.py"
)

func pythonVerification() project.Verification {
	return project.Verification{Repeat: 2, TestGlobs: []string{"tests/**", "lib/tests/**", "svc/tests/**"}, HarnessGlobs: []string{"pyproject.toml", "tests/conftest.py"},
		Result: project.Result{ExitCode: true, JUnitPath: "ai-sdlc-junit.xml"}}
}

// pytestRun runs a report through the runner (as a tests pod does) and the
// result line (as the verifier reads it).
func pytestRun(t *testing.T, report string, exit int, locate bool) Run {
	t.Helper()
	run, err := runReport(t, report, exit, locate)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseRun(run.Encode())
	if err != nil {
		t.Fatal("result line", err)
	}
	return parsed
}

type pytestEvidence struct {
	baseline, cross, candidate Run
}

func realPytestEvidence(t *testing.T) pytestEvidence {
	t.Helper()
	return pytestEvidence{
		baseline:  pytestRun(t, pytestBaseline, 0, false),
		cross:     pytestRun(t, pytestCross, 2, true),
		candidate: pytestRun(t, pytestCandidate, 0, true),
	}
}

func (p pytestEvidence) decide(changes []Change) Decision {
	return Decide(pythonVerification(), Evidence{Baseline: p.baseline, Cross: p.cross, Candidate: []Run{p.candidate, p.candidate}, Changes: changes})
}

var pyChanges = []Change{{Path: pyCode}, {Path: pyNewTest, Added: true, AddsLines: true}}

// The regression test of issue #1870: the cross runner records run 12's
// collection error by its identity, and the candidate's new module
// functions count as failing on the base code at file level.
func TestPytestCollectionErrorOnTheBaseIsFileLevelEvidence(t *testing.T) {
	p := realPytestEvidence(t)
	module := ClassKey("tests.test_autoupdate")
	if !reflect.DeepEqual(p.cross.CollectionErrorModules, map[string]string{run12CollectionError: module}) ||
		!reflect.DeepEqual(p.cross.Tests, map[string]string{run12CollectionError: Fail}) || len(p.cross.Classes) != 0 {
		t.Fatalf("cross run: %+v", p.cross)
	}
	d := p.decide(pyChanges)
	if !d.Passed || d.Reason != "" || d.Summary.FailToPass != 2 || d.Summary.CollectionFailToPass != 2 ||
		!reflect.DeepEqual(d.Summary.CollectionErrorFiles, []string{pyNewTest}) || d.Summary.CompileFailToPass != 0 || d.Summary.Weak {
		t.Fatalf("collection failure on the base refused: %+v", d)
	}
	// A modified test file counts too (new functions in an existing module).
	modified := []Change{{Path: pyCode}, {Path: pyNewTest, AddsLines: true}}
	if d := p.decide(modified); !d.Passed || d.Summary.CollectionFailToPass != 2 {
		t.Fatalf("modified test file refused: %+v", d)
	}
	// Without the runner's record (an older runner, or a run without
	// locate) the decision is the refusal of run 12.
	plain := p
	plain.cross.CollectionErrorModules = nil
	if d := plain.decide(pyChanges); d.Passed || d.Reason != "no-failing-test" || d.Summary.CollectionFailToPass != 0 || d.Summary.CollectionErrorFiles != nil {
		t.Fatalf("without collection errors: %+v", d)
	}
}

// The runner records only a pytest collection error, only with locate and
// only on a failed run.
func TestTheRunnerRecordsOnlyPytestCollectionErrors(t *testing.T) {
	if got := pytestRun(t, pytestCross, 2, false); got.CollectionErrorModules != nil {
		t.Fatal("without locate", got.CollectionErrorModules)
	}
	// A passing run explains nothing (and ParseRun refuses one that does).
	if got := pytestRun(t, pytestCross, 0, true); got.CollectionErrorModules != nil {
		t.Fatal("passing run", got.CollectionErrorModules)
	}
	suite := func(cases string) string {
		return `<testsuites name="pytest tests"><testsuite name="pytest">` + cases + `</testsuite></testsuites>`
	}
	for name, c := range map[string]string{
		"a failure, not an error":       `<testcase classname="" name="tests.test_x"><failure message="collection failure"/></testcase>`,
		"another message":               `<testcase classname="" name="tests.test_x"><error message="collection skipped"/></testcase>`,
		"a case with a class":           `<testcase classname="tests" name="test_x"><error message="collection failure"/></testcase>`,
		"an earlier failure element":    `<testcase classname="" name="tests.test_x"><failure message="x"/><error message="collection failure"/></testcase>`,
		"an empty name":                 `<testcase classname="" name=""><error message="collection failure"/></testcase>`,
		"a message in another case":     `<testcase classname="" name="tests.test_x"><error message="boom"/></testcase><testcase classname="" name="tests.test_y"/>`,
		"a passing case of that module": `<testcase classname="" name="tests.test_x"/>`,
	} {
		if got := pytestRun(t, suite(c), 2, true); got.CollectionErrorModules != nil {
			t.Fatalf("%s: recorded %v", name, got.CollectionErrorModules)
		}
	}
	// Positive twin: the same shape with the collection error recorded.
	got := pytestRun(t, suite(`<testcase classname="" name="tests.test_x"><error message="collection failure"/></testcase>`), 2, true)
	if len(got.CollectionErrorModules) != 1 {
		t.Fatal("positive twin", got)
	}
	for id, module := range got.CollectionErrorModules {
		if got.Tests[id] != Fail || module != ClassKey("tests.test_x") {
			t.Fatal("positive twin", got)
		}
	}
}

// Every condition of the rule, each with the positive twin above.
func TestCollectionErrorsThatAreNotTheCandidatesNewModuleAreNoEvidence(t *testing.T) {
	p := realPytestEvidence(t)
	otherError := strings.Repeat("e", 64)
	withCross := func(mutate func(*Run)) pytestEvidence {
		q := p
		q.cross.Tests, q.cross.CollectionErrorModules = map[string]string{}, map[string]string{}
		for id, status := range p.cross.Tests {
			q.cross.Tests[id] = status
		}
		for id, module := range p.cross.CollectionErrorModules {
			q.cross.CollectionErrorModules[id] = module
		}
		mutate(&q.cross)
		return q
	}
	for name, tc := range map[string]struct {
		p       pytestEvidence
		changes []Change
		want    string
	}{
		"module of an unchanged test file": {p, []Change{{Path: pyCode}, {Path: "tests/test_other.py", Added: true}}, "no-failing-test"},
		"a second, unchanged module that does not import": {withCross(func(r *Run) {
			r.Tests[otherError], r.CollectionErrorModules[otherError] = Fail, ClassKey("tests.test_old")
		}), pyChanges, "no-failing-test"},
		"a module the candidate did not change": {withCross(func(r *Run) {
			r.Tests[otherError], r.CollectionErrorModules[otherError] = Fail, ClassKey("tests.helpers")
		}), pyChanges, "no-failing-test"},
		"the base code could not import it either": {func() pytestEvidence {
			q := p
			q.baseline.Tests = map[string]string{run12CollectionError: Fail}
			q.baseline.ExitCode = 2
			return q
		}(), pyChanges, "no-failing-test"},
		"not a Python file": {p, []Change{{Path: pyCode}, {Path: "tests/test_autoupdate.java", Added: true}}, "no-failing-test"},
		"a module key another file shares": {p, []Change{{Path: pyCode},
			{Path: pyNewTest, Added: true, SharedClassKeys: []string{ClassKey("tests.test_autoupdate")}}}, "no-failing-test"},
		"two changed files own the key": {p, []Change{{Path: pyCode}, {Path: pyNewTest, Added: true}, {Path: "lib/tests/test_autoupdate.py", Added: true}},
			"no-failing-test"},
		"timeout":             {withCross(func(r *Run) { r.ExitCode = 124 }), pyChanges, "no-failing-test"},
		"command did not run": {withCross(func(r *Run) { r.ExitCode = 125 }), pyChanges, "no-failing-test"},
		"a harness file":      {p, []Change{{Path: pyCode}, {Path: pyNewTest, Added: true}, {Path: "tests/conftest.py"}}, "harness-changed"},
		"the module deleted":  {p, []Change{{Path: pyCode}, {Path: pyNewTest, Deleted: true}}, "test-deleted"},
	} {
		if d := tc.p.decide(tc.changes); d.Passed || d.Reason != tc.want || d.Summary.CollectionFailToPass != 0 || d.Summary.CollectionErrorFiles != nil {
			t.Fatalf("%s: %+v", name, d)
		}
	}
}

// Only new, passing module functions of the attributed module count.
func TestOnlyNewPassingModuleFunctionsOfTheModuleCount(t *testing.T) {
	p := realPytestEvidence(t)
	candidate := func(report string, exit int) pytestEvidence {
		q := p
		q.candidate = pytestRun(t, report, exit, true)
		return q
	}
	cases := func(c string) string {
		return `<testsuites name="pytest tests"><testsuite name="pytest">` + c +
			`<testcase classname="tests.test_old" name="test_old"/></testsuite></testsuites>`
	}
	for name, tc := range map[string]struct {
		p    pytestEvidence
		want string
	}{
		"skipped on the candidate": {candidate(cases(`<testcase classname="tests.test_autoupdate" name="test_new_a"><skipped/></testcase>`), 0), "no-failing-test"},
		"a method of a pytest class": {candidate(cases(`<testcase classname="tests.test_autoupdate.TestUpdate" name="test_new_a"/>`), 0),
			"no-failing-test"},
		"a module with no test":         {candidate(cases(``), 0), "no-failing-test"},
		"the candidate does not import": {candidate(pytestCross, 2), "candidate-failed"},
	} {
		if d := tc.p.decide(pyChanges); d.Passed || d.Reason != tc.want || d.Summary.CollectionFailToPass != 0 {
			t.Fatalf("%s: %+v", name, d)
		}
	}
	// An existing test of a modified module is collateral: missing from the
	// cross report only because the module did not import.
	existing := p
	existing.baseline = pytestRun(t, `<testsuites name="pytest tests"><testsuite name="pytest"><testcase classname="tests.test_autoupdate" name="test_new_a"/>`+
		`<testcase classname="tests.test_old" name="test_old"/></testsuite></testsuites>`, 0, false)
	d := existing.decide([]Change{{Path: pyCode}, {Path: pyNewTest, AddsLines: true}})
	if !d.Passed || d.Summary.FailToPass != 1 || d.Summary.CollectionFailToPass != 1 {
		t.Fatalf("existing test counted: %+v", d)
	}
	// Candidate repetitions that disagree are uncertain before any rule.
	flaky := Decide(pythonVerification(), Evidence{Baseline: p.baseline, Cross: p.cross,
		Candidate: []Run{p.candidate, pytestRun(t, pytestCross, 2, true)}, Changes: pyChanges})
	if flaky.Passed || flaky.Reason != "uncertain" {
		t.Fatalf("flaky: %+v", flaky)
	}
}

// ParseRun accepts collection errors only as failing, unclassed cases of a
// failed run, within the case bound.
func TestParseRunBoundsCollectionErrors(t *testing.T) {
	test, other := strings.Repeat("a", 64), strings.Repeat("b", 64)
	module := ClassKey("tests.test_x")
	valid := Run{ExitCode: 2, Tests: map[string]string{test: Fail, other: Pass}, Classes: map[string]string{other: ClassKey("tests.test_y")},
		CollectionErrorModules: map[string]string{test: module}}
	if got, err := ParseRun(valid.Encode()); err != nil || !reflect.DeepEqual(got.CollectionErrorModules, valid.CollectionErrorModules) {
		t.Fatal("valid", got, err)
	}
	for name, mutate := range map[string]func(*Run){
		"a passing run": func(r *Run) { r.ExitCode = 0 },
		"not a test":    func(r *Run) { r.CollectionErrorModules = map[string]string{strings.Repeat("c", 64): module} },
		"a passing test": func(r *Run) {
			r.Classes, r.CollectionErrorModules = map[string]string{}, map[string]string{other: module}
		},
		"a skipped test":     func(r *Run) { r.Tests[test] = Skip },
		"a classed test":     func(r *Run) { r.Classes[test] = module },
		"a malformed module": func(r *Run) { r.CollectionErrorModules[test] = "tests.test_x" },
	} {
		r := valid
		r.Tests, r.Classes, r.CollectionErrorModules = map[string]string{test: Fail, other: Pass}, map[string]string{other: ClassKey("tests.test_y")}, map[string]string{test: module}
		mutate(&r)
		raw := r.Encode()
		if _, err := ParseRun(raw); err == nil {
			t.Fatalf("%s accepted: %s", name, raw)
		}
	}
}

// A collection error takes the place of a class key on the result line, so
// each test still adds at most ResultBytesPerTest and a line at MaxTests
// fits MaxResultBytes.
func TestACollectionErrorAddsNoMoreThanAClass(t *testing.T) {
	r := Run{ExitCode: 2, Tests: map[string]string{}, Classes: map[string]string{}, CollectionErrorModules: map[string]string{}}
	for i := 0; i < 2; i++ {
		r.Tests[fmt.Sprintf("%064x", i)], r.CollectionErrorModules[fmt.Sprintf("%064x", i)] = Fail, fmt.Sprintf("%016x", i)
	}
	before := len(r.Encode())
	r.Tests[fmt.Sprintf("%064x", 2)], r.CollectionErrorModules[fmt.Sprintf("%064x", 2)] = Fail, fmt.Sprintf("%016x", 2)
	if grew := len(r.Encode()) - before; grew > ResultBytesPerTest {
		t.Fatalf("a collection error test adds %d bytes, ResultBytesPerTest is %d", grew, ResultBytesPerTest)
	}
	full := Run{ExitCode: 2, Tests: map[string]string{}, Classes: map[string]string{}, CollectionErrorModules: map[string]string{}}
	for i := 0; i < MaxTests; i++ {
		id := fmt.Sprintf("%064x", i)
		full.Tests[id] = Fail
		if i%2 == 0 {
			full.Classes[id] = fmt.Sprintf("%016x", i)
		} else {
			full.CollectionErrorModules[id] = fmt.Sprintf("%016x", i)
		}
	}
	if raw := full.Encode(); len(raw) > MaxResultBytes {
		t.Fatalf("a line at MaxTests is %d bytes, over %d", len(raw), MaxResultBytes)
	} else if _, err := ParseRun(raw); err != nil {
		t.Fatal(err)
	}
}

// BuildTrees records an added test file's shared module keys, so a module
// key another candidate file also has is never attributed to it.
func TestBuildTreesSharesTheKeysOfAnAddedTestFile(t *testing.T) {
	file := func(path, data string) workspacebundle.File {
		return workspacebundle.File{Path: path, Mode: 0o644, Data: []byte(data)}
	}
	base := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40),
		Files: []workspacebundle.File{file("lib/tests/test_autoupdate.py", "old"), file(pyCode, "old")}}
	result := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: base.SourceSHA,
		Files: []workspacebundle.File{file("lib/tests/test_autoupdate.py", "old"), file(pyCode, "new"), file(pyNewTest, "from pkg import new_thing\n")}}
	d, err := delta.Build(base, result)
	if err != nil {
		t.Fatal(err)
	}
	v := testPod().Verification
	v.TestGlobs, v.HarnessGlobs = pythonVerification().TestGlobs, pythonVerification().HarnessGlobs
	trees, err := BuildTrees(base, d, v)
	if err != nil {
		t.Fatal(err)
	}
	shared := []string{ClassKey("tests.test_autoupdate"), ClassKey("test_autoupdate")}
	sort.Strings(shared)
	found := false
	for _, c := range trees.Changes {
		if c.Path == pyNewTest {
			found = true
			if !c.Added || !reflect.DeepEqual(c.SharedClassKeys, shared) {
				t.Fatalf("added test file: %+v", c)
			}
		}
	}
	if !found {
		t.Fatal("no change for the added test file", trees.Changes)
	}
	// Positive twin: without the other file nothing is shared.
	base.Files, result.Files = base.Files[1:], result.Files[1:]
	d, err = delta.Build(base, result)
	if err != nil {
		t.Fatal(err)
	}
	trees, err = BuildTrees(base, d, v)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range trees.Changes {
		if c.Path == pyNewTest && (!c.Added || len(c.SharedClassKeys) != 0) {
			t.Fatalf("added test file without a twin: %+v", c)
		}
	}
}

// The rule changes the decision rules (issue #1870).
func TestTheCollectionFailureRuleMovesTheRulesVersion(t *testing.T) {
	if RulesVersion != "decide/v14" {
		t.Fatal(RulesVersion)
	}
}

// A test the cross run reports as passing never counts, even when its
// module also has a collection error there (audit P2-a, probe P9).
func TestATestThatRanOnTheBaseNeverCountsByItsModulesCollectionError(t *testing.T) {
	v := pythonVerification()
	base := pytestRun(t, `<testsuites name="pytest tests"><testsuite name="pytest"><testcase classname="tests.test_old" name="test_ok"/></testsuite></testsuites>`, 0, false)
	cross := pytestRun(t, `<testsuites name="pytest tests"><testsuite name="pytest"><testcase classname="" name="tests.test_z"><error message="collection failure">x</error></testcase>`+
		`<testcase classname="tests.test_z" name="t1"/></testsuite></testsuites>`, 2, true)
	candidate := pytestRun(t, `<testsuites name="pytest tests"><testsuite name="pytest"><testcase classname="tests.test_z" name="t1"/><testcase classname="tests.test_old" name="test_ok"/></testsuite></testsuites>`, 0, true)
	changes := []Change{{Path: pyCode}, {Path: "tests/test_z.py", Added: true}}
	d := Decide(v, Evidence{Baseline: base, Cross: cross, Candidate: []Run{candidate, candidate}, Changes: changes})
	if d.Passed || d.Reason != "no-failing-test" || d.Summary.FailToPass != 0 || d.Summary.CollectionFailToPass != 0 {
		t.Fatalf("a test passing on the base counted: %+v", d)
	}
	// Positive twin: the same test missing from the cross report counts.
	cross = pytestRun(t, `<testsuites name="pytest tests"><testsuite name="pytest"><testcase classname="" name="tests.test_z"><error message="collection failure">x</error></testcase></testsuite></testsuites>`, 2, true)
	if d := Decide(v, Evidence{Baseline: base, Cross: cross, Candidate: []Run{candidate, candidate}, Changes: changes}); !d.Passed || d.Summary.CollectionFailToPass != 1 {
		t.Fatalf("positive twin: %+v", d)
	}
}

// Several attributed modules are all counted and listed sorted, so the
// decision digest is deterministic, and the list is cut at MaxSummaryPaths
// (audit P2-b, probe P8).
func TestCollectionErrorFilesAreSortedAndBounded(t *testing.T) {
	v := pythonVerification()
	base := pytestRun(t, `<testsuites name="pytest tests"><testsuite name="pytest"><testcase classname="tests.test_old" name="test_ok"/></testsuite></testsuites>`, 0, false)
	cross := pytestRun(t, `<testsuites name="pytest tests"><testsuite name="pytest"><testcase classname="" name="tests.test_z"><error message="collection failure">x</error></testcase>`+
		`<testcase classname="" name="tests.test_a"><error message="collection failure">x</error></testcase></testsuite></testsuites>`, 2, true)
	candidate := pytestRun(t, `<testsuites name="pytest tests"><testsuite name="pytest"><testcase classname="tests.test_z" name="t1"/><testcase classname="tests.test_a" name="t2"/>`+
		`<testcase classname="tests.test_old" name="test_ok"/></testsuite></testsuites>`, 0, true)
	changes := []Change{{Path: pyCode}, {Path: "tests/test_z.py", Added: true}, {Path: "tests/test_a.py", Added: true}}
	first := Decide(v, Evidence{Baseline: base, Cross: cross, Candidate: []Run{candidate, candidate}, Changes: changes})
	if !first.Passed || first.Summary.CollectionFailToPass != 2 || !reflect.DeepEqual(first.Summary.CollectionErrorFiles, []string{"tests/test_a.py", "tests/test_z.py"}) {
		t.Fatalf("two modules: %+v", first.Summary)
	}
	// Map order varies between runs; the digest must not.
	for i := 0; i < 32; i++ {
		if d := Decide(v, Evidence{Baseline: base, Cross: cross, Candidate: []Run{candidate, candidate}, Changes: changes}); d.Digest() != first.Digest() {
			t.Fatalf("decision digest varies: %+v", d.Summary)
		}
	}

	// MaxSummaryPaths+1 attributed modules: all counted, the first
	// MaxSummaryPaths files (sorted) listed.
	n := MaxSummaryPaths + 1
	many := pythonVerification()
	many.Repeat = 1
	cross = Run{ExitCode: 2, Tests: map[string]string{}, CollectionErrorModules: map[string]string{}}
	cand := Run{ExitCode: 0, Tests: map[string]string{}, Classes: map[string]string{}}
	changes = []Change{{Path: pyCode}}
	var files []string
	for i := 0; i < n; i++ {
		module := fmt.Sprintf("tests.test_m%03d", i)
		errorID, testID := fmt.Sprintf("%064x", 2*i+1), fmt.Sprintf("%064x", 2*i+2)
		cross.Tests[errorID], cross.CollectionErrorModules[errorID] = Fail, ClassKey(module)
		cand.Tests[testID], cand.Classes[testID] = Pass, ClassKey(module)
		file := fmt.Sprintf("tests/test_m%03d.py", i)
		changes = append(changes, Change{Path: file, Added: true})
		files = append(files, file)
	}
	d := Decide(many, Evidence{Baseline: Run{ExitCode: 0, Tests: map[string]string{}}, Cross: cross, Candidate: []Run{cand}, Changes: changes})
	if !d.Passed || d.Summary.CollectionFailToPass != n || !reflect.DeepEqual(d.Summary.CollectionErrorFiles, files[:MaxSummaryPaths]) {
		t.Fatalf("over MaxSummaryPaths: passed=%v count=%d files=%d", d.Passed, d.Summary.CollectionFailToPass, len(d.Summary.CollectionErrorFiles))
	}
}

// A collection error named after a package (an import error in
// tests/sub/conftest.py is named "tests.sub") is never attributed to a
// module file tests/sub.py (audit LOW-1): BuildTrees marks the key shared.
func TestAPackageCollectionErrorIsNotAttributedToAModuleOfTheSameName(t *testing.T) {
	file := func(path, data string) workspacebundle.File {
		return workspacebundle.File{Path: path, Mode: 0o644, Data: []byte(data)}
	}
	base := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40),
		Files: []workspacebundle.File{file(pyCode, "old"), file("tests/sub/conftest.py", "import x\n"), file("tests/sub/test_in.py", "def test_in(): pass\n")}}
	result := base
	result.Files = append([]workspacebundle.File{file(pyCode, "new")}, base.Files[1:]...)
	result.Files = append(result.Files, file("tests/sub.py", "from pkg import new_thing\ndef test_s(): pass\n"))
	sort.Slice(result.Files, func(i, j int) bool { return result.Files[i].Path < result.Files[j].Path })
	d, err := delta.Build(base, result)
	if err != nil {
		t.Fatal(err)
	}
	v := testPod().Verification
	v.TestGlobs, v.HarnessGlobs = pythonVerification().TestGlobs, pythonVerification().HarnessGlobs
	trees, err := BuildTrees(base, d, v)
	if err != nil {
		t.Fatal(err)
	}
	decide := func(changes []Change) Decision {
		errorID, testID := strings.Repeat("e", 64), strings.Repeat("f", 64)
		cross := Run{ExitCode: 2, Tests: map[string]string{errorID: Fail}, CollectionErrorModules: map[string]string{errorID: ClassKey("tests.sub")}}
		cand := Run{ExitCode: 0, Tests: map[string]string{testID: Pass}, Classes: map[string]string{testID: ClassKey("tests.sub")}}
		pv := pythonVerification()
		pv.Repeat = 1
		return Decide(pv, Evidence{Baseline: Run{ExitCode: 0, Tests: map[string]string{}}, Cross: cross, Candidate: []Run{cand}, Changes: changes})
	}
	if got := decide(trees.Changes); got.Passed || got.Reason != "no-failing-test" {
		t.Fatalf("package error attributed to tests/sub.py: %+v", got)
	}
	// Positive twin: without the package directory the module is attributed.
	base.Files = base.Files[:1]
	result.Files = []workspacebundle.File{file(pyCode, "new"), file("tests/sub.py", "from pkg import new_thing\ndef test_s(): pass\n")}
	if d, err = delta.Build(base, result); err != nil {
		t.Fatal(err)
	}
	if trees, err = BuildTrees(base, d, v); err != nil {
		t.Fatal(err)
	}
	if got := decide(trees.Changes); !got.Passed || got.Summary.CollectionFailToPass != 1 {
		t.Fatalf("positive twin: %+v", got)
	}
}

// Package keys are read only for Python sources: a Java test class whose
// key a conftest.py directory also has (src/test/java/org/acme/HeroTest/)
// keeps the shared keys it had before decide/v14, so the already-satisfied
// and executed-file rules read it as before.
func TestPackageKeysApplyOnlyToPythonSources(t *testing.T) {
	file := func(path, data string) workspacebundle.File {
		return workspacebundle.File{Path: path, Mode: 0o644, Data: []byte(data)}
	}
	const java = "src/test/java/org/acme/HeroTest.java"
	base := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40),
		Files: []workspacebundle.File{file(java, "class HeroTest {}\n"), file("src/test/java/org/acme/HeroTest/conftest.py", "\n")}}
	result := base
	result.Files = []workspacebundle.File{file(java, "class HeroTest { void t() {} }\n"), base.Files[1]}
	d, err := delta.Build(base, result)
	if err != nil {
		t.Fatal(err)
	}
	v := testPod().Verification
	v.TestGlobs = []string{"src/test/**"}
	trees, err := BuildTrees(base, d, v)
	if err != nil {
		t.Fatal(err)
	}
	if len(trees.Changes) != 1 || trees.Changes[0].Path != java || len(trees.Changes[0].SharedClassKeys) != 0 {
		t.Fatalf("java test file: %+v", trees.Changes)
	}
}

// treeFile is one file of a test bundle.
func treeFile(path, data string) workspacebundle.File {
	return workspacebundle.File{Path: path, Mode: 0o644, Data: []byte(data)}
}

// pyTrees builds the trees of a delta from base to result files (any order)
// under the Python test globs.
func pyTrees(t *testing.T, baseFiles, resultFiles []workspacebundle.File) Trees {
	t.Helper()
	sorted := func(files []workspacebundle.File) workspacebundle.Bundle {
		out := append([]workspacebundle.File{}, files...)
		sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
		return workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: out}
	}
	base, result := sorted(baseFiles), sorted(resultFiles)
	d, err := delta.Build(base, result)
	if err != nil {
		t.Fatal(err)
	}
	v := testPod().Verification
	v.TestGlobs, v.HarnessGlobs = []string{"tests/**", "lib/tests/**", "svc/tests/**", "a/**"}, []string{"pyproject.toml"}
	trees, err := BuildTrees(base, d, v)
	if err != nil {
		t.Fatal(err)
	}
	return trees
}

func sharedOf(t *testing.T, trees Trees, path string) []string {
	t.Helper()
	for _, c := range trees.Changes {
		if c.Path == path {
			return c.SharedClassKeys
		}
	}
	t.Fatalf("no change for %s: %+v", path, trees.Changes)
	return nil
}

// decideModule decides a cross run whose only collection error is module,
// and a candidate whose only test is a module function of it.
func decideModule(changes []Change, module string) Decision {
	errorID, testID := strings.Repeat("e", 64), strings.Repeat("f", 64)
	cross := Run{ExitCode: 2, Tests: map[string]string{errorID: Fail}, CollectionErrorModules: map[string]string{errorID: ClassKey(module)}}
	cand := Run{ExitCode: 0, Tests: map[string]string{testID: Pass}, Classes: map[string]string{testID: ClassKey(module)}}
	pv := pythonVerification()
	pv.Repeat = 1
	return Decide(pv, Evidence{Baseline: Run{ExitCode: 0, Tests: map[string]string{}}, Cross: cross, Candidate: []Run{cand}, Changes: changes})
}

// pytest-datadir and pytest-regressions keep a data directory next to its
// module (tests/test_foo/ beside tests/test_foo.py). It is no package, so
// the module's collection error still counts (delta audit P2).
func TestADataDirectoryBesideItsModuleSharesNoKey(t *testing.T) {
	trees := pyTrees(t, []workspacebundle.File{treeFile(pyCode, "old"), treeFile("tests/test_foo/expected.yml", "a: 1\n")},
		[]workspacebundle.File{treeFile(pyCode, "new"), treeFile("tests/test_foo/expected.yml", "a: 1\n"), treeFile("tests/test_foo.py", "from pkg import new_thing\n")})
	if got := sharedOf(t, trees, "tests/test_foo.py"); len(got) != 0 {
		t.Fatalf("data directory shares %v", got)
	}
	if d := decideModule(trees.Changes, "tests.test_foo"); !d.Passed || d.Summary.CollectionFailToPass != 1 {
		t.Fatalf("data directory layout refused: %+v", d)
	}
	// An __init__.py in the directory makes no difference: pytest reports
	// a raising __init__.py under each module, never the directory.
	trees = pyTrees(t, []workspacebundle.File{treeFile(pyCode, "old"), treeFile("tests/test_foo/__init__.py", "")},
		[]workspacebundle.File{treeFile(pyCode, "new"), treeFile("tests/test_foo/__init__.py", ""), treeFile("tests/test_foo.py", "from pkg import new_thing\n")})
	if got := sharedOf(t, trees, "tests/test_foo.py"); len(got) != 0 {
		t.Fatalf("package without conftest.py shares %v", got)
	}
}

// The conftest directory check covers a modified module (B7), a working
// directory below the repository root, whose rootdir-relative name is a
// trailing part of the path (B8), and a conftest.py only the base tree
// still has; the shared keys are sorted and unique.
func TestConftestDirectoryKeysCoverEveryLayout(t *testing.T) {
	conftest := treeFile("tests/sub/conftest.py", "import missing\n")
	want := []string{ClassKey("tests.sub"), ClassKey("sub")}
	sort.Strings(want)

	// B7: a modified module file.
	trees := pyTrees(t, []workspacebundle.File{treeFile(pyCode, "old"), conftest, treeFile("tests/sub.py", "def test_a(): pass\n")},
		[]workspacebundle.File{treeFile(pyCode, "new"), conftest, treeFile("tests/sub.py", "def test_a(): pass\nfrom pkg import new_thing\ndef test_b(): pass\n")})
	if got := sharedOf(t, trees, "tests/sub.py"); !reflect.DeepEqual(got, want) {
		t.Fatalf("modified module: %v", got)
	}
	if d := decideModule(trees.Changes, "tests.sub"); d.Passed {
		t.Fatalf("modified module attributed: %+v", d)
	}

	// B8: the project lives in svc/, pytest's rootdir, so the error is
	// named "tests.sub" while the files are under svc/tests/.
	trees = pyTrees(t, []workspacebundle.File{treeFile(pyCode, "old"), treeFile("svc/tests/sub/conftest.py", "import missing\n")},
		[]workspacebundle.File{treeFile(pyCode, "new"), treeFile("svc/tests/sub/conftest.py", "import missing\n"), treeFile("svc/tests/sub.py", "from pkg import new_thing\n")})
	if d := decideModule(trees.Changes, "tests.sub"); d.Passed || d.Reason != "no-failing-test" {
		t.Fatalf("working directory below the root: %+v", d)
	}
	trees = pyTrees(t, []workspacebundle.File{treeFile(pyCode, "old")},
		[]workspacebundle.File{treeFile(pyCode, "new"), treeFile("svc/tests/sub.py", "from pkg import new_thing\n")})
	if d := decideModule(trees.Changes, "tests.sub"); !d.Passed || d.Summary.CollectionFailToPass != 1 {
		t.Fatalf("working directory below the root, positive twin: %+v", d)
	}

	// A conftest.py the candidate deleted is still in the cross tree.
	trees = pyTrees(t, []workspacebundle.File{treeFile(pyCode, "old"), conftest},
		[]workspacebundle.File{treeFile(pyCode, "new"), treeFile("tests/sub.py", "from pkg import new_thing\n")})
	if got := sharedOf(t, trees, "tests/sub.py"); !reflect.DeepEqual(got, want) {
		t.Fatalf("deleted conftest.py: %v", got)
	}

	// Sorted and unique, also when a file shares the same keys: map order
	// varies, so repeat.
	for i := 0; i < 16; i++ {
		trees = pyTrees(t, []workspacebundle.File{treeFile(pyCode, "old"), conftest, treeFile("lib/tests/sub.py", "x\n")},
			[]workspacebundle.File{treeFile(pyCode, "new"), conftest, treeFile("lib/tests/sub.py", "x\n"), treeFile("tests/sub.py", "from pkg import new_thing\n")})
		if got := sharedOf(t, trees, "tests/sub.py"); !reflect.DeepEqual(got, want) {
			t.Fatalf("shared with a file and a directory: %v", got)
		}
		deep := treeFile("a/b/c/tests/sub/conftest.py", "import missing\n")
		trees = pyTrees(t, []workspacebundle.File{treeFile(pyCode, "old"), deep},
			[]workspacebundle.File{treeFile(pyCode, "new"), deep, treeFile("a/b/c/tests/sub.py", "from pkg import new_thing\n")})
		deepWant := []string{ClassKey("sub"), ClassKey("tests.sub"), ClassKey("c.tests.sub"), ClassKey("b.c.tests.sub"), ClassKey("a.b.c.tests.sub")}
		sort.Strings(deepWant)
		if got := sharedOf(t, trees, "a/b/c/tests/sub.py"); !reflect.DeepEqual(got, deepWant) {
			t.Fatalf("shared with a directory only: %v", got)
		}
	}
}
