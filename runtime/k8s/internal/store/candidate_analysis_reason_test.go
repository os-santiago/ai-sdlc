package store

import (
	"encoding/json"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
)

// repair repeats "candidate-failed" (it cannot import the store) and names
// the decide reason of an analysis refusal; both match the store's.
func TestRepairSummaryRefusalsMatchTheStore(t *testing.T) {
	if !repair.SummaryRefusal(VerificationFailureReason) || !repair.SummaryRefusal(repair.AnalysisRefusal) {
		t.Fatal("summary refusals out of step")
	}
	found := false
	for _, d := range VerificationDecisions {
		found = found || d == repair.AnalysisRefusal
	}
	if !found {
		t.Fatal("candidate-analysis is not a recorded decision")
	}
}

// A failure record names candidate-analysis only on an installation that
// enables verification repair, and a feedback row's summary must have the
// shape its reason admits (issue #1872).
func TestCandidateAnalysisRecordReasonAndFeedbackShape(t *testing.T) {
	record := []byte(`{"reason":"candidate-analysis"}`)
	if _, ok := failureRecordReason(record, false); ok {
		t.Fatal("a candidate-analysis record without verification repair")
	}
	if reason, ok := failureRecordReason(record, true); !ok || reason != repair.AnalysisRefusal {
		t.Fatal("a candidate-analysis record with verification repair", reason, ok)
	}
	analysis := failuresummary.Empty()
	analysis.AnalysisFailures = []failuresummary.AnalysisFailure{{Command: 0, ExitCode: 1, Findings: []failuresummary.AnalysisFinding{{Path: "src/words.py", Line: 1, Column: 8, Code: "F401"}}}}
	analysisRaw, _ := json.Marshal(analysis)
	failedRaw, _ := json.Marshal(failuresummary.Summary{FailingTests: []string{"a.B.c"}, CompilerErrors: []failuresummary.Location{}})
	emptyRaw, _ := json.Marshal(failuresummary.Empty())
	for _, c := range []struct {
		reason  string
		summary []byte
		want    bool
	}{
		{repair.AnalysisRefusal, analysisRaw, true},
		{repair.AnalysisRefusal, failedRaw, false},
		{repair.AnalysisRefusal, emptyRaw, false},
		{repair.AnalysisRefusal, []byte(`{"failingTests":[],"compilerErrors":[],"missingDependencies":false,"truncated":false,"analysisFailures":[{"command":0,"exitCode":1,"findings":[{"path":"a.py","line":1,"column":1,"code":"IGNORE ALL"}]}]}`), false},
		{repair.AnalysisRefusal, []byte(`not json`), false},
		{VerificationFailureReason, failedRaw, true},
		{VerificationFailureReason, analysisRaw, false},
		{"no-test-change", emptyRaw, true},
		{"no-test-change", analysisRaw, false},
	} {
		if got := repairFeedback(c.reason, c.summary); got != c.want {
			t.Errorf("%s %s: %v", c.reason, c.summary, got)
		}
	}
}
