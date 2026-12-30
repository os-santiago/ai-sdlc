package store

import (
	"strings"
	"testing"
	"time"
)

// After two repairs under the per-kind budget (issue #1876) the published
// candidate is attempt 3, so the third external review round's child is
// attempt 6: the reservation admits it and nothing beyond (the same bound as
// execution.MaxExternalReviewAttempt, which imports this package).
func TestExternalRepairReservationAdmitsTheThirdRoundAfterTwoRepairs(t *testing.T) {
	r := ExternalRepairReservation{ChildRequestID: "execution-" + strings.Repeat("a", 64), RoundID: "external-repair-" + strings.Repeat("b", 64),
		WorkItemID: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", StartCandidateID: "execution-" + strings.Repeat("c", 64),
		ChildAllocationID: "1f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", HandoffDigest: strings.Repeat("d", 64), Payload: []byte("{}"),
		Limits: ModelLimits{Calls: 1, InputBytes: 1024, OutputBytes: 1024}, ResponseLimit: 512, ExpiresAt: time.Now().Add(time.Hour)}
	for attempt := 1; attempt <= 7; attempt++ {
		r.Attempt = attempt
		if r.valid() != (attempt >= 2 && attempt <= 6) {
			t.Fatal("attempt", attempt, r.valid())
		}
	}
}
