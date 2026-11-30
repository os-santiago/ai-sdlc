package verificationflow

import (
	"errors"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
)

// Only a "candidate-failed" refusal whose candidate run carries a valid
// summary keeps it, with the digest of the candidate result lines; the
// summary never reaches the operator log lines or the error text.
func TestCompareRunsAttachesTheFailureSummaryOnlyToACandidateFailure(t *testing.T) {
	summary := &repositorytests.FailureSummary{FailingTests: []string{"io.V.VillainTest.testHello"}, CompilerErrors: []repositorytests.SourceLocation{{Path: "src/V.java", Line: 12, Column: 5}}}
	v := project.Verification{Repeat: 1, TestGlobs: []string{"src/test/**"}}
	changes := []repositorytests.Change{{Path: "src/test/A.java"}}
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
	candidate := repositorytests.Run{ExitCode: 1, Failure: summary}
	lines := map[string]repositorytests.Run{repositorytests.RunBaseline: {ExitCode: 0}, repositorytests.RunCross: {ExitCode: 1}, repositorytests.RunCandidate: candidate}
	refused := refusal(lines)
	if refused.Reason != "candidate-failed" || refused.Failure == nil || refused.Failure.FailingTests[0] != summary.FailingTests[0] || refused.CandidateResultSHA256 != authority.Digest(candidate.Encode()) {
		t.Fatalf("candidate failure: %+v", refused)
	}
	if strings.Contains(refused.Error(), "VillainTest") || strings.Contains(strings.Join(OperatorDiagnostics(refused), " "), "VillainTest") || strings.Contains(DiagnosticStage(refused), "Villain") {
		t.Fatal("the summary reached a log surface")
	}
	// Another refusal reason keeps no summary, even with one in the line.
	changes = []repositorytests.Change{{Path: "src/main/A.java"}}
	if refused = refusal(lines); refused.Reason != "no-test-change" || refused.Failure != nil {
		t.Fatalf("other refusal: %+v", refused)
	}
	changes = []repositorytests.Change{{Path: "src/test/A.java"}}
	lines[repositorytests.RunCandidate] = repositorytests.Run{ExitCode: 1}
	if refused = refusal(lines); refused.Reason != "candidate-failed" || refused.Failure != nil {
		t.Fatalf("no summary asked for: %+v", refused)
	}
}

func failureRecordFixture() FailureRecord {
	return FailureRecord{Version: FailureRecordVersion, VerificationID: "verification-" + strings.Repeat("1", 64), PayloadDigest: strings.Repeat("2", 64), Reason: "candidate-failed",
		CandidateTreeSHA256: strings.Repeat("3", 64), CandidateResultSHA256: strings.Repeat("4", 64),
		Summary: repositorytests.FailureSummary{FailingTests: []string{"a.B.c"}, CompilerErrors: []repositorytests.SourceLocation{}}}
}

// The record is bound to the verification it describes: a consumer that
// authenticated another verification or payload gets nothing.
func TestFailureRecordIsBoundAndBounded(t *testing.T) {
	r := failureRecordFixture()
	raw, err := encodeFailureRecord(r)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ParseFailureRecord(raw, r.VerificationID, r.PayloadDigest); err != nil || got.Summary.FailingTests[0] != "a.B.c" {
		t.Fatal(got, err)
	}
	if _, err := ParseFailureRecord(raw, "verification-"+strings.Repeat("9", 64), r.PayloadDigest); err == nil {
		t.Fatal("another verification accepted the record")
	}
	if _, err := ParseFailureRecord(raw, r.VerificationID, strings.Repeat("9", 64)); err == nil {
		t.Fatal("another payload accepted the record")
	}
	if _, err := ParseFailureRecord([]byte(strings.Replace(string(raw), `"truncated":false`, `"truncated":false,"message":"x"`, 1)), r.VerificationID, r.PayloadDigest); err == nil {
		t.Fatal("an unknown field was accepted")
	}
	for name, mutate := range map[string]func(*FailureRecord){
		"version":  func(r *FailureRecord) { r.Version = "v0" },
		"reason":   func(r *FailureRecord) { r.Reason = "regression" },
		"id":       func(r *FailureRecord) { r.VerificationID = "verification-x" },
		"tree":     func(r *FailureRecord) { r.CandidateTreeSHA256 = "" },
		"result":   func(r *FailureRecord) { r.CandidateResultSHA256 = "" },
		"payload":  func(r *FailureRecord) { r.PayloadDigest = "X" },
		"summary":  func(r *FailureRecord) { r.Summary.FailingTests = []string{"a b"} },
		"nil list": func(r *FailureRecord) { r.Summary.CompilerErrors = nil },
	} {
		bad := failureRecordFixture()
		mutate(&bad)
		if _, err := encodeFailureRecord(bad); err == nil {
			t.Fatal("encoded", name)
		}
	}
	// The largest summary still fits the stored bound.
	r.Summary.Truncated, r.Summary.MissingDependencies = true, true
	r.Summary.FailingTests = nil
	for i := 0; i < repositorytests.MaxFailingTests; i++ {
		r.Summary.FailingTests = append(r.Summary.FailingTests, string(rune('a'+i))+strings.Repeat("$", repositorytests.MaxFailureName-1))
	}
	for i := 0; i < repositorytests.MaxCompilerErrors; i++ {
		r.Summary.CompilerErrors = append(r.Summary.CompilerErrors, repositorytests.SourceLocation{Path: string(rune('a'+i)) + strings.Repeat("b", repositorytests.MaxFailureName-1), Line: 10_000_000, Column: 100_000})
	}
	if _, err := encodeFailureRecord(r); err != nil {
		t.Fatal("the largest record does not fit", err)
	}
}
