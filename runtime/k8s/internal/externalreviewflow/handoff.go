package externalreviewflow

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/delivery"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// IdentityLoader returns the current policy and the release manager's
// signing identity.
type IdentityLoader func() (authority.Policy, authority.Identity, error)

// MaxHandoffLifetime bounds the signed derivation command (the round's
// deadline bounds it too).
const MaxHandoffLifetime = 15 * time.Minute

// record journals the round the planner authorized: its lineage, sanitized
// items and deadline. Recording spends the round from the budget.
func (p Planner) record(ctx context.Context, l externalreview.Lineage, items []externalreview.Item) error {
	encoded, e := externalreview.EncodeItems(items)
	if e != nil {
		return ErrPlanner
	}
	raw, _ := json.Marshal(l)
	if p.DB.PlanExternalReviewRound(ctx, store.ExternalReviewRound{ID: l.ID(), PublicationID: l.PublicationID, Round: l.Round, Lineage: raw, Items: encoded,
		LineageSHA256: authority.Digest(raw), FeedbackSHA256: authority.Digest(encoded), DeadlineAt: time.UnixMilli(l.DeadlineAt)}) != nil {
		return ErrPlanner
	}
	return nil
}

// HandOff is the shared handoff of a planned round, used by this package's
// planner (handoff) and by cifailureflow: a CI-failure round is recorded by
// store.PlanCIFailureRound instead, but derives identically, so it is signed
// and queued here. records are the publication's rounds in round order.
func HandOff(ctx context.Context, db *store.DB, identity IdentityLoader, now func() time.Time, s Subject, records []store.ExternalRepairRound, round store.ExternalRepairRound) error {
	return Planner{DB: db, Identity: identity, Now: now}.handoff(ctx, s, records, round)
}

// handoff signs the derivation command of a planned round that was not
// handed off yet and appends it to the outbox in the transaction that marks
// the round handed off, so a round is handed off at most once and a round
// recorded just before a crash is handed off with its recorded lineage.
func (p Planner) handoff(ctx context.Context, s Subject, records []store.ExternalRepairRound, round store.ExternalRepairRound) error {
	var l externalreview.Lineage
	if authority.DecodeStrict(round.Lineage, &l) != nil || l.ID() != round.ID || l.PublicationID != s.PublicationID || l.Round != round.Round ||
		l.ParentCandidateID != s.CandidateID || authority.Digest(round.Items) != l.FeedbackSHA256 || round.HandoffID != "" || round.State != "planned" {
		return ErrPlanner
	}
	// Round 1 starts from the published candidate; a later round from the
	// previous round's pushed, repaired candidate.
	start := s.CandidateID
	if l.Round > 1 {
		previous := records[l.Round-2]
		if previous.Round != l.Round-1 || previous.State != "pushed" || previous.ResultHead != l.ParentHeadSHA || previous.RepublishedCandidateID == "" {
			return ErrPlanner
		}
		start = previous.RepublishedCandidateID
	}
	published, e := p.DB.ReadExternalRepairCandidate(ctx, s.CandidateID)
	if e != nil {
		return ErrPlanner
	}
	candidate, e := p.DB.ReadExternalRepairCandidate(ctx, start)
	if e != nil || candidate.WorkItemID != published.WorkItemID || candidate.SourceTreeSHA256 != published.SourceTreeSHA256 {
		return ErrPlanner
	}
	policy, identity, e := p.Identity()
	if e != nil || identity.Role != "release-manager" || policy.Repository != s.Expected.Repository {
		return ErrPlanner
	}
	now := p.now()
	ref := externalreview.Reference{RoundID: l.ID(), PublicationID: l.PublicationID, Round: l.Round, StartCandidateID: start, ParentHeadSHA: l.ParentHeadSHA,
		BaseSHA: l.BaseSHA, FeedbackSHA256: l.FeedbackSHA256, StartTreeSHA256: candidate.CandidateTreeSHA256, OriginalTreeSHA256: candidate.SourceTreeSHA256, DeadlineAt: l.DeadlineAt}
	c := externalreview.Command{Version: externalreview.CommandVersion, Repository: policy.Repository, WorkItemID: published.WorkItemID,
		AuthorityRevision: policy.Revision(), Reference: ref, ExpiresAt: min(l.DeadlineAt, now.Add(MaxHandoffLifetime).UnixMilli())}
	if !ref.Binds(l) {
		return ErrPlanner
	}
	raw, _ := json.Marshal(c)
	signed, e := identity.Seal(policy, c.ID(), externalreview.Operation, raw)
	if e != nil {
		return ErrPlanner
	}
	if _, e = externalreview.VerifyCommand(policy, signed, raw, time.Now()); e != nil {
		return ErrPlanner
	}
	if e = p.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if e := store.HandOffExternalRepairRound(ctx, tx, round.ID, c.ID()); e != nil {
			return e
		}
		latest, key, e := p.Identity()
		if e != nil || latest.Revision() != policy.Revision() || key.KeyID != identity.KeyID {
			return ErrPlanner
		}
		return delivery.Append(ctx, tx, latest, key, c.ID(), externalreview.Operation, raw)
	}); e != nil {
		return ErrPlanner
	}
	return nil
}
