// Package cifailureflow is the release manager step of CI-failure repair
// (docs/operations/ci-failure-repair.md, issue #964). It runs only when the
// installation policy enables the feature and the merge gate observed a
// required check that failed for good on the expected head; disabled, it
// reads nothing and writes nothing, and the merge controller records the
// required-check-failed stop as before.
//
// The step decides whether the publication's one CI-failure repair round may
// start, from the publication's external review repair lineage (one lineage
// per publication: store.ExternalRepairRounds) and the bounded, sanitized
// evidence of the failed checks (cifailure.Build and Items). A round that
// passes is recorded (store.PlanCIFailureRound, which also refuses a round
// late to a publication that already stopped) and handed to the orchestrator
// as the shared signed derivation command (externalreviewflow.HandOff); the
// merge journal then waits out the round (store.ErrMergeRoundOpen) instead of
// recording the stop. A planner without a signing identity stops at
// plan-ready and records nothing.
package cifailureflow

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/cifailure"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreviewflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

var ErrPlanner = errors.New("ci failure repair planner refused")

// Checks reads the structured evidence of the failed required checks on
// the expected head (mergegate.Client.FailedChecks under the installed
// merge policy).
type Checks interface {
	FailedChecks(context.Context, mergegate.Expected) ([]cifailure.RawCheck, error)
}

// Rounds reads a publication's repair rounds in round order
// (store.DB.ExternalRepairRounds).
type Rounds interface {
	ExternalRepairRounds(context.Context, string) ([]store.ExternalRepairRound, error)
}

// Subject is the published pull request whose required check failed.
type Subject struct {
	PublicationID, CandidateID string
	Expected                   mergegate.Expected
}

// Outcome is the bounded result of one step, for the log and the metric:
// a state of States and evidence counts, never forge text.
type Outcome struct {
	State                          string
	Checks, Annotations, Summaries int
	Truncated                      bool
}

// States is the closed set of Outcome states:
//   - disabled: the policy is off; nothing was read;
//   - round-open: a repair round of the publication is planned and before
//     its deadline (the merge refusal waits for it);
//   - budget-exhausted: the publication already had its CI-failure round,
//     an earlier round ended without a push, or the lineage is full;
//   - lineage-refused: the observed head is not the chain head;
//   - plan-ready: one round may start with the evidence read, but no signing
//     identity is installed, so nothing is recorded;
//   - derived: one round was recorded and handed off (or a round recorded
//     before a crash was handed off now).
var States = []string{"disabled", "round-open", "budget-exhausted", "lineage-refused", "plan-ready", "derived"}

// Planner is the step.
type Planner struct {
	Rounds Rounds
	Policy func() (cifailure.Config, error)
	Checks Checks
	Now    func() time.Time
	// DB journals the round (store.PlanCIFailureRound) and reads it back for
	// the handoff. Together with Identity it is set only when the
	// installation enables the signed derivation (AI_SDLC_EXTERNAL_REVIEW);
	// without either the planner stops at plan-ready and records nothing.
	DB *store.DB
	// Identity signs the derivation command as the release manager
	// (externalreviewflow.HandOff).
	Identity externalreviewflow.IdentityLoader
}

func (p Planner) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// Step decides one publication. It returns "disabled" without any read when
// the policy is off, and refuses (ErrPlanner) an invalid policy, an
// unreadable journal or evidence that cannot be read or bounded.
func (p Planner) Step(ctx context.Context, s Subject) (Outcome, error) {
	if p.Policy == nil {
		return Outcome{}, ErrPlanner
	}
	cfg, e := p.Policy()
	if e != nil || !cfg.Valid() {
		return Outcome{}, ErrPlanner
	}
	if !cfg.Enabled {
		return Outcome{State: "disabled"}, nil
	}
	if p.Rounds == nil || p.Checks == nil {
		return Outcome{}, ErrPlanner
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	records, e := p.Rounds.ExternalRepairRounds(ctx, s.PublicationID)
	if e != nil {
		return Outcome{}, ErrPlanner
	}
	now := p.now()
	if n := len(records); n > 0 && records[n-1].State == "planned" && records[n-1].DeadlineAt.After(now) {
		// A round recorded just before a crash still needs its handoff;
		// anything else planned is in progress. The branch is not
		// kind-gated: a review-kind round recorded before a crash is
		// handed off here too — harmless, since the shared pipeline
		// applies the same validation either way.
		if records[n-1].HandoffID == "" && p.DB != nil && p.Identity != nil {
			if e := p.handoff(ctx, s, records, records[n-1]); e != nil {
				return Outcome{}, e
			}
			return Outcome{State: "derived"}, nil
		}
		return Outcome{State: "round-open"}, nil
	}
	prior := []externalreview.Lineage{}
	published, parent := s.Expected.HeadSHA, s.Expected.HeadSHA
	ciRounds := 0
	for i, r := range records {
		var l externalreview.Lineage
		if authority.DecodeStrict(r.Lineage, &l) != nil {
			return Outcome{}, ErrPlanner
		}
		l.ResultHeadSHA = r.ResultHead
		prior = append(prior, l)
		items, e := externalreview.DecodeItems(r.Items)
		if e != nil {
			return Outcome{}, ErrPlanner
		}
		if externalreview.ItemsKind(items) == "check" {
			ciRounds++
		}
		if i == 0 {
			published, parent = l.ParentHeadSHA, l.ParentHeadSHA
		}
		if r.ResultHead != "" {
			parent = r.ResultHead
		}
	}
	// An open or failed round ends the budget (externalreview.Authorize), as
	// does a full lineage or the publication's one CI-failure round: the item
	// kind discriminates it, decided before any forge read.
	if len(prior) >= externalreview.MaxRoundsLimit || ciRounds > 0 || slices.ContainsFunc(records, func(r store.ExternalRepairRound) bool { return r.ResultHead == "" }) {
		return Outcome{State: "budget-exhausted"}, nil
	}
	raw, e := p.Checks.FailedChecks(ctx, s.Expected)
	if e != nil {
		return Outcome{}, ErrPlanner
	}
	evidence, e := cifailure.Build(raw)
	if e != nil {
		return Outcome{}, ErrPlanner
	}
	items, e := cifailure.Items(evidence)
	if e != nil {
		return Outcome{}, ErrPlanner
	}
	out := Outcome{Checks: len(evidence.Checks), Truncated: evidence.Truncated}
	out.Annotations, out.Summaries = evidence.Counts()
	digest, e := externalreview.FeedbackDigest(items)
	if e != nil {
		return Outcome{}, ErrPlanner
	}
	next := externalreview.Lineage{Version: externalreview.LineageVersion, PublicationID: s.PublicationID, ParentCandidateID: s.CandidateID,
		Round: len(prior) + 1, BaseSHA: s.Expected.BaseSHA, ParentHeadSHA: parent, FeedbackSHA256: digest,
		StartedAt: now.UnixMilli(), DeadlineAt: now.Add(time.Duration(cfg.DeadlineSeconds) * time.Second).UnixMilli()}
	switch e = externalreview.AuthorizeChain(externalreview.MaxRoundsLimit, cfg.DeadlineSeconds, published, prior, next, now); {
	case errors.Is(e, externalreview.ErrBudget):
		out.State = "budget-exhausted"
		return out, nil
	case e != nil:
		out.State = "lineage-refused"
		return out, nil
	}
	// The observed pull request head must be the chain head.
	if s.Expected.HeadSHA != parent {
		out.State = "lineage-refused"
		return out, nil
	}
	if p.DB == nil || p.Identity == nil {
		out.State = "plan-ready"
		return out, nil
	}
	if e = p.record(ctx, next, items); e != nil {
		return Outcome{}, e
	}
	if records, e = p.DB.ExternalRepairRounds(ctx, s.PublicationID); e != nil || len(records) != next.Round || records[next.Round-1].ID != next.ID() {
		return Outcome{}, ErrPlanner
	}
	if e = p.handoff(ctx, s, records, records[next.Round-1]); e != nil {
		return Outcome{}, e
	}
	out.State = "derived"
	return out, nil
}

// record journals the authorized round: its lineage, sanitized items and
// deadline. Recording spends the publication's one CI-failure round from the
// budget; the journal refuses it when the publication is already over
// (store.PlanCIFailureRound).
func (p Planner) record(ctx context.Context, l externalreview.Lineage, items []externalreview.Item) error {
	encoded, e := externalreview.EncodeItems(items)
	if e != nil {
		return ErrPlanner
	}
	raw, _ := json.Marshal(l)
	if p.DB.PlanCIFailureRound(ctx, store.ExternalReviewRound{ID: l.ID(), PublicationID: l.PublicationID, Round: l.Round, Lineage: raw, Items: encoded,
		LineageSHA256: authority.Digest(raw), FeedbackSHA256: authority.Digest(encoded), DeadlineAt: time.UnixMilli(l.DeadlineAt)}) != nil {
		return ErrPlanner
	}
	return nil
}

// handoff signs the derivation command of a planned round through the shared
// external review repair pipeline (externalreviewflow.HandOff).
func (p Planner) handoff(ctx context.Context, s Subject, records []store.ExternalRepairRound, round store.ExternalRepairRound) error {
	subject := externalreviewflow.Subject{PublicationID: s.PublicationID, CandidateID: s.CandidateID, Expected: s.Expected}
	if e := externalreviewflow.HandOff(ctx, p.DB, p.Identity, p.now, subject, records, round); e != nil {
		return ErrPlanner
	}
	return nil
}
