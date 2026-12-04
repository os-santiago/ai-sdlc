package candidate

import (
	"slices"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
)

// The capture refusal reasons are a closed, distinct list whose stop reasons
// are bounded names (each within the flow event diagnostic grammar and the
// 0059 check), and only that list reads back from a stop reason.
func TestCaptureRefusalsAreClosedAndBounded(t *testing.T) {
	seen := map[string]bool{}
	for _, reason := range CaptureRefusals {
		if seen[reason] || !KnownCaptureRefusal(reason) {
			t.Fatal("duplicate or unknown reason", reason)
		}
		seen[reason] = true
		stop := CaptureStopReason(reason)
		if !flowevent.IsName(stop) || len(stop) > 64 {
			t.Fatal("unbounded stop reason", stop)
		}
		if got, ok := CaptureRefusalOf(stop); !ok || got != reason {
			t.Fatal("stop reason round trip", stop)
		}
		if AuthorityCaptureRefusal(reason) && RefusesTheWork(reason) {
			t.Fatal("a reason is both an authority stop and a refusal of the work", reason)
		}
	}
	for _, stop := range []string{"", "uncertain", "candidate-captured", "capture-", "capture-private path", "capture-unknown", "repair-unchanged-tree"} {
		if _, ok := CaptureRefusalOf(stop); ok {
			t.Fatal("unnamed stop reason read as a refusal", stop)
		}
	}
	if !slices.Contains(CaptureRefusals, RefusalRepairUnchangedTree) || RefusesTheWork(RefusalRepairUnchangedTree) || AuthorityCaptureRefusal(RefusalRepairUnchangedTree) {
		t.Fatal("an unchanged repair tree is a safe repair-no-change stop")
	}
}
