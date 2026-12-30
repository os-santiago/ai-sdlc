package verificationflow

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
)

// Issue #1872: a candidate-analysis refusal carries the analysis summary
// (the new failure's command index and exit code, and the known tool's
// locations in files the candidate changed) and names the command index and
// exit code in the stop line. The locations never reach a log surface.
func TestCandidateAnalysisRefusalCarriesTheAnalysisSummaryAndTheOperatorDetail(t *testing.T) {
	v := project.Verification{Repeat: 1, TestGlobs: []string{"tests/**"},
		Analysis: &project.Analysis{Commands: [][]string{{"ruff", "check", "--no-cache", "."}, {"ruff", "format", "--check", "--no-cache", "."}}, TimeoutSeconds: 60}}
	changes := []repositorytests.Change{{Path: "src/words.py"}, {Path: "tests/test_words.py", Added: true}}
	refusal := func(lines map[string]repositorytests.Run) DecisionError {
		t.Helper()
		collect := func(run string) ([]repositorytests.Run, []byte, error) {
			parsed, err := repositorytests.ParseRun(lines[run].Encode())
			if err != nil {
				t.Fatal(err)
			}
			return []repositorytests.Run{parsed}, lines[run].Encode(), nil
		}
		_, _, err := compareRuns(v, changes, collect, func() error { return nil }, func(string) {})
		var refused DecisionError
		if !errors.As(err, &refused) {
			t.Fatal("not refused", err)
		}
		return refused
	}
	candidate := repositorytests.Run{ExitCode: 0, Analysis: []int{1, 0}, AnalysisFindings: &repositorytests.AnalysisFindings{Commands: []failuresummary.AnalysisFailure{
		{Command: 0, ExitCode: 1, Findings: []failuresummary.AnalysisFinding{
			{Path: "src/words.py", Line: 1, Column: 8, Code: "F401"},
			{Path: "src/forged_elsewhere.py", Line: 1, Column: 1, Code: "E999"},
		}}}}}
	lines := map[string]repositorytests.Run{repositorytests.RunBaseline: {ExitCode: 0, Analysis: []int{0, 0}}, repositorytests.RunCross: {ExitCode: 1}, repositorytests.RunCandidate: candidate}
	refused := refusal(lines)
	want := failuresummary.Empty()
	want.Truncated = true
	want.AnalysisFailures = []failuresummary.AnalysisFailure{{Command: 0, ExitCode: 1, Findings: []failuresummary.AnalysisFinding{{Path: "src/words.py", Line: 1, Column: 8, Code: "F401"}}}}
	if refused.Reason != repositorytests.CandidateAnalysis || refused.Failure == nil || !reflect.DeepEqual(*refused.Failure, want) ||
		refused.CandidateResultSHA256 != authority.Digest(candidate.Encode()) {
		t.Fatalf("analysis refusal: %+v", refused)
	}
	if detail := StopDetail(refused); detail != "analysis=commands[0]:exit=1" {
		t.Fatalf("stop detail %q", detail)
	}
	for _, surface := range []string{refused.Error(), strings.Join(OperatorDiagnostics(refused), " "), DiagnosticStage(refused), StopDetail(refused)} {
		if strings.Contains(surface, "words") || strings.Contains(surface, "F401") || strings.Contains(surface, "forged") {
			t.Fatal("the analysis summary reached a log surface", surface)
		}
	}
	// An old runner (no findings): the summary names the command alone, and
	// the operator detail is the same.
	lines[repositorytests.RunCandidate] = repositorytests.Run{ExitCode: 0, Analysis: []int{1, 2}}
	refused = refusal(lines)
	if refused.Failure == nil || len(refused.Failure.AnalysisFailures) != 2 || len(refused.Failure.AnalysisFailures[0].Findings) != 0 || refused.Failure.Truncated ||
		StopDetail(refused) != "analysis=commands[0]:exit=1,commands[1]:exit=2" {
		t.Fatalf("without findings: %+v %q", refused.Failure, StopDetail(refused))
	}
	// A command that also fails on the baseline is no new failure: neither
	// the summary nor the detail names it.
	lines[repositorytests.RunBaseline] = repositorytests.Run{ExitCode: 0, Analysis: []int{0, 3}}
	refused = refusal(lines)
	if len(refused.Failure.AnalysisFailures) != 1 || refused.Failure.AnalysisFailures[0].Command != 0 || StopDetail(refused) != "analysis=commands[0]:exit=1" {
		t.Fatalf("baseline failure counted: %+v %q", refused.Failure, StopDetail(refused))
	}
	// Positive twin: the analysis passes, so the candidate passes.
	lines[repositorytests.RunCandidate] = repositorytests.Run{ExitCode: 0, Analysis: []int{0, 3}}
	collect := func(run string) ([]repositorytests.Run, []byte, error) {
		return []repositorytests.Run{lines[run]}, lines[run].Encode(), nil
	}
	if _, _, err := compareRuns(v, changes, collect, func() error { return nil }, func(string) {}); err != nil {
		t.Fatal("a clean analysis was refused", err)
	}
}

// Any other refusal has no analysis detail, and the detail admits only
// bounded integers.
func TestAnalysisDetailOnlyForACandidateAnalysisRefusal(t *testing.T) {
	exits := []repositorytests.AnalysisExit{{Command: 1, ExitCode: 124}}
	if got := analysisDetail(DecisionError{Reason: "candidate-analysis", Analysis: exits}); got != "analysis=commands[1]:exit=124" {
		t.Fatal(got)
	}
	for name, err := range map[string]error{
		"other reason":    DecisionError{Reason: "regression", Analysis: exits},
		"no exits":        DecisionError{Reason: "candidate-analysis"},
		"index too large": DecisionError{Reason: "candidate-analysis", Analysis: []repositorytests.AnalysisExit{{Command: 4, ExitCode: 1}}},
		"exit zero":       DecisionError{Reason: "candidate-analysis", Analysis: []repositorytests.AnalysisExit{{Command: 0, ExitCode: 0}}},
		"exit over 255":   DecisionError{Reason: "candidate-analysis", Analysis: []repositorytests.AnalysisExit{{Command: 0, ExitCode: 256}}},
		"too many":        DecisionError{Reason: "candidate-analysis", Analysis: make([]repositorytests.AnalysisExit, 5)},
		"not a decision":  errors.New("candidate-analysis"),
	} {
		if got := analysisDetail(err); got != "" {
			t.Error(name, got)
		}
	}
}

// A candidate-analysis record is written only with verification repair
// enabled, as v4; its summary holds analysis failures only, and no other
// reason's record may carry them.
func TestCandidateAnalysisRecordNeedsRepairAndItsOwnShape(t *testing.T) {
	r := failureRecordFixture()
	s := failuresummary.Empty()
	s.AnalysisFailures = []failuresummary.AnalysisFailure{{Command: 0, ExitCode: 1, Findings: []failuresummary.AnalysisFinding{{Path: "src/words.py", Line: 1, Column: 8, Code: "F401"}}}}
	refused := DecisionError{Reason: repositorytests.CandidateAnalysis, Failure: &s, CandidateResultSHA256: r.CandidateResultSHA256}
	if _, ok := failureToRecord(true, false, "comparison-failed", refused, r.VerificationID, r.PayloadDigest, r.CandidateTreeSHA256); ok {
		t.Fatal("recorded without verification repair")
	}
	if _, ok := failureToRecord(false, true, "comparison-failed", refused, r.VerificationID, r.PayloadDigest, r.CandidateTreeSHA256); ok {
		t.Fatal("recorded without failure summaries")
	}
	raw, ok := failureToRecord(true, true, "comparison-failed", refused, r.VerificationID, r.PayloadDigest, r.CandidateTreeSHA256)
	if !ok || !strings.Contains(string(raw), `"version":"`+FailureRecordAnalysisVersion+`"`) || !strings.Contains(string(raw), `"reason":"candidate-analysis"`) {
		t.Fatalf("record %s", raw)
	}
	got, err := ParseFailureRecord(raw, r.VerificationID, r.PayloadDigest)
	if err != nil || !reflect.DeepEqual(got.Summary, s) {
		t.Fatal("v4 record refused", err)
	}
	for _, older := range []string{FailureRecordVersion, FailureRecordMessagesVersion, FailureRecordTestMessagesVersion} {
		if _, err := ParseFailureRecord([]byte(strings.Replace(string(raw), FailureRecordAnalysisVersion, older, 1)), r.VerificationID, r.PayloadDigest); err == nil {
			t.Fatal("an analysis summary under", older)
		}
	}
	for name, bad := range map[string]FailureRecord{
		"candidate-failed with analysis":   {Reason: "candidate-failed", Summary: s},
		"analysis without analysis":        {Reason: repositorytests.CandidateAnalysis, Summary: r.Summary},
		"analysis with the empty summary":  {Reason: repositorytests.CandidateAnalysis, Summary: failuresummary.Empty()},
		"missing tests with analysis":      {Reason: "no-test-change", Summary: s},
		"another reason with analysis":     {Reason: "regression", Summary: s},
		"module mismatch with analysis":    {Reason: project.ModuleMismatch, Summary: s},
		"publication scope with analysis":  {Reason: project.OutOfPublicationScope, Summary: s},
		"already satisfied with analysis":  {Reason: project.AlreadySatisfied, Summary: s},
		"candidate-analysis, test entries": {Reason: repositorytests.CandidateAnalysis, Summary: withTests(s)},
	} {
		record := r
		record.Reason, record.Summary = bad.Reason, bad.Summary
		record.Version = failureRecordVersion(bad.Summary)
		if _, err := encodeFailureRecord(record); err == nil {
			t.Error("encoded", name)
		}
	}
	// A candidate-failed record keeps its bytes and versions.
	if raw, err := encodeFailureRecord(r); err != nil || strings.Contains(string(raw), "analysis") || !strings.Contains(string(raw), FailureRecordVersion) {
		t.Fatal("candidate-failed record changed", string(raw), err)
	}
}

func withTests(s failuresummary.Summary) failuresummary.Summary {
	s.FailingTests = []string{"a.B.c"}
	return s
}
