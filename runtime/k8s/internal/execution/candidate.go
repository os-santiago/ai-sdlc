package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// CaptureCandidate preserves one bounded unvalidated delta. It does not accept
// generated code, complete an attempt, or grant publication/release authority.
// Zero changes and zero confirmed model calls are not successful captures.
func (l *Lifecycle) CaptureCandidate(ctx context.Context, exported []byte) (record store.CandidateRecord, err error) {
	if l == nil || !l.mu.TryLock() {
		return record, ErrAuthority
	}
	defer l.mu.Unlock()
	if l.stopped || l.captured || l.model == nil {
		return record, ErrAuthority
	}
	ctx, cancel := context.WithDeadline(ctx, l.durable.Claim.Until)
	defer cancel()
	ctx, bound := context.WithTimeout(ctx, 20*time.Second)
	defer bound()
	defer func() {
		if recover() != nil {
			err = ErrAuthority
		}
		if err != nil {
			record = store.CandidateRecord{}
			l.stopped = true
			stopLifecycleClaim(l.db, l.durable.Claim)
		}
	}()
	if len(exported) < 1 || len(exported) > workspacebundle.MaxWireBytes {
		return record, ErrAuthority
	}
	raw := bytes.Clone(exported)
	_, phase, err := l.proofPhase(ctx)
	if err != nil || phase != "export-ready" {
		return record, ErrAuthority
	}
	// Repairs export a cumulative delta against the original repository tree,
	// although the agent's workspace started from the rejected candidate.
	source, err := workspacebundle.Decode(l.prepared.originalSource)
	if err != nil {
		return record, ErrAuthority
	}
	result, err := workspacebundle.Decode(raw)
	if err != nil {
		return record, ErrAuthority
	}
	assignment, err := executor.ParseAssignment(l.prepared.assignment, workspacebundle.Digest(l.prepared.assignment), time.Now())
	if err != nil {
		return record, ErrAuthority
	}
	if assignment.Repair != nil {
		tree, e := result.TreeDigest()
		if e != nil || tree == assignment.Repair.Reference.ParentTreeSHA256 {
			return record, ErrAuthority
		}
	}
	var declaration *store.ExternalReviewDeclaration
	if assignment.ExternalReview != nil {
		// An external review repair must change the tree it started from,
		// and only files the publication allows outside the test harness
		// (externalreview.CheckDelta, enforced here independent of the
		// prompt and again before the push).
		start, e := workspacebundle.Decode(l.prepared.source)
		if e != nil {
			return record, ErrAuthority
		}
		// The generator's declaration of the items it addressed leaves the
		// workspace first: it is journaled with the candidate, never part of
		// its tree. A malformed declaration, or one naming an unknown or
		// repeated item, refuses the capture.
		var addressed []string
		if result, addressed, e = externalreview.TakeDeclaration(start, result, assignment.ExternalReview.Items); e != nil {
			return record, ErrAuthority
		}
		items, e := externalreview.EncodeItems(assignment.ExternalReview.Items)
		if e != nil {
			return record, ErrAuthority
		}
		declaration = &store.ExternalReviewDeclaration{Items: items, Addressed: externalreview.EncodeAddressed(addressed)}
		tree, e := result.TreeDigest()
		if e != nil || tree == assignment.TreeSHA256 || externalRepairDelta(assignment.Repository, l.prepared.projectSHA256, start, result) != nil {
			return record, ErrAuthority
		}
	}
	delta, err := candidate.Build(source, result)
	if err != nil {
		return record, ErrAuthority
	}
	if _, err = candidate.Apply(source, delta); err != nil {
		return record, ErrAuthority
	}
	encoded, err := candidate.Encode(delta)
	if err != nil {
		return record, ErrAuthority
	}
	if _, phase, err = l.proofPhase(ctx); err != nil || phase != "export-ready" {
		return record, ErrAuthority
	}
	record, err = l.db.CaptureLifecycleCandidateDeclared(ctx, l.durable, l.model.scope.AllocationID, raw, encoded, declaration)
	if err != nil {
		return record, ErrAuthority
	}
	// All candidate/model database reads precede the final current preparation
	// check in proofPhase. No blocking artifact read follows that check.
	if _, phase, err = l.proofPhase(ctx); err != nil || phase != "candidate-captured" {
		return record, ErrAuthority
	}
	l.captured = true
	return record, nil
}

// Unchanged reports whether an exported workspace carries no change to keep:
// its tree equals the original source tree or the tree the agent's workspace
// started from (for a repair, the rejected candidate's tree). It reads only
// the bounded export and the prepared inputs, and depends on no clock. An
// export it cannot decode is not unchanged, so capture refuses it with the
// same checks as any other.
func (l *Lifecycle) Unchanged(exported []byte) bool {
	if l == nil || len(exported) < 1 || len(exported) > workspacebundle.MaxWireBytes {
		return false
	}
	// Inspect binds each tree without decoding a copy of it.
	result, err := workspacebundle.Inspect(exported)
	if err != nil {
		return false
	}
	tree := result.TreeDigest
	// An external review repair's declaration is not a change: capture takes
	// it out before comparing trees, and so does this check, so a step-budget
	// run that only wrote a declaration stops as the step-budget exit.
	var assignment struct {
		ExternalReview json.RawMessage `json:"externalReview"`
	}
	if json.Unmarshal(l.prepared.assignment, &assignment) == nil && assignment.ExternalReview != nil {
		if decoded, e := workspacebundle.Decode(exported); e == nil {
			if i := slices.IndexFunc(decoded.Files, func(f workspacebundle.File) bool { return f.Path == externalreview.DeclarationPath }); i >= 0 {
				decoded.Files = slices.Delete(decoded.Files, i, i+1)
				if stripped, e := decoded.TreeDigest(); e == nil {
					tree = stripped
				}
			}
		}
	}
	for _, raw := range [][]byte{l.prepared.originalSource, l.prepared.source} {
		if base, e := workspacebundle.Inspect(raw); e == nil && base.TreeDigest == tree {
			return true
		}
	}
	return false
}
