package mergeflow

import (
	"context"
	"errors"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergewriter"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Retired branches (issues #1587 and #1360,
// docs/operations/merge-controller.md#retried-publications): once the
// release manager has closed a retried pull request itself, it deletes that
// attempt's publication branch, one per poll, with a ref update conditional
// on the head the journal proved.

// RetiredBranchJournal is the branch deletion journal (*store.DB).
type RetiredBranchJournal interface {
	NextRetiredBranch(context.Context, string) (store.RetiredBranch, bool, error)
	RetiredBranchLive(context.Context, store.RetiredBranch) (bool, error)
	FinishRetiredBranch(context.Context, store.RetiredBranch, string) error
	ReadPublishedRecord(context.Context, string) (store.PublishedRecord, error)
	ExternalReviewMergeTarget(context.Context, string, string, string) (store.ExternalReviewMergeTarget, error)
}

// BranchDeleter is the branch deletion forge effect (*mergewriter.Writer).
type BranchDeleter interface {
	DeleteBranch(context.Context, mergewriter.SupersedeTarget, mergewriter.SupersedeFence) (string, error)
}

// Branch deletion states RetiredBranches returns.
const (
	RetiredBranchIdle    = "retired-branch-idle"
	RetiredBranchDeleted = "retired-branch-deleted"
	RetiredBranchAbsent  = "retired-branch-absent"
	RetiredBranchKept    = "retired-branch-kept"
	RetiredBranchRetry   = "retired-branch-retry"
)

var errRetiredBranchStale = errors.New("retired branch no longer pending")

// RetiredBranches deletes at most one pending retired branch: it reads the
// proven head from the publication record (as a supersession does), checks
// immediately before the write that the deletion is still pending and the
// authority not frozen, and records the outcome. A failure leaves the
// deletion pending, tried again after store.RetiredBranchRetryAfter; it
// never blocks the merge loop or a delivery. Under a frozen authority, or
// without a deleter, it writes nothing.
func (r Runtime) RetiredBranches(ctx context.Context, journal RetiredBranchJournal, deleter BranchDeleter) (string, error) {
	if journal == nil {
		return "", ErrMerge
	}
	if deleter == nil {
		return RetiredBranchIdle, nil
	}
	p, _, e := r.selection()
	if e != nil {
		return "", ErrMerge
	}
	if p.Freeze {
		return RetiredBranchIdle, nil
	}
	b, found, e := journal.NextRetiredBranch(ctx, p.Repository)
	if e != nil {
		return "", ErrMerge
	}
	if !found {
		return RetiredBranchIdle, nil
	}
	bound := r.StrandingFinishTimeout
	if bound <= 0 {
		bound = SupersessionFinishTimeout
	}
	finish := func(outcome, state string) (string, error) {
		record, done := context.WithTimeout(context.WithoutCancel(ctx), bound)
		defer done()
		if journal.FinishRetiredBranch(record, b, outcome) != nil {
			return state, ErrMerge
		}
		return state, nil
	}
	send, cancel := context.WithTimeout(ctx, SupersessionTimeout)
	defer cancel()
	target, e := branchTarget(send, journal, b)
	if e != nil {
		return finish(store.RetiredBranchRetry, RetiredBranchRetry)
	}
	fence := func(ctx context.Context) error {
		current, _, e := r.selection()
		if e != nil {
			return e
		}
		// A rotation to another repository during the send stops it: the
		// forge client now targets that repository.
		if current.Freeze || current.Repository != b.Repository {
			return errRetiredBranchStale
		}
		live, e := journal.RetiredBranchLive(ctx, b)
		if e != nil {
			return e
		}
		if !live {
			return errRetiredBranchStale
		}
		return nil
	}
	outcome, e := deleter.DeleteBranch(send, target, fence)
	switch {
	case e != nil:
		return finish(store.RetiredBranchRetry, RetiredBranchRetry)
	case outcome == mergewriter.BranchDeleted:
		return finish(store.RetiredBranchDeleted, RetiredBranchDeleted)
	case outcome == mergewriter.BranchAbsent:
		return finish(store.RetiredBranchAbsent, RetiredBranchAbsent)
	case outcome == mergewriter.BranchKept:
		return finish(store.RetiredBranchKept, RetiredBranchKept)
	default:
		return finish(store.RetiredBranchRetry, RetiredBranchRetry)
	}
}

// branchTarget is the publication branch to delete and the last head the
// journal proved for it, derived exactly as a supersession target.
func branchTarget(ctx context.Context, journal RetiredBranchJournal, b store.RetiredBranch) (mergewriter.SupersedeTarget, error) {
	return supersessionTarget(ctx, journal, store.MergeStranding{PublicationID: b.PublicationID, PullRequest: b.PullRequest, Branch: b.Branch})
}
