package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"
)

// Readiness feedback (migration 0078, issue #1339): an at-most-once journal
// of the one issue comment that tells a held issue's author that the
// repository is not ready (a definitive readiness cause), so the issue waits
// and starts by itself once the repository is ready. It follows the stop
// feedback journal (stop_feedback.go): the release manager records a pending
// row, moves it to intent before the forge call and records the outcome once.

// ErrReadinessFeedback never carries driver errors or row contents.
var ErrReadinessFeedback = errors.New("readiness feedback journal denied")

// ReadinessHold is an active readiness hold with a definitive cause that has
// no journal row yet.
type ReadinessHold struct {
	Repository  string
	IssueNumber int
	HeldSince   time.Time
	Cause       string
}

// ReadinessFeedbackSettle is how long a readiness hold's current cause must
// have lasted (from its first observation, cause_since) before it is
// commented on, so a hold that ends at the next scan (an operator re-check
// that succeeds at once) adds no comment. A cache-incomplete cause waits
// CacheRecheckAfter longer: the intake re-checks it automatically after
// that time (the CI cache fill may still have been running after an
// install), so it is commented on only once it outlasted a re-check, that
// is, once the automatic re-checks are exhausted.
const ReadinessFeedbackSettle = 2 * time.Minute

// ReadinessFeedbackRenewed bounds how old a hold's latest renewal may be:
// a hold no complete scan renewed recently (the intake is down) is not
// commented on until a scan renews it.
const ReadinessFeedbackRenewed = 10 * time.Minute

// ReadinessFeedbackPerIssue bounds the readiness comments one issue can
// receive over its lifetime; superseded rows (never sent) do not count.
const ReadinessFeedbackPerIssue = 3

// ReadinessFeedbackIntentAge and ReadinessFeedbackPendingAge are the stop
// feedback bounds: an intent older than the first is uncertain, a pending row
// older than the second is superseded instead of posted late.
const (
	ReadinessFeedbackIntentAge  = StopFeedbackIntentAge
	ReadinessFeedbackPendingAge = StopFeedbackPendingAge
)

const readinessFeedbackBatch = 16

func (h ReadinessHold) valid() bool {
	known := false
	for _, c := range ReadinessCauses {
		known = known || c == h.Cause
	}
	return known && feedbackRepository.MatchString(h.Repository) && h.IssueNumber >= 1 && h.IssueNumber <= 2147483647 && !h.HeldSince.IsZero()
}

// readinessFeedbackCurrent holds for a journal row (alias f) while its hold
// continues: the issue's hold row has the same start, is not released,
// still holds it for readiness with the row's cause in the same cause period
// (cause_since no later than the row: a cause that changed and came back
// after the row was journaled starts a new period), and a scan renewed it
// within ReadinessFeedbackRenewed. Any other row is superseded before its
// send, so the comment never names a cause the hold no longer has, never
// goes out before the current cause period settled, and never while the
// intake is not renewing the hold; the hold is journaled again once its
// current cause settles and a scan renews it.
var readinessFeedbackCurrent = `EXISTS(SELECT 1 FROM intake_lane_holds h WHERE h.repository=f.repository AND h.issue_number=f.issue_number
 AND h.held_since=f.held_since AND h.released_at IS NULL AND h.reason='` + LaneHoldNotReady + `' AND h.cause=f.cause
 AND h.cause IN ('` + CauseBaselineRed + `','` + CauseCacheIncomplete + `','` + CauseVerificationUnrunnable + `')
 AND h.observed_at>clock_timestamp()-interval '` + strconv.Itoa(int(ReadinessFeedbackRenewed/time.Second)) + ` seconds'
 AND h.cause_since<=f.created_at)`

// ReadinessFeedbackCandidates returns the active readiness holds of the
// repository with a definitive cause that lasted ReadinessFeedbackSettle
// (plus CacheRecheckAfter for cache-incomplete) since its first observation,
// were renewed within ReadinessFeedbackRenewed and have no journal row other
// than superseded ones, oldest
// first, at most readinessFeedbackBatch, skipping issues that reached
// ReadinessFeedbackPerIssue comments.
func (db *DB) ReadinessFeedbackCandidates(ctx context.Context, repository string) ([]ReadinessHold, error) {
	if !feedbackRepository.MatchString(repository) {
		return nil, ErrReadinessFeedback
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var out []ReadinessHold
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if AssertComponent(ctx, tx, "release-manager") != nil {
			return ErrReadinessFeedback
		}
		rows, err := tx.QueryContext(ctx, `SELECT h.repository,h.issue_number,h.held_since,h.cause FROM intake_lane_holds h
 WHERE h.repository=$1 AND h.released_at IS NULL AND h.reason='`+LaneHoldNotReady+`'
  AND h.cause IN ('`+CauseBaselineRed+`','`+CauseCacheIncomplete+`','`+CauseVerificationUnrunnable+`')
  AND h.cause_since<=clock_timestamp()-(CASE WHEN h.cause='`+CauseCacheIncomplete+`' THEN $2::bigint+$5::bigint ELSE $2::bigint END)*interval '1 second'
  AND h.observed_at>clock_timestamp()-$3::bigint*interval '1 second'
  AND NOT EXISTS(SELECT 1 FROM readiness_feedback e WHERE e.repository=h.repository AND e.issue_number=h.issue_number AND e.held_since=h.held_since AND e.state<>'superseded')
  AND (SELECT count(*) FROM readiness_feedback c WHERE c.repository=h.repository AND c.issue_number=h.issue_number AND c.state<>'superseded')<$4
 ORDER BY h.held_since,h.issue_number LIMIT `+strconv.Itoa(readinessFeedbackBatch),
			repository, int64(ReadinessFeedbackSettle/time.Second), int64(ReadinessFeedbackRenewed/time.Second), ReadinessFeedbackPerIssue, int64(CacheRecheckAfter/time.Second))
		if err != nil {
			return ErrReadinessFeedback
		}
		defer rows.Close()
		for rows.Next() {
			var h ReadinessHold
			if rows.Scan(&h.Repository, &h.IssueNumber, &h.HeldSince, &h.Cause) != nil {
				return ErrReadinessFeedback
			}
			out = append(out, h)
		}
		if rows.Err() != nil {
			return ErrReadinessFeedback
		}
		return nil
	})
	if err != nil {
		return nil, ErrReadinessFeedback
	}
	return out, nil
}

// RecordReadinessFeedback journals a pending comment for a readiness hold. It
// records nothing, without error, when the hold already has a row, when the
// issue reached ReadinessFeedbackPerIssue comments, or when the hold no
// longer holds the issue. It reports whether it recorded.
func (db *DB) RecordReadinessFeedback(ctx context.Context, h ReadinessHold) (bool, error) {
	if !h.valid() {
		return false, ErrReadinessFeedback
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return false, ErrReadinessFeedback
	}
	result, err := db.Pool.ExecContext(ctx, `INSERT INTO readiness_feedback(repository,issue_number,held_since,cause)
 SELECT f.repository,f.issue_number,f.held_since,f.cause FROM (SELECT $1::text AS repository,$2::integer AS issue_number,$3::timestamptz AS held_since,$4::text AS cause,clock_timestamp() AS created_at) f
 WHERE (SELECT count(*) FROM readiness_feedback c WHERE c.repository=f.repository AND c.issue_number=f.issue_number AND c.state<>'superseded')<$5::bigint
  AND `+readinessFeedbackCurrent+`
 ON CONFLICT (repository,issue_number,held_since) WHERE state<>'superseded' DO NOTHING`, h.Repository, h.IssueNumber, h.HeldSince, h.Cause, ReadinessFeedbackPerIssue)
	if err != nil {
		return false, ErrReadinessFeedback
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, ErrReadinessFeedback
	}
	return n == 1, nil
}

// SweepReadinessFeedback records every send left in intent for longer than
// ReadinessFeedbackIntentAge as uncertain (final) and supersedes every
// pending row whose hold ended or that is older than
// ReadinessFeedbackPendingAge. It returns the rows it changed.
func (db *DB) SweepReadinessFeedback(ctx context.Context, repository string) (int64, error) {
	if !feedbackRepository.MatchString(repository) {
		return 0, ErrReadinessFeedback
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return 0, ErrReadinessFeedback
	}
	age := strconv.FormatInt(int64(ReadinessFeedbackIntentAge/time.Second), 10)
	pendingAge := strconv.FormatInt(int64(ReadinessFeedbackPendingAge/time.Second), 10)
	var total int64
	for _, query := range []string{
		`UPDATE readiness_feedback SET state='uncertain',finished_at=clock_timestamp()
 WHERE repository=$1 AND state='intent' AND started_at<=clock_timestamp()-interval '` + age + ` seconds'`,
		`UPDATE readiness_feedback f SET state='superseded',finished_at=clock_timestamp()
 WHERE f.repository=$1 AND f.state='pending' AND (f.created_at<=clock_timestamp()-interval '` + pendingAge + ` seconds' OR NOT ` + readinessFeedbackCurrent + `)`,
	} {
		result, err := db.Pool.ExecContext(ctx, query, repository)
		if err != nil {
			return total, ErrReadinessFeedback
		}
		n, err := result.RowsAffected()
		if err != nil {
			return total, ErrReadinessFeedback
		}
		total += n
	}
	return total, nil
}

// BeginReadinessFeedback moves the oldest current pending row of the
// repository to intent and returns it, or false when there is none. An
// intent is never returned again.
func (db *DB) BeginReadinessFeedback(ctx context.Context, repository string) (ReadinessHold, bool, error) {
	var h ReadinessHold
	if !feedbackRepository.MatchString(repository) {
		return h, false, ErrReadinessFeedback
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	found := false
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if AssertComponent(ctx, tx, "release-manager") != nil {
			return ErrReadinessFeedback
		}
		err := tx.QueryRowContext(ctx, `SELECT f.repository,f.issue_number,f.held_since,f.cause FROM readiness_feedback f
 WHERE f.repository=$1 AND f.state='pending' AND `+readinessFeedbackCurrent+`
 ORDER BY f.created_at,f.issue_number LIMIT 1 FOR UPDATE OF f SKIP LOCKED`, repository).Scan(&h.Repository, &h.IssueNumber, &h.HeldSince, &h.Cause)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil || !h.valid() {
			return ErrReadinessFeedback
		}
		result, err := tx.ExecContext(ctx, `UPDATE readiness_feedback SET state='intent',started_at=clock_timestamp()
 WHERE repository=$1 AND issue_number=$2 AND held_since=$3 AND state='pending'`, h.Repository, h.IssueNumber, h.HeldSince)
		if err != nil {
			return ErrReadinessFeedback
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return ErrReadinessFeedback
		}
		found = true
		return nil
	})
	if err != nil {
		return ReadinessHold{}, false, ErrReadinessFeedback
	}
	if !found {
		return ReadinessHold{}, false, nil
	}
	return h, true, nil
}

// ReadinessFeedbackLive is the write fence: the row is still in intent,
// started within its send bound (feedbackSendable), and its hold continues.
func (db *DB) ReadinessFeedbackLive(ctx context.Context, h ReadinessHold) (bool, error) {
	if !h.valid() {
		return false, ErrReadinessFeedback
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return false, ErrReadinessFeedback
	}
	var live bool
	if err := db.Pool.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM readiness_feedback f
 WHERE f.repository=$1 AND f.issue_number=$2 AND f.held_since=$3 AND f.state='intent' AND `+feedbackSendable("f.started_at", ReadinessFeedbackIntentAge)+` AND `+readinessFeedbackCurrent+`)`, h.Repository, h.IssueNumber, h.HeldSince).Scan(&live); err != nil {
		return false, ErrReadinessFeedback
	}
	return live, nil
}

// ReleaseReadinessFeedback returns an intent to pending when its write fence
// could not be evaluated, so no forge call happened. An intent past its send
// bound is not released (as ReleaseStopFeedback).
func (db *DB) ReleaseReadinessFeedback(ctx context.Context, h ReadinessHold) error {
	return db.readinessFeedbackTransition(ctx, h, `UPDATE readiness_feedback SET state='pending',started_at=NULL
 WHERE repository=$1 AND issue_number=$2 AND held_since=$3 AND state='intent' AND `+feedbackSendable("started_at", ReadinessFeedbackIntentAge))
}

// FinishReadinessFeedback records a send's outcome exactly once from intent:
// sent (with the comment ID), uncertain or superseded.
func (db *DB) FinishReadinessFeedback(ctx context.Context, h ReadinessHold, state string, commentID int64) error {
	if (state == "sent") != (commentID > 0) || commentID < 0 {
		return ErrReadinessFeedback
	}
	switch state {
	case "sent", "uncertain", "superseded":
	default:
		return ErrReadinessFeedback
	}
	var id any
	if commentID > 0 {
		id = commentID
	}
	return db.readinessFeedbackTransition(ctx, h, `UPDATE readiness_feedback SET state=$4,comment_id=$5,finished_at=clock_timestamp()
 WHERE repository=$1 AND issue_number=$2 AND held_since=$3 AND state='intent'`, state, id)
}

func (db *DB) readinessFeedbackTransition(ctx context.Context, h ReadinessHold, query string, extra ...any) error {
	if !h.valid() {
		return ErrReadinessFeedback
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return ErrReadinessFeedback
	}
	result, err := db.Pool.ExecContext(ctx, query, append([]any{h.Repository, h.IssueNumber, h.HeldSince}, extra...)...)
	if err != nil {
		return ErrReadinessFeedback
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return ErrReadinessFeedback
	}
	return nil
}
