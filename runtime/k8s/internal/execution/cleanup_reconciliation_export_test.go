package execution

import (
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// QuarantineTestFixture is a verification or review whose cleanup is
// quarantined by one unresolved config effect, its claim ended. Exported
// only into the external test binary; Settle (the fixture admin) moves the
// claim past the settle window and makes the observation due.
type QuarantineTestFixture struct {
	DB                       *store.DB
	Policy                   func() (authority.Policy, intake.Config, string, error)
	ID, WorkItem, Assignment string
	Settle                   func()
}

func NewQuarantinedVerificationForTest(t *testing.T) QuarantineTestFixture {
	t.Helper()
	f, db, r := verificationClaimFixture(t)
	quarantineVerification(t, f, db, r)
	return QuarantineTestFixture{DB: db, ID: r.ID, Settle: func() { settleVerification(t, f, r.ID) },
		Policy: func() (authority.Policy, intake.Config, string, error) {
			return f.Material.Policy, f.Config, f.command.ProfileSHA256, nil
		}}
}

func NewQuarantinedReviewForTest(t *testing.T) QuarantineTestFixture {
	t.Helper()
	f, db, r := reviewJournalFixture(t)
	quarantineReview(t, db, r)
	return QuarantineTestFixture{DB: db, ID: r.ID, WorkItem: r.WorkItem, Assignment: r.AssignmentDigest, Settle: func() { settleReview(t, f, r.ID) },
		Policy: func() (authority.Policy, intake.Config, string, error) {
			return f.Material.Policy, f.Config, f.command.ProfileSHA256, nil
		}}
}
