package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"
)

// Branch deletion of a retried pull request (migration 0089, issues #1587
// and #1360). A retried pull request the release manager closed itself
// (FinishMergeSupersession with a comment) leaves its publication branch
// pending; the release manager then deletes it with a ref update that is
// conditional on the proven head, and records the outcome.

// Branch deletion outcomes (FinishRetiredBranch).
const (
	// RetiredBranchDeleted: the branch was deleted at the proven head.
	RetiredBranchDeleted = "deleted"
	// RetiredBranchAbsent: the branch was already gone.
	RetiredBranchAbsent = "absent"
	// RetiredBranchKept: the branch moved, or the pull request was reopened
	// or merged; it is not the work the journal proved and is left alone.
	RetiredBranchKept = "kept"
	// RetiredBranchRetry: nothing is known to have changed (a read failed,
	// or the conditional delete was refused or not confirmed); the deletion
	// stays pending and is tried again after RetiredBranchRetryAfter.
	RetiredBranchRetry = "pending"
)

// RetiredBranchRetryAfter is how long a failed branch deletion waits before
// it is tried again, so it never starves the other pending deletions or
// floods a failing forge.
const RetiredBranchRetryAfter = 10 * time.Minute

// RetiredBranchAge bounds how long a branch deletion stays pending after its
// supersession (finished_at): about six attempts at RetiredBranchRetryAfter.
// An older pending deletion is abandoned, the branch stays on the forge, and
// it is never selected (NextRetiredBranch), fenced live (RetiredBranchLive)
// or counted by repository quiescence again (issue #1761). Without the bound,
// a deletion that keeps failing, or one left when the release manager stops,
// would hold a drain and a disconnect forever. The row stays pending as
// history: migration 0089's branch states have no abandoned value, and an
// abandoned deletion is told apart by its age alone.
const RetiredBranchAge = time.Hour

// ErrRetiredBranch never carries driver errors or row contents.
var ErrRetiredBranch = errors.New("retired branch journal denied")

// RetiredBranch is a pending branch deletion: the retried publication, its
// closed pull request and its publication branch.
type RetiredBranch struct {
	PublicationID string
	Repository    string
	Issue         int
	PullRequest   int
	Branch        string
}

func (b RetiredBranch) valid() bool {
	return MergeStranding{PublicationID: b.PublicationID, Repository: b.Repository, Issue: b.Issue, PullRequest: b.PullRequest, Branch: b.Branch,
		Reason: StrandedAuthority}.valid()
}

// NextRetiredBranch returns the oldest pending branch deletion that is not
// waiting for a retry and is within its send bound (RetiredBranchAge less
// FeedbackSendWindow since the supersession, feedbackSendable); ok is false when there is none. Nothing is claimed:
// the deletion is conditional on the proven head, so sending it twice can
// never delete anything else, and a restarted release manager may send it
// again. Only a branch of repository, the policy repository, is returned
// (issue #1641): the release manager's forge client is bound to that
// repository, so another repository's pending deletion waits until that
// repository is connected again.
func (db *DB) NextRetiredBranch(ctx context.Context, repository string) (RetiredBranch, bool, error) {
	if db == nil || !laneRepository.MatchString(repository) {
		return RetiredBranch{}, false, ErrRetiredBranch
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return RetiredBranch{}, false, ErrRetiredBranch
	}
	var b RetiredBranch
	err := db.Pool.QueryRowContext(ctx, `SELECT publication_id,repository,issue_number,pull_request,branch FROM merge_strandings
 WHERE repository=$1 AND branch_state='pending' AND state='superseded' AND reason='`+StrandedRetried+`'
  AND `+feedbackSendable("finished_at", RetiredBranchAge)+`
  AND (branch_retry_at IS NULL OR branch_retry_at<=clock_timestamp())
 ORDER BY finished_at, publication_id LIMIT 1`, repository).Scan(&b.PublicationID, &b.Repository, &b.Issue, &b.PullRequest, &b.Branch)
	if errors.Is(err, sql.ErrNoRows) {
		return RetiredBranch{}, false, nil
	}
	if err != nil || !b.valid() || b.Repository != repository {
		return RetiredBranch{}, false, ErrRetiredBranch
	}
	return b, true, nil
}

// RetiredBranchLive is the write fence of a branch deletion: the deletion
// is still pending for the same repository, pull request and branch, and
// within its send bound (as NextRetiredBranch), so repository quiescence
// counts it until its forge request has ended.
func (db *DB) RetiredBranchLive(ctx context.Context, b RetiredBranch) (bool, error) {
	if db == nil || !b.valid() {
		return false, ErrRetiredBranch
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return false, ErrRetiredBranch
	}
	var live bool
	err := db.Pool.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM merge_strandings WHERE publication_id=$1 AND pull_request=$2 AND branch=$3 AND repository=$4
 AND branch_state='pending' AND state='superseded' AND reason='`+StrandedRetried+`' AND `+feedbackSendable("finished_at", RetiredBranchAge)+`)`, b.PublicationID, b.PullRequest, b.Branch, b.Repository).Scan(&live)
	if err != nil {
		return false, ErrRetiredBranch
	}
	return live, nil
}

// FinishRetiredBranch records the outcome of a pending branch deletion:
// RetiredBranchDeleted, RetiredBranchAbsent or RetiredBranchKept (final),
// or RetiredBranchRetry (still pending, tried again after
// RetiredBranchRetryAfter). Only a pending deletion is finished.
func (db *DB) FinishRetiredBranch(ctx context.Context, b RetiredBranch, outcome string) error {
	if db == nil || !b.valid() {
		return ErrRetiredBranch
	}
	var statement string
	switch outcome {
	case RetiredBranchDeleted, RetiredBranchAbsent, RetiredBranchKept:
		statement = `UPDATE merge_strandings SET branch_state='` + outcome + `',branch_retry_at=NULL`
	case RetiredBranchRetry:
		statement = `UPDATE merge_strandings SET branch_retry_at=clock_timestamp()+interval '` + strconv.Itoa(int(RetiredBranchRetryAfter/time.Second)) + ` seconds'`
	default:
		return ErrRetiredBranch
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := AssertComponent(ctx, tx, "release-manager"); err != nil {
			return ErrRetiredBranch
		}
		result, err := tx.ExecContext(ctx, statement+` WHERE publication_id=$1 AND pull_request=$2 AND branch=$3 AND branch_state='pending'`, b.PublicationID, b.PullRequest, b.Branch)
		if err != nil {
			return ErrRetiredBranch
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return ErrRetiredBranch
		}
		return nil
	})
}
