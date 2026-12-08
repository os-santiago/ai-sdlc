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

// The stop record's decision check (0050, 0058, 0067) admits exactly the
// closed VerificationDecisions and the empty decision, so no decision the
// verifier names is silently dropped (issue #1100 added already-satisfied).
func TestVerificationStopDecisionCheckMatchesTheClosedSet(t *testing.T) {
	db := testDB(t)
	var def string
	if err := db.Pool.QueryRow(`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='verification_stops_decision_check'`).Scan(&def); err != nil {
		t.Fatal(err)
	}
	for _, d := range append([]string{""}, VerificationDecisions...) {
		if !strings.Contains(def, "'"+d+"'::text") {
			t.Fatal("decision check refuses a known decision", d)
		}
	}
	if n := strings.Count(def, "::text"); n != len(VerificationDecisions)+1 {
		t.Fatal("decision check admits a value outside the closed set", n, def)
	}
}
