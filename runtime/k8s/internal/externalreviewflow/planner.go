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
// nothing. A thread by a reviewer the policy does not list, and an
// over-limit thread, are never answered or resolved
// (externalreview.Answered). After a push, the items of the pushed round
// are answered first (addressed.go); only addressed threads are resolved
// for a repair.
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

// Threads reads the unresolved threads of the expected pull request,
// re-checks that it is still open at the expected head, and re-reads one
// thread's resolution and comment authors immediately before a reply or a
// resolution (mergegate.Client.UnresolvedThreads, Current and
// ThreadParticipants).
type Threads interface {
	UnresolvedThreads(context.Context, mergegate.Expected) ([]externalreview.Thread, error)
	Current(context.Context, mergegate.Expected) error
	ThreadParticipants(context.Context, mergegate.Expected, string) (externalreview.Thread, bool, error)
}

// Forge writes template replies and resolutions (externalreview.Writer).
// Reply returns the posted comment's node ID.
type Forge interface {
	Reply(context.Context, externalreview.WriteFence, string, string) (string, error)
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
	// PersonJoined counts a pushed round's threads left unanswered and
	// unresolved because a person replied in them.
	PersonJoined int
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
	// Approved, when set, replaces how a pushed round's approved items are
	// read (default: roundApproved, from the round's republication and the
	// independent review of its child candidate).
	Approved func(context.Context, store.ExternalReviewRoundRecord, []externalreview.Item) (map[string]bool, error)
	// Identity signs the derivation command. Without it the planner stops at
	// plan-ready and records no round.
	Identity IdentityLoader
	// Self is ai-sdlc's own forge login (the publication credential's).
	// Its comments count as ai-sdlc's only up to the replies the journal
	// recorded as sent on that thread.
	Self string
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
	// ai-sdlc's own comments are vouched for only by its journal.
	sent, e := p.DB.ExternalReviewSentReplies(ctx, s.PublicationID)
	if e != nil {
		return Outcome{}, ErrPlanner
	}
	for i := range threads {
		threads[i].SelfReplies = sent[threads[i].ID]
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
	items, skipped, e := externalreview.Triage(cfg, s.Scope, p.Self, threads)
	if e != nil {
		return out, ErrPlanner
	}
	out.Items, out.NotApplicable = len(items), len(skipped)
	if e = p.replyNotApplicable(ctx, cfg, s, skipped, &out); e != nil {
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

// fence is the write fence of one step: immediately before each forge write
// it re-reads the policy (still enabled, with the same actors, thread bound
// and resolution setting), re-checks that the publication is still live
// (published for the candidate, no merge attempt in flight or done), and
// that the pull request is still open at the expected head and base.
func (p Planner) fence(cfg externalreview.Config, s Subject) externalreview.WriteFence {
	actors := sortedActors(cfg.Actors)
	return func(ctx context.Context) error {
		if ctx.Err() != nil {
			return errStopped
		}
		current, e := p.Policy()
		if e != nil || !current.Valid() || !current.Enabled || current.ResolveNotApplicable != cfg.ResolveNotApplicable ||
			current.MaxThreads != cfg.MaxThreads || !slices.Equal(sortedActors(current.Actors), actors) {
			return errStopped
		}
		if live, e := p.DB.ExternalReviewPublicationLive(ctx, s.PublicationID, s.CandidateID); e != nil || !live {
			return errStopped
		}
		if p.Threads.Current(ctx, s.Expected) != nil {
			return errStopped
		}
		return nil
	}
}

// ownThread re-reads one thread and the reply journal and applies Triage's
// participant rule (externalreview.Config.OwnThread): the thread is still
// unresolved and every comment is by a listed actor or is one of ai-sdlc's
// own replies the journal recorded as sent. A thread a person joined (a
// maintainer writing "don't merge until Y", even during the round) is never
// answered or resolved.
func (p Planner) ownThread(ctx context.Context, cfg externalreview.Config, s Subject, thread string) bool {
	t, resolved, e := p.Threads.ThreadParticipants(ctx, s.Expected, thread)
	if e != nil || resolved || t.ID != thread {
		return false
	}
	sent, e := p.DB.ExternalReviewSentReplies(ctx, s.PublicationID)
	if e != nil {
		return false
	}
	t.SelfReplies = sent[thread]
	return cfg.OwnThread(p.Self, t)
}

// threadFence is the step's fence for a write on one thread: immediately
// before the write it also re-checks ownThread.
func (p Planner) threadFence(fence externalreview.WriteFence, cfg externalreview.Config, s Subject, thread string) externalreview.WriteFence {
	return func(ctx context.Context) error {
		if e := fence(ctx); e != nil {
			return e
		}
		if !p.ownThread(ctx, cfg, s, thread) {
			return errStopped
		}
		return nil
	}
}

// intentFence adds the journal half of the write fence (issue #1761): the
// thread's reply (or, with resolve, its resolution) is still in an intent
// within its send bound (store.ExternalReviewIntentLive), checked last, right
// before the forge write. A write is never sent for an intent that
// repository quiescence stopped counting.
func (p Planner) intentFence(fence externalreview.WriteFence, publicationID, thread string, resolve bool) externalreview.WriteFence {
	return func(ctx context.Context) error {
		if e := fence(ctx); e != nil {
			return e
		}
		if live, e := p.DB.ExternalReviewIntentLive(ctx, publicationID, thread, resolve); e != nil || !live {
			return errStopped
		}
		return nil
	}
}

func sortedActors(actors []string) []string {
	out := slices.Clone(actors)
	slices.Sort(out)
	return out
}

// replyNotApplicable answers each skipped thread whose code is answered once
// with its template, intent first: the journal's insert decides, so a thread
// with any row is never answered again. With resolution allowed, it then
// resolves each sent reply whose code is resolvable and that has no
// resolution yet, so a thread answered while resolution was off, or whose
// earlier resolution intent failed to record, is resolved by a later step.
// At most MaxThreads threads get a forge write per step; the rest wait for
// the next.
func (p Planner) replyNotApplicable(ctx context.Context, cfg externalreview.Config, s Subject, skipped []externalreview.Skipped, out *Outcome) error {
	fence := p.fence(cfg, s)
	written := 0
	for _, t := range skipped {
		if written >= cfg.MaxThreads {
			break
		}
		if !externalreview.Answered(t.Code) {
			continue
		}
		body, ok := externalreview.NotApplicableReply(t.Code)
		if !ok {
			return ErrPlanner
		}
		resolve := externalreview.ShouldResolve(cfg, false, t.Code)
		created, e := p.DB.BeginExternalReviewReply(ctx, store.ExternalReviewReply{PublicationID: s.PublicationID, ThreadID: t.Thread, Kind: "not-applicable", Code: t.Code, BodySHA256: authority.Digest([]byte(body)), Resolve: resolve})
		if e != nil {
			return ErrPlanner
		}
		wrote := false
		if created {
			wrote = true
			state, comment := sentReply(p.Forge.Reply(ctx, p.intentFence(p.threadFence(fence, cfg, s, t.Thread), s.PublicationID, t.Thread, false), t.Thread, body))
			if p.finish(func(c context.Context) error {
				return p.DB.FinishExternalReviewReply(c, s.PublicationID, t.Thread, state, comment)
			}) != nil {
				return ErrPlanner
			}
			if state != "sent" {
				out.Uncertain++
				written++
				continue
			}
			out.Replied++
		}
		if resolve {
			// False: the reply was not sent (uncertain or still in intent)
			// or the thread already has a resolution row.
			begun, e := p.DB.BeginExternalReviewResolve(ctx, s.PublicationID, t.Thread)
			if e != nil {
				return ErrPlanner
			}
			if begun {
				wrote = true
				resolved := "resolved"
				if p.Forge.Resolve(ctx, p.intentFence(p.threadFence(fence, cfg, s, t.Thread), s.PublicationID, t.Thread, true), t.Thread) != nil {
					resolved = "uncertain"
				}
				if p.finish(func(c context.Context) error {
					return p.DB.FinishExternalReviewResolve(c, s.PublicationID, t.Thread, resolved)
				}) != nil {
					return ErrPlanner
				}
			}
		}
		if wrote {
			written++
		}
	}
	return nil
}

// sentReply maps a forge reply's result to its journal outcome: "sent" with
// the posted comment's ID, or "uncertain" with none (a failed reply, or one
// whose answer named no well-formed comment).
func sentReply(comment string, e error) (string, string) {
	if e != nil || !externalreview.ValidCommentID(comment) {
		return "uncertain", ""
	}
	return "sent", comment
}

// finish records an outcome with its own short deadline, so a cancelled step
// still records what it sent.
func (p Planner) finish(record func(context.Context) error) error {
	ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	return record(ctx)
}
