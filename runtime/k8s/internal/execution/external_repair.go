package execution

import (
	"context"
	"encoding/json"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// externalRepairPreparation binds an external review repair child to the
// round and start candidate the orchestrator derived it from: the round's
// sanitized items (never raw review text), its lineage, and the captured
// start candidate whose signed generation the child copies with only the
// attempt, the expiry and the reference changed.
func externalRepairPreparation(ctx context.Context, db *store.DB, p authority.Policy, c Command) (externalreview.Assignment, store.VerificationCandidate, error) {
	deny := func() (externalreview.Assignment, store.VerificationCandidate, error) {
		return externalreview.Assignment{}, store.VerificationCandidate{}, ErrAuthority
	}
	r := c.ExternalReview
	if r == nil || c.Repair != nil || c.Attempt < 2 {
		return deny()
	}
	raw, _ := json.Marshal(c)
	a, start, e := db.ReadExternalRepairPreparation(ctx, c.ID(), raw)
	if e != nil || !a.Valid() || a.Lineage.ID() != r.RoundID || !r.Binds(a.Lineage) || start.Record.RequestID != r.StartCandidateID ||
		start.WorkItem != c.WorkItemID || start.Record.CandidateTreeSHA256 != r.StartTreeSHA256 || start.Record.SourceTreeSHA256 != r.OriginalTreeSHA256 ||
		start.Record.SourceSHA != c.SourceSHA || workspacebundle.Digest(start.Delta) != start.Record.DeltaSHA256 {
		return deny()
	}
	var receipt authority.Receipt
	if authority.DecodeStrict(start.Receipt, &receipt) != nil {
		return deny()
	}
	// The start generation's own command has long expired; its signature and
	// shape are checked without its lifetime, and every field the child
	// copies must be equal.
	var original Command
	if authority.DecodeStrict(start.Payload, &original) != nil || original.ID() != r.StartCandidateID || receipt.ID != original.ID() ||
		p.VerifyReceipt(receipt, "worker", "execute-work", start.Payload) != nil || original.Attempt != c.Attempt-1 {
		return deny()
	}
	expected := original
	expected.Attempt, expected.Repair, expected.ExternalReview, expected.ExpiresAt = c.Attempt, nil, r, c.ExpiresAt
	if expected.ID() != c.ID() || time.UnixMilli(c.ExpiresAt).After(time.UnixMilli(r.DeadlineAt)) {
		return deny()
	}
	return a, start, nil
}

// externalRepairDelta enforces, independent of the prompt, the files an
// external review repair may change relative to the tree it started from:
// externalreview.CheckDelta over the manifest the authorizing policy binds.
func externalRepairDelta(repository, projectSHA256 string, start, result workspacebundle.Bundle) error {
	manifest, ok := project.Bound(repository, projectSHA256)
	if !ok {
		return ErrAuthority
	}
	if externalreview.CheckDelta(externalreview.ManifestScope{Manifest: manifest}, changedPaths(start, result)) != nil {
		return ErrAuthority
	}
	return nil
}

// changedPaths lists every path whose presence, mode or content differs.
func changedPaths(before, after workspacebundle.Bundle) []string {
	old := map[string]workspacebundle.File{}
	for _, f := range before.Files {
		old[f.Path] = f
	}
	changed := []string{}
	seen := map[string]bool{}
	for _, f := range after.Files {
		seen[f.Path] = true
		if o, ok := old[f.Path]; !ok || o.Mode != f.Mode || string(o.Data) != string(f.Data) {
			changed = append(changed, f.Path)
		}
	}
	for _, f := range before.Files {
		if !seen[f.Path] {
			changed = append(changed, f.Path)
		}
	}
	return changed
}
