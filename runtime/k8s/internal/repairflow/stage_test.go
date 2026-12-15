package repairflow

import (
	"errors"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// A repair handoff error names its bounded stage for the verifier's stop
// line and metric (#1015) and keeps the wrapped error for errors.Is.
func TestFailureStageNamesTheStepAndKeepsTheCause(t *testing.T) {
	err := staged("repair-allowance-unavailable", store.ErrObservationUnavailable)
	if FailureStage(err) != "repair-allowance-unavailable" || !errors.Is(err, store.ErrObservationUnavailable) {
		t.Fatal("staged error", err)
	}
	if staged("configuration", nil) != nil {
		t.Fatal("a nil error stays nil")
	}
	if FailureStage(errors.New("arbitrary")) != metrics.Unclassified || FailureStage(nil) != metrics.Unclassified {
		t.Fatal("an unstaged error is unclassified")
	}
	if _, err := VerificationHandoff(t.Context(), nil, nil); FailureStage(err) != "configuration" || !errors.Is(err, repair.ErrRepair) {
		t.Fatal("verification handoff without inputs", err)
	}
}
