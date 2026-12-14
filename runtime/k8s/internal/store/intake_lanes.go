package store

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strconv"
	"time"
)

// LaneSettle is how long a lane of a repository keeps it busy after its last
// recorded activity when nothing of it is pending (docs/operations/
// repository-lanes.md). The stages hand work to each other through separate
// controllers, so between one stage's verdict and the next stage's request
// there is a short moment with nothing pending; the settle window covers it.
// It is longer than the intake scan bound (90 s), so a merge that lands
// after a scan read main still keeps the repository busy when that scan
// checks the lane.
const LaneSettle = 5 * time.Minute

// LaneHoldReason is the bounded reason of a hold, in logs, the flow console
// and metrics.
const LaneHoldReason = "repository-busy"

// LaneQuery names the issue about to be recorded and the authority it is
// recorded under.
type LaneQuery struct {
	Repository        string
	Issue             int
	AuthorityRevision string
	ConfigDigest      string
}

var laneRepository = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

func (q LaneQuery) valid() bool {
	return laneRepository.MatchString(q.Repository) && q.Issue >= 1 && q.Issue <= 2147483647 && modelDigest.MatchString(q.AuthorityRevision) && modelDigest.MatchString(q.ConfigDigest)
}

// ErrLaneCheck is the single error of the lane check: driver errors and SQL
// are never returned.
var ErrLaneCheck = errors.New("repository lane check unavailable")

// laneBlockerQuery returns the lowest other issue of the repository whose
// lane is not terminal, or NULL. A lane is not terminal while any of these
// holds:
//
//   - its newest intake revision is eligible under the current authority and
//     configuration, and planning has not processed it yet (admission and
//     planning are pending), unless admission already decided against it or
//     its signed delivery is exhausted;
//   - a delivery run of the issue has not finished (merged, delivery still
//     running or awaiting an approval);
//   - one of its work items merged within the settle window;
//   - one of its unmerged work items has an uncertain publication or merge
//     effect (begun, neither acknowledged nor known unsent): a quarantine
//     holds the repository until it is resolved, whatever the work item's
//     status;
//   - one of its live (ready or running) unmerged work items has a pending
//     request at any stage (queued and unexpired, or claimed, including a
//     lapsed claim awaiting recovery), a published pull request the merge
//     loop may still merge under the current authority, or any activity
//     within the settle window. Activity is the latest of the work item's
//     update, each generation's last change (a stop records it), each
//     request's creation, the claim lease of a verification, review,
//     publication or merge (a short lease renewed while the stage works, so
//     its end follows the verdict by at most one lease), the publication
//     and the merge. A generation's claim is not activity: it is sized to
//     the whole generation and outlives a stop.
//
// A withdrawn or superseded work item (blocked or failed) is terminal except
// for an uncertain effect or a running delivery, because no stage selects
// it any more.
var laneBlockerQuery = `WITH items AS (
 SELECT w.uuid, w.status, w.updated_at, i.value::int AS issue
 FROM work_items w JOIN plans p ON p.id=w.plan_id
 CROSS JOIN LATERAL jsonb_array_elements_text(w.issue_numbers) i(value)
 WHERE p.repository=$1
), live AS (
 SELECT x.issue, x.status, x.updated_at,
  EXISTS(SELECT 1 FROM execution_requests e JOIN publication_requests p ON p.candidate_id=e.id JOIN merge_requests m ON m.publication_id=p.id
   WHERE e.work_item_uuid=x.uuid AND (m.state='merged' OR EXISTS(SELECT 1 FROM merge_effects f WHERE f.request_id=m.id AND f.completed_at IS NOT NULL))) AS merged,
  EXISTS(SELECT 1 FROM execution_requests e JOIN publication_requests p ON p.candidate_id=e.id JOIN merge_requests m ON m.publication_id=p.id
   WHERE e.work_item_uuid=x.uuid AND (m.merged_at>clock_timestamp()-$5::bigint*interval '1 second'
    OR EXISTS(SELECT 1 FROM merge_effects f WHERE f.request_id=m.id AND f.completed_at>clock_timestamp()-$5::bigint*interval '1 second'))) AS recently_merged,
  EXISTS(SELECT 1 FROM execution_requests e JOIN publication_requests p ON p.candidate_id=e.id
   WHERE e.work_item_uuid=x.uuid AND (
    EXISTS(SELECT 1 FROM publication_effects f WHERE f.request_id=p.id AND f.completed_at IS NULL AND f.not_sent_at IS NULL)
    OR EXISTS(SELECT 1 FROM merge_requests m JOIN merge_effects f ON f.request_id=m.id WHERE m.publication_id=p.id AND f.completed_at IS NULL AND f.not_sent_at IS NULL))) AS uncertain,
  EXISTS(SELECT 1 FROM execution_requests e WHERE e.work_item_uuid=x.uuid AND (e.state='claimed' OR (e.state='queued' AND e.expires_at>clock_timestamp())))
  OR EXISTS(SELECT 1 FROM execution_requests e JOIN verification_requests v ON v.candidate_id=e.id WHERE e.work_item_uuid=x.uuid AND (v.state='claimed' OR (v.state='queued' AND v.expires_at>clock_timestamp())))
  OR EXISTS(SELECT 1 FROM execution_requests e JOIN review_runs r ON r.candidate_id=e.id WHERE e.work_item_uuid=x.uuid AND (r.state='claimed' OR (r.state='queued' AND r.expires_at>clock_timestamp())))
  OR EXISTS(SELECT 1 FROM execution_requests e JOIN publication_requests p ON p.candidate_id=e.id WHERE e.work_item_uuid=x.uuid AND (p.state='claimed' OR (p.state='queued' AND p.expires_at>clock_timestamp())))
  OR EXISTS(SELECT 1 FROM execution_requests e JOIN publication_requests p ON p.candidate_id=e.id JOIN merge_requests m ON m.publication_id=p.id WHERE e.work_item_uuid=x.uuid AND (m.state='claimed' OR (m.state='queued' AND m.expires_at>clock_timestamp()))) AS pending,
  EXISTS(SELECT 1 FROM execution_requests e JOIN publication_requests p ON p.candidate_id=e.id JOIN published_records d ON d.publication_id=p.id
   WHERE e.work_item_uuid=x.uuid AND e.authority_revision=$3 AND p.state='published'
    AND NOT EXISTS(SELECT 1 FROM merge_requests m WHERE m.publication_id=p.id AND (m.state='merged' OR (m.state='failed' AND m.reason<>'` + MergeNotSent + `')))
    AND (SELECT count(*) FROM merge_requests m WHERE m.publication_id=p.id)<` + strconv.Itoa(MergeAttempts) + `) AS awaiting_merge,
  GREATEST(x.updated_at,
   (SELECT max(e.updated_at) FROM execution_requests e WHERE e.work_item_uuid=x.uuid),
   (SELECT max(GREATEST(v.created_at,v.claim_until)) FROM execution_requests e JOIN verification_requests v ON v.candidate_id=e.id WHERE e.work_item_uuid=x.uuid),
   (SELECT max(GREATEST(r.created_at,r.claim_until)) FROM execution_requests e JOIN review_runs r ON r.candidate_id=e.id WHERE e.work_item_uuid=x.uuid),
   (SELECT max(GREATEST(p.created_at,p.claim_until,d.published_at)) FROM execution_requests e JOIN publication_requests p ON p.candidate_id=e.id LEFT JOIN published_records d ON d.publication_id=p.id WHERE e.work_item_uuid=x.uuid),
   (SELECT max(GREATEST(m.created_at,m.claim_until,m.merged_at)) FROM execution_requests e JOIN publication_requests p ON p.candidate_id=e.id JOIN merge_requests m ON m.publication_id=p.id WHERE e.work_item_uuid=x.uuid)
  ) AS last_activity
 FROM items x WHERE x.issue<>$2
)
SELECT min(issue) FROM (
 SELECT h.issue_number AS issue FROM intake_heads h
  JOIN intake_revisions r ON r.repository=h.repository AND r.issue_number=h.issue_number AND r.generation=h.generation
  LEFT JOIN planning_heads ph ON ph.repository=h.repository AND ph.issue_number=h.issue_number
  WHERE h.repository=$1 AND h.issue_number<>$2 AND h.generation>0 AND r.config_digest=$4
   AND convert_from(r.payload,'UTF8')::jsonb->>'eligible'='true'
   AND convert_from(r.payload,'UTF8')::jsonb->>'authorityRevision'=$3
   AND COALESCE(ph.generation,0)<h.generation
   AND NOT EXISTS(SELECT 1 FROM admissions a WHERE a.repository=h.repository AND a.issue_number=h.issue_number AND a.issue_revision=r.revision||':'||h.generation AND a.decision<>'accepted')
   AND NOT EXISTS(SELECT 1 FROM authorized_outbox o WHERE o.producer='intake' AND o.event_id=r.event_id AND o.exhausted)
 UNION ALL
 SELECT d.issue_number FROM delivery_runs d WHERE d.repository=$1 AND d.issue_number<>$2 AND d.finished_at IS NULL
 UNION ALL
 SELECT l.issue FROM live l WHERE l.recently_merged OR (NOT l.merged AND l.uncertain)
  OR (l.status IN ('ready','running') AND NOT l.merged AND (l.pending OR l.awaiting_merge OR l.last_activity>clock_timestamp()-$5::bigint*interval '1 second'))
) busy`

// RepositoryLaneBlocker returns the lowest other issue of the repository
// whose lane is not terminal (laneBlockerQuery), or 0 when there is none, so
// the intake may record q.Issue's eligible revision now. It runs in the
// intake's recording transaction, after the caller took the repository's
// lane lock (LockRepositoryLane), so two scans cannot both see a free
// repository. The issue itself is never its own blocker: a new revision of
// an issue supersedes its own earlier lane, exactly as before.
func RepositoryLaneBlocker(ctx context.Context, tx *sql.Tx, q LaneQuery) (int, error) {
	if tx == nil || !q.valid() {
		return 0, ErrLaneCheck
	}
	if AssertComponent(ctx, tx, "intake") != nil {
		return 0, ErrLaneCheck
	}
	var blocker sql.NullInt64
	if err := tx.QueryRowContext(ctx, laneBlockerQuery, q.Repository, q.Issue, q.AuthorityRevision, q.ConfigDigest, int64(LaneSettle/time.Second)).Scan(&blocker); err != nil {
		return 0, ErrLaneCheck
	}
	if !blocker.Valid {
		return 0, nil
	}
	if blocker.Int64 < 1 || blocker.Int64 > 2147483647 {
		return 0, ErrLaneCheck
	}
	return int(blocker.Int64), nil
}

// LockRepositoryLane serializes the lane check and the recording of an
// eligible revision of one repository until the transaction ends (a
// transaction-scoped advisory lock keyed by the repository). The intake's
// cursor lease already admits one scan per repository and configuration;
// the lock also covers two configurations scanning one repository.
func LockRepositoryLane(ctx context.Context, tx *sql.Tx, repository string) error {
	if tx == nil || !laneRepository.MatchString(repository) {
		return ErrLaneCheck
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('ai-sdlc.intake-lane:'||$1, 0))`, repository); err != nil {
		return ErrLaneCheck
	}
	return nil
}

// HoldIssue records that issue waits for blocker's lane. It reports whether
// the hold is new (the issue was not held before, or its last hold was
// released), so the caller logs a hold once rather than on every scan.
func HoldIssue(ctx context.Context, tx *sql.Tx, repository string, issue, blocker int) (bool, error) {
	if tx == nil || !laneRepository.MatchString(repository) || issue < 1 || blocker < 1 || issue == blocker {
		return false, ErrLaneCheck
	}
	var active sql.NullBool
	err := tx.QueryRowContext(ctx, `SELECT released_at IS NULL FROM intake_lane_holds WHERE repository=$1 AND issue_number=$2 FOR UPDATE`, repository, issue).Scan(&active)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, ErrLaneCheck
	}
	// One statement time (now()) for both columns of a renewed hold keeps
	// observed_at >= held_since.
	if _, err = tx.ExecContext(ctx, `INSERT INTO intake_lane_holds AS h(repository,issue_number,blocking_issue) VALUES($1,$2,$3)
 ON CONFLICT(repository,issue_number) DO UPDATE SET blocking_issue=EXCLUDED.blocking_issue,
  held_since=CASE WHEN h.released_at IS NULL THEN h.held_since ELSE now() END,
  observed_at=GREATEST(now(),h.held_since), released_at=NULL`, repository, issue, blocker); err != nil {
		return false, ErrLaneCheck
	}
	return !(active.Valid && active.Bool), nil
}

// ReleaseIssueHold ends issue's hold, if any (it was recorded, or it is no
// longer eligible).
func ReleaseIssueHold(ctx context.Context, tx *sql.Tx, repository string, issue int) error {
	if tx == nil || !laneRepository.MatchString(repository) || issue < 1 {
		return ErrLaneCheck
	}
	if _, err := tx.ExecContext(ctx, `UPDATE intake_lane_holds SET released_at=GREATEST(clock_timestamp(),held_since) WHERE repository=$1 AND issue_number=$2 AND released_at IS NULL`, repository, issue); err != nil {
		return ErrLaneCheck
	}
	return nil
}

// ReleaseStaleHolds ends the holds of the repository that a complete scan
// started at since did not renew: the issue was closed, lost its label or
// its authorization while held. It returns how many holds remain.
func ReleaseStaleHolds(ctx context.Context, db *DB, repository string, since time.Time) (int, error) {
	if db == nil || !laneRepository.MatchString(repository) || since.IsZero() {
		return 0, ErrLaneCheck
	}
	var held int
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := AssertComponent(ctx, tx, "intake"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE intake_lane_holds SET released_at=GREATEST(clock_timestamp(),held_since) WHERE repository=$1 AND released_at IS NULL AND observed_at<$2`, repository, since); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT count(*) FROM intake_lane_holds WHERE repository=$1 AND released_at IS NULL`, repository).Scan(&held)
	})
	if err != nil {
		return 0, ErrLaneCheck
	}
	return held, nil
}
