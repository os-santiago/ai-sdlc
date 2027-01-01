package reviewflow

import "testing"

// The review stop line names a deterministic reservation refusal by its
// enumerated reason, apart from an uncertain model-reservation.
func TestDiagnosticStageNamesReviewModelRefusals(t *testing.T) {
	for stage, want := range map[string]string{
		"model-request-too-large":            "model-request-too-large",
		"model-reservation":                  "model-reservation",
		"model-reservation-budget-exhausted": "model-reservation-budget-exhausted",
		"model-reservation-private payload":  "model-unknown",
	} {
		if got := DiagnosticStage(ControllerError{Stage: stage}); got != want {
			t.Fatalf("%s: %q", stage, got)
		}
	}
}
