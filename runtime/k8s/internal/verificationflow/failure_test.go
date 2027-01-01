package verificationflow

import (
	"errors"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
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
	// A missing-tests refusal keeps only the empty summary, even with one
	// in the line: nothing read from the runs.
	changes = []repositorytests.Change{{Path: "src/main/A.java"}}
	if refused = refusal(lines); refused.Reason != "no-test-change" || refused.Failure == nil || !failuresummary.IsEmpty(*refused.Failure) {
		t.Fatalf("missing-tests refusal: %+v", refused)
	}
	// Another refusal reason keeps no summary, even with one in the line.
	changes = []repositorytests.Change{{Path: "src/test/A.java"}, {Path: "src/test/B.java", Deleted: true}}
	if refused = refusal(lines); refused.Reason != "test-deleted" || refused.Failure != nil {
		t.Fatalf("other refusal: %+v", refused)
	}
	changes = []repositorytests.Change{{Path: "src/test/A.java"}}
	passing := map[string]repositorytests.Run{repositorytests.RunBaseline: {ExitCode: 0}, repositorytests.RunCross: {ExitCode: 0}, repositorytests.RunCandidate: {ExitCode: 0}}
	if refused = refusal(passing); refused.Reason != "no-failing-test" || refused.Failure == nil || !failuresummary.IsEmpty(*refused.Failure) {
		t.Fatalf("no-failing-test refusal: %+v", refused)
	}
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

// The pod plan carries Summarize only from the installation option, and the
// recording decision needs the option, a refusal under the live claim and a
// kept summary.
func TestSummarizeWiringFollowsTheOption(t *testing.T) {
	c := verification.Command{Repository: "fixture/product", SourceSHA: strings.Repeat("c", 40), WorkItemID: "11111111-1111-4111-8111-111111111111"}
	for _, option := range []bool{false, true} {
		for _, run := range repositorytests.RunNames() {
			if p := testsPod(c, run, strings.Repeat("d", 64), project.Verification{}, "", "", "m", "r", option); p.Summarize != option || p.Run != run {
				t.Fatal("pod plan", option, run, p.Summarize)
			}
		}
	}
	r := failureRecordFixture()
	refused := DecisionError{Reason: "candidate-failed", Failure: &r.Summary, CandidateResultSHA256: r.CandidateResultSHA256}
	if raw, ok := failureToRecord(true, false, "comparison-failed", refused, r.VerificationID, r.PayloadDigest, r.CandidateTreeSHA256); !ok {
		t.Fatal("no record with the option")
	} else if got, err := ParseFailureRecord(raw, r.VerificationID, r.PayloadDigest); err != nil || got.CandidateTreeSHA256 != r.CandidateTreeSHA256 {
		t.Fatal(got, err)
	}
	for name, tc := range map[string]struct {
		summarize bool
		reason    string
		refused   DecisionError
	}{
		"option off":      {false, "comparison-failed", refused},
		"uncertain stop":  {true, "uncertain", refused},
		"no summary kept": {true, "comparison-failed", DecisionError{Reason: "candidate-failed"}},
		"invalid summary": {true, "comparison-failed", DecisionError{Reason: "candidate-failed", Failure: &repositorytests.FailureSummary{}}},
	} {
		if _, ok := failureToRecord(tc.summarize, false, tc.reason, tc.refused, r.VerificationID, r.PayloadDigest, r.CandidateTreeSHA256); ok {
			t.Fatal("recorded", name)
		}
	}
}

// The verifier drops entries with a manifest secret again, and a record with
// a credential-shaped entry is refused.
func TestVerifierDropsSecretsFromTheSummary(t *testing.T) {
	v := project.Verification{Repeat: 1, TestGlobs: []string{"src/test/**"}, Env: map[string]string{"API_TOKEN": "Zq9xLm2Wv7"}}
	summary := &repositorytests.FailureSummary{FailingTests: []string{"a.B.testOk", "a.B.testZq9xLm2Wv7"}, CompilerErrors: []repositorytests.SourceLocation{}}
	lines := map[string]repositorytests.Run{repositorytests.RunBaseline: {ExitCode: 0}, repositorytests.RunCross: {ExitCode: 1}, repositorytests.RunCandidate: {ExitCode: 1, Failure: summary}}
	collect := func(run string) ([]repositorytests.Run, []byte, error) {
		return []repositorytests.Run{lines[run]}, lines[run].Encode(), nil
	}
	_, _, err := compareRuns(v, []repositorytests.Change{{Path: "src/test/A.java"}}, collect, func() error { return nil }, func(string) {})
	var refused DecisionError
	if !errors.As(err, &refused) || refused.Failure == nil || len(refused.Failure.FailingTests) != 1 || refused.Failure.FailingTests[0] != "a.B.testOk" || !refused.Failure.Truncated {
		t.Fatalf("secret kept: %+v", refused.Failure)
	}
	r := failureRecordFixture()
	r.Summary.FailingTests = []string{"a.B.ghp_" + strings.Repeat("A1b2", 9)}
	if _, err := encodeFailureRecord(r); err == nil {
		t.Fatal("a token-shaped entry was recorded")
	}
}

// A record whose summary carries no compiler message keeps v1, byte for
// byte, so an orchestrator that predates messages still reads it; a record
// with a message is v2. A v1 record with a message and a v2 record without
// one are refused. The verifier also drops a message with a manifest secret
// (keeping its location) before recording.
func TestFailureRecordVersionFollowsCompilerMessages(t *testing.T) {
	r := failureRecordFixture()
	r.Summary.CompilerErrors = []repositorytests.SourceLocation{{Path: "src/V.java", Line: 12, Column: 5}}
	stored := `{"version":"ai-sdlc.verification-failure/v1","verificationId":"` + r.VerificationID + `","payloadDigest":"` + r.PayloadDigest + `","reason":"candidate-failed","candidateTreeSHA256":"` + r.CandidateTreeSHA256 + `","candidateResultSHA256":"` + r.CandidateResultSHA256 + `","summary":{"failingTests":["a.B.c"],"compilerErrors":[{"path":"src/V.java","line":12,"column":5}],"missingDependencies":false,"truncated":false}}`
	if raw, err := encodeFailureRecord(r); err != nil || string(raw) != stored {
		t.Fatalf("v1 record changed: %s %v", raw, err)
	}
	if _, err := ParseFailureRecord([]byte(stored), r.VerificationID, r.PayloadDigest); err != nil {
		t.Fatal("stored v1 record refused", err)
	}
	refused := DecisionError{Reason: "candidate-failed", CandidateResultSHA256: r.CandidateResultSHA256, Failure: &r.Summary}
	raw, ok := failureToRecord(true, false, "comparison-failed", refused, r.VerificationID, r.PayloadDigest, r.CandidateTreeSHA256)
	if !ok || string(raw) != stored {
		t.Fatalf("recorded without messages: %s", raw)
	}
	withMessage := r.Summary
	withMessage.CompilerErrors = []repositorytests.SourceLocation{{Path: "src/V.java", Line: 12, Column: 5, Message: "incompatible types: List<String> cannot be converted to int"}}
	refused.Failure = &withMessage
	raw, ok = failureToRecord(true, false, "comparison-failed", refused, r.VerificationID, r.PayloadDigest, r.CandidateTreeSHA256)
	if !ok || !strings.Contains(string(raw), `"version":"`+FailureRecordMessagesVersion+`"`) || !strings.Contains(string(raw), `"message":"incompatible types: List<String> cannot be converted to int"`) {
		t.Fatalf("recorded with a message: %s", raw)
	}
	if got, err := ParseFailureRecord(raw, r.VerificationID, r.PayloadDigest); err != nil || got.Summary.CompilerErrors[0].Message == "" {
		t.Fatal("v2 record refused", err)
	}
	if _, err := ParseFailureRecord([]byte(strings.Replace(string(raw), FailureRecordMessagesVersion, FailureRecordVersion, 1)), r.VerificationID, r.PayloadDigest); err == nil {
		t.Fatal("a v1 record with a message was accepted")
	}
	if _, err := ParseFailureRecord([]byte(strings.Replace(stored, FailureRecordVersion, FailureRecordMessagesVersion, 1)), r.VerificationID, r.PayloadDigest); err == nil {
		t.Fatal("a v2 record without a message was accepted")
	}
	// The largest summary with messages, after Fit, still fits the record.
	big := repositorytests.FailureSummary{FailingTests: []string{}, CompilerErrors: []repositorytests.SourceLocation{}, Truncated: true}
	for i := 0; i < repositorytests.MaxFailingTests; i++ {
		big.FailingTests = append(big.FailingTests, string(rune('a'+i))+strings.Repeat("$", repositorytests.MaxFailureName-1))
	}
	for i := 0; i < repositorytests.MaxCompilerErrors; i++ {
		big.CompilerErrors = append(big.CompilerErrors, repositorytests.SourceLocation{Path: string(rune('a'+i)) + strings.Repeat("b", repositorytests.MaxFailureName-1), Line: 10_000_000, Column: 100_000, Message: strings.Repeat("x", 160)})
	}
	big = failuresummary.Fit(big)
	r.Version, r.Summary = failureRecordVersion(big), big
	if raw, err := encodeFailureRecord(r); err != nil || len(raw) > store.MaxVerificationFailureBytes {
		t.Fatal("the largest record with messages does not fit", err)
	}
	// The verifier's filter drops a message with a manifest secret.
	v := project.Verification{Repeat: 1, TestGlobs: []string{"src/test/**"}, Env: map[string]string{"API_TOKEN": "Zq9xLm2Wv7"}}
	secret := &repositorytests.FailureSummary{FailingTests: []string{}, CompilerErrors: []repositorytests.SourceLocation{{Path: "src/V.java", Line: 1, Message: "cannot find symbol Zq9xLm2Wv7"}}}
	lines := map[string]repositorytests.Run{repositorytests.RunBaseline: {ExitCode: 0}, repositorytests.RunCross: {ExitCode: 1}, repositorytests.RunCandidate: {ExitCode: 1, Failure: secret}}
	collect := func(run string) ([]repositorytests.Run, []byte, error) {
		return []repositorytests.Run{lines[run]}, lines[run].Encode(), nil
	}
	_, _, err := compareRuns(v, []repositorytests.Change{{Path: "src/test/A.java"}}, collect, func() error { return nil }, func(string) {})
	var decision DecisionError
	if !errors.As(err, &decision) || decision.Failure == nil || len(decision.Failure.CompilerErrors) != 1 || decision.Failure.CompilerErrors[0].Message != "" || !decision.Failure.Truncated {
		t.Fatalf("secret message kept: %+v", decision.Failure)
	}
}

// A missing-tests refusal records its empty summary only with verification
// repair enabled (repairable), and a missing-tests record carrying any entry
// is refused: its repair gets fixed feedback, never candidate data.
func TestMissingTestsRecordNeedsRepairAndAnEmptySummary(t *testing.T) {
	r := failureRecordFixture()
	empty := failuresummary.Empty()
	for _, reason := range []string{"no-test-change", "no-failing-test"} {
		refused := DecisionError{Reason: reason, Failure: &empty, CandidateResultSHA256: r.CandidateResultSHA256}
		if _, ok := failureToRecord(true, false, "comparison-failed", refused, r.VerificationID, r.PayloadDigest, r.CandidateTreeSHA256); ok {
			t.Fatal("recorded without verification repair", reason)
		}
		raw, ok := failureToRecord(true, true, "comparison-failed", refused, r.VerificationID, r.PayloadDigest, r.CandidateTreeSHA256)
		if !ok {
			t.Fatal("not recorded with verification repair", reason)
		}
		if got, err := ParseFailureRecord(raw, r.VerificationID, r.PayloadDigest); err != nil || got.Reason != reason || !failuresummary.IsEmpty(got.Summary) {
			t.Fatal("missing-tests record refused", reason, err)
		}
		withEntry := r
		withEntry.Reason = reason
		if _, err := encodeFailureRecord(withEntry); err == nil {
			t.Fatal("a missing-tests record with an entry was encoded", reason)
		}
		truncated := withEntry
		truncated.Summary = failuresummary.Empty()
		truncated.Summary.Truncated = true
		if _, err := encodeFailureRecord(truncated); err == nil {
			t.Fatal("a missing-tests record with a flag was encoded", reason)
		}
	}
	// Any other refusal reason is never a record.
	other := r
	other.Reason, other.Summary = "test-deleted", failuresummary.Empty()
	if _, err := encodeFailureRecord(other); err == nil {
		t.Fatal("another reason was encoded")
	}
}

// A summary with a test failure message (issue 1019) is recorded as v3, which
// a v1 or v2 claim cannot carry, and v3 without one is refused. The largest
// summary with every kind of message, after Fit, still fits the record.
func TestFailureRecordVersionFollowsTestFailureMessages(t *testing.T) {
	r := failureRecordFixture()
	r.Summary.FailureMessages = []failuresummary.TestFailure{{Test: r.Summary.FailingTests[0], Type: "java.lang.AssertionError",
		Message: "1 expectation failed.\nExpected: is \"Darth Vader\"\nActual: Palpatine"}}
	refused := DecisionError{Reason: "candidate-failed", CandidateResultSHA256: r.CandidateResultSHA256, Failure: &r.Summary}
	raw, ok := failureToRecord(true, false, "comparison-failed", refused, r.VerificationID, r.PayloadDigest, r.CandidateTreeSHA256)
	if !ok || !strings.Contains(string(raw), `"version":"`+FailureRecordTestMessagesVersion+`"`) ||
		!strings.Contains(string(raw), `"failureMessages":[{"test":"a.B.c","type":"java.lang.AssertionError","message":"1 expectation failed.\nExpected: is \"Darth Vader\"\nActual: Palpatine"}]`) {
		t.Fatalf("recorded with a test message: %s", raw)
	}
	if got, err := ParseFailureRecord(raw, r.VerificationID, r.PayloadDigest); err != nil || len(got.Summary.FailureMessages) != 1 {
		t.Fatal("v3 record refused", err)
	}
	for _, older := range []string{FailureRecordVersion, FailureRecordMessagesVersion} {
		if _, err := ParseFailureRecord([]byte(strings.Replace(string(raw), FailureRecordTestMessagesVersion, older, 1)), r.VerificationID, r.PayloadDigest); err == nil {
			t.Fatal("an older record with a test message was accepted", older)
		}
	}
	without := failureRecordFixture()
	plain, _ := encodeFailureRecord(without)
	if _, err := ParseFailureRecord([]byte(strings.Replace(string(plain), FailureRecordVersion, FailureRecordTestMessagesVersion, 1)), r.VerificationID, r.PayloadDigest); err == nil {
		t.Fatal("a v3 record without a test message was accepted")
	}
	big := repositorytests.FailureSummary{FailingTests: []string{}, CompilerErrors: []repositorytests.SourceLocation{}, Truncated: true}
	for i := 0; i < repositorytests.MaxFailingTests; i++ {
		name := string(rune('a'+i)) + strings.Repeat("$", repositorytests.MaxFailureName-1)
		big.FailingTests = append(big.FailingTests, name)
		big.FailureMessages = append(big.FailureMessages, failuresummary.TestFailure{Test: name, Type: "T", Message: strings.Repeat("\"", failuresummary.MaxTestMessage)})
	}
	for i := 0; i < repositorytests.MaxCompilerErrors; i++ {
		big.CompilerErrors = append(big.CompilerErrors, repositorytests.SourceLocation{Path: string(rune('a'+i)) + strings.Repeat("b", repositorytests.MaxFailureName-1), Line: 10_000_000, Column: 100_000, Message: strings.Repeat("x", 160)})
	}
	big = failuresummary.Fit(big)
	r.Version, r.Summary = failureRecordVersion(big), big
	if raw, err := encodeFailureRecord(r); err != nil || len(raw) > store.MaxVerificationFailureBytes {
		t.Fatal("the largest record with messages does not fit", err)
	}
}
