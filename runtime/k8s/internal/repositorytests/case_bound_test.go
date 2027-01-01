package repositorytests

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	candidatedelta "github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

// Issue #1868: a mid-size repository's report (about 878 pytest cases) was
// refused as report-too-many-tests at the former 512-case bound, so no
// verification could decide. The bound must hold at least this many.
const requiredCases = 8192

// Budgets of the work one report or result line at MaxTests costs. They are
// several times what the parse measured on an ordinary 12-core machine
// (noted beside each), so they catch a change in complexity or a copy per
// test, not scheduler noise. The wall-clock budgets bound a failure, they
// never wait.
const (
	// parseJUnitClassesChunk over a MaxTests-case pytest report with
	// classes and a failing callback: about 15 MiB allocated, 100 ms.
	reportParseAllocBudget = 64 << 20
	reportParseTimeBudget  = 5 * time.Second
	// ParseRun of the worst-case line (MaxTests tests and classes): about
	// 13 MiB allocated, 45 ms.
	resultParseAllocBudget = 48 << 20
	resultParseTimeBudget  = 5 * time.Second
	// DecideWith over a baseline, a cross run and three candidate runs at
	// MaxTests, on the fail-to-pass path and on the modified-file evidence
	// path with candidatedelta.MaxChanges modified test files: about 4 ms
	// and 90 ms.
	decideTimeBudget = 5 * time.Second
	// Runner.Run with Summarize over a MaxTests-case report whose every
	// case failed: the runner keeps every failing name and its bounded
	// message until it sorts them (failureCollector), in the repository's
	// own tests container: about 32 MiB allocated, 0.9 s.
	summaryRunAllocBudget = 128 << 20
)

func TestTheCaseBoundCoversAMidSizeRepository(t *testing.T) {
	if MaxTests < requiredCases {
		t.Fatalf("MaxTests is %d, below the %d cases issue #1868 requires", MaxTests, requiredCases)
	}
	if MaxResultBytes != MaxTests*ResultBytesPerTest+ResultReserveBytes {
		t.Fatal("MaxResultBytes is not derived from MaxTests", MaxResultBytes)
	}
}

// Every test adds at most ResultBytesPerTest to a line, whatever its
// status, so MaxResultBytes covers MaxTests tests with their classes.
func TestEachTestAddsAtMostResultBytesPerTest(t *testing.T) {
	for _, status := range []string{Pass, Fail, Skip} {
		r := Run{ExitCode: 1, Tests: map[string]string{}, Classes: map[string]string{}}
		for i := 0; i < 2; i++ {
			r.Tests[fmt.Sprintf("%064x", i)], r.Classes[fmt.Sprintf("%064x", i)] = status, fmt.Sprintf("%016x", i)
		}
		before := len(r.Encode())
		r.Tests[fmt.Sprintf("%064x", 2)], r.Classes[fmt.Sprintf("%064x", 2)] = status, fmt.Sprintf("%016x", 2)
		if grew := len(r.Encode()) - before; grew != ResultBytesPerTest {
			t.Fatalf("a %s test adds %d bytes, ResultBytesPerTest is %d", status, grew, ResultBytesPerTest)
		}
	}
}

// pytestCase is one case of a pytest-shaped report: module functions of
// tests/test_modNNN.py, 64 per module.
func pytestCase(b *strings.Builder, i int, body string) {
	fmt.Fprintf(b, `<testcase classname="tests.test_mod%03d" name="test_case_%05d" time="0.001">%s</testcase>`, i/64, i, body)
}

// pytestReport is a pytest-shaped JUnit report of n module cases, then the
// extra cases verbatim.
func pytestReport(n int, failing bool, extra string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><testsuites><testsuite name="pytest" tests="1">`)
	body := ""
	if failing {
		body = `<failure message="assert 1 == 2">tests/test_mod.py:10: AssertionError</failure>`
	}
	for i := 0; i < n; i++ {
		pytestCase(&b, i, body)
	}
	b.WriteString(extra)
	b.WriteString(`</testsuite></testsuites>`)
	return b.String()
}

// runReport runs a command with exit code exit after writing report as the
// manifest's JUnit report, as the verifier's runner does in a tests pod.
func runReport(t *testing.T, report string, exit int, locate bool) (Run, error) {
	t.Helper()
	r, workspace := runner(t, []string{"/bin/sh", "-c", fmt.Sprintf("exit %d", exit)}, "report.xml")
	r.Locate = locate
	if err := os.WriteFile(filepath.Join(workspace, "report.xml"), []byte(report), 0o600); err != nil {
		t.Fatal(err)
	}
	return r.Run(context.Background())
}

// The regression test of issue #1868: a report at the new maximum is read by
// the runner, carried on one result line within MaxResultBytes, parsed and
// decided; one case over it is refused by name (report-too-many-tests).
func TestAReportAtTheCaseBoundIsDecidedAndOneMoreIsRefused(t *testing.T) {
	newTest := func(body string) string {
		return `<testcase classname="tests.test_new" name="test_feature">` + body + `</testcase>`
	}
	lines := map[string][]byte{}
	for _, c := range []struct {
		run    string
		report string
		exit   int
	}{
		{RunBaseline, pytestReport(MaxTests-1, false, ""), 0},
		{RunCross, pytestReport(MaxTests-1, false, newTest(`<failure message="missing"/>`)), 1},
		{RunCandidate, pytestReport(MaxTests-1, false, newTest("")), 0},
	} {
		got, err := runReport(t, c.report, c.exit, c.run != RunBaseline)
		if err != nil || len(got.Tests) != MaxTests-1+boolInt(c.run != RunBaseline) {
			t.Fatalf("%s: %d tests, %v", c.run, len(got.Tests), err)
		}
		lines[c.run] = got.Encode()
		if len(lines[c.run]) > MaxResultBytes {
			t.Fatalf("%s: a line of %d bytes over %d", c.run, len(lines[c.run]), MaxResultBytes)
		}
	}
	parsed := map[string]Run{}
	for run, line := range lines {
		r, err := ParseRun(line)
		if err != nil {
			t.Fatal(run, err)
		}
		parsed[run] = r
	}
	if len(parsed[RunCandidate].Tests) != MaxTests || len(parsed[RunCandidate].Classes) != MaxTests {
		t.Fatal("the candidate line does not carry every test and class", len(parsed[RunCandidate].Tests), len(parsed[RunCandidate].Classes))
	}
	v := project.Verification{Repeat: project.MaxVerificationRepeat, TestGlobs: []string{"**/test_*.py"}, HarnessGlobs: []string{"pyproject.toml"},
		Result: project.Result{ExitCode: true, JUnitPath: "report.xml"}}
	changes := []Change{{Path: "pkg/feature.py"}, {Path: "tests/test_new.py", Added: true}}
	d := DecideWith(v, Evidence{Baseline: parsed[RunBaseline], Cross: parsed[RunCross], Candidate: runs(v.Repeat, parsed[RunCandidate]), Changes: changes}, Policy{})
	if !d.Passed || d.Summary.FailToPass != 1 || d.Summary.Regressions != 0 || d.Summary.Weak ||
		strings.Join(d.Summary.ExecutedTestFiles, ",") != "tests/test_new.py" {
		t.Fatalf("decision at the case bound: %+v", d)
	}

	// One case over the bound, at the end of the report.
	_, err := runReport(t, pytestReport(MaxTests, false, newTest("")), 0, true)
	if RefusalReason(err) != RunnerFailureReportTooManyTests {
		t.Fatal("a report of MaxTests+1 cases:", err)
	}
	// And ParseRun refuses a line with one test or one class over it.
	over := Run{ExitCode: 0, Tests: map[string]string{}}
	for i := 0; i <= MaxTests; i++ {
		over.Tests[fmt.Sprintf("%064x", i)] = Pass
	}
	if _, err := ParseRun(over.Encode()); err == nil {
		t.Fatal("a line of MaxTests+1 tests was accepted")
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// A failing report at the case bound feeds the repair flow only a bounded
// failure summary: MaxFailingTests names, marked truncated, however many of
// the MaxTests cases failed (failuresummary bounds the repair prompt
// separately from MaxTests).
func TestAFailureSummaryAtTheCaseBoundStaysBounded(t *testing.T) {
	r, workspace := runner(t, []string{"/bin/sh", "-c", "exit 1"}, "report.xml")
	r.Summarize = true
	if err := os.WriteFile(filepath.Join(workspace, "report.xml"), []byte(pytestReport(MaxTests, true, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	var got Run
	var err error
	alloc, elapsed := measure(func() { got, err = r.Run(context.Background()) })
	t.Logf("a summarized run of %d failing cases: %d bytes allocated in %v", MaxTests, alloc, elapsed)
	if err != nil || len(got.Tests) != MaxTests || got.Failure == nil {
		t.Fatalf("%d tests, %v", len(got.Tests), err)
	}
	if alloc > summaryRunAllocBudget {
		t.Fatalf("%d bytes allocated, budget %d", alloc, summaryRunAllocBudget)
	}
	if len(got.Failure.FailingTests) != MaxFailingTests || !got.Failure.Truncated {
		t.Fatalf("the summary lists %d failing tests (truncated %v), bound %d", len(got.Failure.FailingTests), got.Failure.Truncated, MaxFailingTests)
	}
	if line := got.Encode(); len(line) > MaxResultBytes {
		t.Fatal("line over the bound", len(line))
	} else if _, err := ParseRun(line); err != nil {
		t.Fatal(err)
	}
}

// measure runs f once and returns the bytes it allocated and how long it
// took.
func measure(f func()) (uint64, time.Duration) {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	started := time.Now()
	f()
	elapsed := time.Since(started)
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc, elapsed
}

func TestAReportAtTheCaseBoundParsesWithinItsMemoryAndTimeBudget(t *testing.T) {
	report := pytestReport(MaxTests, true, "")
	var tests map[string]string
	var err error
	classes, failing := map[string]string{}, 0
	alloc, elapsed := measure(func() {
		tests, err = parseJUnitClasses(strings.NewReader(report), func(string, string, caseFailure) { failing++ }, classes)
	})
	t.Logf("report of %d bytes: %d bytes allocated in %v", len(report), alloc, elapsed)
	if err != nil || len(tests) != MaxTests || len(classes) != MaxTests || failing != MaxTests {
		t.Fatal(len(tests), len(classes), failing, err)
	}
	if alloc > reportParseAllocBudget || elapsed > reportParseTimeBudget {
		t.Fatalf("%d bytes in %v, budget %d bytes in %v", alloc, elapsed, reportParseAllocBudget, reportParseTimeBudget)
	}
}

// worstCaseTests is a result at MaxTests whose every test has a class.
func worstCaseTests(status func(int) string) Run {
	r := Run{ExitCode: 1, Tests: make(map[string]string, MaxTests), Classes: make(map[string]string, MaxTests)}
	for i := 0; i < MaxTests; i++ {
		test := fmt.Sprintf("%064x", i)
		r.Tests[test], r.Classes[test] = status(i), ClassKey(fmt.Sprintf("tests.test_mod%03d", i/64))
	}
	return r
}

func TestAResultLineAtTheCaseBoundParsesWithinItsMemoryAndTimeBudget(t *testing.T) {
	line := worstCaseTests(func(i int) string { return []string{Pass, Fail, Skip}[i%3] }).Encode()
	var got Run
	var err error
	alloc, elapsed := measure(func() { got, err = ParseRun(line) })
	t.Logf("line of %d bytes: %d bytes allocated in %v", len(line), alloc, elapsed)
	if err != nil || len(got.Tests) != MaxTests || len(got.Classes) != MaxTests {
		t.Fatal(len(got.Tests), err)
	}
	if alloc > resultParseAllocBudget || elapsed > resultParseTimeBudget {
		t.Fatalf("%d bytes in %v, budget %d bytes in %v", alloc, elapsed, resultParseAllocBudget, resultParseTimeBudget)
	}
}

func TestADecisionAtTheCaseBoundStaysWithinItsTimeBudget(t *testing.T) {
	v := project.Verification{Repeat: project.MaxVerificationRepeat, TestGlobs: []string{"**/test_*.py"}, HarnessGlobs: []string{"pyproject.toml"},
		Result: project.Result{ExitCode: true, JUnitPath: "report.xml"}}
	pass := worstCaseTests(func(int) string { return Pass })
	pass.ExitCode = 0
	// Fail-to-pass: the cross run fails the last test, the candidate passes
	// every test, the baseline lacks the last one.
	baseline := Run{ExitCode: 0, Tests: map[string]string{}}
	cross := Run{ExitCode: 1, Tests: map[string]string{}}
	last := fmt.Sprintf("%064x", MaxTests-1)
	for test, status := range pass.Tests {
		if test != last {
			baseline.Tests[test] = status
		}
		cross.Tests[test] = status
	}
	cross.Tests[last] = Fail
	var d Decision
	_, elapsed := measure(func() {
		d = DecideWith(v, Evidence{Baseline: baseline, Cross: cross, Candidate: runs(v.Repeat, pass), Changes: []Change{{Path: "pkg/feature.py"}, {Path: "tests/test_new.py", Added: true}}}, Policy{})
	})
	t.Logf("fail-to-pass decision in %v", elapsed)
	if !d.Passed || d.Summary.FailToPass != 1 || elapsed > decideTimeBudget {
		t.Fatalf("%+v in %v", d, elapsed)
	}
	// Modified-file evidence: a test-only candidate modifying
	// candidatedelta.MaxChanges test files, each the module of 64 passing
	// tests, scans every test once per file (modifiedEvidence).
	var modified []Change
	for i := 0; i < candidatedelta.MaxChanges; i++ {
		modified = append(modified, Change{Path: fmt.Sprintf("tests/test_mod%03d.py", i), AddsLines: true})
	}
	_, elapsed = measure(func() {
		d = DecideWith(v, Evidence{Baseline: pass, Cross: pass, Candidate: runs(v.Repeat, pass), Changes: modified}, Policy{})
	})
	t.Logf("modified-file evidence decision in %v", elapsed)
	if d.Summary.AlreadySatisfiedEvidence != EvidenceModifiedFiles || elapsed > decideTimeBudget {
		t.Fatalf("%+v in %v", d, elapsed)
	}
}
