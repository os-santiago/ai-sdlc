package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidateformat"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/steptrace"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// captureBound bounds one candidate capture.
const captureBound = 20 * time.Second

// CaptureCandidate preserves one bounded unvalidated delta. It does not accept
// generated code, complete an attempt, or grant publication/release authority.
// Zero changes and zero confirmed model calls are not successful captures.
func (l *Lifecycle) CaptureCandidate(ctx context.Context, exported []byte) (record store.CandidateRecord, err error) {
	return l.CaptureCandidateTraced(ctx, exported, nil)
}

// CaptureCandidateTraced is CaptureCandidate that also keeps the generation's
// step trace, when one was read, with the number of test files the delta
// changes (traceRecord). The trace is evaluation data only: it never decides
// the capture, and verification, review and publication never read it.
//
// Every refusal is a CaptureRefusal naming one of candidate.CaptureRefusals.
// Once the capture started, the refusal also stops the execution request
// with that reason (candidate.CaptureStopReason), or "uncertain" on a schema
// that does not admit it.
func (l *Lifecycle) CaptureCandidateTraced(ctx context.Context, exported []byte, trace *steptrace.Trace) (record store.CandidateRecord, err error) {
	if l == nil || !l.mu.TryLock() {
		return record, CaptureRefusal{candidate.RefusalLifecycle}
	}
	defer l.mu.Unlock()
	if l.stopped || l.captured || l.model == nil {
		return record, CaptureRefusal{candidate.RefusalLifecycle}
	}
	ctx, cancel := context.WithDeadline(ctx, l.durable.Claim.Until)
	defer cancel()
	ctx, bound := context.WithTimeout(ctx, captureBound)
	defer bound()
	defer func() {
		if recover() != nil {
			err = CaptureRefusal{candidate.RefusalInternal}
		}
		if err != nil {
			record = store.CandidateRecord{}
			l.stopped = true
			stopRefusedCapture(l.db, l.durable.Claim, CaptureRefusalReason(err))
		}
	}()
	refuse := func(reason string) (store.CandidateRecord, error) {
		return store.CandidateRecord{}, CaptureRefusal{reason}
	}
	if len(exported) < 1 || len(exported) > workspacebundle.MaxWireBytes {
		return refuse(candidate.RefusalExportSize)
	}
	raw := bytes.Clone(exported)
	_, phase, err := l.proofPhase(ctx)
	if err != nil || phase != "export-ready" {
		return refuse(l.authorityRefusal(ctx))
	}
	// Repairs export a cumulative delta against the original repository tree,
	// although the agent's workspace started from the rejected candidate.
	source, err := workspacebundle.Decode(l.prepared.originalSource)
	if err != nil {
		return refuse(candidate.RefusalPreparedInput)
	}
	result, err := workspacebundle.Decode(raw)
	if err != nil {
		return refuse(candidate.RefusalBundle)
	}
	now := time.Now()
	assignment, err := executor.ParseAssignment(l.prepared.assignment, workspacebundle.Digest(l.prepared.assignment), now)
	if err != nil {
		// An assignment refused only because its expiry or its round's
		// deadline passed is the attempt's time running out, not a bad
		// prepared input.
		if reason := l.lapse(ctx); reason != "" {
			return refuse(reason)
		}
		if assignmentLapsed(l.prepared.assignment, now) {
			return refuse(candidate.RefusalClaimLapsed)
		}
		return refuse(candidate.RefusalPreparedInput)
	}
	if assignment.Repair != nil {
		// A repair whose net tree is the rejected candidate's addressed
		// nothing, however many files it edited on the way.
		tree, e := result.TreeDigest()
		if e != nil {
			return refuse(candidate.RefusalBundle)
		}
		if tree == assignment.Repair.Reference.ParentTreeSHA256 {
			return refuse(candidate.RefusalRepairUnchangedTree)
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
			return refuse(candidate.RefusalPreparedInput)
		}
		// The generator's declaration of the items it addressed leaves the
		// workspace first: it is journaled with the candidate, never part of
		// its tree. A malformed declaration, or one naming an unknown or
		// repeated item, refuses the capture.
		var addressed []string
		if result, addressed, e = externalreview.TakeDeclaration(start, result, assignment.ExternalReview.Items); e != nil {
			return refuse(candidate.RefusalExternalReviewDeclaration)
		}
		items, e := externalreview.EncodeItems(assignment.ExternalReview.Items)
		if e != nil {
			return refuse(candidate.RefusalPreparedInput)
		}
		declaration = &store.ExternalReviewDeclaration{Items: items, Addressed: externalreview.EncodeAddressed(addressed)}
		tree, e := result.TreeDigest()
		switch {
		case e != nil:
			return refuse(candidate.RefusalBundle)
		case tree == assignment.TreeSHA256:
			return refuse(candidate.RefusalRepairUnchangedTree)
		case externalRepairDelta(assignment.Repository, l.prepared.projectSHA256, start, result) != nil:
			return refuse(candidate.RefusalExternalReviewScope)
		}
	}
	if tree, e := result.TreeDigest(); e == nil {
		if base, e := source.TreeDigest(); e == nil && tree == base {
			return refuse(candidate.RefusalNoChange)
		}
	}
	// The format step's attempt (format.go) decides here, on the exact tree
	// the formatter ran on: the candidate is the formatted tree only when
	// candidateformat.Apply accepts it, and the delta below binds that tree.
	var format []byte
	if l.format != nil {
		if manifest, ok := project.Bound(assignment.Repository, l.prepared.projectSHA256); ok {
			formatted, evidence := l.format.apply(manifest, source, result)
			// Every outcome is counted (issue #1831): a formatter that
			// cannot run (skipped/infrastructure, skipped/formatter-
			// unavailable) leaves every candidate unformatted, and the
			// counter is where an operator sees it across captures.
			metrics.CandidateFormat(evidence.Outcome, evidence.Reason)
			if evidence.Outcome == candidateformat.Failed && evidence.Reason == candidateformat.ReasonExit {
				// The formatter exited nonzero on this exact tree (issue
				// #1831): it refused a file, typically one it cannot
				// parse. The candidate is not handed to verification
				// unformatted and unnoticed; the refusal names it.
				return refuse(candidate.RefusalFormatFailed)
			}
			if assignment.Repair != nil && evidence.Outcome == candidateformat.Applied && evidence.OutputTreeSHA256 == assignment.Repair.Reference.ParentTreeSHA256 {
				// A repair whose only difference from the rejected
				// candidate was formatting addressed nothing.
				return refuse(candidate.RefusalRepairUnchangedTree)
			}
			result, format = formatted, evidence.Encode()
		}
	}
	delta, err := candidate.Build(source, result)
	if err != nil {
		return refuse(candidate.RefusalDeltaBuild)
	}
	if _, err = candidate.Apply(source, delta); err != nil {
		return refuse(candidate.RefusalDeltaBuild)
	}
	encoded, err := candidate.Encode(delta)
	if err != nil {
		return refuse(candidate.RefusalDeltaBuild)
	}
	if _, phase, err = l.proofPhase(ctx); err != nil || phase != "export-ready" {
		return refuse(l.authorityRefusal(ctx))
	}
	traced := traceRecord(trace, assignment.Repository, l.prepared.projectSHA256, delta)
	record, err = l.db.CaptureLifecycleCandidateTraced(ctx, l.durable, l.model.scope.AllocationID, raw, encoded, declaration, traced)
	if err != nil {
		if reason := l.lapse(ctx); reason != "" {
			return refuse(reason)
		}
		return refuse(candidate.RefusalStore)
	}
	// All candidate/model database reads precede the final current preparation
	// check in proofPhase. No blocking artifact read follows that check.
	if _, phase, err = l.proofPhase(ctx); err != nil || phase != "candidate-captured" {
		return refuse(l.authorityRefusal(ctx))
	}
	l.captured = true
	record.Format = string(format)
	return record, nil
}

// CaptureRefusal is a refused candidate capture with its enumerated reason
// (candidate.CaptureRefusals). The authority and lifecycle reasons
// (candidate.AuthorityCaptureRefusal) unwrap to ErrAuthority; every other
// reason is a refusal of the exported work and unwraps to ErrCaptureRefused,
// so the two never read as one another. Both stop the run fail-closed.
type CaptureRefusal struct{ Reason string }

// ErrCaptureRefused is a capture refused for its exported work, not for
// authority.
var ErrCaptureRefused = errors.New("candidate capture refused")

func (e CaptureRefusal) Error() string { return "candidate capture refused: " + e.Reason }
func (e CaptureRefusal) Unwrap() error {
	if candidate.AuthorityCaptureRefusal(e.Reason) {
		return ErrAuthority
	}
	return ErrCaptureRefused
}

// CaptureRefusalReason is the enumerated reason of a capture refusal, or ""
// for any other error. A reason outside the closed list is "".
func CaptureRefusalReason(err error) string {
	var refused CaptureRefusal
	if errors.As(err, &refused) && candidate.KnownCaptureRefusal(refused.Reason) {
		return refused.Reason
	}
	return ""
}

// lapse names a refusal caused by the capture's context ending: the claim
// ended (claim-lapsed), the capture's own bound or the caller's deadline
// passed within the claim (timeout), or the caller canceled it (canceled,
// never a timeout). It is "" while the context is live.
func (l *Lifecycle) lapse(ctx context.Context) string {
	if !time.Now().Before(l.durable.Claim.Until) {
		return candidate.RefusalClaimLapsed
	}
	switch err := ctx.Err(); {
	case errors.Is(err, context.DeadlineExceeded):
		return candidate.RefusalTimeout
	case err != nil:
		return candidate.RefusalCanceled
	}
	return ""
}

// assignmentLapsed reports whether a signed assignment's expiry, or its
// external review round's deadline, is at or before now: the bound
// ParseAssignment refuses on the clock. It reads only those two instants.
func assignmentLapsed(raw []byte, now time.Time) bool {
	var a struct {
		ExpiresAt      int64 `json:"expiresAt"`
		ExternalReview *struct {
			Lineage struct {
				DeadlineAt int64 `json:"deadlineAt"`
			} `json:"lineage"`
		} `json:"externalReview"`
	}
	if json.Unmarshal(raw, &a) != nil {
		return false
	}
	if a.ExpiresAt > 0 && now.UnixMilli() >= a.ExpiresAt {
		return true
	}
	return a.ExternalReview != nil && a.ExternalReview.Lineage.DeadlineAt > 0 && now.UnixMilli() >= a.ExternalReview.Lineage.DeadlineAt
}

// authorityRefusal names a refused proof: a lapse, else proof-phase (current
// authority refused, or the lifecycle not in the phase the capture needs).
func (l *Lifecycle) authorityRefusal(ctx context.Context) string {
	if reason := l.lapse(ctx); reason != "" {
		return reason
	}
	return candidate.RefusalProofPhase
}

// stopRefusedCapture stops the claim with the refusal's named stop reason.
// A schema without migration 0059, or an unnamed refusal, stops it as
// "uncertain", as before. The claim token bounds both: a claim that another
// path already stopped, or that captured, is never changed.
func stopRefusedCapture(db *store.DB, claim store.ExecutionClaim, reason string) {
	if db == nil {
		return
	}
	if candidate.KnownCaptureRefusal(reason) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := db.StopExecutionClaim(ctx, claim, candidate.CaptureStopReason(reason))
		cancel()
		if err == nil {
			return
		}
	}
	stopLifecycleClaim(db, claim)
}

// traceRecord encodes a read trace with the number of test files the delta
// changes, by the test globs of the manifest the authorizing policy binds
// (steptrace.UnknownTestFiles without one). Paths are only matched here,
// never kept. No trace, or one that cannot be encoded, is "". A trace the
// previous release's transfer helper cut at steptrace.LegacyMaxSteps during
// a rolling upgrade is stored verbatim (EncodeStored): the store and the
// database admit exactly that readable record (#1005).
func traceRecord(trace *steptrace.Trace, repository, projectSHA256 string, delta candidate.Delta) string {
	if trace == nil {
		return ""
	}
	tests := steptrace.UnknownTestFiles
	if manifest, ok := project.Bound(repository, projectSHA256); ok && manifest.Verification != nil && len(manifest.Verification.TestGlobs) > 0 {
		tests = 0
		for _, change := range delta.Changes {
			if manifest.Verification.MatchesTest(change.Path) {
				tests++
			}
		}
	}
	encoded, err := steptrace.Record{Trace: *trace, TestFiles: tests}.EncodeStored()
	if err != nil {
		return ""
	}
	return encoded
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
