package reviewflow

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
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
	// A decision that confirms none of its changed test files ran says so,
	// and never falls back to the changed files.
	for name, edit := range map[string]func(*repositorytests.Decision){
		"no executed files":  func(d *repositorytests.Decision) { d.Summary.ExecutedTestFiles = nil },
		"weak":               func(d *repositorytests.Decision) { d.Summary.TestReport, d.Summary.Weak = false, true },
		"weak with report":   func(d *repositorytests.Decision) { d.Summary.Weak = true },
		"candidate failed":   func(d *repositorytests.Decision) { d.Summary.CandidateExitCode = 1 },
		"no candidate runs":  func(d *repositorytests.Decision) { d.Summary.CandidateRuns = 0 },
		"all files excluded": func(d *repositorytests.Decision) { d.Summary.ExecutedTestFiles = []string{villainTest} },
	} {
		excluded := []string(nil)
		if name == "all files excluded" {
			excluded = []string{villainTest}
		}
		note := executedTestsNote("body", executedProof(t, edit), excluded)
		if note != "\n\n"+UnconfirmedExecutionNote || strings.Contains(note, "src/test") {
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
