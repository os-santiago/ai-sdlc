package externalreviewflow

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publication"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// replyAddressed answers the items of every pushed round of the publication
// whose thread is still unresolved, at most once per thread (journal, intent
// first):
//   - addressed, then resolved, when the round's generator declared the item
//     addressed, the independent review of the repaired candidate approved
//     it (roundApproved), and the repaired candidate changed the item's file
//     (roundChanges): the two model judgements never decide alone. The
//     candidate as a whole also passed fresh verification and that review
//     before the push;
//   - not-reproduced otherwise (not declared, not approved, or its file
//     untouched), never resolved: a person decides.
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
		// The round's evidence is read only when one of its threads is
		// still unresolved.
		if !slices.ContainsFunc(items, func(it externalreview.Item) bool { return unresolved[it.Thread] }) {
			continue
		}
		approvedItems := p.roundApproved
		if p.Approved != nil {
			approvedItems = p.Approved
		}
		approved, e := approvedItems(ctx, r, items)
		if e != nil {
			return nil, ErrPlanner
		}
		// The deterministic condition next to the two model judgements:
		// the repaired candidate changed the item's file.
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
			// A thread a person replied in (on the step's read, before the
			// round or during it) is left to people: no reply, no resolution.
			if !cfg.OwnThread(p.Self, read[it.Thread]) {
				out.PersonJoined++
				continue
			}
			reply := store.ExternalReviewReply{PublicationID: s.PublicationID, ThreadID: it.Thread}
			var body string
			var ok bool
			if approved[it.Thread] && slices.Contains(changed, it.Path) {
				body, ok = externalreview.AddressedReply(r.ResultHead)
				reply.Kind, reply.RoundID, reply.Resolve = "addressed", r.ID, externalreview.ShouldResolve(cfg, true, "")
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

// roundApproved returns the items of a pushed round that are both declared
// by its generator and approved by the independent review of its repaired
// candidate. The evidence is the round's republication command and the
// passed review of the round's own child that the command binds by digest:
//   - the command names the child, this round and its items' digest;
//   - its review digest is the digest of the proof read;
//   - the proof approves the child, and its per-item section reviews exactly
//     these items (externalreview.ItemReview.Binds), with the approved IDs a
//     subset of the declared ones.
//
// No ID read here ever reaches a reply: an ID only selects which template a
// round's own item gets. A proof without a per-item section (a round pushed
// before per-item review) approves no item; any other mismatch stops the
// step.
func (p Planner) roundApproved(ctx context.Context, r store.ExternalReviewRoundRecord, items []externalreview.Item) (map[string]bool, error) {
	evidence, e := p.DB.ExternalReviewRoundReview(ctx, r.ID)
	if e != nil {
		return nil, ErrPlanner
	}
	// Both documents are decoded strictly: the signed publication command
	// and the persisted v1 review proof schema, no unknown or repeated key.
	var command publication.Command
	if authority.DecodeStrict(evidence.Publication, &command) != nil || command.CandidateID != evidence.ChildCandidateID || command.ExternalReview == nil ||
		command.ExternalReview.RoundID != r.ID || command.ExternalReview.FeedbackSHA256 != r.FeedbackSHA256 || command.IndependentReviewSHA256 != authority.Digest(evidence.Proof) {
		return nil, ErrPlanner
	}
	var proof struct {
		Version               string                     `json:"version"`
		ReviewID              string                     `json:"reviewID"`
		VerificationID        string                     `json:"verificationID"`
		CandidateID           string                     `json:"candidateID"`
		BehaviorSHA256        string                     `json:"behaviorSHA256"`
		ProfileSHA256         string                     `json:"profileSHA256"`
		ConfigurationSHA256   string                     `json:"configurationSHA256"`
		AssignmentSHA256      string                     `json:"assignmentSHA256"`
		CandidateTreeSHA256   string                     `json:"candidateTreeSHA256"`
		ModelEvidenceSHA256   string                     `json:"modelEvidenceSHA256"`
		Verdict               string                     `json:"verdict"`
		SourceUnchanged       bool                       `json:"sourceUnchanged"`
		PublicationAuthorized bool                       `json:"publicationAuthorized"`
		ExternalReview        *externalreview.ItemReview `json:"externalReview,omitempty"`
	}
	if authority.DecodeStrict(evidence.Proof, &proof) != nil || proof.Version != "ai-sdlc.independent-review-proof/v1" || proof.Verdict != "approve" ||
		proof.CandidateID != evidence.ChildCandidateID || proof.VerificationID != command.VerificationID || proof.PublicationAuthorized {
		return nil, ErrPlanner
	}
	if proof.ExternalReview == nil {
		return map[string]bool{}, nil
	}
	approved, e := proof.ExternalReview.ApprovedSet(items)
	if e != nil {
		return nil, ErrPlanner
	}
	return approved, nil
}

// replyOnce posts one template reply, and the resolution it allows, through
// the journal: the insert decides (a thread with any row is never answered
// again), the outcome is recorded once, and an uncertain reply is never sent
// again or resolved. Right before the reply and before the resolution, the
// thread is re-read (ownThread): one a person joined meanwhile gets neither,
// and the re-check repeats inside the write fence. A thread already answered
// is not replied to again, but the resolution its sent reply allows is
// resumed when an earlier step's resolution intent was never recorded (issue
// #1766): the store's begin admits only a sent, resolvable reply with no
// resolution row, so a resolution is still begun at most once.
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
		// The thread was re-read just above, right before this resolution.
		return p.resolveOnce(ctx, cfg, s, fence, reply, out, true)
	}
	state, comment := sentReply(p.Forge.Reply(ctx, p.intentFence(fence, reply.PublicationID, reply.ThreadID, false), reply.ThreadID, body))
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
	return p.resolveOnce(ctx, cfg, s, fence, reply, out, false)
}

// resolveOnce resolves the thread of a sent reply the policy allows to
// resolve, through the journal and the intent fence (issue #1761): the
// resolution intent is begun (its age bound starts there), the thread is
// resolved only while that intent is live, and the outcome is recorded once.
// resumed is a later step's attempt for a reply sent earlier: the store's
// begin then decides quietly (false when the reply was not sent, is not
// resolvable, or already has a resolution row), and the thread was re-read by
// the caller right before it.
func (p Planner) resolveOnce(ctx context.Context, cfg externalreview.Config, s Subject, fence externalreview.WriteFence, reply store.ExternalReviewReply, out *Outcome, resumed bool) error {
	if !reply.Resolve {
		return nil
	}
	if !resumed && !p.ownThread(ctx, cfg, s, reply.ThreadID) {
		out.PersonJoined++
		return nil
	}
	ok, e := p.DB.BeginExternalReviewResolve(ctx, reply.PublicationID, reply.ThreadID)
	if e != nil || (!ok && !resumed) {
		return ErrPlanner
	}
	if !ok {
		return nil
	}
	resolved := "resolved"
	if p.Forge.Resolve(ctx, p.intentFence(fence, reply.PublicationID, reply.ThreadID, true), reply.ThreadID) != nil {
		resolved = "uncertain"
	}
	cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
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
