package store

import "testing"

// Issue #902: the journal reader keeps a stop record's decision only when it
// is one of the closed VerificationDecisions, never a value that merely has
// the shape of an attribute.
func TestFlowConsoleKeepsOnlyKnownVerificationDecisions(t *testing.T) {
	for _, d := range VerificationDecisions {
		if knownVerificationDecision(d) != d {
			t.Fatal("known decision dropped", d)
		}
	}
	for _, d := range []string{"", "made-up", "Regression", "regression ", "comparison-failed", "expired"} {
		if knownVerificationDecision(d) != "" {
			t.Fatal("unknown decision kept", d)
		}
	}
}
