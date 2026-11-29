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
//     independent review before the push), and only when the item is the
//     round's only one on that file: items sharing a file are answered as
//     addressed but left unresolved;
//   - not-reproduced otherwise, never resolved: a person decides.
//
// A thread a person replied in gets neither (Triage's participant rule,
// checked on the step's read and again right before each reply and each
// resolution).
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
	read := map[string]externalreview.Thread{}
	for _, t := range threads {
		unresolved[t.ID] = true
		read[t.ID] = t
	}
	owned := map[string]bool{}
	// The step's fence: the same policy, a live unmerged publication, and
	// the pull request open at the expected (chain) head.
	fence := p.fence(cfg, s)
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
		// Until items are declared and reviewed one by one (a follow-up),
		// "addressed" only means the repair changed the item's file. When
		// several items of the round share a path, that does not tell which
		// of them was fixed, so their threads get the addressed reply but are
		// left unresolved for a person.
		perPath := map[string]int{}
		for _, it := range items {
			perPath[it.Path]++
		}
		for _, it := range items {
			if !unresolved[it.Thread] {
				continue
			}
			// A thread a person replied in (on the step's read, before the
			// round or during it) is left to people: no reply, no resolution.
			if !cfg.OwnThread(p.Self, read[it.Thread]) {
				out.PersonJoined++
				continue
			}
			reply := store.ExternalReviewReply{PublicationID: s.PublicationID, ThreadID: it.Thread}
			var body string
			var ok bool
			if slices.Contains(changed, it.Path) {
				body, ok = externalreview.AddressedReply(r.ResultHead)
				reply.Kind, reply.RoundID, reply.Resolve = "addressed", r.ID, externalreview.ShouldResolve(cfg, true, "") && perPath[it.Path] == 1
			} else {
				body, ok = externalreview.NotApplicableReply(externalreview.CodeNotReproduced)
				reply.Kind, reply.Code, reply.Resolve = "not-applicable", externalreview.CodeNotReproduced, false
			}
			if !ok {
				return nil, ErrPlanner
			}
			reply.BodySHA256 = authority.Digest([]byte(body))
			if e := p.replyOnce(ctx, cfg, s, fence, reply, body, out); e != nil {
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
// again or resolved. Right before the reply and before the resolution, the
// thread is re-read (ownThread): one a person joined meanwhile gets neither,
// and the re-check repeats inside the write fence.
func (p Planner) replyOnce(ctx context.Context, cfg externalreview.Config, s Subject, fence externalreview.WriteFence, reply store.ExternalReviewReply, body string, out *Outcome) error {
	fence = p.threadFence(fence, cfg, s, reply.ThreadID)
	if !p.ownThread(ctx, cfg, s, reply.ThreadID) {
		out.PersonJoined++
		return nil
	}
	created, e := p.DB.BeginExternalReviewReply(ctx, reply)
	if e != nil {
		return ErrPlanner
	}
	if !created {
		return nil
	}
	state, comment := sentReply(p.Forge.Reply(ctx, fence, reply.ThreadID, body))
	cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
	e = p.DB.FinishExternalReviewReply(cleanup, reply.PublicationID, reply.ThreadID, state, comment)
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
	if !p.ownThread(ctx, cfg, s, reply.ThreadID) {
		out.PersonJoined++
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
