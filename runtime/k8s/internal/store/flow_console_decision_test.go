package store

import (
	"strings"
	"testing"
)

// Issue #902: the journal reader keeps a stop record's decision only when it
// is one of the closed VerificationDecisions, never a value that merely has
// the shape of an attribute.
func TestFlowConsoleKeepsOnlyKnownVerificationDecisions(t *testing.T) {
	for _, d := range VerificationDecisions {
		if knownVerificationDecision("comparison-failed", d) != d {
			t.Fatal("known decision dropped", d)
		}
		// A refusal's decision never names an uncertain stop.
		if knownVerificationDecision("uncertain", d) != "" {
			t.Fatal("refusal decision kept on an uncertain stop", d)
		}
	}
	// Issue #1092 (0069): an infrastructure decision names an uncertain
	// stop, never a refusal or any other stop.
	for _, d := range VerificationInfrastructureDecisions {
		if knownVerificationDecision("uncertain", d) != d {
			t.Fatal("infrastructure decision dropped", d)
		}
		for _, reason := range []string{"comparison-failed", "revoked", "expired", "rejected"} {
			if knownVerificationDecision(reason, d) != "" {
				t.Fatal("infrastructure decision kept on", reason)
			}
		}
	}
	for _, d := range []string{"", "made-up", "Regression", "regression ", "comparison-failed", "expired"} {
		if knownVerificationDecision("comparison-failed", d) != "" || knownVerificationDecision("uncertain", d) != "" {
			t.Fatal("unknown decision kept", d)
		}
	}
}

// The stop record's decision check (0050, 0058, 0067, 0069) admits exactly
// the closed VerificationDecisions, VerificationInfrastructureDecisions and
// the empty decision, so no decision the verifier names is silently dropped
// (issue #1100 added already-satisfied, #1092
// candidate-dependencies-unavailable).
func TestVerificationStopDecisionCheckMatchesTheClosedSet(t *testing.T) {
	db := testDB(t)
	var def string
	if err := db.Pool.QueryRow(`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='verification_stops_decision_check'`).Scan(&def); err != nil {
		t.Fatal(err)
	}
	known := append(append([]string{""}, VerificationDecisions...), VerificationInfrastructureDecisions...)
	for _, d := range known {
		if !strings.Contains(def, "'"+d+"'::text") {
			t.Fatal("decision check refuses a known decision", d)
		}
	}
	if n := strings.Count(def, "::text"); n != len(known) {
		t.Fatal("decision check admits a value outside the closed set", n, def)
	}
}
