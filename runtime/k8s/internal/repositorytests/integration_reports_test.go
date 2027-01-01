package repositorytests

import (
	"fmt"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

// Verification runs the integration tests the target repository's required
// CI check runs: for quarkus-super-heroes, `mvn verify` per module, with the
// Failsafe reports merged next to Surefire's into one JUnit report (#82: the
// candidate passed verification, which ran only Surefire, and its PR failed
// CI on VillainResourceIT). These tests pin how the decision rules read such
// a merged report. No rule changed: Failsafe writes the same JUnit XML as
// Surefire, and the identity of a case includes its suite and class.

// mergedReport is a report the manifest's merge step writes: every
// TEST-*.xml of target/surefire-reports and then target/failsafe-reports,
// without their XML declarations, inside one <testsuites>. Each case is
// "Class#method" with an optional "!fail" suffix.
func mergedReport(cases ...string) string {
	var b strings.Builder
	b.WriteString("<testsuites>\n")
	for _, c := range cases {
		name, failing := strings.CutSuffix(c, "!fail")
		class, method, _ := strings.Cut(name, "#")
		fmt.Fprintf(&b, `<testsuite name=%q tests="1"><testcase name=%q classname=%q time="0.1">`, class, method, class)
		if failing {
			b.WriteString(`<failure message="Expected status code &lt;201&gt; but was &lt;400&gt;." type="java.lang.AssertionError"/>`)
		}
		b.WriteString("</testcase></testsuite>\n")
	}
	b.WriteString("</testsuites>\n")
	return b.String()
}

func parsedReport(t *testing.T, cases ...string) map[string]string {
	t.Helper()
	tests, err := ParseJUnit(strings.NewReader(mergedReport(cases...)))
	if err != nil {
		t.Fatal(err)
	}
	return tests
}

const (
	unitTest     = "io.quarkus.sample.superheroes.villain.rest.VillainResourceTests#shouldAddAnItem"
	newUnitTest  = "io.quarkus.sample.superheroes.villain.rest.VillainPictureValidationTests#shouldRejectAPicture"
	uiUnitTest   = "io.quarkus.sample.superheroes.villain.rest.UIResourceTests#tableFilters"
	uiIT         = "io.quarkus.sample.superheroes.villain.rest.UIResourceIT#tableFilters"
	resourceIT   = "io.quarkus.sample.superheroes.villain.rest.VillainResourceIT#shouldAddAnItem"
	newIT        = "io.quarkus.sample.superheroes.villain.rest.VillainPictureIT#shouldRejectAPicture"
	villainTests = "rest-villains/src/test/**"
)

func integrationVerification() project.Verification {
	return project.Verification{Repeat: 1, TestGlobs: []string{villainTests}, HarnessGlobs: []string{"pom.xml", "**/pom.xml"},
		Result: project.Result{ExitCode: true, JUnitPath: "ai-sdlc-junit.xml"}}
}

var integrationChanges = []Change{
	{Path: "rest-villains/src/main/java/io/quarkus/sample/superheroes/villain/rest/VillainResource.java"},
	{Path: "rest-villains/src/test/java/io/quarkus/sample/superheroes/villain/rest/VillainPictureValidationTests.java", Added: true},
}

// An integration test that inherits a unit test's methods (UIResourceIT
// extends UIResourceTests) is a separate test: the class is part of the
// identity, so a failure of one never hides behind the other. Both cases sit
// in one suite here, with the same method name, so only their classes keep
// them apart (mergedReport gives each case its own suite, which would keep
// them distinct by suite alone).
func TestIntegrationTestCasesAreSeparateFromTheirUnitTests(t *testing.T) {
	_, method, _ := strings.Cut(uiUnitTest, "#")
	unitClass, _, _ := strings.Cut(uiUnitTest, "#")
	itClass, itMethod, _ := strings.Cut(uiIT, "#")
	if method != itMethod {
		t.Fatal("the fixture's cases must share their method name")
	}
	report := fmt.Sprintf(`<testsuites><testsuite name="ui" tests="2">`+
		`<testcase name=%q classname=%q time="0.1"/>`+
		`<testcase name=%q classname=%q time="0.1"><failure message="Expected 3 rows" type="java.lang.AssertionError"/></testcase>`+
		`</testsuite></testsuites>`, method, unitClass, method, itClass)
	tests, err := ParseJUnit(strings.NewReader(report))
	if err != nil {
		t.Fatal(err)
	}
	if len(tests) != 2 {
		t.Fatal("unit and integration cases share an identity", tests)
	}
	statuses := map[string]int{}
	for _, status := range tests {
		statuses[status]++
	}
	if statuses[Pass] != 1 || statuses[Fail] != 1 {
		t.Fatal("statuses", statuses)
	}
}

// The #82 / PR #84 shape: the candidate's new unit tests fail on the base
// code and pass on the candidate, but its change breaks VillainResourceIT.
// Maven's verify stops at Failsafe's verify goal, so the candidate run exits
// non-zero with the failing integration test in its report, and the
// candidate is refused (repairable) instead of passing on its unit tests.
func TestAFailingIntegrationTestRefusesTheCandidate(t *testing.T) {
	v := integrationVerification()
	base := Run{ExitCode: 0, Tests: parsedReport(t, unitTest, resourceIT)}
	// The cross run stops in Surefire (the new unit test fails on the base
	// code), so Failsafe never runs there and its tests are missing.
	crossRun := Run{ExitCode: 1, Tests: parsedReport(t, unitTest, newUnitTest+"!fail")}
	candidate := Run{ExitCode: 1, Tests: parsedReport(t, unitTest, newUnitTest, resourceIT+"!fail")}
	d := Decide(v, Evidence{Baseline: base, Cross: crossRun, Candidate: []Run{candidate}, Changes: integrationChanges})
	if d.Passed || d.Reason != "candidate-failed" {
		t.Fatal("a candidate that fails an integration test must not pass", d)
	}
	// Under the former unit-only command the same candidate passed: its run
	// exited zero without the integration tests.
	unitOnly := Run{ExitCode: 0, Tests: parsedReport(t, unitTest, newUnitTest)}
	d = Decide(v, Evidence{Baseline: Run{ExitCode: 0, Tests: parsedReport(t, unitTest)}, Cross: crossRun, Candidate: []Run{unitOnly}, Changes: integrationChanges})
	if !d.Passed || d.Summary.FailToPass != 1 {
		t.Fatal("unit-only evidence", d)
	}
}

// Integration tests that are missing from the cross report (Surefire failed
// first there) are neither a regression nor fail-to-pass evidence: the
// baseline, which runs the whole suite, is what regressions compare with.
func TestIntegrationTestsMissingFromTheCrossRunAreNoRegression(t *testing.T) {
	v := integrationVerification()
	base := Run{ExitCode: 0, Tests: parsedReport(t, unitTest, resourceIT, uiIT)}
	crossRun := Run{ExitCode: 1, Tests: parsedReport(t, unitTest, newUnitTest+"!fail")}
	candidate := Run{ExitCode: 0, Tests: parsedReport(t, unitTest, newUnitTest, resourceIT, uiIT)}
	d := Decide(v, Evidence{Baseline: base, Cross: crossRun, Candidate: []Run{candidate}, Changes: integrationChanges})
	if !d.Passed || d.Summary.FailToPass != 1 || d.Summary.Regressions != 0 {
		t.Fatal("passing candidate", d)
	}
	// A baseline integration test that no longer passes is a regression,
	// even when the candidate run's exit code was zero.
	broken := Run{ExitCode: 0, Tests: parsedReport(t, unitTest, newUnitTest, resourceIT+"!fail", uiIT)}
	if d := Decide(v, Evidence{Baseline: base, Cross: crossRun, Candidate: []Run{broken}, Changes: integrationChanges}); d.Passed || d.Reason != "regression" {
		t.Fatal("integration regression", d)
	}
}

// A new integration test is fail-to-pass evidence on its own: when the
// candidate's unit tests pass on the base code, the cross run reaches
// Failsafe and reports the new integration test failing there.
func TestANewIntegrationTestFailingOnTheBaseIsEvidence(t *testing.T) {
	v := integrationVerification()
	changes := []Change{integrationChanges[0], {Path: "rest-villains/src/test/java/io/quarkus/sample/superheroes/villain/rest/VillainPictureIT.java", Added: true}}
	base := Run{ExitCode: 0, Tests: parsedReport(t, unitTest, resourceIT)}
	crossRun := Run{ExitCode: 1, Tests: parsedReport(t, unitTest, resourceIT, newIT+"!fail")}
	candidate := Run{ExitCode: 0, Tests: parsedReport(t, unitTest, resourceIT, newIT)}
	d := Decide(v, Evidence{Baseline: base, Cross: crossRun, Candidate: []Run{candidate}, Changes: changes})
	if !d.Passed || d.Summary.FailToPass != 1 {
		t.Fatal("integration fail-to-pass", d)
	}
}
