// Package cifailureflow is the release manager step of CI-failure repair
// (docs/operations/ci-failure-repair.md, issue #966). It runs only when the
// installation policy enables the feature and the merge gate observed a
// required check that failed for good on the expected head; disabled, it
// reads nothing and writes nothing, and the merge controller records the
// required-check-failed stop as before.
//
// The step decides whether one CI-failure repair round may start, from the
// publication's external review repair lineage (one lineage per
// publication: store.ExternalRepairRounds) and the bounded, sanitized
// evidence of the failed checks (cifailure.Build and Items). This stage
// only decides and reports: it records no round, so the merge controller's
// refusal (store.MergeJournal.RefuseMerge) still stops the publication with
// required-check-failed.
package cifailureflow

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/cifailure"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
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
//   - plan-ready: one round may start with the evidence read.
var States = []string{"disabled", "round-open", "budget-exhausted", "lineage-refused", "plan-ready"}

// Planner is the step.
type Planner struct {
	Rounds Rounds
	Policy func() (cifailure.Config, error)
	Checks Checks
	Now    func() time.Time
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
		return Outcome{State: "round-open"}, nil
	}
	prior := []externalreview.Lineage{}
	published, parent := s.Expected.HeadSHA, s.Expected.HeadSHA
	for i, r := range records {
		var l externalreview.Lineage
		if authority.DecodeStrict(r.Lineage, &l) != nil {
			return Outcome{}, ErrPlanner
		}
		l.ResultHeadSHA = r.ResultHead
		prior = append(prior, l)
		if i == 0 {
			published, parent = l.ParentHeadSHA, l.ParentHeadSHA
		}
		if r.ResultHead != "" {
			parent = r.ResultHead
		}
	}
	// An open or failed round ends the budget (externalreview.Authorize),
	// as does a full lineage: decided before any forge read.
	if len(prior) >= externalreview.MaxRoundsLimit || slices.ContainsFunc(records, func(r store.ExternalRepairRound) bool { return r.ResultHead == "" }) {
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
	out.State = "plan-ready"
	return out, nil
}
