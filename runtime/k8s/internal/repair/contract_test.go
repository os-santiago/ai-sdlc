package repair

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
)

func digest(c string) string { return strings.Repeat(c, 64) }

func reviewReference() Reference {
	return Reference{ParentCandidateID: "execution-" + digest("1"), ParentReviewID: "review-" + digest("2"), VerificationID: "verification-" + digest("3"),
		FeedbackSHA256: digest("4"), BehaviorSHA256: digest("5"), ParentTreeSHA256: digest("6"), OriginalTreeSHA256: digest("7")}
}

func verificationReference() Reference {
	return Reference{ParentCandidateID: "execution-" + digest("1"), VerificationID: "verification-" + digest("3"),
		FailureSHA256: digest("8"), ParentTreeSHA256: digest("6"), OriginalTreeSHA256: digest("7")}
}

// A review repair reference keeps its exact bytes (and so every signed
// command and execution ID that embeds it); a verification reference omits
// the review members.
func TestReferenceEncodingKeepsReviewBytes(t *testing.T) {
	legacy := struct {
		ParentCandidateID  string `json:"parentCandidateID"`
		ParentReviewID     string `json:"parentReviewID"`
		VerificationID     string `json:"verificationID"`
		FeedbackSHA256     string `json:"feedbackSHA256"`
		BehaviorSHA256     string `json:"behaviorSHA256"`
		ParentTreeSHA256   string `json:"parentTreeSHA256"`
		OriginalTreeSHA256 string `json:"originalTreeSHA256"`
	}{"execution-" + digest("1"), "review-" + digest("2"), "verification-" + digest("3"), digest("4"), digest("5"), digest("6"), digest("7")}
	want, _ := json.Marshal(legacy)
	got, _ := json.Marshal(reviewReference())
	if string(got) != string(want) {
		t.Fatalf("review reference bytes changed:\n%s\n%s", got, want)
	}
	raw, _ := json.Marshal(verificationReference())
	for _, member := range []string{"parentReviewID", "feedbackSHA256", "behaviorSHA256"} {
		if strings.Contains(string(raw), member) {
			t.Fatal("verification reference carries", member)
		}
	}
	if !strings.Contains(string(raw), `"failureSHA256":"`+digest("8")+`"`) {
		t.Fatal("verification reference lacks its failure digest", string(raw))
	}
}

func TestReferenceKindsDoNotMix(t *testing.T) {
	if !reviewReference().Valid() || reviewReference().Verification() || !verificationReference().Valid() || !verificationReference().Verification() {
		t.Fatal("valid references refused")
	}
	for name, mutate := range map[string]func(*Reference){
		"verification with review":   func(r *Reference) { *r = verificationReference(); r.ParentReviewID = "review-" + digest("2") },
		"verification with feedback": func(r *Reference) { *r = verificationReference(); r.FeedbackSHA256 = digest("4") },
		"verification with behavior": func(r *Reference) { *r = verificationReference(); r.BehaviorSHA256 = digest("5") },
		"bad failure digest":         func(r *Reference) { *r = verificationReference(); r.FailureSHA256 = "x" },
		"unchanged tree":             func(r *Reference) { *r = verificationReference(); r.ParentTreeSHA256 = r.OriginalTreeSHA256 },
		"bad parent":                 func(r *Reference) { *r = verificationReference(); r.ParentCandidateID = "review-" + digest("1") },
		"bad verification":           func(r *Reference) { *r = verificationReference(); r.VerificationID = "execution-" + digest("3") },
		"review without behavior":    func(r *Reference) { *r = reviewReference(); r.BehaviorSHA256 = "" },
	} {
		var r Reference
		mutate(&r)
		if r.Valid() {
			t.Fatal("accepted", name)
		}
	}
}

func summary() *failuresummary.Summary {
	return &failuresummary.Summary{FailingTests: []string{"pkg.WordsTest.countsLongerWords"}, CompilerErrors: []failuresummary.Location{{Path: "src/words.py", Line: 3, Column: 1}}}
}

func TestAssignmentKinds(t *testing.T) {
	a := Assignment{Reference: verificationReference(), VerificationFailure: summary(), RemainingCalls: 4}
	if !a.Valid() {
		t.Fatal("verification assignment refused")
	}
	feedback := "Please fix.\nVERDICT: request_changes"
	review := Assignment{Reference: reviewReference(), Feedback: feedback, FinalSHA256: authority.Digest([]byte(feedback)), RemainingCalls: 4}
	if !review.Valid() {
		t.Fatal("review assignment refused")
	}
	// A repair may hold the whole 64-call cap (an external review round's
	// allowance, or a reserve plus a first attempt's unused calls).
	if top := a; func() bool { top.RemainingCalls = 64; return !top.Valid() }() {
		t.Fatal("the 64-call cap was refused")
	}
	for name, mutate := range map[string]func(*Assignment){
		"no summary":            func(a *Assignment) { a.VerificationFailure = nil },
		"feedback with summary": func(a *Assignment) { a.Feedback = feedback },
		"final digest":          func(a *Assignment) { a.FinalSHA256 = digest("9") },
		"invalid summary": func(a *Assignment) {
			a.VerificationFailure = &failuresummary.Summary{FailingTests: []string{"a b"}, CompilerErrors: []failuresummary.Location{}}
		},
		"nil lists":        func(a *Assignment) { a.VerificationFailure = &failuresummary.Summary{} },
		"no calls":         func(a *Assignment) { a.RemainingCalls = 0 },
		"too many calls":   func(a *Assignment) { a.RemainingCalls = 65 },
		"review reference": func(a *Assignment) { a.Reference = reviewReference() },
	} {
		c := a
		mutate(&c)
		if c.Valid() {
			t.Fatal("accepted", name)
		}
	}
	mixed := review
	mixed.VerificationFailure = summary()
	if mixed.Valid() {
		t.Fatal("a review assignment accepted a failure summary")
	}
}

// Each route accepts only its own version and reference kind, so a review
// repair command can never be read as a verification repair or the reverse.
func TestCommandVersionsAreExclusive(t *testing.T) {
	material, err := authority.Bootstrap("example/project", "production-test")
	if err != nil {
		t.Fatal(err)
	}
	material.Policy.Freeze, material.Policy.Autonomy = false, "auto-pr"
	p, verifier := material.Policy, material.Identities["verifier"]
	now := time.Now()
	seal := func(c Command) (authority.Receipt, []byte) {
		raw, _ := json.Marshal(c)
		receipt, e := verifier.Seal(p, c.ID(), "repair-candidate", raw)
		if e != nil {
			t.Fatal(e)
		}
		return receipt, raw
	}
	base := Command{Repository: p.Repository, WorkItemID: "11111111-1111-4111-8111-111111111111", AuthorityRevision: p.Revision(), ExpiresAt: now.Add(10 * time.Minute).UnixMilli()}
	v := base
	v.Version, v.Reference = VerificationVersion, verificationReference()
	receipt, raw := seal(v)
	if _, e := VerifyVerification(p, receipt, raw, now); e != nil {
		t.Fatal("verification command refused", e)
	}
	if _, e := Verify(p, receipt, raw, now); e == nil {
		t.Fatal("review route accepted a verification command")
	}
	if CommandVersion(raw) != VerificationVersion {
		t.Fatal("version routing")
	}
	r := base
	r.Version, r.Reference = Version, reviewReference()
	receipt, raw = seal(r)
	if _, e := Verify(p, receipt, raw, now); e != nil {
		t.Fatal("review command refused", e)
	}
	if _, e := VerifyVerification(p, receipt, raw, now); e == nil {
		t.Fatal("verification route accepted a review command")
	}
	// A version and reference kind that disagree are refused by both.
	for _, c := range []Command{{Version: VerificationVersion, Reference: reviewReference()}, {Version: Version, Reference: verificationReference()}} {
		c.Repository, c.WorkItemID, c.AuthorityRevision, c.ExpiresAt = base.Repository, base.WorkItemID, base.AuthorityRevision, base.ExpiresAt
		receipt, raw = seal(c)
		if _, e := Verify(p, receipt, raw, now); e == nil {
			t.Fatal("review route accepted a mixed command")
		}
		if _, e := VerifyVerification(p, receipt, raw, now); e == nil {
			t.Fatal("verification route accepted a mixed command")
		}
	}
	if CommandVersion([]byte("{")) != "" || CommandVersion(nil) != "" {
		t.Fatal("malformed command routed")
	}
}

// Each refusal reason admits exactly its summary shape (issue #1872): a
// candidate-failed summary never lists analysis failures, a
// candidate-analysis summary lists them and nothing else, a fixed-feedback
// refusal's is empty, and any other reason none.
func TestSummaryShapeBindsEachReasonToItsSummary(t *testing.T) {
	failed := failuresummary.Summary{FailingTests: []string{"a.B.c"}, CompilerErrors: []failuresummary.Location{}}
	analysis := failuresummary.Empty()
	analysis.AnalysisFailures = []failuresummary.AnalysisFailure{{Command: 0, ExitCode: 1, Findings: []failuresummary.AnalysisFinding{}}}
	empty := failuresummary.Empty()
	for _, c := range []struct {
		reason string
		s      failuresummary.Summary
		want   bool
	}{
		{"candidate-failed", failed, true},
		{"candidate-failed", empty, true},
		{"candidate-failed", analysis, false},
		{AnalysisRefusal, analysis, true},
		{AnalysisRefusal, empty, false},
		{AnalysisRefusal, failed, false},
		{"no-test-change", empty, true},
		{"no-test-change", analysis, false},
		{"module-mismatch", analysis, false},
		{"out-of-publication-scope", failed, false},
		{"regression", empty, false},
		{"regression", analysis, false},
		{"", analysis, false},
	} {
		if got := SummaryShape(c.reason, c.s); got != c.want {
			t.Errorf("%s %+v: %v", c.reason, c.s, got)
		}
	}
	if !SummaryRefusal("candidate-failed") || !SummaryRefusal(AnalysisRefusal) || SummaryRefusal("no-test-change") || FixedFeedbackRefusal(AnalysisRefusal) {
		t.Fatal("summary refusals")
	}
	// A verification repair assignment carries an analysis summary like a
	// candidate-failed one: no refusal member.
	a := Assignment{Reference: verificationReference(), VerificationFailure: &analysis, RemainingCalls: 3}
	if !a.Valid() {
		t.Fatal("analysis repair assignment refused")
	}
	a.Refusal = AnalysisRefusal
	if a.Valid() {
		t.Fatal("candidate-analysis is no fixed-feedback refusal")
	}
}
