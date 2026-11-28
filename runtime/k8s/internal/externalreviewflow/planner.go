// Package externalreviewflow is the release manager step of external review
// repair. It runs only when the installation policy enables the feature;
// disabled, it reads nothing beyond the merge gate and writes nothing.
//
// It plans and hands off: it reads the unresolved threads of a published
// pull request the merge gate holds on review threads, triages them against
// the reviewed policy and manifest scope, and answers each thread judged not
// applicable with its fixed template reply, at most once per thread (store
// journal, intent first). It then checks the repair budget and lineage. Only
// a round that passes them (plan-ready) is recorded, which spends it from the
// publication's budget, and handed to the orchestrator as a signed
// derivation command (handoff.go); every other outcome records no round. A
// planner without a signing identity stops at plan-ready and records
// nothing.
package externalreviewflow

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

var (
	ErrPlanner = errors.New("external review planner refused")
	errStopped = errors.New("external review authority changed")
)

// Threads reads the unresolved threads of the expected pull request
// (mergegate.Client.UnresolvedThreads).
type Threads interface {
	UnresolvedThreads(context.Context, mergegate.Expected) ([]externalreview.Thread, error)
}

// Forge writes template replies and resolutions (externalreview.Writer).
type Forge interface {
	Reply(context.Context, externalreview.WriteFence, string, string) error
	Resolve(context.Context, externalreview.WriteFence, string) error
}

// Subject is the published pull request the merge gate holds.
type Subject struct {
	PublicationID, CandidateID string
	Expected                   mergegate.Expected
	Scope                      externalreview.Scope
}

// Outcome is the bounded result of one step, for the log.
type Outcome struct {
	// State is one of States.
	State                         string
	Items, NotApplicable, Replied int
	Uncertain                     int
	// Resolved counts threads resolved after an addressed reply.
	Resolved int
}

// States is the closed set of Outcome states.
var States = []string{"disabled", "no-threads", "addressed", "plan-ready", "derived", "repair-in-progress", "budget-exhausted", "lineage-refused", "not-applicable-only"}

// Planner is the step. Policy is re-read before every forge write.
type Planner struct {
	DB      *store.DB
	Policy  func() (externalreview.Config, error)
	Threads Threads
	Forge   Forge
	Now     func() time.Time
	// Changes, when set, replaces how the files a pushed round changed are
	// read (default: the round's start and repaired candidates' deltas).
	Changes func(context.Context, string) ([]string, error)
	// Identity signs the derivation command. Without it the planner stops at
	// plan-ready and records no round.
	Identity IdentityLoader
}

func (p Planner) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// Step plans one publication. It returns "disabled" without any read or
// write when the policy is off.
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
	if p.DB == nil || p.Threads == nil || p.Forge == nil || s.Scope == nil {
		return Outcome{}, ErrPlanner
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	threads, e := p.Threads.UnresolvedThreads(ctx, s.Expected)
	if e != nil {
		return Outcome{}, ErrPlanner
	}
	if len(threads) == 0 {
		return Outcome{State: "no-threads"}, nil
	}
	// Threads of a pushed round are answered first (addressed or
	// not-reproduced); threads any live round owns never reach triage.
	var out Outcome
	open := false
	owned, e := p.replyAddressed(ctx, cfg, s, threads, &out, &open)
	if e != nil {
		return out, e
	}
	// A new slice: the reader's slice is never modified.
	threads = slices.DeleteFunc(slices.Clone(threads), func(t externalreview.Thread) bool { return owned[t.ID] })
	if len(threads) == 0 && open {
		// Only the open round's threads remain: hand it off if it was not
		// yet, or report it in progress.
		out.State, e = p.authorize(ctx, cfg, s, nil)
		return out, e
	}
	if len(threads) == 0 {
		out.State = "no-threads"
		if out.Replied+out.Uncertain > 0 {
			out.State = "addressed"
		}
		return out, nil
	}
	items, skipped, e := externalreview.Triage(cfg, s.Scope, threads)
	if e != nil {
		return out, ErrPlanner
	}
	out.Items, out.NotApplicable = len(items), len(skipped)
	if e = p.replyNotApplicable(ctx, cfg, s.PublicationID, skipped, &out); e != nil {
		return out, e
	}
	if len(items) == 0 {
		out.State = "not-applicable-only"
		return out, nil
	}
	out.State, e = p.authorize(ctx, cfg, s, items)
	return out, e
}

// authorize decides the publication's next round from its recorded rounds.
// An open round is handed off if it was not yet (repair-in-progress
// otherwise); a new round that passes the budget and lineage is recorded and
// handed off (derived), or only reported (plan-ready) without an identity.
func (p Planner) authorize(ctx context.Context, cfg externalreview.Config, s Subject, items []externalreview.Item) (string, error) {
	if p.DB.ExpireExternalReviewRounds(ctx) != nil {
		return "", ErrPlanner
	}
	records, e := p.DB.ExternalRepairRounds(ctx, s.PublicationID)
	if e != nil {
		return "", ErrPlanner
	}
	if n := len(records); n > 0 && records[n-1].State == "planned" {
		if records[n-1].HandoffID != "" || p.Identity == nil {
			return "repair-in-progress", nil
		}
		if e = p.handoff(ctx, s, records, records[n-1]); e != nil {
			return "", e
		}
		return "derived", nil
	}
	prior := []externalreview.Lineage{}
	// The original published head is round 1's parent; once a round pushed,
	// the pull request head is the chain head, never the published one.
	published, parent := s.Expected.HeadSHA, s.Expected.HeadSHA
	for i, r := range records {
		var l externalreview.Lineage
		if authority.DecodeStrict(r.Lineage, &l) != nil {
			return "", ErrPlanner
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
	digest, e := externalreview.FeedbackDigest(items)
	if e != nil {
		return "", ErrPlanner
	}
	now := p.now()
	next := externalreview.Lineage{Version: externalreview.LineageVersion, PublicationID: s.PublicationID, ParentCandidateID: s.CandidateID,
		Round: len(prior) + 1, BaseSHA: s.Expected.BaseSHA, ParentHeadSHA: parent, FeedbackSHA256: digest,
		StartedAt: now.UnixMilli(), DeadlineAt: now.Add(time.Duration(cfg.DeadlineSeconds) * time.Second).UnixMilli()}
	switch e = externalreview.Authorize(cfg, published, prior, next, now); {
	case errors.Is(e, externalreview.ErrBudget):
		return "budget-exhausted", nil
	case e != nil:
		return "lineage-refused", nil
	}
	// The observed pull request head must be the chain head.
	if s.Expected.HeadSHA != parent {
		return "lineage-refused", nil
	}
	if p.Identity == nil {
		return "plan-ready", nil
	}
	if e = p.record(ctx, next, items); e != nil {
		return "", e
	}
	if records, e = p.DB.ExternalRepairRounds(ctx, s.PublicationID); e != nil || len(records) != next.Round || records[next.Round-1].ID != next.ID() {
		return "", ErrPlanner
	}
	if e = p.handoff(ctx, s, records, records[next.Round-1]); e != nil {
		return "", e
	}
	return "derived", nil
}

// replyNotApplicable answers each skipped thread once with its template,
// intent first: the journal's insert decides, so a thread with any row is
// never answered again. At most MaxThreads replies are sent per step; the
// rest wait for the next.
func (p Planner) replyNotApplicable(ctx context.Context, cfg externalreview.Config, publicationID string, skipped []externalreview.Skipped, out *Outcome) error {
	if len(skipped) == 0 {
		return nil
	}
	fence := func(ctx context.Context) error {
		current, e := p.Policy()
		if e != nil || !current.Enabled || current.ResolveNotApplicable != cfg.ResolveNotApplicable || ctx.Err() != nil {
			return errStopped
		}
		return nil
	}
	sent := 0
	for _, s := range skipped {
		if sent >= cfg.MaxThreads {
			break
		}
		body, ok := externalreview.NotApplicableReply(s.Code)
		if !ok {
			return ErrPlanner
		}
		resolve := externalreview.ShouldResolve(cfg, false)
		created, e := p.DB.BeginExternalReviewReply(ctx, store.ExternalReviewReply{PublicationID: publicationID, ThreadID: s.Thread, Kind: "not-applicable", Code: s.Code, BodySHA256: authority.Digest([]byte(body)), Resolve: resolve})
		if e != nil {
			return ErrPlanner
		}
		if !created {
			continue
		}
		sent++
		state := "sent"
		if p.Forge.Reply(ctx, fence, s.Thread, body) != nil {
			state = "uncertain"
		}
		cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
		e = p.DB.FinishExternalReviewReply(cleanup, publicationID, s.Thread, state)
		stop()
		if e != nil {
			return ErrPlanner
		}
		if state != "sent" {
			out.Uncertain++
			continue
		}
		out.Replied++
		if !resolve {
			continue
		}
		if ok, e := p.DB.BeginExternalReviewResolve(ctx, publicationID, s.Thread); e != nil || !ok {
			return ErrPlanner
		}
		resolved := "resolved"
		if p.Forge.Resolve(ctx, fence, s.Thread) != nil {
			resolved = "uncertain"
		}
		cleanup, stop = context.WithTimeout(context.Background(), 3*time.Second)
		e = p.DB.FinishExternalReviewResolve(cleanup, publicationID, s.Thread, resolved)
		stop()
		if e != nil {
			return ErrPlanner
		}
	}
	return nil
}
