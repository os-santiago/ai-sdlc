package execution_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repairflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
)

// analysisRefusalSummary is the summary the verifier builds for issue
// #1872's fixture: ruff check reports F401 in a file the candidate changed,
// and a forged location in a file it did not change is dropped.
func analysisRefusalSummary(t *testing.T) failuresummary.Summary {
	t.Helper()
	v := project.Verification{Analysis: &project.Analysis{Commands: [][]string{{"ruff", "check", "--no-cache", "."}, {"ruff", "format", "--check", "--no-cache", "."}}, TimeoutSeconds: 60}}
	line := repositorytests.Run{ExitCode: 0, Analysis: []int{1, 0}, AnalysisFindings: &repositorytests.AnalysisFindings{Commands: []failuresummary.AnalysisFailure{
		{Command: 0, ExitCode: 1, Findings: []failuresummary.AnalysisFinding{{Path: "src/words.py", Line: 1, Column: 8, Code: "F401"}, {Path: "etc/forged.py", Line: 1, Column: 1, Code: "E999"}}}}}}.Encode()
	candidate, err := repositorytests.ParseRun(line)
	if err != nil {
		t.Fatal(err)
	}
	s, ok := repositorytests.AnalysisSummary(v, repositorytests.Run{Analysis: []int{0, 0}}, candidate, []repositorytests.Change{{Path: "src/words.py"}, {Path: "tests/test_words.py", Added: true}}, nil)
	if !ok || len(s.AnalysisFailures) != 1 || len(s.AnalysisFailures[0].Findings) != 1 || !s.Truncated {
		t.Fatalf("analysis summary %+v", s)
	}
	return s
}

// Issue #1872: a candidate-analysis refusal derives exactly one child
// through the same ledger as candidate-failed. The child's feedback row
// holds the analysis summary under its reason, and its prompt names the
// failed command (from the bound manifest), its exit code and the F401
// location in the changed file, fenced; the forged location never reaches
// it. The generation prompt of the child lists the analysis commands too. A
// refusal of the repaired candidate is terminal, also when it is a second
// candidate-analysis refusal (repair once).
func TestConnectedVerificationRepairCandidateAnalysisDerivesOneChildWithAnalysisFeedback(t *testing.T) {
	for name, secondAnalysis := range map[string]bool{"second no-test-change": false, "second candidate-analysis": true} {
		t.Run(name, func(t *testing.T) { connectedAnalysisRepair(t, secondAnalysis) })
	}
}

func connectedAnalysisRepair(t *testing.T, secondAnalysis bool) {
	summary := analysisRefusalSummary(t)
	f, refused := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{Reason: repair.AnalysisRefusal, Summary: &summary, Analysis: true})
	ctx := context.Background()
	var recorded string
	if e := f.Admin.Pool.QueryRow(`SELECT reason FROM verification_failures WHERE verification_id=$1`, refused).Scan(&recorded); e != nil || recorded != repair.AnalysisRefusal {
		t.Fatal("refusal record", recorded, e)
	}
	if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("handoff", sent, e)
	}
	if verificationOutcome(t, f, refused) != "forwarded" {
		t.Fatal("not forwarded")
	}
	if duplicate, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil || duplicate {
		t.Fatal("derive", duplicate, e)
	}
	if duplicate, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil || !duplicate {
		t.Fatal("duplicate derive", duplicate, e)
	}
	var child, stored string
	var storedSummary []byte
	if e := f.Admin.Pool.QueryRow(`SELECT r.child_request_id,f.reason,f.summary FROM execution_repairs r JOIN verification_repair_feedback f USING(child_request_id) WHERE r.parent_review_id IS NULL`).Scan(&child, &stored, &storedSummary); e != nil {
		t.Fatal("lineage", e)
	}
	want, _ := json.Marshal(summary)
	if stored != repair.AnalysisRefusal || string(storedSummary) != string(want) {
		t.Fatal("feedback", stored, string(storedSummary))
	}
	if _, e := relayRepair(t, f, "execute-work", nil); e != nil {
		t.Fatal("child inbox", e)
	}
	p, l := f.Prepare(t, child)
	a, e := executor.ParseAssignment(p.Assignment(), authority.Digest(p.Assignment()), time.Now())
	if e != nil || a.Repair == nil || a.Repair.Refusal != "" || a.Repair.VerificationFailure == nil || !failuresummary.HasAnalysis(*a.Repair.VerificationFailure) || a.Analysis == nil {
		t.Fatal("repair assignment", e)
	}
	prompt := executor.BuildPrompt(a, "reviewed-policy")
	section, e := executor.AnalysisFailureSection(summary, a.Analysis)
	if e != nil || !strings.HasSuffix(prompt, section) {
		t.Fatal("prompt", prompt)
	}
	for _, text := range []string{
		`verification.analysis.commands[0] (ruff check --no-cache ., run from the repository root) exited with code 1`,
		`analysis-command 0 exit-code 1`,
		`analysis-finding 0 "src/words.py:1:8" "F401"`,
		`truncated true`,
		"Verification also runs the repository's static analysis on the candidate",
		"ruff format --check --no-cache .",
		`("candidate-analysis")`,
	} {
		if !strings.Contains(prompt, text) {
			t.Fatal("prompt lacks", text)
		}
	}
	if strings.Contains(prompt, "forged") || strings.Contains(prompt, "E999") || strings.Contains(prompt, "failing-test") || strings.Contains(prompt, "untrusted-repair-feedback") {
		t.Fatal("prompt carries more than the analysis summary")
	}
	captureRepairChild(t, f, child, p, l)
	var second string
	if e = f.Admin.Pool.QueryRow(`SELECT id FROM verification_requests WHERE candidate_id=$1`, child).Scan(&second); e != nil {
		t.Fatal(e)
	}
	if secondAnalysis {
		execution.RefuseAnalysisForTest(t, f, second, summary)
	} else {
		execution.RefuseMissingTestsForTest(t, f, second, "no-test-change")
	}
	if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || sent {
		t.Fatal("second handoff", sent, e)
	}
	if verificationOutcome(t, f, second) != "terminal-rejection" {
		t.Fatal("second refusal not terminal")
	}
	if _, e = relayRepair(t, f, "stop-rejected-work", nil); e != nil {
		t.Fatal("closure", e)
	}
	if status, children := workStatus(t, f); status != "failed" || children != 1 {
		t.Fatal("second refusal retried", status, children)
	}
}

// The analysis commands never get a repair refused that fits without them
// (issue #1872 audit P2): an issue whose body and acceptance criteria take
// most of MaxAssignmentBytes, with analysis commands that alone would push
// the assignment over it, prepares through the full path (the early shape
// check included) without them, and the repair names the failed command by
// its index alone.
func TestConnectedCandidateAnalysisRepairDropsAnalysisThatWouldOverflowTheAssignment(t *testing.T) {
	var prefix strings.Builder
	prefix.WriteString("## Acceptance criteria\n")
	for i := 0; i < 8; i++ {
		fmt.Fprintf(&prefix, "- Criterion %d: %s\n", i, strings.Repeat("c", 3500))
	}
	prefix.WriteString("\n")
	var commands [][]string
	for i := 0; i < 4; i++ {
		command := []string{"go", "vet"}
		for j := 0; j < 30; j++ {
			command = append(command, fmt.Sprintf("./%02d/%s", j, strings.Repeat("p", 96)))
		}
		commands = append(commands, command)
	}
	summary := analysisRefusalSummary(t)
	f, refused := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{Reason: repair.AnalysisRefusal, Summary: &summary,
		Analysis: true, AnalysisCommands: commands, IssueBodyPrefix: prefix.String()})
	ctx := context.Background()
	if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent || verificationOutcome(t, f, refused) != "forwarded" {
		t.Fatal("handoff", sent, e)
	}
	if duplicate, e := relayRepair(t, f, "repair-candidate", repairLoad(f, "orchestrator")); e != nil || duplicate {
		t.Fatal("derive", duplicate, e)
	}
	var child string
	if e := f.Admin.Pool.QueryRow(`SELECT child_request_id FROM execution_repairs WHERE parent_review_id IS NULL`).Scan(&child); e != nil {
		t.Fatal("lineage", e)
	}
	if _, e := relayRepair(t, f, "execute-work", nil); e != nil {
		t.Fatal("child inbox", e)
	}
	p := f.PrepareOnly(t, child)
	a, e := executor.ParseAssignment(p.Assignment(), authority.Digest(p.Assignment()), time.Now())
	if e != nil || a.Repair == nil || a.Repair.VerificationFailure == nil || a.Analysis != nil || len(a.AcceptanceCriteria) != 8 || !strings.HasPrefix(a.Body, prefix.String()) {
		t.Fatal("repair assignment", e, a.Analysis != nil, len(a.AcceptanceCriteria))
	}
	// The fallback was needed: the same assignment with the commands is
	// refused.
	a.Analysis = &executor.Analysis{Commands: commands}
	with, _ := json.Marshal(a)
	if _, e = executor.ParseAssignment(with, authority.Digest(with), time.Now()); e == nil {
		t.Fatalf("fixture does not overflow: %d bytes with the commands", len(with))
	}
	a.Analysis = nil
	prompt := executor.BuildPrompt(a, "reviewed-policy")
	if !strings.Contains(prompt, "- verification.analysis.commands[0] exited with code 1; it reported the locations below.") || strings.Contains(prompt, "go vet ./00/") {
		t.Fatal("prompt", prompt)
	}
}

// Migration 0111 admits candidate-analysis in the failure record's and the
// feedback row's reason checks, and lets that reason's feedback row carry a
// summary; every other fixed-feedback reason still carries only the empty one.
func TestConnectedCandidateAnalysisConstraints(t *testing.T) {
	summary := analysisRefusalSummary(t)
	f, _ := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{Reason: repair.AnalysisRefusal, Summary: &summary, Analysis: true})
	for constraint, want := range map[string][]string{
		"verification_failures_reason_check":               {"candidate-analysis", "module-mismatch", "candidate-failed"},
		"verification_repair_feedback_reason_check":        {"candidate-analysis", "module-mismatch", "candidate-failed"},
		"verification_repair_feedback_missing_tests_empty": {"candidate-analysis", "candidate-failed", `"failingTests":[]`},
	} {
		var definition string
		if e := f.Admin.Pool.QueryRow(`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname=$1`, constraint).Scan(&definition); e != nil {
			t.Fatal(constraint, e)
		}
		for _, value := range want {
			if !strings.Contains(definition, value) {
				t.Error(constraint, "lacks", value, definition)
			}
		}
		if strings.Contains(definition, "regression") {
			t.Error(constraint, "admits regression")
		}
	}
}
