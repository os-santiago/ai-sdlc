package executor

import (
	"encoding/json"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// The generation budget's maximum is 1,800 s (#986): a profile at 1,800 s
// loads and one at 1,801 s is refused.
func TestProfileGenerationSecondsBoundIs1800(t *testing.T) {
	for seconds, ok := range map[int]bool{600: true, 900: true, 1800: true, 1801: false} {
		p := profileFixture()
		p.MaxSeconds = seconds
		raw, _ := json.Marshal(p)
		if _, err := ParseProfile(raw, workspacebundle.Digest(raw)); (err == nil) != ok {
			t.Fatal("profile bound", seconds, err)
		}
	}
}

// SCC's budget keeps its original values at and below 900 s, and above it
// keeps the margin rule: one call window plus 15 s, at most an eighth of the
// budget.
func TestSCCSecondsAtTheGenerationMaximum(t *testing.T) {
	for _, tc := range []struct{ maxSeconds, callSeconds, want int }{
		{600, 0, 600}, {900, 0, 825}, {900, 300, 788}, {1800, 0, 1725}, {1800, 330, 1575}, {1800, 600, 1575},
	} {
		p := profileFixture()
		p.MaxSeconds, p.CallSeconds = tc.maxSeconds, tc.callSeconds
		if got := SCCSeconds(p); got != tc.want {
			t.Fatal("SCC seconds", tc, got)
		}
	}
}
