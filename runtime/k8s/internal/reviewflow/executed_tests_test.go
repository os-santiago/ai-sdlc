package reviewflow

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verificationflow"
)

func executedProof(t *testing.T, edit func(*repositorytests.Decision)) verificationflow.BehaviorProof {
	t.Helper()
	d := repositorytests.Decision{Passed: true, Summary: repositorytests.Summary{CandidateRuns: 2, TestReport: true, FailToPass: 1,
		ChangedTestFiles: []string{"rest-villains/src/test/java/VillainResourceIT.java", "rest-villains/src/test/java/VillainResourceTest.java", "rest-villains/src/test/java/VillainServiceTest.java"}}}
	if edit != nil {
		edit(&d)
	}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	return verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV2, Decision: raw}
}

// The review data lists the changed test files verification executed and
// passed, the only files the level substitution rule may count (issue
// #1022): a passed decision with a per-test report, minus the files the test
// selection excludes. Anything weaker lists nothing.
func TestExecutedTestsNoteListsOnlyExecutedPassingFiles(t *testing.T) {
	excluded := []string{"rest-villains/src/test/java/VillainResourceIT.java"}
	note := executedTestsNote("body", executedProof(t, nil), excluded)
	if !strings.Contains(note, `["rest-villains/src/test/java/VillainResourceTest.java","rest-villains/src/test/java/VillainServiceTest.java"]`) || strings.Contains(note, "VillainResourceIT") {
		t.Fatal(note)
	}
	if !strings.Contains(note, "Changed test files that verification executed and passed") {
		t.Fatal(note)
	}
	for name, edit := range map[string]func(*repositorytests.Decision){
		"refused":            func(d *repositorytests.Decision) { d.Passed = false },
		"weak":               func(d *repositorytests.Decision) { d.Summary.TestReport, d.Summary.Weak = false, true },
		"weak with report":   func(d *repositorytests.Decision) { d.Summary.Weak = true },
		"candidate failed":   func(d *repositorytests.Decision) { d.Summary.CandidateExitCode = 1 },
		"no candidate runs":  func(d *repositorytests.Decision) { d.Summary.CandidateRuns = 0 },
		"no changed tests":   func(d *repositorytests.Decision) { d.Summary.ChangedTestFiles = []string{} },
		"all tests excluded": func(d *repositorytests.Decision) { d.Summary.ChangedTestFiles = excluded },
	} {
		if note := executedTestsNote("body", executedProof(t, edit), excluded); note != "" {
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
