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

// Verification repair keeps the verifier insert-only on failure records and
// gives a read to the orchestrator alone (narrowed by the 0049 policy to
// forwarded refusals); the worker reads only its child's filtered summary.
func TestOnlyTheOrchestratorReadsFailureRecords(t *testing.T) {
	lists := map[string][]string{"verifier": append(append(append([]string{}, verificationPrivileges...), repairVerifierPrivileges...), verificationRepairVerifierPrivileges...),
		"worker": append(append([]string{}, executionPrivileges...), verificationRepairWorkerPrivileges...), "orchestrator": append(append([]string{}, repairOrchestratorPrivileges...), verificationRepairOrchestratorPrivileges...)}
	for role, grants := range lists {
		for _, grant := range grants {
			if !strings.Contains(grant, " verification_failures ") && !strings.HasSuffix(strings.Split(grant, " TO ")[0], "verification_failures") {
				continue
			}
			switch {
			case role == "verifier" && grant == VerificationFailureGrant:
			case role == "orchestrator" && grant == VerificationFailureRepairRead:
			default:
				t.Fatal("unexpected failure record grant", role, grant)
			}
		}
	}
	if !strings.HasPrefix(VerificationFailureRepairRead, "GRANT SELECT(") || !strings.HasSuffix(VerificationFailureRepairRead, "TO aisdlc_orchestrator") {
		t.Fatal("orchestrator read", VerificationFailureRepairRead)
	}
	for _, grant := range verificationRepairWorkerPrivileges {
		if grant != `GRANT SELECT ON verification_repair_feedback TO aisdlc_worker` {
			t.Fatal("worker grant", grant)
		}
	}
}
