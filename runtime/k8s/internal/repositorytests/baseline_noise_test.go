package repositorytests

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

// The baseline noise rule (decide/v10, issue #1317). The fixtures follow
// quarkus-super-heroes#87: the candidate changes rest-heroes (picture URL
// validation and its tests), and the manifest's command runs `mvn verify` in
// rest-villains and then rest-heroes inside Kata, so rest-villains'
// UIResourceIT, which the candidate never touches, can error when its
// packaged application does not report its start in time ("Unable to
// determine the status of the running process").

const (
	heroUnitTest    = "io.quarkus.sample.superheroes.hero.rest.HeroResourceTests#shouldGetAllHeroes"
	heroCreateTest  = "io.quarkus.sample.superheroes.hero.rest.HeroResourceTests#shouldCreateAHero"
	newHeroTest     = "io.quarkus.sample.superheroes.hero.rest.HeroPictureValidationTests#shouldRejectAJavascriptPicture"
	villainUIIT     = "io.quarkus.sample.superheroes.villain.rest.UIResourceIT#correctTable"
	villainUnitTest = "io.quarkus.sample.superheroes.villain.rest.VillainResourceTests#shouldGetAllVillains"
	heroTestRoot    = "rest-heroes/src/test/java/io/quarkus/sample/superheroes/hero/rest/"
)

func noiseVerification() project.Verification {
	return project.Verification{Repeat: 1, TestGlobs: []string{"rest-villains/src/test/**", "rest-heroes/src/test/**"},
		HarnessGlobs: []string{"pom.xml"}, Result: project.Result{ExitCode: true, JUnitPath: "ai-sdlc-junit.xml"}}
}

// noiseChanges is the #87 shape: a production change and a new test file in
// rest-heroes.
var noiseChanges = []Change{
	{Path: "rest-heroes/src/main/java/io/quarkus/sample/superheroes/hero/Hero.java"},
	{Path: heroTestRoot + "HeroPictureValidationTests.java", Added: true},
}

// noiseRun is a run whose merged report holds cases ("Class#method", with
// an optional "!fail" suffix), with the classes the runner records for the
// cross and candidate runs (Run.Classes).
func noiseRun(t *testing.T, exitCode int, cases ...string) Run {
	t.Helper()
	classes := map[string]string{}
	tests, err := parseJUnitClasses(strings.NewReader(mergedReport(cases...)), nil, classes)
	if err != nil {
		t.Fatal(err)
	}
	return Run{ExitCode: exitCode, Tests: tests, Classes: classes}
}

// The #87 attempt 2 evidence as far as the operator log shows it: the
// baseline exits 1 because UIResourceIT errors, the candidate run exits 0,
// and the candidate's new tests pass in the cross run. The baseline's error
// is neither a regression nor evidence, so the refusal is the candidate's
// own "no-failing-test", under decide/v9 and decide/v10 alike: the flaky
// baseline did not cause it.
func TestABaselineErrorInAnUntouchedModuleDoesNotDecideTheCandidate(t *testing.T) {
	base := noiseRun(t, 1, villainUnitTest, villainUIIT+"!fail", heroUnitTest)
	crossRun := noiseRun(t, 0, villainUnitTest, villainUIIT, heroUnitTest, newHeroTest)
	candidate := noiseRun(t, 0, villainUnitTest, villainUIIT, heroUnitTest, newHeroTest)
	d := Decide(noiseVerification(), Evidence{Baseline: base, Cross: crossRun, Candidate: []Run{candidate}, Changes: noiseChanges})
	if d.Passed || d.Reason != "no-failing-test" || d.Summary.Regressions != 0 || !d.Summary.BaselineFailing ||
		d.Summary.BaselineNoise != 0 || d.Summary.CrossNoise != 0 {
		t.Fatal("decision", d)
	}
	// The same evidence with the new test failing on the base code passes:
	// the baseline's error does not block a real fail-to-pass test.
	crossRun = noiseRun(t, 1, villainUnitTest, villainUIIT, heroUnitTest, newHeroTest+"!fail")
	d = Decide(noiseVerification(), Evidence{Baseline: base, Cross: crossRun, Candidate: []Run{candidate}, Changes: noiseChanges})
	if !d.Passed || d.Summary.FailToPass != 1 || d.Summary.BaselineNoise != 0 {
		t.Fatal("real fail-to-pass next to a baseline error", d)
	}
}

// The fail-open path decide/v10 closes: UIResourceIT errors in the cross run
// (base code plus the candidate's tests), passes on the candidate, and the
// candidate's own new test passes on the base code. Under decide/v9 the
// untouched test counted as fail-to-pass and the candidate passed.
func TestAnUntouchedTestFailingOnlyInTheCrossRunIsNoEvidence(t *testing.T) {
	base := noiseRun(t, 0, villainUnitTest, villainUIIT, heroUnitTest)
	crossRun := noiseRun(t, 1, villainUnitTest, villainUIIT+"!fail", heroUnitTest, newHeroTest)
	candidate := noiseRun(t, 0, villainUnitTest, villainUIIT, heroUnitTest, newHeroTest)
	d := Decide(noiseVerification(), Evidence{Baseline: base, Cross: crossRun, Candidate: []Run{candidate}, Changes: noiseChanges})
	if d.Passed || d.Reason != "no-failing-test" || d.Summary.FailToPass != 0 || d.Summary.CrossNoise != 1 || d.Summary.BaselineNoise != 0 {
		t.Fatal("a cross-run flake passed the candidate", d)
	}
	// With a real fail-to-pass test the candidate passes, and the summary
	// still tells the reviewer what was discarded.
	crossRun = noiseRun(t, 1, villainUnitTest, villainUIIT+"!fail", heroUnitTest, newHeroTest+"!fail")
	d = Decide(noiseVerification(), Evidence{Baseline: base, Cross: crossRun, Candidate: []Run{candidate}, Changes: noiseChanges})
	if !d.Passed || d.Summary.FailToPass != 1 || d.Summary.CrossNoise != 1 {
		t.Fatal("real fail-to-pass next to a cross-run flake", d)
	}
}

// A test that errors in both base code runs (the same load hits the baseline
// and the cross run) and passes on the candidate is baseline noise, not
// evidence that the candidate fixed it.
func TestATestFailingInTheBaselineAndTheCrossRunIsBaselineNoise(t *testing.T) {
	base := noiseRun(t, 1, villainUnitTest, villainUIIT+"!fail", heroUnitTest)
	crossRun := noiseRun(t, 1, villainUnitTest, villainUIIT+"!fail", heroUnitTest, newHeroTest)
	candidate := noiseRun(t, 0, villainUnitTest, villainUIIT, heroUnitTest, newHeroTest)
	d := Decide(noiseVerification(), Evidence{Baseline: base, Cross: crossRun, Candidate: []Run{candidate}, Changes: noiseChanges})
	if d.Passed || d.Reason != "no-failing-test" || d.Summary.FailToPass != 0 || d.Summary.BaselineNoise != 1 {
		t.Fatal("baseline noise passed the candidate", d)
	}
}

// A test the candidate modified still counts when the baseline passed its
// former version: its class maps to the changed file.
func TestAModifiedExistingTestStillCounts(t *testing.T) {
	changes := []Change{noiseChanges[0], {Path: heroTestRoot + "HeroResourceTests.java"}}
	base := noiseRun(t, 0, villainUnitTest, villainUIIT, heroUnitTest, heroCreateTest)
	crossRun := noiseRun(t, 1, villainUnitTest, villainUIIT, heroUnitTest, heroCreateTest+"!fail")
	candidate := noiseRun(t, 0, villainUnitTest, villainUIIT, heroUnitTest, heroCreateTest)
	d := Decide(noiseVerification(), Evidence{Baseline: base, Cross: crossRun, Candidate: []Run{candidate}, Changes: changes})
	if !d.Passed || d.Summary.FailToPass != 1 || d.Summary.CrossNoise != 0 {
		t.Fatal("modified test", d)
	}
	// Without the class the runner records, the test cannot be tied to the
	// changed file, so it no longer counts (the rule's yield cost).
	candidate.Classes = nil
	d = Decide(noiseVerification(), Evidence{Baseline: base, Cross: crossRun, Candidate: []Run{candidate}, Changes: changes})
	if d.Passed || d.Reason != "no-failing-test" || d.Summary.CrossNoise != 1 {
		t.Fatal("unmapped existing test counted", d)
	}
}

// Baseline noise that touches the delta (the candidate modified a test the
// base code already fails) is named explicitly instead of the repairable
// "no-failing-test".
func TestBaselineNoiseInAChangedTestFileIsBaselineFailing(t *testing.T) {
	changes := []Change{noiseChanges[0], {Path: heroTestRoot + "HeroResourceTests.java"}}
	base := noiseRun(t, 1, villainUnitTest, heroUnitTest, heroCreateTest+"!fail")
	crossRun := noiseRun(t, 1, villainUnitTest, heroUnitTest, heroCreateTest+"!fail")
	candidate := noiseRun(t, 0, villainUnitTest, heroUnitTest, heroCreateTest)
	d := Decide(noiseVerification(), Evidence{Baseline: base, Cross: crossRun, Candidate: []Run{candidate}, Changes: changes})
	if d.Passed || d.Reason != "baseline-failing" || d.Summary.BaselineNoise != 1 || d.Summary.FailToPass != 0 {
		t.Fatal("noise in the delta", d)
	}
	// Other evidence still passes it: the noise is only discarded.
	changes = append(changes, noiseChanges[1])
	crossRun = noiseRun(t, 1, villainUnitTest, heroUnitTest, heroCreateTest+"!fail", newHeroTest+"!fail")
	candidate = noiseRun(t, 0, villainUnitTest, heroUnitTest, heroCreateTest, newHeroTest)
	d = Decide(noiseVerification(), Evidence{Baseline: base, Cross: crossRun, Candidate: []Run{candidate}, Changes: changes})
	if !d.Passed || d.Summary.FailToPass != 1 || d.Summary.BaselineNoise != 1 {
		t.Fatal("real evidence next to noise in the delta", d)
	}
}

// Summaries without noise encode exactly as before decide/v10.
func TestSummariesWithoutNoiseOmitTheNoiseFields(t *testing.T) {
	d := Decide(verification(true, 1), Evidence{Baseline: baseline, Cross: cross, Candidate: runs(1, candidate), Changes: changes})
	encoded, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	raw := string(encoded)
	if !d.Passed || strings.Contains(raw, "baselineNoise") || strings.Contains(raw, "crossNoise") {
		t.Fatal(raw)
	}
}
