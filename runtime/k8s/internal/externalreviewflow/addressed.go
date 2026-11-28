package externalreviewflow

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// replyAddressed answers the items of every pushed round of the publication
// whose thread is still unresolved, at most once per thread (journal, intent
// first):
//   - addressed, then resolved, when the pushed repair changed the item's
//     file (the repaired candidate passed fresh verification and an
//     independent review before the push);
//   - not-reproduced otherwise, never resolved: a person decides.
//
// It returns the threads that belong to a planned or pushed round: triage
// skips them, so a thread a round owns never gets a second, different answer
// (a thread a push made outdated is still answered as addressed). open
// reports a planned round.
func (p Planner) replyAddressed(ctx context.Context, cfg externalreview.Config, s Subject, threads []externalreview.Thread, out *Outcome, open *bool) (map[string]bool, error) {
	records, e := p.DB.ExternalReviewRounds(ctx, s.PublicationID)
	if e != nil {
		return nil, ErrPlanner
	}
	unresolved := map[string]bool{}
	for _, t := range threads {
		unresolved[t.ID] = true
	}
	owned := map[string]bool{}
	fence := func(ctx context.Context) error {
		current, e := p.Policy()
		if e != nil || !current.Valid() || !current.Enabled || ctx.Err() != nil {
			return errStopped
		}
		return nil
	}
	for _, r := range records {
		if r.State != "planned" && r.State != "pushed" {
			continue
		}
		var items []externalreview.Item
		if json.Unmarshal(r.Items, &items) != nil {
			return nil, ErrPlanner
		}
		if digest, e := externalreview.FeedbackDigest(items); e != nil || digest != r.FeedbackSHA256 {
			return nil, ErrPlanner
		}
		for _, it := range items {
			owned[it.Thread] = true
		}
		if r.State != "pushed" {
			*open = true
			continue
		}
		// The repair's changes are read only when one of its threads is
		// still unresolved.
		if !slices.ContainsFunc(items, func(it externalreview.Item) bool { return unresolved[it.Thread] }) {
			continue
		}
		changes := p.roundChanges
		if p.Changes != nil {
			changes = p.Changes
		}
		changed, e := changes(ctx, r.ID)
		if e != nil {
			return nil, ErrPlanner
		}
		for _, it := range items {
			if !unresolved[it.Thread] {
				continue
			}
			reply := store.ExternalReviewReply{PublicationID: s.PublicationID, ThreadID: it.Thread}
			var body string
			var ok bool
			if slices.Contains(changed, it.Path) {
				body, ok = externalreview.AddressedReply(r.ResultHead)
				reply.Kind, reply.RoundID, reply.Resolve = "addressed", r.ID, externalreview.ShouldResolve(cfg, true)
			} else {
				body, ok = externalreview.NotApplicableReply(externalreview.CodeNotReproduced)
				reply.Kind, reply.Code, reply.Resolve = "not-applicable", externalreview.CodeNotReproduced, false
			}
			if !ok {
				return nil, ErrPlanner
			}
			reply.BodySHA256 = authority.Digest([]byte(body))
			if e := p.replyOnce(ctx, fence, reply, body, out); e != nil {
				return nil, e
			}
		}
	}
	return owned, nil
}

// roundChanges lists the files a pushed round's repaired candidate changed
// relative to the candidate it started from.
func (p Planner) roundChanges(ctx context.Context, roundID string) ([]string, error) {
	start, child, e := p.DB.ExternalReviewRoundCandidates(ctx, roundID)
	if e != nil {
		return nil, e
	}
	deltas := make([]candidate.Delta, 2)
	for i, id := range []string{start, child} {
		c, e := p.DB.ReadPublicationCandidate(ctx, id)
		if e != nil || workspacebundle.Digest(c.Delta) != c.Record.DeltaSHA256 {
			return nil, ErrPlanner
		}
		if deltas[i], e = candidate.Decode(c.Delta); e != nil {
			return nil, ErrPlanner
		}
	}
	return externalreview.ChangedPaths(deltas[0], deltas[1])
}

// replyOnce posts one template reply, and the resolution it allows, through
// the journal: the insert decides (a thread with any row is never answered
// again), the outcome is recorded once, and an uncertain reply is never sent
// again or resolved.
func (p Planner) replyOnce(ctx context.Context, fence externalreview.WriteFence, reply store.ExternalReviewReply, body string, out *Outcome) error {
	created, e := p.DB.BeginExternalReviewReply(ctx, reply)
	if e != nil {
		return ErrPlanner
	}
	if !created {
		return nil
	}
	state := "sent"
	if p.Forge.Reply(ctx, fence, reply.ThreadID, body) != nil {
		state = "uncertain"
	}
	cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
	e = p.DB.FinishExternalReviewReply(cleanup, reply.PublicationID, reply.ThreadID, state)
	stop()
	if e != nil {
		return ErrPlanner
	}
	if state != "sent" {
		out.Uncertain++
		return nil
	}
	out.Replied++
	if !reply.Resolve {
		return nil
	}
	if ok, e := p.DB.BeginExternalReviewResolve(ctx, reply.PublicationID, reply.ThreadID); e != nil || !ok {
		return ErrPlanner
	}
	resolved := "resolved"
	if p.Forge.Resolve(ctx, fence, reply.ThreadID) != nil {
		resolved = "uncertain"
	}
	cleanup, stop = context.WithTimeout(context.Background(), 3*time.Second)
	e = p.DB.FinishExternalReviewResolve(cleanup, reply.PublicationID, reply.ThreadID, resolved)
	stop()
	if e != nil {
		return ErrPlanner
	}
	if resolved == "resolved" {
		out.Resolved++
	}
	return nil
}
