package reviewflow

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verificationflow"
)

const (
	villainIT      = "rest-villains/src/test/java/VillainResourceIT.java"
	villainTest    = "rest-villains/src/test/java/VillainResourceTest.java"
	villainService = "rest-villains/src/test/java/VillainServiceTest.java"
)

func executedProof(t *testing.T, edit func(*repositorytests.Decision)) verificationflow.BehaviorProof {
	t.Helper()
	d := repositorytests.Decision{Passed: true, Summary: repositorytests.Summary{CandidateRuns: 2, TestReport: true, FailToPass: 1,
		ChangedTestFiles:  []string{villainIT, villainTest, villainService},
		ExecutedTestFiles: []string{villainTest, villainService}}}
	if edit != nil {
		edit(&d)
	}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	return verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV2, Decision: raw}
}

// The review data lists only the changed test files the decision shows ran
// and passed (Summary.ExecutedTestFiles, issue #1022), never the changed
// test files matching the globs: an IT class verification skipped is not
// listed even when the selection does not exclude it.
func TestExecutedTestsNoteListsOnlyReportedPassingFiles(t *testing.T) {
	note := executedTestsNote("body", executedProof(t, nil), nil)
	if !strings.Contains(note, `["`+villainTest+`","`+villainService+`"]`) || strings.Contains(note, "VillainResourceIT") {
		t.Fatal(note)
	}
	if note := executedTestsNote("body", executedProof(t, nil), []string{villainService}); !strings.Contains(note, `["`+villainTest+`"]`) {
		t.Fatal("an excluded file listed", note)
	}
	// A report whose classes map to no changed file gets the fixed note,
	// which never claims that no test passed and never falls back to the
	// changed files (review of 0541e62c, N1).
	unmatched := func(d *repositorytests.Decision) {
		d.Summary.ExecutedTestFiles, d.Summary.ExecutedTestFilesUnmatched = nil, true
	}
	if note := executedTestsNote("body", executedProof(t, unmatched), nil); note != "\n\n"+UnmatchedExecutionNote || strings.Contains(note, "src/test") {
		t.Fatal("unmatched", note)
	}
	if strings.Contains(UnmatchedExecutionNote, "no candidate report shows a passing test") || !strings.Contains(UnmatchedExecutionNote, "same-level coverage is judged as usual") {
		t.Fatal("unmatched note wording", UnmatchedExecutionNote)
	}
	// Without per-test classes, or without a confirmable run, there is no
	// note at all: nothing is claimed either way.
	for name, edit := range map[string]func(*repositorytests.Decision){
		"no classes":         func(d *repositorytests.Decision) { d.Summary.ExecutedTestFiles = nil },
		"weak":               func(d *repositorytests.Decision) { unmatched(d); d.Summary.TestReport, d.Summary.Weak = false, true },
		"weak with report":   func(d *repositorytests.Decision) { unmatched(d); d.Summary.Weak = true },
		"candidate failed":   func(d *repositorytests.Decision) { unmatched(d); d.Summary.CandidateExitCode = 1 },
		"no candidate runs":  func(d *repositorytests.Decision) { unmatched(d); d.Summary.CandidateRuns = 0 },
		"all files excluded": func(d *repositorytests.Decision) { d.Summary.ExecutedTestFiles = []string{villainTest} },
	} {
		excluded := []string(nil)
		if name == "all files excluded" {
			excluded = []string{villainTest}
		}
		if note := executedTestsNote("body", executedProof(t, edit), excluded); note != "" {
			t.Fatal(name, note)
		}
	}
	for name, edit := range map[string]func(*repositorytests.Decision){
		"refused": func(d *repositorytests.Decision) { d.Passed = false },
		"no changed tests": func(d *repositorytests.Decision) {
			d.Summary.ChangedTestFiles = []string{}
			d.Summary.ExecutedTestFiles = nil
		},
	} {
		if note := executedTestsNote("body", executedProof(t, edit), nil); note != "" {
			t.Fatal(name, note)
		}
	}
	if note := executedTestsNote("body", verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV1}, nil); note != "" {
		t.Fatal("a v1 proof lists executed tests", note)
	}
	if note := executedTestsNote("body", verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV2, Decision: []byte("{")}, nil); note != "" {
		t.Fatal("an undecodable decision lists executed tests", note)
	}
	if note := executedTestsNote(strings.Repeat("x", executor.MaxBodyBytes-20), executedProof(t, nil), nil); note != "" {
		t.Fatal("note beyond the body bound")
	}
}

// Regression (review of 0541e62c, N1): a Go repository adds a same-level
// test, verification passes, and gotestsum's classname (the package import
// path) maps to no file. The review data does not claim that no test passed,
// and the review prompt restricts only level substitution to listed files:
// same-level coverage is judged by the executed coverage rule, as on main.
func TestGoSameLevelCoverageWithAnUnmappedReport(t *testing.T) {
	const goTest = "pkg/parse/parse_test.go"
	v := project.Verification{Repeat: 1, TestGlobs: []string{"**/*_test.go"}, Result: project.Result{ExitCode: true, JUnitPath: "junit.xml"}}
	report := func(failing bool) repositorytests.Run {
		failure := ""
		if failing {
			failure = `<failure message="parse"/>`
		}
		xml := `<testsuites><testsuite name="example.com/app/pkg/parse"><testcase classname="example.com/app/pkg/parse" name="TestParse">` + failure + `</testcase></testsuite></testsuites>`
		tests, err := repositorytests.ParseJUnit(strings.NewReader(xml))
		if err != nil {
			t.Fatal(err)
		}
		run := repositorytests.Run{Tests: tests, Classes: map[string]string{}}
		for id := range tests {
			run.Classes[id] = repositorytests.ClassKey("example.com/app/pkg/parse")
		}
		if failing {
			run.ExitCode = 1
		}
		return run
	}
	base := repositorytests.Run{ExitCode: 0, Tests: map[string]string{}}
	d := repositorytests.Decide(v, repositorytests.Evidence{Baseline: base, Cross: report(true), Candidate: []repositorytests.Run{report(false)},
		Changes: []repositorytests.Change{{Path: "pkg/parse/parse.go"}, {Path: goTest, Added: true}}})
	if !d.Passed || d.Summary.ExecutedTestFiles != nil || !d.Summary.ExecutedTestFilesUnmatched {
		t.Fatal("decision", d)
	}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	note := executedTestsNote("Add parsing.\n\n- unit test: parse rejects an empty input", verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV2, Decision: raw}, nil)
	if note != "\n\n"+UnmatchedExecutionNote {
		t.Fatal("note", note)
	}
	prompt := executor.BuildReviewPrompt(executor.Assignment{Repository: "example/app", IssueNumbers: []int{1}, Title: "Parse", Body: "Add parsing." + note,
		AcceptanceCriteria: []string{"unit test: parse rejects an empty input"}}, "reviewed-policy", 8)
	flat := strings.Join(strings.Fields(prompt), " ")
	for _, banned := range []string{"A test counts as executed only if", "no candidate report shows a passing test"} {
		if strings.Contains(flat, banned) {
			t.Fatalf("review prompt restricts same-level coverage: %q", banned)
		}
	}
	for _, want := range []string{
		"A test at the level the criterion names is judged as any other coverage, by the rule above on executed coverage; this rule does not change that.",
		"A test at a stronger level stands in for the named level only if the task data lists its file",
		strings.Join(strings.Fields(executor.ReviewExecutedCoverageRule), " "),
	} {
		if !strings.Contains(flat, want) {
			t.Fatalf("review prompt lacks %q", want)
		}
	}
}
