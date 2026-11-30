package store

import (
	"strings"
	"testing"
)

// The verifier's only privilege on verification_failures is the column
// insert: no read, update or delete.
func TestVerifierMayOnlyInsertFailureSummaries(t *testing.T) {
	found := 0
	for _, grant := range verificationPrivileges {
		if !strings.Contains(grant, "verification_failures") {
			continue
		}
		found++
		if grant != VerificationFailureGrant {
			t.Fatal("unexpected grant", grant)
		}
	}
	if found != 1 || !strings.HasPrefix(VerificationFailureGrant, "GRANT INSERT(") || strings.Contains(VerificationFailureGrant, "SELECT") || strings.Contains(VerificationFailureGrant, "UPDATE") || strings.Contains(VerificationFailureGrant, "DELETE") {
		t.Fatal("verification failure grant", found, VerificationFailureGrant)
	}
}
