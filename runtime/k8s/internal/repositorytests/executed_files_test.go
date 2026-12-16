package repositorytests

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// Summary.ExecutedTestFiles (decide/v11, issue #1022) lists a changed test
// file only when the candidate report has a passing case whose class maps to
// it. A changed integration test the runner skipped (an *IT class outside
// Surefire), a disabled or skipped class, and a changed helper or fixture
// are not listed, although each matches the test globs.
func TestExecutedTestFilesComeFromPassingReportedCases(t *testing.T) {
	const skippedTest = "io.quarkus.sample.superheroes.hero.rest.HeroPictureSkippedTests#disabled"
	changes := append(append([]Change(nil), noiseChanges...),
		Change{Path: heroTestRoot + "HeroPictureValidationIT.java", Added: true},
		Change{Path: heroTestRoot + "HeroPictureSkippedTests.java", Added: true},
		Change{Path: heroTestRoot + "PictureFixtures.java", Added: true},
		Change{Path: "rest-heroes/src/test/resources/pictures.json", Added: true})
	base := noiseRun(t, 0, heroUnitTest)
	cross := noiseRun(t, 1, heroUnitTest, newHeroTest+"!fail")
	// The IT class never runs; the skipped class is reported, not passing.
	report := mergedReport(heroUnitTest, newHeroTest)
	report = strings.Replace(report, "</testsuite>", `<testcase classname="io.quarkus.sample.superheroes.hero.rest.HeroPictureSkippedTests" name="disabled"><skipped/></testcase></testsuite>`, 1)
	classes := map[string]string{}
	tests, err := parseJUnitClasses(strings.NewReader(report), nil, classes)
	if err != nil {
		t.Fatal(err)
	}
	if tests[skippedTest] == Pass {
		t.Fatal("fixture: the skipped case passes", tests)
	}
	candidate := Run{ExitCode: 0, Tests: tests, Classes: classes}
	d := Decide(noiseVerification(), Evidence{Baseline: base, Cross: cross, Candidate: []Run{candidate}, Changes: changes})
	if !d.Passed || len(d.Summary.ChangedTestFiles) != 5 {
		t.Fatal("decision", d)
	}
	if want := []string{heroTestRoot + "HeroPictureValidationTests.java"}; !reflect.DeepEqual(d.Summary.ExecutedTestFiles, want) {
		t.Fatalf("executed %q, want %q", d.Summary.ExecutedTestFiles, want)
	}
	// A run without classes confirms nothing, and the field is omitted.
	candidate.Classes = nil
	d = Decide(noiseVerification(), Evidence{Baseline: base, Cross: cross, Candidate: []Run{candidate}, Changes: changes})
	if d.Summary.ExecutedTestFiles != nil {
		t.Fatal("executed files without classes", d.Summary.ExecutedTestFiles)
	}
	raw, _ := json.Marshal(d.Summary)
	if strings.Contains(string(raw), "executedTestFiles") {
		t.Fatal("empty field serialized", string(raw))
	}
	if RulesVersion != "decide/v11" {
		t.Fatal("rules version", RulesVersion)
	}
}
