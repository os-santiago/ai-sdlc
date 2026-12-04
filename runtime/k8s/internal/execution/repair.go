package execution

import (
	"context"
	"encoding/json"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

func repairPreparation(ctx context.Context, db *store.DB, p authority.Policy, c Command) (repair.Assignment, store.VerificationCandidate, error) {
	deny := func() (repair.Assignment, store.VerificationCandidate, error) {
		return repair.Assignment{}, store.VerificationCandidate{}, ErrAuthority
	}
	if c.Repair == nil || c.Attempt != 2 {
		return deny()
	}
	raw, _ := json.Marshal(c)
	read := db.ReadRepairPreparation
	if c.Repair.Verification() {
		read = db.ReadVerificationRepairPreparation
	}
	a, parent, e := read(ctx, c.ID(), raw)
	if e != nil || a.Reference != *c.Repair {
		return deny()
	}
	if c.Repair.Verification() {
		// Filter the orchestrator's summary again with the manifest the
		// current policy binds (dropping, never rewriting): a summary that
		// cannot be checked is refused. A missing-tests refusal carries no
		// summary, only the reason of its fixed feedback (a.Valid).
		m, ok := project.Bound(c.Repository, p.ProjectSHA256)
		if !ok || m.Verification == nil || m.Verification.Result.JUnitPath == "" || (a.VerificationFailure == nil) == (a.Refusal == "") {
			return deny()
		}
		if a.VerificationFailure != nil {
			filtered := repositorytests.FilterFailureSummary(*a.VerificationFailure, repositorytests.SecretLiterals(m.Verification.Env))
			a.VerificationFailure = &filtered
		}
	}
	if !a.Valid() {
		return deny()
	}
	original, e := issuedCommand(p, parent.Receipt, parent.Payload)
	if e != nil || original.Attempt != 1 || original.Repair != nil || original.ID() != c.Repair.ParentCandidateID {
		return deny()
	}
	expected := original
	expected.Attempt = 2
	expected.Repair = c.Repair
	expected.ExpiresAt = c.ExpiresAt
	if expected.ID() != c.ID() {
		return deny()
	}
	return a, parent, nil
}

// issuedCommand verifies a parent's signed generation as it was issued:
// signature, shape and authority revision under the current policy, at its
// own validity instant. A repair child runs in its own window, which the
// orchestrator derived while the original was still valid and which may end
// after it; a policy change since the original refuses it.
func issuedCommand(p authority.Policy, receipt, payload []byte) (Command, error) {
	var signed authority.Receipt
	var issued Command
	if authority.DecodeStrict(receipt, &signed) != nil || authority.DecodeStrict(payload, &issued) != nil || issued.ExpiresAt < 1 {
		return Command{}, ErrAuthority
	}
	return Verify(p, signed, payload, time.UnixMilli(issued.ExpiresAt-1))
}

func repairInputs(ctx context.Context, db *store.DB, in PreparationInputs, c Command) error {
	profile, e := executor.ParseProfile(in.Profile, c.ProfileSHA256)
	if e != nil || profile.MaxRepairs != 1 || (c.Repair != nil && c.Repair.Verification() && !profile.VerificationRepair) {
		return ErrAuthority
	}
	_, _, e = repairPreparation(ctx, db, in.Policy, c)
	return e
}
