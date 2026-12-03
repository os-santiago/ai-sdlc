package reviewflow

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verificationflow"
)

func TestReviewerSeesTheRepositoryTestSummary(t *testing.T) {
	d, _ := json.Marshal(repositorytests.Decision{Passed: true, Summary: repositorytests.Summary{CrossExitCode: 1, CandidateRuns: 2, Weak: true, FailToPass: 1, ChangedTestFiles: []string{"textutil/textutil_test.go"}}})
	text := verificationSummary(verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV2, Decision: d})
	if !strings.Contains(text, "textutil/textutil_test.go") || !strings.Contains(text, "weak result") {
		t.Fatal(text)
	}
	if verificationSummary(verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV1}) != "" {
		t.Fatal("v1 proofs add nothing")
	}
}

// A decision that counted compile failures on the base says so (issue 972),
// and one without them reads as before.
func TestReviewerSeesCompileFailureEvidence(t *testing.T) {
	d, _ := json.Marshal(repositorytests.Decision{Passed: true, Summary: repositorytests.Summary{CrossExitCode: 1, CandidateRuns: 1, TestReport: true, FailToPass: 2,
		CompileFailToPass: 1, CompileErrorFiles: []string{"src/test/java/HeroServiceTest.java"}, ChangedTestFiles: []string{"src/test/java/HeroServiceTest.java"}}})
	text := verificationSummary(verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV2, Decision: d})
	if !strings.Contains(text, "1 of the failing-to-passing tests count only because the base code could not compile") || !strings.Contains(text, `["src/test/java/HeroServiceTest.java"]:`) {
		t.Fatal(text)
	}
	plain, _ := json.Marshal(repositorytests.Decision{Passed: true, Summary: repositorytests.Summary{TestReport: true, FailToPass: 1, ChangedTestFiles: []string{}}})
	if text := verificationSummary(verificationflow.BehaviorProof{Version: verificationflow.BehaviorProofV2, Decision: plain}); strings.Contains(text, "compile") {
		t.Fatal(text)
	}
}
