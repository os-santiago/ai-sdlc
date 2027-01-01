package repositorytests

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

// The compile-failure rule (issue 972): a Maven-like manifest whose cross run
// could not compile the candidate's test files against the base code.
func javaVerification() project.Verification {
	return project.Verification{Repeat: 1, TestGlobs: []string{"src/test/java/**"}, HarnessGlobs: []string{"pom.xml"},
		Result: project.Result{ExitCode: true, JUnitPath: "target/report.xml"}}
}

const (
	heroService = "src/main/java/org/acme/HeroService.java"
	heroTest    = "src/test/java/org/acme/HeroServiceTest.java"
	otherTest   = "src/test/java/org/acme/VillainTest.java"
)

func compileErrors(files ...string) *CompileErrors {
	return &CompileErrors{Files: files}
}

// existing is a test the base already has; count is the candidate's new test.
var (
	existing, count = id("a"), id("c")
	javaBaseline    = Run{ExitCode: 0, Tests: map[string]string{existing: Pass}}
	javaCandidate   = Run{ExitCode: 0, Tests: map[string]string{existing: Pass, count: Pass},
		Classes: map[string]string{existing: ClassKey("org.acme.ExistingTest"), count: ClassKey("org.acme.HeroServiceTest")}}
	newCodeChanges = []Change{{Path: heroService}, {Path: heroTest, Added: true}}
)

func decideJava(cross Run, candidate Run, changes []Change) Decision {
	return Decide(javaVerification(), Evidence{Baseline: javaBaseline, Cross: cross, Candidate: []Run{candidate}, Changes: changes})
}

// A new test class that cannot compile on the base code (no report at all)
// and passes on the candidate passes, marked as compile evidence.
func TestNewTestClassThatDoesNotCompileOnTheBasePasses(t *testing.T) {
	cross := Run{ExitCode: 1, CompileErrors: compileErrors(heroTest)}
	d := decideJava(cross, javaCandidate, newCodeChanges)
	if !d.Passed || d.Reason != "" || d.Summary.FailToPass != 1 || d.Summary.CompileFailToPass != 1 ||
		!reflect.DeepEqual(d.Summary.CompileErrorFiles, []string{heroTest}) || d.Summary.Weak {
		t.Fatalf("compile failure on the base refused: %+v", d)
	}
	// A modified test file counts too (a new method in an existing class).
	modified := []Change{{Path: heroService}, {Path: heroTest}}
	if d := decideJava(cross, javaCandidate, modified); !d.Passed || d.Summary.CompileFailToPass != 1 {
		t.Fatalf("modified test file refused: %+v", d)
	}
	// Another module still reported: the existing test there is not counted.
	partial := Run{ExitCode: 1, Tests: map[string]string{existing: Pass}, CompileErrors: compileErrors(heroTest)}
	if d := decideJava(partial, javaCandidate, newCodeChanges); !d.Passed || d.Summary.FailToPass != 1 || d.Summary.CompileFailToPass != 1 {
		t.Fatalf("partial cross report: %+v", d)
	}
}

// Every other cause of a compile failure is refused as before.
func TestCompileFailuresOutsideTheCandidatesTestFilesAreRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		cross Run
		want  string
	}{
		"non-test file":       {Run{ExitCode: 1, CompileErrors: compileErrors(heroService)}, "no-cross-report"},
		"untouched test file": {Run{ExitCode: 1, CompileErrors: compileErrors(otherTest)}, "no-cross-report"},
		"mixed with non-test": {Run{ExitCode: 1, CompileErrors: compileErrors(heroService, heroTest)}, "no-cross-report"},
		"mixed with untouched test": {Run{ExitCode: 1, CompileErrors: compileErrors(heroTest, otherTest)},
			"no-cross-report"},
		"incomplete list":     {Run{ExitCode: 1, CompileErrors: &CompileErrors{Files: []string{heroTest}, Truncated: true}}, "no-cross-report"},
		"no compiler error":   {Run{ExitCode: 1}, "no-cross-report"},
		"timeout":             {Run{ExitCode: 124, CompileErrors: compileErrors(heroTest)}, "no-cross-report"},
		"command did not run": {Run{ExitCode: 125, CompileErrors: compileErrors(heroTest)}, "no-cross-report"},
		"with report, non-test file": {Run{ExitCode: 1, Tests: map[string]string{existing: Pass}, CompileErrors: compileErrors(heroService)},
			"no-failing-test"},
		"with report, untouched test file": {Run{ExitCode: 1, Tests: map[string]string{existing: Pass}, CompileErrors: compileErrors(otherTest)},
			"no-failing-test"},
	} {
		if d := decideJava(tc.cross, javaCandidate, newCodeChanges); d.Passed || d.Reason != tc.want || d.Summary.CompileFailToPass != 0 || d.Summary.CompileErrorFiles != nil {
			t.Fatalf("%s: %+v", name, d)
		}
	}
	// A deleted test file never qualifies: test-deleted refuses first.
	deleted := []Change{{Path: heroService}, {Path: heroTest, Deleted: true}, {Path: otherTest, Added: true}}
	if d := decideJava(Run{ExitCode: 1, CompileErrors: compileErrors(otherTest)}, javaCandidate, deleted); d.Passed || d.Reason != "test-deleted" {
		t.Fatalf("deleted: %+v", d)
	}
}

// Mixed evidence: explicit failures and compile failures add up, existing
// tests missing only because their module did not compile are not counted,
// and the other gates keep their order.
func TestMixedExplicitAndCompileFailures(t *testing.T) {
	explicit := id("d")
	candidate := Run{ExitCode: 0, Tests: map[string]string{existing: Pass, count: Pass, explicit: Pass},
		Classes: map[string]string{existing: ClassKey("org.acme.ExistingTest"), count: ClassKey("org.acme.HeroServiceTest"), explicit: ClassKey("org.acme.VillainTest")}}
	cross := Run{ExitCode: 1, Tests: map[string]string{explicit: Fail}, CompileErrors: compileErrors(heroTest)}
	changes := []Change{{Path: heroService}, {Path: heroTest, Added: true}, {Path: otherTest}}
	d := decideJava(cross, candidate, changes)
	if !d.Passed || d.Summary.FailToPass != 2 || d.Summary.CompileFailToPass != 1 {
		t.Fatalf("mixed: %+v", d)
	}
	// A regression still refuses: an existing test that fails, or is gone.
	for _, regressed := range []Run{{ExitCode: 0, Tests: map[string]string{existing: Fail, count: Pass}}, {ExitCode: 0, Tests: map[string]string{count: Pass}}} {
		if d := decideJava(Run{ExitCode: 1, CompileErrors: compileErrors(heroTest)}, regressed, newCodeChanges); d.Passed || d.Reason != "regression" {
			t.Fatalf("a regression passed: %+v", d)
		}
	}
	// Harness and deletion gates come first.
	harness := append([]Change{{Path: "pom.xml"}}, newCodeChanges...)
	if d := decideJava(Run{ExitCode: 1, CompileErrors: compileErrors(heroTest)}, javaCandidate, harness); d.Passed || d.Reason != "harness-changed" {
		t.Fatalf("harness: %+v", d)
	}
	// A skipped candidate test never counts.
	skipped := Run{ExitCode: 0, Tests: map[string]string{existing: Pass, count: Skip}}
	if d := decideJava(Run{ExitCode: 1, CompileErrors: compileErrors(heroTest)}, skipped, newCodeChanges); d.Passed || d.Reason != "no-failing-test" {
		t.Fatalf("skipped: %+v", d)
	}
	// The compile files are listed only when the rule counted a test.
	if d := decideJava(Run{ExitCode: 1, Tests: map[string]string{existing: Pass, count: Fail}, CompileErrors: compileErrors(heroTest)}, javaCandidate, newCodeChanges); !d.Passed ||
		d.Summary.CompileFailToPass != 0 || d.Summary.CompileErrorFiles != nil {
		t.Fatalf("explicit only: %+v", d)
	}
}

// Gaming attempts: a deliberately broken extra test file, an existing test
// made to look new, and a forged compiler line.
func TestCompileFailureRuleGamingAttempts(t *testing.T) {
	broken := "src/test/java/org/acme/BrokenTest.java"
	// A broken extra file that also breaks the candidate fails the candidate.
	if d := decideJava(Run{ExitCode: 1, CompileErrors: compileErrors(broken)}, Run{ExitCode: 1}, append(newCodeChanges, Change{Path: broken, Added: true})); d.Passed ||
		d.Reason != "candidate-failed" {
		t.Fatalf("broken candidate: %+v", d)
	}
	// Only existing tests missing from the cross report: nothing new counts.
	onlyExisting := Run{ExitCode: 0, Tests: map[string]string{existing: Pass}}
	if d := decideJava(Run{ExitCode: 1, CompileErrors: compileErrors(broken)}, onlyExisting, append(newCodeChanges, Change{Path: broken, Added: true})); d.Passed ||
		d.Reason != "no-failing-test" {
		t.Fatalf("existing tests counted: %+v", d)
	}
	// A broken extra file next to a real compile error elsewhere refuses.
	if d := decideJava(Run{ExitCode: 1, CompileErrors: compileErrors(heroService, broken)}, javaCandidate, append(newCodeChanges, Change{Path: broken, Added: true})); d.Passed {
		t.Fatalf("broken file masked a base error: %+v", d)
	}
	// A forged compiler line for an untouched file can only refuse.
	if d := decideJava(Run{ExitCode: 1, CompileErrors: compileErrors(heroTest, otherTest)}, javaCandidate, newCodeChanges); d.Passed {
		t.Fatalf("forged file accepted: %+v", d)
	}
	// Compile errors on a run that passes are refused by the parser.
	if _, err := ParseRun([]byte(`{"exitCode":0,"compileErrors":{"files":["a.java"],"truncated":false}}`)); err == nil {
		t.Fatal("compile errors on a passing run")
	}
	// Without a report, the rule does not apply and nothing changes.
	weak := project.Verification{Repeat: 1, TestGlobs: []string{"src/test/java/**"}, Result: project.Result{ExitCode: true}}
	if d := Decide(weak, Evidence{Baseline: Run{}, Cross: Run{ExitCode: 1, CompileErrors: compileErrors(heroTest)}, Candidate: []Run{{}}, Changes: newCodeChanges}); !d.Passed ||
		!d.Summary.Weak || d.Summary.CompileFailToPass != 0 {
		t.Fatalf("weak: %+v", d)
	}
}

// Summaries without the rule encode as before.
func TestSummaryWithoutTheCompileRuleIsUnchanged(t *testing.T) {
	d := Decide(verification(true, 1), Evidence{Baseline: baseline, Cross: cross, Candidate: runs(1, candidate), Changes: changes})
	encoded, _ := json.Marshal(d)
	raw := string(encoded)
	if strings.Contains(raw, "compile") {
		t.Fatal("compile fields encoded without the rule", raw)
	}
}

func TestParseRunValidatesCompileErrors(t *testing.T) {
	ok := `{"exitCode":1,"compileErrors":{"files":["a/B.java","a/C.java"],"truncated":false}}`
	if r, err := ParseRun([]byte(ok)); err != nil || !reflect.DeepEqual(r.CompileErrors.Files, []string{"a/B.java", "a/C.java"}) {
		t.Fatal(r, err)
	}
	if _, err := ParseRun([]byte(`{"exitCode":1,"compileErrors":{"files":[],"truncated":true}}`)); err != nil {
		t.Fatal("an empty incomplete list refused", err)
	}
	token := "ghp_" + strings.Repeat("A1b2", 9)
	many := make([]string, MaxCompileErrorFiles+1)
	for i := range many {
		many[i] = fmt.Sprintf(`"f%02d.java"`, i)
	}
	for _, bad := range []string{
		`{"exitCode":1,"compileErrors":{"files":[],"truncated":false}}`,
		`{"exitCode":1,"compileErrors":{"truncated":true}}`,
		`{"exitCode":1,"compileErrors":{"files":["b.java","a.java"],"truncated":false}}`,
		`{"exitCode":1,"compileErrors":{"files":["a.java","a.java"],"truncated":false}}`,
		`{"exitCode":1,"compileErrors":{"files":["../a.java"],"truncated":false}}`,
		`{"exitCode":1,"compileErrors":{"files":["/a.java"],"truncated":false}}`,
		`{"exitCode":1,"compileErrors":{"files":["a b.java"],"truncated":false}}`,
		`{"exitCode":1,"compileErrors":{"files":["src/` + token + `.java"],"truncated":false}}`,
		`{"exitCode":1,"compileErrors":{"files":[` + strings.Join(many, ",") + `],"truncated":false}}`,
		`{"exitCode":1,"compileErrors":{"files":["a.java"],"truncated":false,"extra":1}}`,
	} {
		if _, err := ParseRun([]byte(bad)); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}

// A result at MaxTests with every optional field at its bound (classes,
// the largest compile error list, a full diagnostic, failure summary and
// analysis codes) still fits.
func TestWorstCaseLocatedResultFitsTheBound(t *testing.T) {
	r := Run{ExitCode: 255, Tests: map[string]string{}, Classes: map[string]string{}, Analysis: make([]int, project.MaxAnalysisCommands),
		CompileErrors: &CompileErrors{Files: []string{}, Truncated: true}}
	for i := 0; i < MaxTests; i++ {
		test := fmt.Sprintf("%064x", i)
		r.Tests[test], r.Classes[test] = Pass, fmt.Sprintf("%016x", i)
	}
	for i := 0; i < MaxCompileErrorFiles; i++ {
		r.CompileErrors.Files = append(r.CompileErrors.Files, fmt.Sprintf("%02d%s", i, strings.Repeat("y", MaxFailureName-2)))
	}
	var d strings.Builder
	for d.Len()+maxDiagnosticLine+1 <= MaxDiagnosticBytes {
		d.WriteString(strings.Repeat(`"\`, maxDiagnosticLine/2) + "\n")
	}
	d.WriteString(strings.Repeat(`"`, MaxDiagnosticBytes-d.Len()))
	r.Diagnostic = d.String()
	r.Failure = &FailureSummary{FailingTests: []string{}, CompilerErrors: []SourceLocation{}, MissingDependencies: true, Truncated: true}
	for i := 0; i < MaxFailingTests; i++ {
		r.Failure.FailingTests = append(r.Failure.FailingTests, fmt.Sprintf("%d%s", i, strings.Repeat("x", MaxFailureName-1)))
	}
	for i := 0; i < MaxCompilerErrors; i++ {
		r.Failure.CompilerErrors = append(r.Failure.CompilerErrors, SourceLocation{Path: fmt.Sprintf("%d%s", i, strings.Repeat("y", MaxFailureName-1)), Line: 1, Column: 1})
	}
	raw := r.Encode()
	if len(raw) > MaxResultBytes {
		t.Fatalf("worst-case line is %d bytes, bound %d", len(raw), MaxResultBytes)
	}
	if _, err := ParseRun(raw); err != nil {
		t.Fatal(err)
	}
}

func locate(workspace string, lines ...string) *CompileErrors {
	f := newFailureCollector(workspace, nil)
	f.locate = true
	tail := &outputTail{failure: f}
	for _, line := range lines {
		_, _ = tail.Write([]byte(line + "\n"))
	}
	tail.flush()
	return f.compileErrors()
}

// The collector names each compiler file once, sorted; anything it cannot
// attribute to a repository file makes the list incomplete.
func TestCollectorLocatesCompilerFiles(t *testing.T) {
	c := locate("/w",
		"[ERROR] /w/src/test/java/A.java:[3,5] cannot find symbol",
		"[ERROR] /w/src/test/java/A.java:[9,1] cannot find symbol",
		"./pkg/b_test.go:7:2: undefined: x",
		"[ERROR] /w/src/test/java/C.java:[1,1] "+strings.Repeat("x", maxCapturedLine),
		"[INFO] plain")
	if !reflect.DeepEqual(c, &CompileErrors{Files: []string{"pkg/b_test.go", "src/test/java/A.java", "src/test/java/C.java"}}) || !validCompileErrors(*c) {
		t.Fatalf("files %+v", c)
	}
	for name, lines := range map[string][]string{
		"outside the workspace": {"[ERROR] /opt/gen/A.java:[1,1] x"},
		"invalid path":          {"[ERROR] /w/a b/A.java:[1,1] x"},
		"invalid path, go":      {"pkg dir/a.go:1:2: undefined: x"},
		"javac form":            {"/w/src/A.java:12: error: cannot find symbol"},
		"kotlinc form":          {"e: file:///w/src/A.kt:12:5 Unresolved reference: count"},
		"tsc with a space":      {"src dir/a.ts(1,2): error TS2304: x"},
		"credential-shaped":     {"[ERROR] /w/src/ghp_" + strings.Repeat("A1b2", 9) + ".java:[1,1] x"},
		"missing dependency":    {"[ERROR] /w/A.java:[1,1] x", "[ERROR] artifact has not been downloaded from it before"},
	} {
		if c := locate("/w", lines...); c == nil || !c.Truncated || !validCompileErrors(*c) {
			t.Fatalf("%s: %+v", name, c)
		}
	}
	var many []string
	for i := 0; i <= MaxCompileErrorFiles; i++ {
		many = append(many, fmt.Sprintf("[ERROR] /w/F%02d.java:[1,1] x", i))
	}
	if c := locate("/w", many...); len(c.Files) != MaxCompileErrorFiles || !c.Truncated {
		t.Fatalf("not bounded: %+v", c)
	}
	// A file outside the workspace sharing a recorded file's name still
	// makes the list incomplete, whatever the order.
	if c := locate("/w", "A_test.go:1:1: x", "/tmp/A_test.go:1:1: x"); c == nil || !c.Truncated {
		t.Fatalf("outside duplicate: %+v", c)
	}
	// Relative paths start at the working directory.
	wd := newFailureCollector("/w", nil)
	wd.locate, wd.workingDir = true, "module"
	tail := &outputTail{failure: wd}
	_, _ = tail.Write([]byte("./pkg/b_test.go:7:2: undefined: x\n../other/c_test.go:1:1: x\n"))
	tail.flush()
	if c := wd.compileErrors(); !reflect.DeepEqual(c, &CompileErrors{Files: []string{"module/pkg/b_test.go", "other/c_test.go"}}) {
		t.Fatalf("working directory: %+v", c)
	}
	if c := locate("/w", "../escape/a.go:1:1: x"); c == nil || !c.Truncated || len(c.Files) != 0 {
		t.Fatalf("escaping relative path: %+v", c)
	}
	if c := locate("/w", "plain output"); c != nil {
		t.Fatalf("no compiler error: %+v", c)
	}
	// Without locate the collector keeps no files.
	f := newFailureCollector("/w", nil)
	f.line("[ERROR] /w/A.java:[1,1] x", false)
	if f.compileErrors() != nil {
		t.Fatal("files kept without locate")
	}
}

// The real runner: only a failed run of a runner asked to locate carries
// CompileErrors, and the line parses.
func TestRunnerLocatesOnlyWhenAsked(t *testing.T) {
	r, _ := runner(t, []string{"/bin/sh", "-c", `echo "[ERROR] $PWD/src/test/java/A.java:[12,5] cannot find symbol" && exit 1`}, "target/report.xml")
	plain, err := r.Run(context.Background())
	if err != nil || plain.CompileErrors != nil || strings.Contains(string(plain.Encode()), "compileErrors") {
		t.Fatalf("a run without Locate changed: %s %v", plain.Encode(), err)
	}
	r.Locate = true
	got, err := r.Run(context.Background())
	if err != nil || got.Failure != nil || got.Diagnostic != "" || !reflect.DeepEqual(got.CompileErrors, &CompileErrors{Files: []string{"src/test/java/A.java"}}) {
		t.Fatalf("located run: %s %v", got.Encode(), err)
	}
	if parsed, err := ParseRun(got.Encode()); err != nil || !reflect.DeepEqual(parsed.CompileErrors, got.CompileErrors) {
		t.Fatal("the runner's line must parse", err)
	}
	r.Verification.Command = []string{"/bin/sh", "-c", `echo "[ERROR] $PWD/src/test/java/A.java:[12,5] x"; exit 0`}
	if got, err := r.Run(context.Background()); err != nil || got.CompileErrors != nil {
		t.Fatalf("a passing run carries compile errors: %+v %v", got, err)
	}
}

// The compile-failure rule counts a new test only when its class maps to one
// of the compiler's files (audit M1): a new test in a module the build never
// reached, next to a broken file, does not count.
func TestCompileFailureCountsOnlyTestsOfTheFailingFiles(t *testing.T) {
	helper := "src/test/java/org/acme/Helper.java"
	villain := id("e")
	candidate := Run{ExitCode: 0, Tests: map[string]string{existing: Pass, villain: Pass},
		Classes: map[string]string{existing: ClassKey("org.acme.ExistingTest"), villain: ClassKey("org.acme.VillainTest")}}
	changes := []Change{{Path: heroService}, {Path: helper, Added: true}, {Path: otherTest, Added: true}}
	if d := decideJava(Run{ExitCode: 1, CompileErrors: compileErrors(helper)}, candidate, changes); d.Passed || d.Reason != "no-failing-test" || d.Summary.CompileFailToPass != 0 {
		t.Fatalf("an unrelated new test counted: %+v", d)
	}
	// With both files failing, only the test of the failing class counts.
	both := Run{ExitCode: 0, Tests: map[string]string{existing: Pass, villain: Pass, count: Pass},
		Classes: map[string]string{existing: ClassKey("org.acme.ExistingTest"), villain: ClassKey("org.acme.VillainTest"), count: ClassKey("org.acme.HeroServiceTest")}}
	changes = append(changes, Change{Path: heroTest, Added: true})
	if d := decideJava(Run{ExitCode: 1, CompileErrors: compileErrors(heroTest, helper)}, both, changes); !d.Passed || d.Summary.CompileFailToPass != 1 {
		t.Fatalf("only the failing class should count: %+v", d)
	}
	// A nested class maps to its outer class's file, in any module.
	nested := Run{ExitCode: 0, Tests: map[string]string{count: Pass}, Classes: map[string]string{count: ClassKey("org.acme.HeroServiceTest$Count")}}
	moduleTest := "rest-heroes/src/test/java/org/acme/HeroServiceTest.java"
	modules := javaVerification()
	modules.TestGlobs = []string{"**/src/test/java/**"}
	if d := Decide(modules, Evidence{Baseline: Run{}, Cross: Run{ExitCode: 1, CompileErrors: compileErrors(moduleTest)}, Candidate: []Run{nested},
		Changes: []Change{{Path: "rest-heroes/src/main/java/org/acme/HeroService.java"}, {Path: moduleTest, Added: true}}}); !d.Passed || d.Summary.CompileFailToPass != 1 {
		t.Fatalf("nested class: %+v", d)
	}
	// Same file name, other package: no mapping.
	otherPackage := Run{ExitCode: 0, Tests: map[string]string{count: Pass}, Classes: map[string]string{count: ClassKey("org.other.HeroServiceTest")}}
	if d := decideJava(Run{ExitCode: 1, CompileErrors: compileErrors(heroTest)}, otherPackage, newCodeChanges); d.Passed {
		t.Fatalf("other package counted: %+v", d)
	}
	// A candidate without classes (an older runner) maps nothing.
	noClasses := Run{ExitCode: 0, Tests: map[string]string{existing: Pass, count: Pass}}
	if d := decideJava(Run{ExitCode: 1, CompileErrors: compileErrors(heroTest)}, noClasses, newCodeChanges); d.Passed || d.Reason != "no-failing-test" {
		t.Fatalf("no classes: %+v", d)
	}
	// Repetitions that disagree on classes are uncertain.
	other := Run{ExitCode: 0, Tests: javaCandidate.Tests, Classes: map[string]string{existing: ClassKey("org.acme.ExistingTest"), count: ClassKey("org.acme.Other")}}
	v := javaVerification()
	v.Repeat = 2
	if d := Decide(v, Evidence{Baseline: javaBaseline, Cross: Run{ExitCode: 1, CompileErrors: compileErrors(heroTest)}, Candidate: []Run{javaCandidate, other}, Changes: newCodeChanges}); d.Passed || d.Reason != "uncertain" {
		t.Fatalf("disagreeing classes: %+v", d)
	}
}

func TestClassKeysMapClassnamesToFiles(t *testing.T) {
	keys := map[string]bool{}
	fileClassKeys("m/src/test/java/a/b/CTest.java", keys)
	for _, class := range []string{"a.b.CTest", "a.b.CTest$Inner", "b.CTest", "CTest"} {
		if !keys[ClassKey(class)] {
			t.Fatal("not mapped", class)
		}
	}
	for _, class := range []string{"a.b.DTest", "x.b.CTest", "a.b", ""} {
		if keys[ClassKey(class)] {
			t.Fatal("mapped", class)
		}
	}
	if ClassKey("") != "" || len(ClassKey("a.B")) != 16 {
		t.Fatal("key shape")
	}
}

func TestParseRunValidatesClasses(t *testing.T) {
	ok := `{"exitCode":0,"tests":{"` + id("a") + `":"pass"},"classes":{"` + id("a") + `":"0123456789abcdef"}}`
	if _, err := ParseRun([]byte(ok)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`{"exitCode":0,"tests":{"` + id("a") + `":"pass"},"classes":{"` + id("b") + `":"0123456789abcdef"}}`,
		`{"exitCode":0,"tests":{"` + id("a") + `":"pass"},"classes":{"` + id("a") + `":"0123456789ABCDEF"}}`,
		`{"exitCode":0,"tests":{"` + id("a") + `":"pass"},"classes":{"` + id("a") + `":"org.acme.T"}}`,
		`{"exitCode":0,"classes":{"` + id("a") + `":"0123456789abcdef"}}`,
	} {
		if _, err := ParseRun([]byte(bad)); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}

// The runner records each case's class key only when asked to locate.
func TestRunnerRecordsClassesOnlyWhenLocating(t *testing.T) {
	report := `<testsuite name="s"><testcase classname="org.acme.HeroServiceTest" name="count"/><testcase classname="org.acme.HeroServiceTest$Inner" name="x"/><testcase name="bare"/></testsuite>`
	r, _ := runner(t, []string{"/bin/sh", "-c", `mkdir -p target && printf '%s' '` + report + `' > target/report.xml`}, "target/report.xml")
	plain, err := r.Run(context.Background())
	if err != nil || plain.Classes != nil || len(plain.Tests) != 3 {
		t.Fatalf("a run without Locate changed: %s %v", plain.Encode(), err)
	}
	r.Locate = true
	got, err := r.Run(context.Background())
	if err != nil || len(got.Classes) != 2 || !reflect.DeepEqual(got.Tests, plain.Tests) || strings.Contains(string(got.Encode()), "HeroService") {
		t.Fatalf("located run: %s %v", got.Encode(), err)
	}
	for _, class := range got.Classes {
		if class != ClassKey("org.acme.HeroServiceTest") {
			t.Fatal("class key", class)
		}
	}
	if parsed, err := ParseRun(got.Encode()); err != nil || !reflect.DeepEqual(parsed.Classes, got.Classes) {
		t.Fatal("the runner's line must parse", err)
	}
}

// Compiler forms the patterns cannot attribute make the list incomplete
// (audit M2), as do compiler caps and an "[ERROR]" glued after output.
func TestUnrecognizedCompilerFormsMakeTheListIncomplete(t *testing.T) {
	for name, line := range map[string]string{
		"go cap":              "pkg/a.go:9:1: too many errors",
		"javac cap":           "only showing the first 100 errors, of 150 total; use -Xmaxerrs if you would like to see more",
		"maven kotlin url":    "[ERROR] file:///w/src/test/kotlin/A.kt:12:5 Unresolved reference: count",
		"maven kotlin paren":  "[ERROR] /w/src/test/kotlin/A.kt: (12, 5): Unresolved reference: count",
		"zinc scala":          "[ERROR] /w/src/test/scala/A.scala:12:5: value count is not a member",
		"ts-jest":             "src/a.test.ts:1:2 - error TS2339: Property 'count' does not exist",
		"glued error":         "Downloading 12%[ERROR] /w/src/main/java/Main.java:[1,1] cannot find symbol",
		"glued after a match": "[ERROR] /w/src/test/java/A.java:[1,1] x[ERROR] /w/src/main/java/Main.java:[2,2] y",
		"gradle javac":        "/w/src/main/java/Main.java:12: error: cannot find symbol",
		"kotlinc":             "e: /w/src/main/kotlin/Main.kt:12:5 Unresolved reference",
	} {
		c := locate("/w", "[ERROR] /w/src/test/java/A.java:[3,5] cannot find symbol", line)
		if c == nil || !c.Truncated {
			t.Fatalf("%s: %+v", name, c)
		}
	}
	// Maven's continuation and summary lines keep the list complete.
	c := locate("/w",
		"[ERROR] COMPILATION ERROR : ",
		"[ERROR] /w/src/test/java/A.java:[25,30] cannot find symbol",
		"  symbol:   method count()",
		"  location: variable heroService of type org.acme.HeroService",
		"[INFO] 1 error",
		"[ERROR] Failed to execute goal org.apache.maven.plugins:maven-compiler-plugin:3.13.0:testCompile (default-testCompile) on project rest-heroes: Compilation failure",
		"[ERROR] /w/src/test/java/A.java:[25,30] cannot find symbol",
		"[ERROR]   symbol:   method count()",
		"[ERROR]   location: variable heroService of type org.acme.HeroService",
		"[ERROR] -> [Help 1]")
	if !reflect.DeepEqual(c, &CompileErrors{Files: []string{"src/test/java/A.java"}}) {
		t.Fatalf("maven output: %+v", c)
	}
}
