package store

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// LaneSettle is how long a lane that stopped keeps its repository busy after
// its last recorded activity (docs/operations/repository-lanes.md). Most
// stage stops leave the work item running, so a stopped lane is one with
// nothing pending, nothing waiting for its next stage and no pull request
// awaiting its merge; the settle window covers a hand-off the check cannot
// see. It is longer than the intake scan bound (90 s), so a merge that lands
// after a scan read main still keeps the repository busy when that scan
// checks the lane.
const LaneSettle = 5 * time.Minute

// OutboxRetryHorizon bounds one signed hand-off between components: the relay
// delivers a command at most eight times within its 20-minute lifetime
// (delivery.retryDelays, about 19 minutes of waits), then marks it exhausted.
const OutboxRetryHorizon = 20 * time.Minute

// LanePlanningHorizon bounds how long an eligible revision that planning has
// not processed keeps its repository busy: two signed hand-offs (intake to
// admission, admission to the orchestrator), each within OutboxRetryHorizon.
// Past it, a revision whose admission or planning never completed (the
// orchestrator's effect keeps failing, or planning refuses under the
// autonomy mode) no longer holds the repository.
const LanePlanningHorizon = 2 * OutboxRetryHorizon

// LaneMaxIdle bounds how long a live lane that waits for its next stage (or
// for a reserved repair's generation) keeps its repository busy after its
// last activity. It covers a whole signed hand-off (OutboxRetryHorizon, for
// example execute-work while a worker restarts) and the merge loop's retry
// waits (MergeRetryWaits), so a slow hand-off is not mistaken for a stop.
const LaneMaxIdle = 30 * time.Minute

// LaneMergeWait bounds how long a published pull request the merge loop may
// still select keeps its repository busy after the lane's last activity.
// While the merge gate waits (required checks, a required review, an
// external review round) the merge loop writes nothing, so the lane looks
// idle; the bound is long enough for such waits. A pull request an upgrade
// stranded (the merge loop never selects it again because its review,
// generation or verification was recorded under another configuration) is
// recorded by the release manager (merge_strandings, issue #1508) and stops
// holding the repository at once. The remaining cost: a pull request a
// person closed, which the intake cannot tell apart, holds the repository up
// to this long unless an operator withdraws or re-labels the issue.
const LaneMergeWait = 4 * time.Hour

// LaneDeliveryMax bounds how long a delivery run that is queued or working
// (building, releasing, deploying or verifying production, including its
// soak) keeps its repository busy after its last update.
const LaneDeliveryMax = time.Hour

// LaneHistory limits the work items the check looks at to those with a
// change, a generation or a later stage's activity within it (or a later
// stage still open), so the check does not grow with every work item the
// repository ever had. Every branch about a live work item is
// already bounded by a shorter limit.
const LaneHistory = 24 * time.Hour

// LaneHoldReason is the bounded reason of a hold, in logs, the flow console
// and metrics.
const LaneHoldReason = "repository-busy"

// LaneQuery names the issue about to be recorded and the authority it is
// recorded under.
type LaneQuery struct {
	Repository        string
	Issue             int
	AuthorityRevision string
}

var laneRepository = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

func (q LaneQuery) valid() bool {
	return laneRepository.MatchString(q.Repository) && q.Issue >= 1 && q.Issue <= 2147483647 && modelDigest.MatchString(q.AuthorityRevision)
}

// ErrLaneCheck is the single error of the lane check: driver errors and SQL
// are never returned.
var ErrLaneCheck = errors.New("repository lane check unavailable")

// laneBlockerQuery returns the lowest other issue of the repository whose
// lane is not terminal (or NULL), and whether the issue's own lane is not
// terminal. Every branch but the quarantine is bounded
// by a terminal fact or a time limit, so a signal the check misses degrades
// to concurrent lanes (as before #1267), never to a repository held forever.
// The quarantine is deliberately bounded only by its resolution or by the
// operator withdrawing the issue. A work item is looked at when it, its
// generation or a later stage of its candidate (a verification, review,
// publication, merge or external review round) changed within LaneHistory
// or is still open, so a fresh merge on an old publication still counts. A
// lane is not terminal while any of these holds:
//
//   - planning: its newest intake revision is eligible under the current
//     authority (under any intake configuration of the repository) and
//     planning has not processed it, for at most LanePlanningHorizon since it
//     was recorded, unless admission decided against it or the signed
//     delivery to admission or from admission to planning is exhausted
//     (intake_plan_admission_exhausted) and its last attempt's lease ended
//     (the relay marks a delivery exhausted when it reserves that attempt,
//     before sending it). An admission-only revision (recorded while the
//     issue is held, issue #1355) is never planned into work, so it never
//     holds the repository;
//   - delivering: a delivery run of the issue is queued or claimed (building,
//     releasing, deploying or verifying production) and changed within
//     LaneDeliveryMax; a run awaiting an approval does not hold;
//   - merged: one of its work items merged within LaneSettle;
//   - quarantined: one of its unmerged work items has an uncertain
//     publication or merge effect (begun, neither acknowledged nor known
//     unsent), whatever the work item's status, until reconciliation
//     resolves it or the issue is withdrawn (its newest intake revision is
//     ineligible);
//   - pending: one of its live (ready or running) unmerged work items has a
//     pending stage request (queued and unexpired, a claimed generation
//     until its command expired, or another claimed stage request whose
//     lease lapsed less than LaneMaxIdle ago) or a planned external review
//     round before its deadline;
//   - waiting: one of those work items waits for its next stage (no
//     generation yet, a captured candidate without a verification, a passed
//     verification without a review, a passed review without a
//     publication, a forwarded review or verification repair without its
//     derivation, or a derived repair whose generation request does not
//     exist yet) with activity within LaneMaxIdle;
//   - awaiting the merge: one of those work items has a published pull
//     request the merge loop may still select (the merge selection's
//     predicates the intake can read: running work item, issue not
//     withdrawn (the merge loop selects only the issue's current intake
//     generation, so a recorded withdrawal ends it before planning blocks
//     the work item), current authority, passed review with complete
//     cleanup, no merge, no terminal merge stop, fewer than MergeAttempts,
//     and not stranded: the release manager, which evaluates the rest of
//     the merge selection (the configuration digests the intake cannot
//     read), has not recorded it in merge_strandings) with activity within
//     LaneMergeWait;
//   - settling: one of those work items had activity within LaneSettle (a
//     lane that stopped).
//
// Activity is the latest of the work item's update, each generation's last
// change, each request's creation, the lease of a verification, review,
// publication or merge (renewed while the stage works), the publication, the
// merge, and each repair hand-off or derivation. A generation's claim is not
// activity: it is sized to the whole generation and outlives a stop.
var laneBlockerQuery = `WITH lv AS MATERIALIZED (
 SELECT w.uuid, w.status, w.updated_at, i.value::int AS issue
 FROM work_items w JOIN plans p ON p.id=w.plan_id
 CROSS JOIN LATERAL jsonb_array_elements_text(w.issue_numbers) i(value)
 WHERE p.repository=$1 AND w.status IN ('ready','running')
  AND (w.updated_at>clock_timestamp()-$8::bigint*interval '1 second'
   OR EXISTS(SELECT 1 FROM execution_requests e WHERE e.work_item_uuid=w.uuid AND (e.updated_at>clock_timestamp()-$8::bigint*interval '1 second' OR e.expires_at>clock_timestamp()-$8::bigint*interval '1 second'))
   OR EXISTS(SELECT 1 FROM execution_requests e JOIN verification_requests v ON v.candidate_id=e.id WHERE e.work_item_uuid=w.uuid
    AND (v.state IN ('queued','claimed') OR GREATEST(v.created_at,v.claim_until)>clock_timestamp()-$8::bigint*interval '1 second'))
   OR EXISTS(SELECT 1 FROM execution_requests e JOIN review_runs r ON r.candidate_id=e.id WHERE e.work_item_uuid=w.uuid
    AND (r.state IN ('queued','claimed') OR GREATEST(r.created_at,r.claim_until)>clock_timestamp()-$8::bigint*interval '1 second'))
   OR EXISTS(SELECT 1 FROM execution_requests e JOIN publication_requests p ON p.candidate_id=e.id WHERE e.work_item_uuid=w.uuid
    AND (p.state IN ('queued','claimed') OR GREATEST(p.created_at,p.claim_until)>clock_timestamp()-$8::bigint*interval '1 second'
     OR EXISTS(SELECT 1 FROM merge_requests m WHERE m.publication_id=p.id AND (m.state IN ('queued','claimed') OR GREATEST(m.created_at,m.claim_until)>clock_timestamp()-$8::bigint*interval '1 second'))
     OR EXISTS(SELECT 1 FROM external_review_rounds o WHERE o.publication_id=p.id AND o.state='planned'))))
), ex AS MATERIALIZED (
 SELECT e.id, e.work_item_uuid AS work, e.state, e.expires_at, e.updated_at, e.authority_revision,
  EXISTS(SELECT 1 FROM execution_candidates c WHERE c.request_id=e.id) AS captured
 FROM execution_requests e WHERE e.work_item_uuid IN (SELECT uuid FROM lv)
), ver AS MATERIALIZED (
 SELECT v.id, v.candidate_id, x.work, v.state, v.expires_at, v.claim_until, v.created_at FROM verification_requests v JOIN ex x ON x.id=v.candidate_id
), rev AS MATERIALIZED (
 SELECT r.id, r.verification_id, x.work, r.state, r.cleanup_state, r.expires_at, r.claim_until, r.created_at FROM review_runs r JOIN ex x ON x.id=r.candidate_id
), pub AS MATERIALIZED (
 SELECT p.id, p.review_id, x.work, x.authority_revision, p.state, p.expires_at, p.claim_until, p.created_at, d.published_at
 FROM publication_requests p JOIN ex x ON x.id=p.candidate_id LEFT JOIN published_records d ON d.publication_id=p.id
), mrg AS MATERIALIZED (
 SELECT m.id, m.publication_id, u.work, m.state, m.reason, m.expires_at, m.claim_until, m.created_at, m.merged_at,
  EXISTS(SELECT 1 FROM merge_effects f WHERE f.request_id=m.id AND f.completed_at IS NOT NULL) AS effect_done
 FROM merge_requests m JOIN pub u ON u.id=m.publication_id
), rph AS MATERIALIZED (
 SELECT h.review_id AS parent, h.work_item_uuid AS work, h.created_at FROM review_repair_handoffs h WHERE h.outcome='forwarded' AND h.work_item_uuid IN (SELECT uuid FROM lv)
 UNION ALL
 SELECT h.verification_id, h.work_item_uuid, h.created_at FROM verification_repair_handoffs h WHERE h.outcome='forwarded' AND h.work_item_uuid IN (SELECT uuid FROM lv)
), rpx AS MATERIALIZED (
 SELECT x.work_item_uuid AS work, x.parent_review_id, x.parent_verification_id, x.child_request_id, x.expires_at, x.created_at
 FROM execution_repairs x WHERE x.work_item_uuid IN (SELECT uuid FROM lv)
), live AS (
 SELECT l.issue, l.status,
  EXISTS(SELECT 1 FROM mrg m WHERE m.work=l.uuid AND (m.state='merged' OR m.effect_done)) AS merged,
  EXISTS(SELECT 1 FROM ex x WHERE x.work=l.uuid AND ((x.state='queued' AND x.expires_at>clock_timestamp()) OR (x.state='claimed' AND x.expires_at>clock_timestamp()-$4::bigint*interval '1 second')))
  OR EXISTS(SELECT 1 FROM ver v WHERE v.work=l.uuid AND ((v.state='queued' AND v.expires_at>clock_timestamp()) OR (v.state='claimed' AND v.claim_until>clock_timestamp()-$5::bigint*interval '1 second')))
  OR EXISTS(SELECT 1 FROM rev r WHERE r.work=l.uuid AND ((r.state='queued' AND r.expires_at>clock_timestamp()) OR (r.state='claimed' AND r.claim_until>clock_timestamp()-$5::bigint*interval '1 second')))
  OR EXISTS(SELECT 1 FROM pub p WHERE p.work=l.uuid AND ((p.state='queued' AND p.expires_at>clock_timestamp()) OR (p.state='claimed' AND p.claim_until>clock_timestamp()-$5::bigint*interval '1 second')))
  OR EXISTS(SELECT 1 FROM mrg m WHERE m.work=l.uuid AND ((m.state='queued' AND m.expires_at>clock_timestamp()) OR (m.state='claimed' AND m.claim_until>clock_timestamp()-$5::bigint*interval '1 second')))
  OR EXISTS(SELECT 1 FROM pub p JOIN external_review_rounds o ON o.publication_id=p.id WHERE p.work=l.uuid AND o.state='planned' AND o.deadline_at>clock_timestamp()) AS pending,
  NOT EXISTS(SELECT 1 FROM ex x WHERE x.work=l.uuid)
  OR EXISTS(SELECT 1 FROM ex x WHERE x.work=l.uuid AND x.captured AND NOT EXISTS(SELECT 1 FROM ver v WHERE v.candidate_id=x.id))
  OR EXISTS(SELECT 1 FROM ver v WHERE v.work=l.uuid AND v.state='passed' AND NOT EXISTS(SELECT 1 FROM rev r WHERE r.verification_id=v.id))
  OR EXISTS(SELECT 1 FROM rev r WHERE r.work=l.uuid AND r.state='passed' AND NOT EXISTS(SELECT 1 FROM pub p WHERE p.review_id=r.id))
  OR EXISTS(SELECT 1 FROM rph h WHERE h.work=l.uuid AND NOT EXISTS(SELECT 1 FROM rpx x WHERE x.work=h.work AND (x.parent_review_id=h.parent OR x.parent_verification_id=h.parent)))
  OR EXISTS(SELECT 1 FROM rpx x WHERE x.work=l.uuid AND x.expires_at>clock_timestamp() AND NOT EXISTS(SELECT 1 FROM ex e WHERE e.id=x.child_request_id)) AS waiting,
  l.status='running' AND NOT EXISTS(SELECT 1 FROM intake_heads h JOIN intake_revisions i ON i.repository=h.repository AND i.issue_number=h.issue_number AND i.generation=h.generation
   WHERE h.repository=$1 AND h.issue_number=l.issue AND h.generation>0 AND convert_from(i.payload,'UTF8')::jsonb->>'eligible'='false')
  AND EXISTS(SELECT 1 FROM pub p JOIN rev r ON r.id=p.review_id
   WHERE p.work=l.uuid AND p.state='published' AND p.published_at IS NOT NULL AND p.authority_revision=$3 AND r.state='passed' AND r.cleanup_state='complete'
    AND NOT EXISTS(SELECT 1 FROM mrg m WHERE m.publication_id=p.id AND (m.state='merged' OR (m.state='failed' AND m.reason NOT IN (` + mergeOpenReasons + `))))
    AND (SELECT count(*) FROM mrg m WHERE m.publication_id=p.id AND m.reason<>'` + MergeRequiredCheckInfraRetry + `')<` + strconv.Itoa(MergeAttempts) + `
    AND NOT EXISTS(SELECT 1 FROM merge_strandings s WHERE s.publication_id=p.id)) AS awaiting_merge,
  GREATEST(l.updated_at,
   (SELECT max(x.updated_at) FROM ex x WHERE x.work=l.uuid),
   (SELECT max(GREATEST(v.created_at,v.claim_until)) FROM ver v WHERE v.work=l.uuid),
   (SELECT max(GREATEST(r.created_at,r.claim_until)) FROM rev r WHERE r.work=l.uuid),
   (SELECT max(GREATEST(p.created_at,p.claim_until,p.published_at)) FROM pub p WHERE p.work=l.uuid),
   (SELECT max(GREATEST(m.created_at,m.claim_until,m.merged_at)) FROM mrg m WHERE m.work=l.uuid),
   (SELECT max(h.created_at) FROM rph h WHERE h.work=l.uuid),
   (SELECT max(x.created_at) FROM rpx x WHERE x.work=l.uuid)
  ) AS last_activity
 FROM lv l
), heads AS MATERIALIZED (
 SELECT h.issue_number, h.generation, r.revision, r.event_id, r.payload
 FROM intake_heads h
 JOIN intake_revisions r ON r.repository=h.repository AND r.issue_number=h.issue_number AND r.generation=h.generation
 LEFT JOIN planning_heads ph ON ph.repository=h.repository AND ph.issue_number=h.issue_number
 WHERE h.repository=$1 AND h.generation>0 AND COALESCE(ph.generation,0)<h.generation
  AND r.observed_at>clock_timestamp()-$6::bigint*interval '1 second'
), recent_merges AS (
 SELECT m.publication_id FROM merge_requests m WHERE m.merged_at>clock_timestamp()-$4::bigint*interval '1 second'
 UNION SELECT m.publication_id FROM merge_effects f JOIN merge_requests m ON m.id=f.request_id WHERE f.completed_at>clock_timestamp()-$4::bigint*interval '1 second'
), uncertain_pubs AS (
 SELECT f.request_id AS publication_id FROM publication_effects f WHERE f.completed_at IS NULL AND f.not_sent_at IS NULL
 UNION SELECT m.publication_id FROM merge_effects f JOIN merge_requests m ON m.id=f.request_id WHERE f.completed_at IS NULL AND f.not_sent_at IS NULL
), pub_items AS MATERIALIZED (
 SELECT p.id AS publication_id, w.uuid, i.value::int AS issue
 FROM publication_requests p JOIN execution_requests e ON e.id=p.candidate_id JOIN work_items w ON w.uuid=e.work_item_uuid JOIN plans pl ON pl.id=w.plan_id
 CROSS JOIN LATERAL jsonb_array_elements_text(w.issue_numbers) i(value)
 WHERE pl.repository=$1 AND p.id IN (SELECT publication_id FROM recent_merges UNION SELECT publication_id FROM uncertain_pubs)
)
SELECT min(issue) FILTER (WHERE issue<>$2), COALESCE(bool_or(issue=$2),false) FROM (
 SELECT h.issue_number AS issue FROM heads h
  WHERE NOT EXISTS(SELECT 1 FROM admissions a WHERE a.repository=$1 AND a.issue_number=h.issue_number AND a.issue_revision=h.revision||':'||h.generation AND a.decision<>'accepted')
   AND NOT EXISTS(SELECT 1 FROM authorized_outbox o WHERE o.producer='intake' AND o.event_id=h.event_id AND o.exhausted AND (o.lease_until IS NULL OR o.lease_until<=clock_timestamp()))
   AND NOT public.intake_plan_admission_exhausted('admission-'||h.event_id)
   AND convert_from(h.payload,'UTF8')::jsonb->>'eligible'='true'
   AND COALESCE(convert_from(h.payload,'UTF8')::jsonb->>'admissionOnly','false')<>'true'
   AND convert_from(h.payload,'UTF8')::jsonb->>'authorityRevision'=$3
 UNION ALL
 SELECT d.issue_number FROM delivery_runs d WHERE d.repository=$1 AND d.finished_at IS NULL
  AND d.state IN ('queued','claimed') AND d.updated_at>clock_timestamp()-$7::bigint*interval '1 second'
 UNION ALL
 SELECT t.issue FROM pub_items t WHERE t.publication_id IN (SELECT publication_id FROM recent_merges)
 UNION ALL
 SELECT t.issue FROM pub_items t WHERE t.publication_id IN (SELECT publication_id FROM uncertain_pubs)
  AND NOT EXISTS(SELECT 1 FROM execution_requests e JOIN publication_requests p ON p.candidate_id=e.id JOIN merge_requests m ON m.publication_id=p.id
   WHERE e.work_item_uuid=t.uuid AND (m.state='merged' OR EXISTS(SELECT 1 FROM merge_effects f WHERE f.request_id=m.id AND f.completed_at IS NOT NULL)))
  AND NOT EXISTS(SELECT 1 FROM intake_heads h JOIN intake_revisions r ON r.repository=h.repository AND r.issue_number=h.issue_number AND r.generation=h.generation
   WHERE h.repository=$1 AND h.issue_number=t.issue AND h.generation>0 AND convert_from(r.payload,'UTF8')::jsonb->>'eligible'='false')
 UNION ALL
 SELECT l.issue FROM live l WHERE NOT l.merged AND (l.pending
  OR (l.waiting AND l.last_activity>clock_timestamp()-$5::bigint*interval '1 second')
  OR (l.awaiting_merge AND l.last_activity>clock_timestamp()-$9::bigint*interval '1 second')
  OR l.last_activity>clock_timestamp()-$4::bigint*interval '1 second')
) busy`

// RepositoryLaneBlocker returns the lowest other issue of the repository
// whose lane is not terminal (laneBlockerQuery), or 0 when the intake may
// record q.Issue's eligible revision now. It runs in the intake's recording
// transaction, after the caller took the repository's lane lock
// (LockRepositoryLane), so two scans cannot both see a free repository.
// An issue whose own lane is not terminal is never held: its new revision
// supersedes that lane, exactly as before, even when another issue's lane is
// active too (lanes started before the upgrade or with concurrent lanes on).
// Only an issue without a lane of its own waits for another issue's.
func RepositoryLaneBlocker(ctx context.Context, tx *sql.Tx, q LaneQuery) (int, error) {
	if tx == nil || !q.valid() {
		return 0, ErrLaneCheck
	}
	if AssertComponent(ctx, tx, "intake") != nil {
		return 0, ErrLaneCheck
	}
	var blocker sql.NullInt64
	var own bool
	if err := tx.QueryRowContext(ctx, laneBlockerQuery, q.Repository, q.Issue, q.AuthorityRevision, laneSeconds(LaneSettle), laneSeconds(LaneMaxIdle), laneSeconds(LanePlanningHorizon), laneSeconds(LaneDeliveryMax), laneSeconds(LaneHistory), laneSeconds(LaneMergeWait)).Scan(&blocker, &own); err != nil {
		return 0, ErrLaneCheck
	}
	if !blocker.Valid || own {
		return 0, nil
	}
	if blocker.Int64 < 1 || blocker.Int64 > 2147483647 {
		return 0, ErrLaneCheck
	}
	return int(blocker.Int64), nil
}

func laneSeconds(d time.Duration) int64 { return int64(d / time.Second) }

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
	// A readiness hold (migration 0078) that turns into a lane hold drops
	// its cause and base revision; the hold itself continues.
	if _, err = tx.ExecContext(ctx, `INSERT INTO intake_lane_holds AS h(repository,issue_number,blocking_issue) VALUES($1,$2,$3)
 ON CONFLICT(repository,issue_number) DO UPDATE SET blocking_issue=EXCLUDED.blocking_issue,reason='`+LaneHoldReason+`',cause='',base_revision=NULL,checking_since=NULL,cause_since=NULL,
  held_since=CASE WHEN h.released_at IS NULL THEN h.held_since ELSE now() END,
  observed_at=GREATEST(now(),h.held_since), released_at=NULL`, repository, issue, blocker); err != nil {
		return false, ErrLaneCheck
	}
	return !(active.Valid && active.Bool), nil
}

// ReleaseIssueHold ends issue's hold, if any (it was recorded, or it is no
// longer eligible).
func ReleaseIssueHold(ctx context.Context, tx *sql.Tx, repository string, issue int) error {
	_, err := ReleaseIssueHoldReport(ctx, tx, repository, issue)
	return err
}

// ReleaseIssueHoldReport is ReleaseIssueHold that also reports whether a
// hold was active and is now released, so the caller logs a release once.
func ReleaseIssueHoldReport(ctx context.Context, tx *sql.Tx, repository string, issue int) (bool, error) {
	if tx == nil || !laneRepository.MatchString(repository) || issue < 1 {
		return false, ErrLaneCheck
	}
	result, err := tx.ExecContext(ctx, `UPDATE intake_lane_holds SET released_at=GREATEST(clock_timestamp(),held_since) WHERE repository=$1 AND issue_number=$2 AND released_at IS NULL`, repository, issue)
	if err != nil {
		return false, ErrLaneCheck
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, ErrLaneCheck
	}
	return n > 0, nil
}

// AdmissionRefused reports whether admission decided issue's revision
// (the intake revision and generation, as admissions records them) and did
// not accept it (issue #1355). An undecided revision is not refused. The
// intake reads only the admission's decision column (intakeLanePrivileges);
// it runs in the intake's recording transaction.
func AdmissionRefused(ctx context.Context, tx *sql.Tx, repository string, issue int, revision string, generation int64) (bool, error) {
	if tx == nil || !laneRepository.MatchString(repository) || issue < 1 || !modelDigest.MatchString(revision) || generation < 1 {
		return false, ErrLaneCheck
	}
	var refused bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM admissions WHERE repository=$1 AND issue_number=$2 AND issue_revision=$3 AND decision<>'accepted')`,
		repository, issue, revision+":"+strconv.FormatInt(generation, 10)).Scan(&refused); err != nil {
		return false, ErrLaneCheck
	}
	return refused, nil
}

// ReleaseStaleHolds ends the holds of the repository that a complete scan
// started at since did not renew: the issue was closed, lost its label or
// its authorization while held. The holds of the issues in except (the scan
// skipped them: their authorization was unavailable) stay. It returns how
// many holds remain.
func ReleaseStaleHolds(ctx context.Context, db *DB, repository string, since time.Time, except []int) (int, error) {
	if db == nil || !laneRepository.MatchString(repository) || since.IsZero() || !validIssues(except) {
		return 0, ErrLaneCheck
	}
	var held int
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := AssertComponent(ctx, tx, "intake"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE intake_lane_holds SET released_at=GREATEST(clock_timestamp(),held_since) WHERE repository=$1 AND released_at IS NULL AND observed_at<$2 AND issue_number <> ALL($3::integer[])`, repository, since, issueArray(except)); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT count(*) FROM intake_lane_holds WHERE repository=$1 AND released_at IS NULL`, repository).Scan(&held)
	})
	if err != nil {
		return 0, ErrLaneCheck
	}
	return held, nil
}

// ReleaseRepositoryHolds ends every active lane hold (repository-busy) of
// the repository. The intake calls it after a complete scan with concurrent
// lanes on, so holds recorded before the option was set do not stay active.
// Readiness holds (migration 0078) are not lane holds and stay, and so do
// the holds of the issues in except (the scan skipped them).
func ReleaseRepositoryHolds(ctx context.Context, db *DB, repository string, except []int) error {
	if db == nil || !laneRepository.MatchString(repository) || !validIssues(except) {
		return ErrLaneCheck
	}
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := AssertComponent(ctx, tx, "intake"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE intake_lane_holds SET released_at=GREATEST(clock_timestamp(),held_since) WHERE repository=$1 AND released_at IS NULL AND reason='`+LaneHoldReason+`' AND issue_number <> ALL($2::integer[])`, repository, issueArray(except))
		return err
	})
	if err != nil {
		return ErrLaneCheck
	}
	return nil
}

// validIssues reports whether every issue number of a sweep's except list
// is positive, and the list is bounded (one scan reads at most 100 pages of
// 100 issues).
func validIssues(issues []int) bool {
	if len(issues) > 10000 {
		return false
	}
	for _, n := range issues {
		if n < 1 {
			return false
		}
	}
	return true
}

// issueArray is a sweep's except list as a PostgreSQL integer array
// literal ("{}" when empty, so the sweep behaves as without one).
func issueArray(issues []int) string {
	parts := make([]string, len(issues))
	for i, n := range issues {
		parts[i] = strconv.Itoa(n)
	}
	return "{" + strings.Join(parts, ",") + "}"
}
