package repositorytests

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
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
	if d.Summary.ExecutedTestFiles != nil || d.Summary.ExecutedTestFilesUnmatched {
		t.Fatal("executed files without classes", d.Summary.ExecutedTestFiles, d.Summary.ExecutedTestFilesUnmatched)
	}
	raw, _ := json.Marshal(d.Summary)
	if strings.Contains(string(raw), "executedTestFiles") {
		t.Fatal("empty field serialized", string(raw))
	}
	if RulesVersion != "decide/v11" {
		t.Fatal("rules version", RulesVersion)
	}
}

// Report shapes whose classname does not map to the test file's path (review
// of 0541e62c, N1): a Go package import path (gotestsum), Jest describe
// text, a pytest class, a JUnit 5 display name, and a Kotlin class named
// unlike its file. The decision lists no executed file and says only that
// the mapping matched nothing (ExecutedTestFilesUnmatched), so the review
// keeps main's same-level coverage and substitutes no level. The class-
// mapped shape (a pytest module function) is listed.
func TestExecutedTestFilesUnmatchedReportShapes(t *testing.T) {
	for name, shape := range map[string]struct {
		file, class string
		listed      bool
	}{
		"go import path":      {"pkg/parse/parse_test.go", "example.com/app/pkg/parse", false},
		"jest describe":       {"src/parse.test.ts", "Parser parses a picture", false},
		"pytest class":        {"tests/test_parse.py", "tests.test_parse.TestParse", false},
		"junit5 display name": {"src/test/java/a/ParseTest.java", "Parsing a picture", false},
		"kotlin other class":  {"src/test/kotlin/a/ParseSpec.kt", "a.ParseTests", false},
		"pytest function":     {"tests/test_parse.py", "tests.test_parse", true},
	} {
		v := project.Verification{Repeat: 1, TestGlobs: []string{"pkg/**/*_test.go", "src/**/*.test.ts", "tests/**", "src/test/**"},
			Result: project.Result{ExitCode: true, JUnitPath: "ai-sdlc-junit.xml"}}
		changes := []Change{{Path: "internal/app/main.code"}, {Path: shape.file, Added: true}}
		newCase := shape.class + "#parses"
		base := noiseRun(t, 0, "example.com/app/pkg/other#ok")
		cross := noiseRun(t, 1, "example.com/app/pkg/other#ok", newCase+"!fail")
		candidate := noiseRun(t, 0, "example.com/app/pkg/other#ok", newCase)
		d := Decide(v, Evidence{Baseline: base, Cross: cross, Candidate: []Run{candidate}, Changes: changes})
		if !d.Passed {
			t.Fatal(name, "decision", d)
		}
		if shape.listed {
			if want := []string{shape.file}; !reflect.DeepEqual(d.Summary.ExecutedTestFiles, want) || d.Summary.ExecutedTestFilesUnmatched {
				t.Fatal(name, d.Summary.ExecutedTestFiles, d.Summary.ExecutedTestFilesUnmatched)
			}
			continue
		}
		if d.Summary.ExecutedTestFiles != nil || !d.Summary.ExecutedTestFilesUnmatched {
			t.Fatal(name, d.Summary.ExecutedTestFiles, d.Summary.ExecutedTestFilesUnmatched)
		}
	}
}
