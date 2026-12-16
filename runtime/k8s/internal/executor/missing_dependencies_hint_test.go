package executor

import (
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
)

// A verification repair prompt whose summary reports missing-dependencies
// carries the fixed infrastructure hint before the untrusted fence (issue
// #1332); every other prompt keeps its bytes.
func TestMissingDependenciesHintOnlyWhenReported(t *testing.T) {
	s := failuresummary.Summary{FailingTests: []string{"io.example.ATest.b"}, CompilerErrors: []failuresummary.Location{}}
	plain, err := VerificationFailureSection(s)
	if err != nil || strings.Contains(plain, MissingDependenciesHint) {
		t.Fatal("hint without missing dependencies", err)
	}
	s.MissingDependencies = true
	hinted, err := VerificationFailureSection(s)
	if err != nil {
		t.Fatal(err)
	}
	hint, fence := strings.Index(hinted, MissingDependenciesHint), strings.Index(hinted, "<"+VerificationFailureTag+">")
	if hint < 0 || fence < 0 || hint+len(MissingDependenciesHint) != fence {
		t.Fatal("hint not right before the fence", hinted)
	}
	if strings.Count(hinted, MissingDependenciesHint) != 1 || strings.Contains(hinted[fence:], "infrastructure condition") {
		t.Fatal("hint repeated or inside the fence")
	}
}
