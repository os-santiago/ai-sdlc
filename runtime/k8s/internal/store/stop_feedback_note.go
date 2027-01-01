package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"
)

// StopFeedbackNote is the one note that supersedes a posted stop comment
// (issue #1744, migration 0097): the stop row it supersedes and the pull
// request a later attempt of the issue opened, a journal value read from
// the publication's proof.
type StopFeedbackNote struct {
	Stop        StopFeedback
	PullRequest int
}

func (n StopFeedbackNote) valid() bool {
	return n.Stop.valid() && n.PullRequest >= 1 && n.PullRequest <= 2147483647
}

// StopFeedbackNoteStopAge bounds the stop rows a note can supersede: a stop
// comment older than this gets no note, so the candidate scan of an idle
// step reads a bounded set of rows however long the journal grows.
const StopFeedbackNoteStopAge = 7 * 24 * time.Hour

// stopFeedbackNoteSibling selects the issue's stop rows (other than alias
// $f) that stopped after it, in the given states (a tie is broken by the
// work item, so exactly one row is newest).
func stopFeedbackNoteSibling(f, states string) string {
	return `EXISTS(SELECT 1 FROM stop_feedback g WHERE g.repository=` + f + `.repository AND g.issue_number=` + f + `.issue_number
  AND g.state IN (` + states + `) AND (g.stopped_at>` + f + `.stopped_at OR (g.stopped_at=` + f + `.stopped_at AND g.work_item_uuid>` + f + `.work_item_uuid)))`
}

// stopFeedbackNoteReplaced holds for a stop row (alias $f) once a newer stop
// comment of its issue was posted or may have been: that comment already
// replaces it for the reader, and a note would contradict it. This is final.
func stopFeedbackNoteReplaced(f string) string {
	return `(` + f + `.state NOT IN ('sent','uncertain') OR ` + stopFeedbackNoteSibling(f, `'sent','uncertain'`) + `)`
}

// stopFeedbackNoteCurrent holds for a stop row (alias $f) while it is the
// issue's newest stop comment that was posted or may have been
// (stopFeedbackNoteReplaced does not hold) and no newer stop comment of the
// issue is still to be sent (pending or intent). A newer stop comment still
// to be sent only defers the note: if it is posted, it replaces the row; if
// it is superseded unsent, the row is current again.
func stopFeedbackNoteCurrent(f string) string {
	return `NOT ` + stopFeedbackNoteReplaced(f) + ` AND NOT ` + stopFeedbackNoteSibling(f, `'pending','intent'`)
}

// stopFeedbackNoteCandidates are, for the repository ($1), the stop rows
// without a note that stopped within StopFeedbackNoteStopAge ($3), are their
// issue's current stop comment (stopFeedbackNoteCurrent) and that a later
// pull request of the same issue in the same repository supersedes: a
// publication of a later attempt of the same work item (an automatic retry)
// or of another work item covering the issue (a manual retry, a relabeled
// issue's new lane), published after the stop and within
// StopFeedbackHistory ($2), so enabling the feature does not comment on old
// work. Each row comes with the proof of its newest such publication, which
// names the pull request (stopFeedbackNotePullRequest). At most
// stopFeedbackNoteBatch rows are read per step.
const stopFeedbackNoteCandidates = `SELECT DISTINCT ON (f.repository,f.issue_number,f.work_item_uuid) f.repository,f.issue_number,f.work_item_uuid,pr.proof
 FROM stop_feedback f
 JOIN work_items w ON w.issue_numbers @> jsonb_build_array(f.issue_number)
 JOIN plans pl ON pl.id=w.plan_id AND pl.repository=f.repository
 JOIN execution_requests e ON e.work_item_uuid=w.uuid AND e.repository=f.repository
 JOIN publication_requests p ON p.candidate_id=e.id
 JOIN published_records pr ON pr.publication_id=p.id
 WHERE f.repository=$1 AND f.note_state IS NULL AND f.stopped_at>clock_timestamp()-$3::bigint*interval '1 second'
  AND (e.work_item_uuid<>f.work_item_uuid OR e.attempt>f.attempt)
  AND pr.published_at>f.stopped_at AND pr.published_at>clock_timestamp()-$2::bigint*interval '1 second'
  AND `

const stopFeedbackNoteBatch = 32

// stopFeedbackNotePullRequest reads the pull request a publication proof
// names: its pullRequest must be a JSON number in 1..2^31-1. Any other
// proof (not JSON, a string, a fraction, out of range) names none, and the
// row gets no note; it never fails the step.
func stopFeedbackNotePullRequest(proof []byte) (int, bool) {
	var p struct {
		PullRequest json.RawMessage `json:"pullRequest"`
	}
	if json.Unmarshal(proof, &p) != nil {
		return 0, false
	}
	// A JSON integer is exactly what ParseInt accepts (JSON has no sign
	// plus, leading zero, fraction or exponent in an integer).
	n, err := strconv.ParseInt(string(p.PullRequest), 10, 64)
	if err != nil || n < 1 || n > 2147483647 {
		return 0, false
	}
	return int(n), true
}

// RecordStopFeedbackNotes journals a pending note for every stop comment of
// the repository that a later pull request of its issue supersedes
// (stopFeedbackNoteCandidates, at most stopFeedbackNoteBatch per call) and
// that is its issue's current stop comment when read. A row gets at most
// one note over its lifetime (the update requires no note yet). A stop
// comment that a newer one replaces right after the read keeps its note
// pending until the sweep supersedes it; it is never begun. It returns the
// notes it recorded.
func (db *DB) RecordStopFeedbackNotes(ctx context.Context, repository string) (int64, error) {
	if !feedbackRepository.MatchString(repository) {
		return 0, ErrStopFeedback
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var total int64
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if AssertComponent(ctx, tx, "release-manager") != nil {
			return ErrStopFeedback
		}
		rows, err := tx.QueryContext(ctx, stopFeedbackNoteCandidates+stopFeedbackNoteCurrent("f")+`
 ORDER BY f.repository,f.issue_number,f.work_item_uuid,pr.published_at DESC,p.id DESC LIMIT `+strconv.Itoa(stopFeedbackNoteBatch),
			repository, stopSeconds(StopFeedbackHistory), stopSeconds(StopFeedbackNoteStopAge))
		if err != nil {
			return ErrStopFeedback
		}
		type candidate struct {
			StopFeedback
			pull int
		}
		var found []candidate
		for rows.Next() {
			var c candidate
			var proof []byte
			if err := rows.Scan(&c.Repository, &c.IssueNumber, &c.WorkItem, &proof); err != nil {
				rows.Close()
				return ErrStopFeedback
			}
			if pull, ok := stopFeedbackNotePullRequest(proof); ok {
				c.pull = pull
				found = append(found, c)
			}
		}
		if rows.Close() != nil || rows.Err() != nil {
			return ErrStopFeedback
		}
		for _, c := range found {
			result, err := tx.ExecContext(ctx, `UPDATE stop_feedback f SET note_state='pending',note_created_at=clock_timestamp(),note_pull_request=$4
 WHERE f.repository=$1 AND f.issue_number=$2 AND f.work_item_uuid=$3 AND f.note_state IS NULL`, c.Repository, c.IssueNumber, c.WorkItem, c.pull)
			if err != nil {
				return ErrStopFeedback
			}
			n, err := result.RowsAffected()
			if err != nil {
				return ErrStopFeedback
			}
			total += n
		}
		return nil
	})
	if err != nil {
		return 0, ErrStopFeedback
	}
	return total, nil
}

// SweepStopFeedbackNotes records every note send left in intent for longer
// than StopFeedbackIntentAge as uncertain, which is final, and supersedes
// every pending note of the repository that is older than
// StopFeedbackPendingAge or whose stop row a newer posted stop comment
// replaced (stopFeedbackNoteReplaced). A newer stop comment still to be sent
// only defers a note: it is superseded only once that comment is posted. It
// returns the notes it changed.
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
 WHERE f.repository=$1 AND f.note_state='pending' AND (f.note_created_at<=clock_timestamp()-interval '` + pendingAge + ` seconds' OR ` + stopFeedbackNoteReplaced("f") + `)`,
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
	// A note past StopFeedbackPendingAge is never begun, even before the
	// sweep supersedes it: the update re-checks the age when it runs, so a
	// note that expired while the step waited (for example on a repository
	// disconnect's lock) stays pending, and a disconnect no longer counts it.
	pendingAge := `f.note_created_at>clock_timestamp()-interval '` + strconv.FormatInt(stopSeconds(StopFeedbackPendingAge), 10) + ` seconds'`
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if AssertComponent(ctx, tx, "release-manager") != nil {
			return ErrStopFeedback
		}
		f := &n.Stop
		err := tx.QueryRowContext(ctx, `SELECT `+stopFeedbackColumns+`,f.note_pull_request FROM stop_feedback f
 WHERE f.repository=$1 AND f.note_state='pending' AND `+pendingAge+` AND `+stopFeedbackNoteCurrent("f")+`
 ORDER BY f.note_created_at,f.issue_number LIMIT 1 FOR UPDATE OF f SKIP LOCKED`, repository).Scan(&f.Repository, &f.IssueNumber, &f.WorkItem, &f.Attempt, &f.IntakeGeneration, &f.Stage, &f.Stop, &f.StoppedAt, &n.PullRequest)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil || !n.valid() {
			return ErrStopFeedback
		}
		result, err := tx.ExecContext(ctx, `UPDATE stop_feedback f SET note_state='intent',note_started_at=clock_timestamp()
 WHERE f.repository=$1 AND f.issue_number=$2 AND f.work_item_uuid=$3 AND f.note_state='pending' AND `+pendingAge, f.Repository, f.IssueNumber, f.WorkItem)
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
// intent, started within its send bound (feedbackSendable), and no newer posted stop comment replaced its stop row
// (stopFeedbackNoteReplaced). A newer stop comment recorded after the note
// began but not yet posted does not stop it: refusing would supersede the
// note for good even if that comment is never posted, and the newer comment,
// when posted, names itself the current stop. The sender checks it
// immediately before the forge call.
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
 WHERE f.repository=$1 AND f.issue_number=$2 AND f.work_item_uuid=$3 AND f.note_state='intent' AND `+feedbackSendable("f.note_started_at", StopFeedbackIntentAge)+` AND f.note_pull_request=$4 AND NOT `+stopFeedbackNoteReplaced("f")+`)`,
		n.Stop.Repository, n.Stop.IssueNumber, n.Stop.WorkItem, n.PullRequest).Scan(&live); err != nil {
		return false, ErrStopFeedback
	}
	return live, nil
}

// ReleaseStopFeedbackNote returns an intent note to pending when its write
// fence could not be evaluated, so no forge call happened, and not past its
// send bound (as ReleaseStopFeedback).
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
 WHERE repository=$1 AND issue_number=$2 AND work_item_uuid=$3 AND note_state='intent' AND `+feedbackSendable("note_started_at", StopFeedbackIntentAge), n.Stop.Repository, n.Stop.IssueNumber, n.Stop.WorkItem)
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
