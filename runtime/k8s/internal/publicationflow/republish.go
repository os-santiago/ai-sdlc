package publicationflow

import (
	"context"
	"errors"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publication"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verificationflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// Republisher fast-forwards an existing pull request branch from parent to
// commit. It must call the fence exactly as publication.Writer does: once
// with the request digest before the write is attempted (the journal records
// the intent) and once more immediately before the write is sent. It returns
// ErrRepublishNotSent, wrapped or not, only when no write was sent: before
// the second fence call, or because that call refused.
type Republisher interface {
	FastForward(ctx context.Context, fence publication.WriteFence, branch, parent, commit string) error
}

// ErrRepublishNotSent: the republisher returned before its pre-send fence
// passed (the branch had moved, the policy was disabled, or the second fence
// call refused), so the fast-forward was never sent.
var ErrRepublishNotSent = errors.New("republish not sent")

// ForgeRepublisher adapts externalreview.Writer to the publication journal's
// two-call fence. Its only write is the conditional, forward-only ref update
// (GraphQL updateRefs with beforeOid and force false). Enabled re-reads the
// installed external review policy; a disabled (or unreadable) policy stops
// the republish before the write.
type ForgeRepublisher struct {
	Writer  FastForwarder
	Enabled func() bool
}

// FastForwarder is externalreview.Writer's conditional ref update.
type FastForwarder interface {
	FastForward(ctx context.Context, fence externalreview.WriteFence, branch, parent, commit string) error
}

func (f ForgeRepublisher) FastForward(ctx context.Context, fence publication.WriteFence, branch, parent, commit string) error {
	digest := publication.RepublishDigest(branch, parent, commit)
	if f.Writer == nil || f.Enabled == nil || fence == nil || digest == "" {
		return publication.ErrPublication
	}
	// First call: the journal records the intent with the request digest.
	if fence(ctx, digest) != nil {
		return publication.ErrPublication
	}
	// sent becomes true only once the second fence call has passed: a
	// refusal there means the write was never sent.
	sent := false
	e := f.Writer.FastForward(ctx, func(ctx context.Context) error {
		if !f.Enabled() {
			return publication.ErrPublication
		}
		// Second call: immediately before the write.
		if e := fence(ctx, digest); e != nil {
			return e
		}
		sent = true
		return nil
	}, branch, parent, commit)
	if e != nil && !sent {
		return errors.Join(ErrRepublishNotSent, e)
	}
	return e
}

// republishAuthority re-reads everything a republish depends on besides the
// signed proof chain: the live round that derived this candidate (planned,
// handed off, before its deadline, no merge sent), its lineage, the original
// publication (re-verified with the current issue, policy and review
// configuration) and the head the repaired commit fast-forwards from. The
// repaired candidate must belong to the original's work item, issue and base
// and have passed review under the same reviewer profile.
func republishAuthority(ctx context.Context, db *store.DB, policy verificationflow.PolicyLoader, review ReviewLoader, c publication.Command) (store.ExternalRepublishTarget, error) {
	deny := func() (store.ExternalRepublishTarget, error) {
		return store.ExternalRepublishTarget{}, publication.ErrPublication
	}
	ref := c.ExternalReview
	if ref == nil || !ref.Valid() {
		return deny()
	}
	t, e := db.ReadExternalRepublishTarget(ctx, ref.RoundID, c.CandidateID)
	if e != nil {
		return deny()
	}
	var lineage externalreview.Lineage
	if authority.DecodeStrict(t.Lineage, &lineage) != nil || !ref.Binds(lineage) || t.PublicationID != ref.PublicationID || t.Round != ref.Round ||
		t.StartCandidateID != ref.StartCandidateID || t.ParentHeadSHA != ref.ParentHeadSHA || t.DeadlineAt.UnixMilli() != ref.DeadlineAt {
		return deny()
	}
	original, _, e := CurrentPublishedProof(ctx, db, policy, review, ref.PublicationID)
	if e != nil || original.ExternalReview != nil || original.CandidateID != lineage.ParentCandidateID || original.WorkItemID != c.WorkItemID ||
		original.Repository != c.Repository || original.IssueNumber != c.IssueNumber || original.SourceSHA != c.SourceSHA ||
		original.ReviewerProfileSHA256 != c.ReviewerProfileSHA256 || original.AuthorityRevision != c.AuthorityRevision {
		return deny()
	}
	return t, nil
}

// roundUnchanged re-reads the republish target (read) and refuses unless it
// is still exactly target: the same live round, publication, start, branch,
// pull request, parent head and deadline.
func roundUnchanged(ctx context.Context, read func(context.Context) (store.ExternalRepublishTarget, error), target store.ExternalRepublishTarget) error {
	latest, e := read(ctx)
	if e != nil || !sameTarget(latest, target) {
		return publication.ErrPublication
	}
	return nil
}

func sameTarget(a, b store.ExternalRepublishTarget) bool {
	return a.RoundID == b.RoundID && a.PublicationID == b.PublicationID && a.Round == b.Round && a.StartCandidateID == b.StartCandidateID &&
		a.Branch == b.Branch && a.PullRequest == b.PullRequest && a.ParentHeadSHA == b.ParentHeadSHA && a.DeadlineAt.Equal(b.DeadlineAt)
}

// republishScope applies externalreview.CheckDelta to the files the repaired
// candidate changes relative to the candidate it started from (whose tree is
// the tree of the head it fast-forwards from), under the manifest of the
// policy that authorized the command: publication.allow and deny rules, the
// repository automation deny, and no harness or dependency file.
func republishScope(ctx context.Context, db *store.DB, projectSHA256 string, c publication.Command, record store.VerificationCandidate) error {
	ref := c.ExternalReview
	manifest, ok := project.Bound(c.Repository, projectSHA256)
	if ref == nil || !ok {
		return publication.ErrPublication
	}
	start, e := db.ReadPublicationCandidate(ctx, ref.StartCandidateID)
	if e != nil || start.WorkItem != record.WorkItem || start.Record.CandidateTreeSHA256 != ref.StartTreeSHA256 || start.Record.SourceTreeSHA256 != ref.OriginalTreeSHA256 ||
		record.Record.SourceTreeSHA256 != ref.OriginalTreeSHA256 || workspacebundle.Digest(start.Delta) != start.Record.DeltaSHA256 || workspacebundle.Digest(record.Delta) != record.Record.DeltaSHA256 {
		return publication.ErrPublication
	}
	before, e := candidate.Decode(start.Delta)
	if e != nil {
		return publication.ErrPublication
	}
	after, e := candidate.Decode(record.Delta)
	if e != nil {
		return publication.ErrPublication
	}
	return republishDelta(externalreview.ManifestScope{Manifest: manifest}, before, after)
}

// republishDelta applies externalreview.CheckDelta to the files after
// changes relative to before (both cumulative against the original source).
func republishDelta(scope externalreview.Scope, before, after candidate.Delta) error {
	changed, e := externalreview.ChangedPaths(before, after)
	if e != nil {
		return publication.ErrPublication
	}
	return externalreview.CheckDelta(scope, changed)
}
