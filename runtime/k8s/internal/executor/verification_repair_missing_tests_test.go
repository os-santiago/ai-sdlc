package executor

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

func missingTestsRepairAssignment(reason string) *repair.Assignment {
	a := verificationRepairAssignment()
	a.VerificationFailure, a.Refusal = nil, reason
	return a
}

// A missing-tests verification repair carries only its reason, never a
// summary or review feedback, and its prompt holds exactly the fixed, trusted
// feedback that reason selects: no fence and nothing else.
func TestMissingTestsRepairGetsOnlyFixedFeedback(t *testing.T) {
	now := time.Now()
	for _, reason := range repair.MissingTestsRefusals {
		a := assignmentFixture(now)
		a.Attempt = 2
		a.Repair = missingTestsRepairAssignment(reason)
		a.TreeSHA256 = a.Repair.Reference.ParentTreeSHA256
		raw, _ := json.Marshal(a)
		parsed, err := ParseAssignment(raw, workspacebundle.Digest(raw), now)
		if err != nil || parsed.Repair.Refusal != reason {
			t.Fatal(reason, err)
		}
		prompt := BuildPrompt(parsed, "reviewed-policy")
		section, err := MissingTestsSection(reason)
		if err != nil || !strings.HasSuffix(prompt, section) || !strings.Contains(section, MissingTestsFeedback[reason]) {
			t.Fatal("fixed feedback", reason, prompt)
		}
		if strings.Contains(prompt, VerificationFailureTag) || strings.Contains(prompt, "untrusted-repair-feedback") ||
			strings.Contains(prompt, a.Repair.Reference.FailureSHA256) || strings.Contains(prompt, a.Repair.Reference.VerificationID) ||
			strings.Contains(prompt, VerificationAuthorityNote) {
			t.Fatal("missing-tests prompt carries more than its fixed feedback", reason)
		}
		for _, phrase := range []string{"keep the existing change", "without the change", "pass", "Never weaken, skip or delete an existing test", "This is the only repair"} {
			if !strings.Contains(strings.ReplaceAll(section, "\n", " "), strings.ReplaceAll(phrase, "\n", " ")) {
				t.Fatal("section lacks", reason, phrase)
			}
		}
		for name, mutate := range map[string]func(*repair.Assignment){
			"with a summary": func(r *repair.Assignment) {
				r.VerificationFailure = &failuresummary.Summary{FailingTests: []string{}, CompilerErrors: []failuresummary.Location{}}
			},
			"other reason":     func(r *repair.Assignment) { r.Refusal = "test-deleted" },
			"candidate-failed": func(r *repair.Assignment) { r.Refusal = "candidate-failed" },
			"review feedback":  func(r *repair.Assignment) { r.Feedback = "VERDICT: request_changes" },
		} {
			copy := a
			copy.Repair = missingTestsRepairAssignment(reason)
			mutate(copy.Repair)
			raw, _ = json.Marshal(copy)
			if _, err := ParseAssignment(raw, workspacebundle.Digest(raw), now); err == nil {
				t.Fatal("accepted", reason, name)
			}
		}
	}
	// The no-failing-test text claims only what Decide establishes: no test
	// was shown to fail on the base code (which also covers timeouts, skipped
	// tests and new tests missing from the cross report), never that every
	// test passed there.
	if text := strings.ReplaceAll(MissingTestsFeedback["no-failing-test"], "\n", " "); !strings.Contains(text, "none of its tests was shown to fail without the change") ||
		!strings.Contains(text, "fail on the base code and pass with the change") || strings.Contains(text, "passed on the base code") {
		t.Fatal("no-failing-test feedback", text)
	}
	// It names the cause of issue #1870: a test module that does not import
	// on the base code, and what of it counts; no-test-change does not.
	if text := strings.ReplaceAll(MissingTestsFeedback["no-failing-test"], "\n", " "); !strings.Contains(text, "When a test file cannot even be loaded on the base code") ||
		!strings.Contains(text, "For pytest, only module-level test functions count") || !strings.Contains(text, "importing the new name inside the test function") ||
		strings.Contains(MissingTestsFeedback["no-test-change"], "import") {
		t.Fatal("no-failing-test feedback does not name the import cause", text)
	}
	// A review repair never carries a refusal.
	r := repairAssignment()
	r.Refusal = "no-test-change"
	if r.Valid() {
		t.Fatal("review repair with a refusal")
	}
	if _, err := MissingTestsSection("candidate-failed"); err == nil {
		t.Fatal("fixed feedback for another reason")
	}
}

// The workload compiler and the launcher admit a missing-tests repair only
// with the verification repair opt-in, exactly as a candidate-failed one.
func TestRepairAllowedGuardsMissingTestsRepairs(t *testing.T) {
	p := profileFixture()
	p.MaxRepairs = 1
	a := Assignment{Attempt: 2, Repair: missingTestsRepairAssignment("no-test-change")}
	if RepairAllowed(a, p) {
		t.Fatal("allowed without the verification repair opt-in")
	}
	p.VerificationRepair = true
	if !RepairAllowed(a, p) || !RepairAllowed(Assignment{Attempt: 2, Repair: missingTestsRepairAssignment("no-failing-test")}, p) {
		t.Fatal("refused with the opt-in")
	}
	a.Repair.Refusal = "regression"
	if RepairAllowed(a, p) {
		t.Fatal("allowed another reason")
	}
	a.Repair = missingTestsRepairAssignment("no-test-change")
	a.Repair.VerificationFailure = &failuresummary.Summary{FailingTests: []string{}, CompilerErrors: []failuresummary.Location{}}
	if RepairAllowed(a, p) {
		t.Fatal("allowed with a summary")
	}
}
