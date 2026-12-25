package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"
)

// StopFeedbackNote is the one note that supersedes a posted stop comment
// (issue #1744, migration 0096): the stop row it supersedes and the pull
// request a later attempt of the issue opened, a journal value read from
// the publication's proof.
type StopFeedbackNote struct {
	Stop        StopFeedback
	PullRequest int
}

func (n StopFeedbackNote) valid() bool {
	return n.Stop.valid() && n.PullRequest >= 1 && n.PullRequest <= 2147483647
}

// stopFeedbackNoteCurrent holds for a stop row (alias $f) while it is the
// issue's newest stop comment that was posted or may have been: no other row
// of the issue that is not superseded stopped later (a tie is broken by the
// work item, so exactly one row is newest). A newer stop comment already
// replaces it for the reader, and a note would then contradict the current
// stop.
func stopFeedbackNoteCurrent(f string) string {
	return f + `.state IN ('sent','uncertain') AND NOT EXISTS(SELECT 1 FROM stop_feedback g WHERE g.repository=` + f + `.repository AND g.issue_number=` + f + `.issue_number
  AND g.state<>'superseded' AND (g.stopped_at>` + f + `.stopped_at OR (g.stopped_at=` + f + `.stopped_at AND g.work_item_uuid>` + f + `.work_item_uuid)))`
}

// stopFeedbackNoteCandidates are, for the repository ($1), the stop rows
// without a note that are their issue's current stop comment
// (stopFeedbackNoteCurrent) and that a later pull request of the same issue
// supersedes: a publication of a later attempt of the same work item (an
// automatic retry) or of another work item covering the issue (a manual
// retry, a relabeled issue's new lane), published after the stop and within
// StopFeedbackHistory ($2), so enabling the feature does not comment on old
// work. The newest such publication names the pull request; a proof whose
// pullRequest is not a JSON number in 1..2^31-1 names none, and the row gets
// no note.
const stopFeedbackNoteCandidates = `SELECT DISTINCT ON (f.repository,f.issue_number,f.work_item_uuid) f.repository,f.issue_number,f.work_item_uuid,
  CASE WHEN jsonb_typeof(convert_from(pr.proof,'UTF8')::jsonb->'pullRequest')='number' AND convert_from(pr.proof,'UTF8')::jsonb->>'pullRequest' ~ '^[1-9][0-9]{0,9}$'
   THEN (convert_from(pr.proof,'UTF8')::jsonb->>'pullRequest')::bigint END AS pull_request
 FROM stop_feedback f
 JOIN work_items w ON w.issue_numbers @> jsonb_build_array(f.issue_number)
 JOIN plans pl ON pl.id=w.plan_id AND pl.repository=f.repository
 JOIN execution_requests e ON e.work_item_uuid=w.uuid AND e.repository=f.repository
 JOIN publication_requests p ON p.candidate_id=e.id
 JOIN published_records pr ON pr.publication_id=p.id
 WHERE f.repository=$1 AND f.note_state IS NULL AND (e.work_item_uuid<>f.work_item_uuid OR e.attempt>f.attempt)
  AND pr.published_at>f.stopped_at AND pr.published_at>clock_timestamp()-$2::bigint*interval '1 second'
 ORDER BY f.repository,f.issue_number,f.work_item_uuid,pr.published_at DESC,p.id DESC`

// RecordStopFeedbackNotes journals a pending note for every stop comment of
// the repository that a later pull request of its issue supersedes
// (stopFeedbackNoteCandidates) and that is still its issue's current stop
// comment. A row gets at most one note over its lifetime. It returns the
// notes it recorded.
func (db *DB) RecordStopFeedbackNotes(ctx context.Context, repository string) (int64, error) {
	if !feedbackRepository.MatchString(repository) {
		return 0, ErrStopFeedback
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return 0, ErrStopFeedback
	}
	result, err := db.Pool.ExecContext(ctx, `UPDATE stop_feedback f SET note_state='pending',note_created_at=clock_timestamp(),note_pull_request=s.pull_request
 FROM (`+stopFeedbackNoteCandidates+`) s
 WHERE f.repository=s.repository AND f.issue_number=s.issue_number AND f.work_item_uuid=s.work_item_uuid AND f.note_state IS NULL
  AND s.pull_request BETWEEN 1 AND 2147483647 AND `+stopFeedbackNoteCurrent("f"), repository, stopSeconds(StopFeedbackHistory))
	if err != nil {
		return 0, ErrStopFeedback
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, ErrStopFeedback
	}
	return n, nil
}

// SweepStopFeedbackNotes records every note send left in intent for longer
// than StopFeedbackIntentAge as uncertain, which is final, and supersedes
// every pending note of the repository that is older than
// StopFeedbackPendingAge or whose stop row is no longer its issue's current
// stop comment. It returns the notes it changed.
func (db *DB) SweepStopFeedbackNotes(ctx context.Context, repository string) (int64, error) {
	if !feedbackRepository.MatchString(repository) {
		return 0, ErrStopFeedback
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return 0, ErrStopFeedback
	}
	age := strconv.FormatInt(stopSeconds(StopFeedbackIntentAge), 10)
	pendingAge := strconv.FormatInt(stopSeconds(StopFeedbackPendingAge), 10)
	var total int64
	for _, query := range []string{
		`UPDATE stop_feedback SET note_state='uncertain',note_finished_at=clock_timestamp()
 WHERE repository=$1 AND note_state='intent' AND note_started_at<=clock_timestamp()-interval '` + age + ` seconds'`,
		`UPDATE stop_feedback f SET note_state='superseded',note_finished_at=clock_timestamp()
 WHERE f.repository=$1 AND f.note_state='pending' AND (f.note_created_at<=clock_timestamp()-interval '` + pendingAge + ` seconds' OR NOT (` + stopFeedbackNoteCurrent("f") + `))`,
	} {
		result, err := db.Pool.ExecContext(ctx, query, repository)
		if err != nil {
			return total, ErrStopFeedback
		}
		n, err := result.RowsAffected()
		if err != nil {
			return total, ErrStopFeedback
		}
		total += n
	}
	return total, nil
}

// BeginStopFeedbackNote moves the oldest current pending note of the
// repository to intent and returns it, or false, without error, when there
// is none. Only an intent note is ever sent, and an intent is never returned
// again.
func (db *DB) BeginStopFeedbackNote(ctx context.Context, repository string) (StopFeedbackNote, bool, error) {
	var n StopFeedbackNote
	if !feedbackRepository.MatchString(repository) {
		return n, false, ErrStopFeedback
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	found := false
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if AssertComponent(ctx, tx, "release-manager") != nil {
			return ErrStopFeedback
		}
		f := &n.Stop
		err := tx.QueryRowContext(ctx, `SELECT `+stopFeedbackColumns+`,f.note_pull_request FROM stop_feedback f
 WHERE f.repository=$1 AND f.note_state='pending' AND `+stopFeedbackNoteCurrent("f")+`
 ORDER BY f.note_created_at,f.issue_number LIMIT 1 FOR UPDATE OF f SKIP LOCKED`, repository).Scan(&f.Repository, &f.IssueNumber, &f.WorkItem, &f.Attempt, &f.IntakeGeneration, &f.Stage, &f.Stop, &f.StoppedAt, &n.PullRequest)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil || !n.valid() {
			return ErrStopFeedback
		}
		result, err := tx.ExecContext(ctx, `UPDATE stop_feedback SET note_state='intent',note_started_at=clock_timestamp()
 WHERE repository=$1 AND issue_number=$2 AND work_item_uuid=$3 AND note_state='pending'`, f.Repository, f.IssueNumber, f.WorkItem)
		if err != nil {
			return ErrStopFeedback
		}
		if k, err := result.RowsAffected(); err != nil || k != 1 {
			return ErrStopFeedback
		}
		found = true
		return nil
	})
	if err != nil {
		return StopFeedbackNote{}, false, ErrStopFeedback
	}
	if !found {
		return StopFeedbackNote{}, false, nil
	}
	return n, true, nil
}

// StopFeedbackNoteLive is the note's write fence: the note is still in
// intent and its stop row is still its issue's current stop comment. The
// sender checks it immediately before the forge call.
func (db *DB) StopFeedbackNoteLive(ctx context.Context, n StopFeedbackNote) (bool, error) {
	if !n.valid() {
		return false, ErrStopFeedback
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return false, ErrStopFeedback
	}
	var live bool
	if err := db.Pool.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM stop_feedback f
 WHERE f.repository=$1 AND f.issue_number=$2 AND f.work_item_uuid=$3 AND f.note_state='intent' AND f.note_pull_request=$4 AND `+stopFeedbackNoteCurrent("f")+`)`,
		n.Stop.Repository, n.Stop.IssueNumber, n.Stop.WorkItem, n.PullRequest).Scan(&live); err != nil {
		return false, ErrStopFeedback
	}
	return live, nil
}

// ReleaseStopFeedbackNote returns an intent note to pending when its write
// fence could not be evaluated, so no forge call happened (as
// ReleaseStopFeedback).
func (db *DB) ReleaseStopFeedbackNote(ctx context.Context, n StopFeedbackNote) error {
	if !n.valid() {
		return ErrStopFeedback
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return ErrStopFeedback
	}
	result, err := db.Pool.ExecContext(ctx, `UPDATE stop_feedback SET note_state='pending',note_started_at=NULL
 WHERE repository=$1 AND issue_number=$2 AND work_item_uuid=$3 AND note_state='intent'`, n.Stop.Repository, n.Stop.IssueNumber, n.Stop.WorkItem)
	if err != nil {
		return ErrStopFeedback
	}
	if k, err := result.RowsAffected(); err != nil || k != 1 {
		return ErrStopFeedback
	}
	return nil
}

// FinishStopFeedbackNote records a note send's outcome exactly once from
// intent: "sent" with the posted comment's ID, "uncertain" (the forge call
// may have happened) or "superseded" (the write fence stopped it before any
// forge call).
func (db *DB) FinishStopFeedbackNote(ctx context.Context, n StopFeedbackNote, state string, commentID int64) error {
	if !n.valid() || (state == "sent") != (commentID > 0) || commentID < 0 {
		return ErrStopFeedback
	}
	switch state {
	case "sent", "uncertain", "superseded":
	default:
		return ErrStopFeedback
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return ErrStopFeedback
	}
	var id any
	if commentID > 0 {
		id = commentID
	}
	result, err := db.Pool.ExecContext(ctx, `UPDATE stop_feedback SET note_state=$4,note_comment_id=$5,note_finished_at=clock_timestamp()
 WHERE repository=$1 AND issue_number=$2 AND work_item_uuid=$3 AND note_state='intent'`, n.Stop.Repository, n.Stop.IssueNumber, n.Stop.WorkItem, state, id)
	if err != nil {
		return ErrStopFeedback
	}
	if k, err := result.RowsAffected(); err != nil || k != 1 {
		return ErrStopFeedback
	}
	return nil
}
