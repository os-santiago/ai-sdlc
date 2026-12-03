package execution

import "testing"

// A deterministic model refusal keeps its enumerated reason in the worker's
// stop line ("candidate reconciliation stopped safely: <stage>"), apart from
// the bare model-reservation of an uncertain storage outcome.
func TestDiagnosticStageNamesModelRefusals(t *testing.T) {
	for stage, want := range map[string]string{
		"model-request-too-large":             "model-request-too-large",
		"model-reservation":                   "model-reservation",
		"model-reservation-request-too-large": "model-reservation-request-too-large",
		"model-reservation-model-policy":      "model-reservation-model-policy",
		"model-reservation-budget-exhausted":  "model-reservation-budget-exhausted",
		"model-reservation-private payload":   "model-unknown",
	} {
		if got := DiagnosticStage(ControllerError{stage}); got != want {
			t.Fatalf("%s: %q", stage, got)
		}
	}
}
