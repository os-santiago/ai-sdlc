package store

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
)

// ErrStopFeedback never carries driver errors or row contents.
var ErrStopFeedback = errors.New("stop feedback journal denied")

// Stop feedback stages and stops (migration 0075; 0077 adds the review stage
// and its criterion-conflict stop, 0079 the already-satisfied-unconfirmed
// verification stop, 0081 the module-mismatch verification stop, and 0082
// the already-satisfied-unconfirmed-modified verification stop of the
// modified-files evidence, 0086 the review-changes-requested review
// stop of a terminal request for changes, and 0093 the review-stopped review
// stop of a review without a verdict). The stops are the closed set
// internal/stopfeedback renders; the store only checks membership.
const (
	StopStageGeneration   = "generation"
	StopStageVerification = "verification"
	StopStageReview       = "review"
)

var stopFeedbackStops = map[string]string{
	"generation-no-change": StopStageGeneration, "repair-no-change": StopStageGeneration, "generation-stopped": StopStageGeneration,
	"verification-refused": StopStageVerification, "verification-stopped": StopStageVerification, "already-satisfied-unconfirmed": StopStageVerification,
	"already-satisfied-unconfirmed-modified": StopStageVerification,
	"module-mismatch":                        StopStageVerification,
	ReviewCriterionConflict:                  StopStageReview,
	ReviewChangesRequestedStop:               StopStageReview,
	ReviewStoppedStop:                        StopStageReview,
}

// ReviewStoppedStop is the review stop of a review that ended without a
// verdict (issue #1650): uncertain, expired, at its step budget
// (ReviewBudgetExhausted), at its model provider (ReviewModelStopReasons) or
// at a model answer the response policy refused (ReviewResponsePolicyReasons);
// never a withdrawn authority (revoked).
const ReviewStoppedStop = "review-stopped"

// ReviewStoppedReasons are the review stop reasons of ReviewStoppedStop.
var ReviewStoppedReasons = append(append([]string{"uncertain", "expired", ReviewBudgetExhausted}, ReviewModelStopReasons...), ReviewResponsePolicyReasons...)

// ReviewChangesRequestedStop is the review stop of a terminal request for
// changes (issue #1504): the review asked for changes and no review repair
// can follow (stopFeedbackCandidateQuery).
const ReviewChangesRequestedStop = "review-changes-requested"

// StopCandidate is the terminal stop of a work item's newest attempt that
// StopFeedbackCandidates found for one of the work item's issues. It carries
// only enumerated journal values (stop reasons, an exit code, the repair
// parent's kind), never payloads or output.
type StopCandidate struct {
	Repository       string
	IssueNumber      int
	WorkItem         string
	Attempt          int
	IntakeGeneration int64
	Stage            string
	// Generation: the execution request's stop reason, its observed worker
	// exit code (nil when none) and its repair parent's kind ("verification",
	// "review" or "" for none).
	StopReason string
	ExitCode   *int
	RepairKind string
	// Verification: the verification request's failure reason, and from
	// its stop record (verification_stops, "" when there is none) the decide
	// reason and the already-satisfied detail (migration 0079): the
	// independent reviewer's outcome and the evidence kind.
	VerificationReason   string
	VerificationDecision string
	Review               string
	Evidence             string
	// Review: the review run's failure reason (only ReviewCriterionConflict,
	// a terminal "request-changes" and ReviewStoppedReasons are candidates).
	ReviewReason string
	StoppedAt    time.Time
}

// StopFeedback is one journaled stop comment: the issue, the work item and
// attempt it reports, the issue's intake generation when it was recorded,
// and the fixed stop it renders.
type StopFeedback struct {
	Repository       string
	IssueNumber      int
	WorkItem         string
	Attempt          int
	IntakeGeneration int64
	Stage            string
	Stop             string
	StoppedAt        time.Time
}

// StopFeedbackPerIssue bounds the stop comments one issue can receive across
// all its lanes; superseded rows (never sent) do not count.
const StopFeedbackPerIssue = 5

// StopFeedbackIntentAge is how long a send may stay in intent before
// SweepStopFeedback records it uncertain (as AdmissionFeedbackIntentAge).
const StopFeedbackIntentAge = 10 * time.Minute

// StopFeedbackPendingAge is how long a pending row may wait to be sent; an
// older one is superseded instead of posted late.
const StopFeedbackPendingAge = 24 * time.Hour

// StopFeedbackHistory bounds the stops StopFeedbackCandidates looks at:
// a stop older than this is never reported, so enabling the feature does not
// comment on old work.
const StopFeedbackHistory = 24 * time.Hour

// StopFeedbackGenerationSettle is how long a generation stop must be the
// work item's last change before it is reported (LaneSettle): no stage
// continues a stopped generation, and the window covers a hand-off the check
// cannot see. StopFeedbackVerificationSettle is the verification
// equivalent (LaneMaxIdle): a refused verification may still be forwarded to
// a verification repair, whose derivation can wait for a whole signed
// hand-off before execution_repairs records it. A refusal that is already
// decided terminal (the refused candidate is itself a repair child, or the
// verifier recorded a terminal repair hand-off outcome for it; issue #1552)
// can be forwarded to nothing, so it waits only
// StopFeedbackGenerationSettle.
const (
	StopFeedbackGenerationSettle   = LaneSettle
	StopFeedbackVerificationSettle = LaneMaxIdle
)

var stopFeedbackWorkItem = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// stopFeedbackBatch bounds the candidates one scan reads.
const stopFeedbackBatch = 16

func (f StopFeedback) valid() bool {
	stage, ok := stopFeedbackStops[f.Stop]
	return ok && stage == f.Stage && feedbackRepository.MatchString(f.Repository) && f.IssueNumber >= 1 && f.IssueNumber <= 2147483647 &&
		stopFeedbackWorkItem.MatchString(f.WorkItem) && f.Attempt >= 1 && f.Attempt <= 16 && f.IntakeGeneration >= 1 && !f.StoppedAt.IsZero()
}

// stopFeedbackLaneCurrent holds for an issue (repository $r, issue $i), a
// work item ($w), its stopped attempt ($a), the stop time ($s) and an intake
// generation ($g) while the stop is still the issue's latest word: the
// issue's newest intake revision is generation $g, is eligible, and planning
// has processed it (an edited or relabeled issue, or one whose new revision
// admission did not accept, has a newer revision that planning has not
// processed); the work item is neither completed nor withdrawn (blocked); it
// has no newer attempt and no publication (a published lane, and with it
// every external review repair child, ends at review, publication or merge,
// never here: its pull request may still be open); and no other work item of the issue was planned or
// started a generation after the stop (a relabeled issue's new lane); and
// the stop itself is younger than StopFeedbackHistory, so a row recorded
// just inside the window is never begun, fenced or kept pending past it. An
// earlier lane of the issue does not count: most stops leave their work item
// running, so its status says nothing. A revision payload that
// is not a JSON object (never written by the intake) counts as not eligible
// instead of failing the statement. Its placeholders are
// substituted by stopFeedbackCurrent and stopFeedbackCandidateQuery.
var stopFeedbackLaneCurrent = `$s>clock_timestamp()-interval '` + strconv.FormatInt(stopSeconds(StopFeedbackHistory), 10) + ` seconds'
 AND EXISTS(SELECT 1 FROM intake_heads h JOIN intake_revisions v ON v.repository=h.repository AND v.issue_number=h.issue_number AND v.generation=h.generation
  JOIN planning_heads ph ON ph.repository=h.repository AND ph.issue_number=h.issue_number
  WHERE h.repository=$r AND h.issue_number=$i AND h.generation=$g AND ph.generation>=h.generation
   AND CASE WHEN convert_from(v.payload,'UTF8') ~ '^\s*\{' THEN convert_from(v.payload,'UTF8')::jsonb->>'eligible'='true' ELSE false END)
 AND EXISTS(SELECT 1 FROM work_items cw WHERE cw.uuid=$w AND cw.status NOT IN ('completed','blocked'))
 AND NOT EXISTS(SELECT 1 FROM execution_requests ce WHERE ce.work_item_uuid=$w AND ce.attempt>$a)
 AND NOT EXISTS(SELECT 1 FROM publication_requests cp JOIN execution_requests cpe ON cpe.id=cp.candidate_id WHERE cpe.work_item_uuid=$w)
 AND NOT EXISTS(SELECT 1 FROM work_items ow JOIN plans op ON op.id=ow.plan_id WHERE op.repository=$r AND ow.issue_numbers @> jsonb_build_array($i) AND ow.uuid<>$w
  AND (ow.created_at>$s OR EXISTS(SELECT 1 FROM execution_requests oe WHERE oe.work_item_uuid=ow.uuid AND oe.created_at>$s)))`

func stopFeedbackPredicate(r, i, w, a, s, g string) string {
	return strings.NewReplacer("$r", r, "$i", i, "$w", w, "$a", a, "$s", s, "$g", g).Replace(stopFeedbackLaneCurrent)
}

// stopFeedbackCurrent is stopFeedbackLaneCurrent for a journal row (alias f).
var stopFeedbackCurrent = stopFeedbackPredicate("f.repository", "f.issue_number", "f.work_item_uuid", "f.attempt", "f.stopped_at", "f.intake_generation")

// stopFeedbackCandidateQuery returns the terminal stops of work items of the
// repository ($1), newest first, that have no journal row yet, at most
// stopFeedbackBatch. A candidate is the work item's newest attempt, for each
// of its issues, and is either
//
//   - a generation stop: the request stopped without a captured candidate,
//     for any reason except a withdrawn authority (authority-revoked), and
//     its last change is older than StopFeedbackGenerationSettle ($2); or
//   - a verification stop: the candidate was captured and its verification
//     failed, for any reason except a withdrawn authority (revoked), with
//     its stop record's decision and already-satisfied detail when it has
//     one (verification_stops, migration 0079), it has
//     no repair derived from it and none can be derived any more (the
//     candidate is itself a repair child that cannot be repaired again,
//     stopFeedbackSpentChild, or the verifier recorded a terminal repair
//     hand-off outcome for the refusal, such as terminal-rejection or
//     not-authorized (migration 0088, issue #1552), or the candidate's own
//     request expired: a verification repair is derived only before then,
//     as repairUnreachableFor), and its last activity (creation or lease) is older
//     than StopFeedbackGenerationSettle ($2) when the refusal is decided
//     terminal (a repair child or a terminal hand-off) and
//     StopFeedbackVerificationSettle ($3) otherwise; or
//   - a review stop: the candidate's review stopped as
//     ReviewCriterionConflict (issue #1022), or as a request for changes
//     (issue #1504) that no review repair was derived from and none can be
//     derived any more (the candidate is itself a repair child that cannot
//     be repaired again, stopFeedbackSpentChild, or the candidate's own
//     request expired: Handoff records a terminal outcome then), with its cleanup
//     complete, and its last activity (creation or lease) is older than
//     StopFeedbackGenerationSettle ($2): no repair or later stage follows
//     that stop; or it stopped without a verdict (ReviewStoppedReasons,
//     issue #1650: a review is one run per verified candidate, so such a
//     stop is terminal for the attempt), with the same cleanup and settle;
//
// none being an external review repair child, within StopFeedbackHistory
// ($4), while the stop is current (stopFeedbackLaneCurrent, with the issue's
// present intake generation) and the issue has not reached
// StopFeedbackPerIssue rows (so a capped issue never crowds the batch).
var stopFeedbackCandidateQuery = `WITH stops AS (
 SELECT r.repository, i.value::int AS issue, r.work_item_uuid AS work, r.id, r.attempt, r.created_at AS requested_at,
  'generation' AS stage, r.stop_reason, f.exit_code,
  CASE WHEN x.parent_verification_id IS NOT NULL THEN 'verification' WHEN x.parent_review_id IS NOT NULL THEN 'review' ELSE '' END AS repair_kind,
  '' AS verification_reason, '' AS verification_decision, '' AS verification_review, '' AS verification_evidence, '' AS review_reason, r.updated_at AS stopped_at
 FROM execution_requests r JOIN work_items w ON w.uuid=r.work_item_uuid JOIN plans p ON p.id=w.plan_id
 CROSS JOIN LATERAL jsonb_array_elements_text(w.issue_numbers) i(value)
 LEFT JOIN execution_failures f ON f.request_id=r.id
 LEFT JOIN execution_repairs x ON x.child_request_id=r.id
 WHERE r.repository=$1 AND p.repository=$1 AND r.state='stopped' AND r.stop_reason NOT IN ('candidate-captured','authority-revoked','repository-disconnected')
  AND NOT EXISTS(SELECT 1 FROM external_repair_executions xr WHERE xr.child_request_id=r.id)
  AND r.updated_at<=clock_timestamp()-$2::bigint*interval '1 second' AND r.updated_at>clock_timestamp()-$4::bigint*interval '1 second'
 UNION ALL
 SELECT r.repository, i.value::int, r.work_item_uuid, r.id, r.attempt, r.created_at,
  'verification', '', NULL, '', v.reason, COALESCE(vs.decision,''), COALESCE(vs.review,''), COALESCE(vs.evidence,''), '', GREATEST(v.created_at,v.claim_until)
 FROM verification_requests v JOIN execution_requests r ON r.id=v.candidate_id JOIN work_items w ON w.uuid=r.work_item_uuid JOIN plans p ON p.id=w.plan_id
 CROSS JOIN LATERAL jsonb_array_elements_text(w.issue_numbers) i(value)
 LEFT JOIN verification_stops vs ON vs.verification_id=v.id
 WHERE r.repository=$1 AND p.repository=$1 AND r.state='stopped' AND r.stop_reason='candidate-captured' AND v.state='failed' AND v.reason<>'revoked'
  AND NOT EXISTS(SELECT 1 FROM external_repair_executions xr WHERE xr.child_request_id=r.id)
  AND NOT EXISTS(SELECT 1 FROM execution_repairs x WHERE x.parent_verification_id=v.id)
  AND (` + stopFeedbackVerificationDecided + `
   OR r.expires_at<=clock_timestamp())
  AND GREATEST(v.created_at,v.claim_until)<=clock_timestamp()-(CASE WHEN ` + stopFeedbackVerificationDecided + ` THEN $2 ELSE $3 END)::bigint*interval '1 second'
  AND GREATEST(v.created_at,v.claim_until)>clock_timestamp()-$4::bigint*interval '1 second'
 UNION ALL
 SELECT r.repository, i.value::int, r.work_item_uuid, r.id, r.attempt, r.created_at,
  'review', '', NULL, '', '', '', '', '', v.reason, GREATEST(v.created_at,v.claim_until)
 FROM review_runs v JOIN execution_requests r ON r.id=v.candidate_id JOIN work_items w ON w.uuid=r.work_item_uuid JOIN plans p ON p.id=w.plan_id
 CROSS JOIN LATERAL jsonb_array_elements_text(w.issue_numbers) i(value)
 WHERE r.repository=$1 AND p.repository=$1 AND v.work_item_uuid=r.work_item_uuid AND v.state='failed' AND v.cleanup_state='complete'
  AND (v.reason='` + ReviewCriterionConflict + `' OR v.reason IN (` + stopFeedbackReviewStoppedReasons + `) OR (v.reason='request-changes'
   AND NOT EXISTS(SELECT 1 FROM execution_repairs x WHERE x.parent_review_id=v.id)
   AND (` + stopFeedbackSpentChild("x.parent_review_id") + `
    OR ` + stopFeedbackPerKindReviewDecided + `
    OR r.expires_at<=clock_timestamp())))
  AND NOT EXISTS(SELECT 1 FROM external_repair_executions xr WHERE xr.child_request_id=r.id)
  AND GREATEST(v.created_at,v.claim_until)<=clock_timestamp()-$2::bigint*interval '1 second' AND GREATEST(v.created_at,v.claim_until)>clock_timestamp()-$4::bigint*interval '1 second'
)
SELECT s.repository, s.issue, s.work::text, s.attempt, h.generation, s.stage, s.stop_reason, s.exit_code, s.repair_kind, s.verification_reason, s.verification_decision, s.verification_review, s.verification_evidence, s.review_reason, s.stopped_at
FROM stops s JOIN intake_heads h ON h.repository=s.repository AND h.issue_number=s.issue
WHERE s.issue>0 AND NOT EXISTS(SELECT 1 FROM stop_feedback e WHERE e.repository=s.repository AND e.issue_number=s.issue AND e.work_item_uuid=s.work)
 AND (SELECT count(*) FROM stop_feedback c WHERE c.repository=s.repository AND c.issue_number=s.issue AND c.state<>'superseded')<` + strconv.Itoa(StopFeedbackPerIssue) + `
 AND ` + stopFeedbackPredicate("s.repository", "s.issue", "s.work", "s.attempt", "s.stopped_at", "h.generation") + `
ORDER BY s.stopped_at DESC, s.issue LIMIT ` + strconv.Itoa(stopFeedbackBatch)

// stopFeedbackReviewStoppedReasons is ReviewStoppedReasons as an SQL list
// of literals (fixed constants, never input).
var stopFeedbackReviewStoppedReasons = "'" + strings.Join(ReviewStoppedReasons, "','") + "'"

// stopFeedbackVerificationDecided holds for a refused verification (alias v)
// of a candidate (alias r) when no repair can ever be derived from it: the
// candidate is itself a repair child that cannot be repaired again
// (stopFeedbackSpentChild), or the verifier already recorded a terminal
// outcome for its repair hand-off (one decision per refusal, migration
// 0049).
var stopFeedbackVerificationDecided = `(` + stopFeedbackSpentChild("x.parent_verification_id") + `
   OR EXISTS(SELECT 1 FROM verification_repair_handoffs vh WHERE vh.verification_id=v.id AND vh.outcome<>'forwarded'))`

// stopFeedbackPerKindReviewDecided holds for a request for changes (alias
// v) of a per-kind first repair's candidate (alias r, a budget-2 child that
// could still get the review repair) once the verifier recorded a terminal
// outcome for its review repair hand-off (issue #1876), as
// stopFeedbackVerificationDecided does for verification. An original's or
// a shared-budget child's request for changes is decided as before.
const stopFeedbackPerKindReviewDecided = `(EXISTS(SELECT 1 FROM execution_repairs x WHERE x.child_request_id=r.id AND x.repair_budget=2)
     AND EXISTS(SELECT 1 FROM review_repair_handoffs rh WHERE rh.review_id=v.id AND rh.outcome<>'forwarded'))`

// stopFeedbackSpentChild holds when the candidate (alias r) is a repair child
// that no repair of the refusal's kind can follow: it was derived under the
// shared budget (a work item has one repair at most), it is a second repair
// (attempt 3: both kinds spent), or it is itself a repair of that kind
// (kind names the lineage column of the refusal's kind; a repair never
// follows a repair of the same kind). A first repair under the per-kind
// budget refused by the other kind can still be repaired, so its stop waits
// for the decision or the candidate's own request expiry (issue #1876).
func stopFeedbackSpentChild(kind string) string {
	return `EXISTS(SELECT 1 FROM execution_repairs x WHERE x.child_request_id=r.id AND (x.repair_budget=1 OR x.attempt=3 OR ` + kind + ` IS NOT NULL))`
}

func stopSeconds(d time.Duration) int64 { return int64(d / time.Second) }

// StopFeedbackCandidates returns the terminal stops of the repository that
// have no journal row yet (stopFeedbackCandidateQuery). Only the release
// manager reads them.
func (db *DB) StopFeedbackCandidates(ctx context.Context, repository string) ([]StopCandidate, error) {
	if !feedbackRepository.MatchString(repository) {
		return nil, ErrStopFeedback
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var out []StopCandidate
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if AssertComponent(ctx, tx, "release-manager") != nil {
			return ErrStopFeedback
		}
		rows, err := tx.QueryContext(ctx, stopFeedbackCandidateQuery, repository, stopSeconds(StopFeedbackGenerationSettle), stopSeconds(StopFeedbackVerificationSettle), stopSeconds(StopFeedbackHistory))
		if err != nil {
			return ErrStopFeedback
		}
		defer rows.Close()
		for rows.Next() {
			var c StopCandidate
			var code sql.NullInt64
			if rows.Scan(&c.Repository, &c.IssueNumber, &c.WorkItem, &c.Attempt, &c.IntakeGeneration, &c.Stage, &c.StopReason, &code, &c.RepairKind, &c.VerificationReason, &c.VerificationDecision, &c.Review, &c.Evidence, &c.ReviewReason, &c.StoppedAt) != nil {
				return ErrStopFeedback
			}
			if code.Valid {
				n := int(code.Int64)
				c.ExitCode = &n
			}
			out = append(out, c)
		}
		if rows.Err() != nil {
			return ErrStopFeedback
		}
		return nil
	})
	if err != nil {
		return nil, ErrStopFeedback
	}
	return out, nil
}

// StopFeedbackOutcome is the enumerated outcome of the stopped attempt's
// newest failed verification: its stop record's decide reason
// (VerificationDecisions or VerificationInfrastructureDecisions, "" when it
// has none) and the verifier's repair hand-off outcome
// ("terminal-rejection", "not-authorized", ..., "" when it has none). It
// carries only closed-set values, never a failure summary, test name,
// message or path (issue #1552).
//
// For a generation stop it carries instead the model call stop recorded with
// the stopped attempt's model-failure exit (ModelStop: one of ModelStops,
// migration 0091, issue #1634; "" when there is none), so the comment can
// name the model provider as the cause; for a review-stopped stop the model
// call stop its review's reason names (ReviewModelStopReasons, migration
// 0093, issue #1650; "" for any other reason).
type StopFeedbackOutcome struct {
	Decision  string
	Repair    string
	ModelStop string
}

// ReadStopFeedbackOutcome returns the StopFeedbackOutcome of the newest
// failed verification of the stopped attempt a verification stop row
// reports, or, for a generation stop row, the model call stop recorded with
// the stopped attempt's model-failure exit (issue #1634), or, for a
// review-stopped row, the model call stop of the attempt's failed review
// (issue #1650); the zero value for any other review stop, an attempt with
// no failed verification, or a generation or review stop without a model
// call stop.
// The caller renders only values it recognizes; a failed read never blocks
// the comment, which is then sent without them.
func (db *DB) ReadStopFeedbackOutcome(ctx context.Context, f StopFeedback) (StopFeedbackOutcome, error) {
	var out StopFeedbackOutcome
	if !f.valid() {
		return out, ErrStopFeedback
	}
	if f.Stage != StopStageVerification && f.Stage != StopStageGeneration && f.Stop != ReviewStoppedStop {
		return out, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return out, ErrStopFeedback
	}
	if f.Stop == ReviewStoppedStop {
		// The stopped attempt's failed review (one run per verified
		// candidate), when its reason names a model call stop.
		var reason string
		err := db.Pool.QueryRowContext(ctx, `SELECT v.reason FROM review_runs v JOIN execution_requests r ON r.id=v.candidate_id
 WHERE r.repository=$1 AND r.work_item_uuid=$2 AND r.attempt=$3 AND v.work_item_uuid=r.work_item_uuid AND v.state='failed'
 ORDER BY v.created_at DESC, v.id DESC LIMIT 1`, f.Repository, f.WorkItem, f.Attempt).Scan(&reason)
		if errors.Is(err, sql.ErrNoRows) {
			return StopFeedbackOutcome{}, nil
		}
		if err != nil {
			return StopFeedbackOutcome{}, ErrStopFeedback
		}
		return StopFeedbackOutcome{ModelStop: ReviewModelStop(reason)}, nil
	}
	if f.Stage == StopStageGeneration {
		// The stopped attempt's model-failure observation, when it names a
		// model call stop. A role provisioned before the column grant fails
		// this read; the comment is then sent without it.
		err := db.Pool.QueryRowContext(ctx, `SELECT COALESCE(f.model_stop,'') FROM execution_requests r
 JOIN execution_failures f ON f.request_id=r.id
 WHERE r.repository=$1 AND r.work_item_uuid=$2 AND r.attempt=$3 AND r.state='stopped' AND f.exit_code=$4
 ORDER BY r.created_at DESC, r.id DESC LIMIT 1`, f.Repository, f.WorkItem, f.Attempt, candidate.ModelFailureExitCode).Scan(&out.ModelStop)
		if errors.Is(err, sql.ErrNoRows) {
			return StopFeedbackOutcome{}, nil
		}
		if err != nil || (out.ModelStop != "" && !slices.Contains(ModelStops, out.ModelStop)) {
			return StopFeedbackOutcome{}, ErrStopFeedback
		}
		return out, nil
	}
	err := db.Pool.QueryRowContext(ctx, `SELECT COALESCE(vs.decision,''), COALESCE(vh.outcome,'') FROM execution_requests r
 JOIN verification_requests v ON v.candidate_id=r.id
 LEFT JOIN verification_stops vs ON vs.verification_id=v.id
 LEFT JOIN verification_repair_handoffs vh ON vh.verification_id=v.id
 WHERE r.repository=$1 AND r.work_item_uuid=$2 AND r.attempt=$3 AND v.state='failed'
 ORDER BY v.created_at DESC, v.id DESC LIMIT 1`, f.Repository, f.WorkItem, f.Attempt).Scan(&out.Decision, &out.Repair)
	if errors.Is(err, sql.ErrNoRows) {
		return StopFeedbackOutcome{}, nil
	}
	if err != nil {
		return StopFeedbackOutcome{}, ErrStopFeedback
	}
	return out, nil
}

// RecordStopFeedback journals a pending comment for a terminal stop. It
// records nothing, without error, when the issue and work item already have
// a row (at most one comment per lane), when the issue reached
// StopFeedbackPerIssue comments over its lifetime (the bound does not reset),
// or when the stop is no longer current. It reports whether it recorded.
func (db *DB) RecordStopFeedback(ctx context.Context, f StopFeedback) (bool, error) {
	if !f.valid() {
		return false, ErrStopFeedback
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return false, ErrStopFeedback
	}
	result, err := db.Pool.ExecContext(ctx, `INSERT INTO stop_feedback(repository,issue_number,work_item_uuid,attempt,intake_generation,stage,stop,stopped_at)
 SELECT $1::text,$2::integer,$3::uuid,$4::integer,$5::bigint,$6::text,$7::text,$8::timestamptz
 WHERE (SELECT count(*) FROM stop_feedback WHERE repository=$1::text AND issue_number=$2::integer AND state<>'superseded') < $9::bigint
  AND `+stopFeedbackPredicate("$1::text", "$2::integer", "$3::uuid", "$4::integer", "$8::timestamptz", "$5::bigint")+`
 ON CONFLICT (repository,issue_number,work_item_uuid) DO NOTHING`,
		f.Repository, f.IssueNumber, f.WorkItem, f.Attempt, f.IntakeGeneration, f.Stage, f.Stop, f.StoppedAt, StopFeedbackPerIssue)
	if err != nil {
		return false, ErrStopFeedback
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, ErrStopFeedback
	}
	return n == 1, nil
}

// SweepStopFeedback records every send left in intent for longer than
// StopFeedbackIntentAge as uncertain, which is final, and supersedes every
// pending row of the repository that is no longer current or is older than
// StopFeedbackPendingAge. It returns the rows it changed.
func (db *DB) SweepStopFeedback(ctx context.Context, repository string) (int64, error) {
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
		`UPDATE stop_feedback SET state='uncertain',finished_at=clock_timestamp()
 WHERE repository=$1 AND state='intent' AND started_at<=clock_timestamp()-interval '` + age + ` seconds'`,
		`UPDATE stop_feedback f SET state='superseded',finished_at=clock_timestamp()
 WHERE f.repository=$1 AND f.state='pending' AND (f.created_at<=clock_timestamp()-interval '` + pendingAge + ` seconds' OR NOT (` + stopFeedbackCurrent + `))`,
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

const stopFeedbackColumns = `f.repository,f.issue_number,f.work_item_uuid::text,f.attempt,f.intake_generation,f.stage,f.stop,f.stopped_at`

// BeginStopFeedback moves the oldest current pending row of the repository
// to intent and returns it. It returns false, without error, when there is
// none. Only an intent row is ever sent, and an intent is never returned
// again.
func (db *DB) BeginStopFeedback(ctx context.Context, repository string) (StopFeedback, bool, error) {
	var f StopFeedback
	if !feedbackRepository.MatchString(repository) {
		return f, false, ErrStopFeedback
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	found := false
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if AssertComponent(ctx, tx, "release-manager") != nil {
			return ErrStopFeedback
		}
		err := tx.QueryRowContext(ctx, `SELECT `+stopFeedbackColumns+` FROM stop_feedback f
 WHERE f.repository=$1 AND f.state='pending' AND `+stopFeedbackCurrent+`
 ORDER BY f.created_at,f.issue_number LIMIT 1 FOR UPDATE OF f SKIP LOCKED`, repository).Scan(&f.Repository, &f.IssueNumber, &f.WorkItem, &f.Attempt, &f.IntakeGeneration, &f.Stage, &f.Stop, &f.StoppedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil || !f.valid() {
			return ErrStopFeedback
		}
		result, err := tx.ExecContext(ctx, `UPDATE stop_feedback SET state='intent',started_at=clock_timestamp()
 WHERE repository=$1 AND issue_number=$2 AND work_item_uuid=$3 AND state='pending'`, f.Repository, f.IssueNumber, f.WorkItem)
		if err != nil {
			return ErrStopFeedback
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return ErrStopFeedback
		}
		found = true
		return nil
	})
	if err != nil {
		return StopFeedback{}, false, ErrStopFeedback
	}
	if !found {
		return StopFeedback{}, false, nil
	}
	return f, true, nil
}

// StopFeedbackLive is the write fence: the row is still in intent, started
// within its send bound (feedbackSendable) and still current. The sender checks it immediately before the forge call.
func (db *DB) StopFeedbackLive(ctx context.Context, f StopFeedback) (bool, error) {
	if !f.valid() {
		return false, ErrStopFeedback
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return false, ErrStopFeedback
	}
	var live bool
	if err := db.Pool.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM stop_feedback f
 WHERE f.repository=$1 AND f.issue_number=$2 AND f.work_item_uuid=$3 AND f.state='intent' AND `+feedbackSendable("f.started_at", StopFeedbackIntentAge)+` AND `+stopFeedbackCurrent+`)`, f.Repository, f.IssueNumber, f.WorkItem).Scan(&live); err != nil {
		return false, ErrStopFeedback
	}
	return live, nil
}

// ReleaseStopFeedback returns an intent to pending when its write fence could
// not be evaluated (a journal read failed), so no forge call happened: the
// next step retries it under the same fence, and an intent that is never
// released still ages to uncertain, never to a second send. An intent past
// its send bound (feedbackSendable) is not released: repository quiescence
// may already have stopped counting it, so it only ages to uncertain.
func (db *DB) ReleaseStopFeedback(ctx context.Context, f StopFeedback) error {
	if !f.valid() {
		return ErrStopFeedback
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return ErrStopFeedback
	}
	result, err := db.Pool.ExecContext(ctx, `UPDATE stop_feedback SET state='pending',started_at=NULL
 WHERE repository=$1 AND issue_number=$2 AND work_item_uuid=$3 AND state='intent' AND `+feedbackSendable("started_at", StopFeedbackIntentAge), f.Repository, f.IssueNumber, f.WorkItem)
	if err != nil {
		return ErrStopFeedback
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return ErrStopFeedback
	}
	return nil
}

// FinishStopFeedback records a send's outcome exactly once from intent:
// "sent" with the ID of the posted comment, "uncertain" (the forge call may
// have happened) or "superseded" (the write fence stopped it before any
// forge call).
func (db *DB) FinishStopFeedback(ctx context.Context, f StopFeedback, state string, commentID int64) error {
	if !f.valid() || (state == "sent") != (commentID > 0) || commentID < 0 {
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
	result, err := db.Pool.ExecContext(ctx, `UPDATE stop_feedback SET state=$4,comment_id=$5,finished_at=clock_timestamp()
 WHERE repository=$1 AND issue_number=$2 AND work_item_uuid=$3 AND state='intent'`, f.Repository, f.IssueNumber, f.WorkItem, state, id)
	if err != nil {
		return ErrStopFeedback
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return ErrStopFeedback
	}
	return nil
}
