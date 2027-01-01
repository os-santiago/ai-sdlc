package store

import (
	"context"
	"database/sql"
	"regexp"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
)

var externalRepairCommandID = regexp.MustCompile(`^external-repair-command-[a-f0-9]{64}$`)
var externalRepairCandidateID = regexp.MustCompile(`^execution-[a-f0-9]{64}$`)

// ExternalRepairRound is a stored round with its derivation state: the
// signed hand-off it was given (empty until handed off) and, once pushed, the
// repaired publication and that publication's candidate.
type ExternalRepairRound struct {
	ExternalReviewRoundRecord
	HandoffID, RepublicationID, RepublishedCandidateID string
}

// ExternalRepairRounds returns a publication's rounds in round order with
// their derivation state (release manager).
func (db *DB) ExternalRepairRounds(ctx context.Context, publicationID string) ([]ExternalRepairRound, error) {
	if !publicationIDPattern.MatchString(publicationID) {
		return nil, ErrExternalReview
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return nil, ErrExternalReview
	}
	rows, e := db.Pool.QueryContext(ctx, `SELECT r.id,r.publication_id,r.round,r.lineage,r.lineage_sha256,r.items,r.feedback_sha256,r.deadline_at,r.state,r.result_head,
 COALESCE(r.handoff_id,''),COALESCE(r.republication_id,''),COALESCE(p.candidate_id,'')
 FROM external_review_rounds r LEFT JOIN external_repair_executions x ON x.round_id=r.id
 LEFT JOIN publication_requests p ON p.id=r.republication_id AND p.candidate_id=x.child_request_id AND p.state='published'
 WHERE r.publication_id=$1 ORDER BY r.round LIMIT 4`, publicationID)
	if e != nil {
		return nil, observationError(e)
	}
	defer rows.Close()
	out := []ExternalRepairRound{}
	for rows.Next() {
		var r ExternalRepairRound
		if rows.Scan(&r.ID, &r.PublicationID, &r.Round, &r.Lineage, &r.LineageSHA256, &r.Items, &r.FeedbackSHA256, &r.DeadlineAt, &r.State, &r.ResultHead,
			&r.HandoffID, &r.RepublicationID, &r.RepublishedCandidateID) != nil {
			return nil, ErrExternalReview
		}
		// A pushed round names its published republication of the round's
		// own child.
		if r.State == "pushed" && (r.RepublicationID == "" || r.RepublishedCandidateID == "") {
			return nil, ErrExternalReview
		}
		out = append(out, r)
	}
	if rows.Err() != nil || len(out) > 3 {
		return nil, ErrExternalReview
	}
	return out, nil
}

// ExternalRepairCandidate is the release manager's view of a captured
// candidate a round starts from: its work item and workspace tree digests.
type ExternalRepairCandidate struct {
	WorkItemID, SourceTreeSHA256, CandidateTreeSHA256 string
}

// ReadExternalRepairCandidate reads a captured candidate (release manager).
func (db *DB) ReadExternalRepairCandidate(ctx context.Context, candidateID string) (ExternalRepairCandidate, error) {
	var c ExternalRepairCandidate
	if !externalRepairCandidateID.MatchString(candidateID) {
		return c, ErrExternalReview
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return c, ErrExternalReview
	}
	if e := db.Pool.QueryRowContext(ctx, `SELECT r.work_item_uuid,c.source_tree_sha256,c.candidate_tree_sha256 FROM execution_candidates c JOIN execution_requests r ON r.id=c.request_id
 WHERE c.request_id=$1 AND r.state='stopped' AND r.stop_reason='candidate-captured'`, candidateID).Scan(&c.WorkItemID, &c.SourceTreeSHA256, &c.CandidateTreeSHA256); e != nil {
		return ExternalRepairCandidate{}, observationError(e)
	}
	return c, nil
}

// HandOffExternalRepairRound records, in the caller's outbox transaction,
// that a planned, live round was handed to the orchestrator with commandID.
// A round is handed off at most once.
func HandOffExternalRepairRound(ctx context.Context, tx *sql.Tx, roundID, commandID string) error {
	if tx == nil || !externalRoundID.MatchString(roundID) || !externalRepairCommandID.MatchString(commandID) || AssertComponent(ctx, tx, "release-manager") != nil {
		return ErrExternalReview
	}
	result, e := tx.ExecContext(ctx, `UPDATE external_review_rounds SET handoff_id=$2
 WHERE id=$1 AND state='planned' AND handoff_id IS NULL AND deadline_at>clock_timestamp()`, roundID, commandID)
	if e != nil {
		return ErrExternalReview
	}
	if n, e := result.RowsAffected(); e != nil || n != 1 {
		return ErrExternalReview
	}
	return nil
}

// ReadExternalRepairRound reads one round for the orchestrator's derivation.
// It reports only the round's own columns; the orchestrator cannot read the
// publication journal.
func ReadExternalRepairRound(ctx context.Context, tx *sql.Tx, roundID string) (ExternalRepairRound, error) {
	var r ExternalRepairRound
	if tx == nil || !externalRoundID.MatchString(roundID) || AssertComponent(ctx, tx, "orchestrator") != nil {
		return r, ErrExternalReview
	}
	var live bool
	if e := tx.QueryRowContext(ctx, `SELECT id,publication_id,round,lineage,lineage_sha256,items,feedback_sha256,deadline_at,state,result_head,COALESCE(handoff_id,''),deadline_at>clock_timestamp()
 FROM external_review_rounds WHERE id=$1`, roundID).Scan(&r.ID, &r.PublicationID, &r.Round, &r.Lineage, &r.LineageSHA256, &r.Items, &r.FeedbackSHA256, &r.DeadlineAt, &r.State, &r.ResultHead, &r.HandoffID, &live); e != nil {
		return ExternalRepairRound{}, observationError(e)
	}
	if !live || r.State != "planned" || authority.Digest(r.Lineage) != r.LineageSHA256 || authority.Digest(r.Items) != r.FeedbackSHA256 {
		return ExternalRepairRound{}, ErrExternalReview
	}
	return r, nil
}

// ExternalRepairPrevious is the previous round of a publication and the
// child generation it derived (orchestrator): a later round starts from that
// child's candidate and from its pushed head.
type ExternalRepairPrevious struct {
	RoundID, State, ResultHead, ChildRequestID string
}

// ReadExternalRepairPrevious reads round n of a publication and its child.
func ReadExternalRepairPrevious(ctx context.Context, tx *sql.Tx, publicationID string, round int) (ExternalRepairPrevious, error) {
	var p ExternalRepairPrevious
	if tx == nil || !publicationIDPattern.MatchString(publicationID) || round < 1 || round > 3 || AssertComponent(ctx, tx, "orchestrator") != nil {
		return p, ErrExternalReview
	}
	if e := tx.QueryRowContext(ctx, `SELECT r.id,r.state,r.result_head,x.child_request_id FROM external_review_rounds r
 JOIN external_repair_executions x ON x.round_id=r.id WHERE r.publication_id=$1 AND r.round=$2`, publicationID, round).Scan(&p.RoundID, &p.State, &p.ResultHead, &p.ChildRequestID); e != nil {
		return ExternalRepairPrevious{}, observationError(e)
	}
	return p, nil
}

// ReadExternalRepairStart reports the attempt and model configuration digest
// of a captured start candidate (orchestrator).
func ReadExternalRepairStart(ctx context.Context, tx *sql.Tx, candidateID string) (int, string, error) {
	if tx == nil || !externalRepairCandidateID.MatchString(candidateID) || AssertComponent(ctx, tx, "orchestrator") != nil {
		return 0, "", ErrExternalReview
	}
	var attempt int
	var config string
	if e := tx.QueryRowContext(ctx, `SELECT r.attempt,m.config_digest FROM execution_candidates c JOIN execution_requests r ON r.id=c.request_id
 JOIN execution_models m ON m.request_id=c.request_id AND m.allocation_id=c.allocation_id
 WHERE c.request_id=$1 AND r.state='stopped' AND r.stop_reason='candidate-captured'`, candidateID).Scan(&attempt, &config); e != nil {
		return 0, "", observationError(e)
	}
	return attempt, config, nil
}

// LockExternalRepairWork takes the work item's ledger locks in the order
// every model transition uses (original budget, review repair budget, then
// the work item) and reports whether the work item is still running.
func LockExternalRepairWork(ctx context.Context, tx *sql.Tx, work string) error {
	if tx == nil || !modelUUID.MatchString(work) || AssertComponent(ctx, tx, "orchestrator") != nil {
		return ErrExternalReview
	}
	if _, e := tx.ExecContext(ctx, `SELECT public.lock_repair_parent_budget($1::uuid)`, work); e != nil {
		return ErrExternalReview
	}
	var status string
	if tx.QueryRowContext(ctx, `SELECT status FROM work_items WHERE uuid=$1 FOR UPDATE`, work).Scan(&status) != nil || status != "running" {
		return ErrExternalReview
	}
	return nil
}

// ExternalRepairReservation is one derived child generation and its
// allowance. The allowance is a new, bounded per-round allowance (the
// reviewed per-attempt model limits), not a transfer of the original's
// remaining capacity: the operator's maxRounds bounds how many exist.
type ExternalRepairReservation struct {
	ChildRequestID, RoundID, WorkItemID, StartCandidateID, ChildAllocationID string
	Attempt                                                                  int
	HandoffDigest                                                            string
	Payload                                                                  []byte
	Limits                                                                   ModelLimits
	ResponseLimit                                                            int
	ExpiresAt                                                                time.Time
}

// maxExternalRepairAttempt is the highest external review repair child
// attempt: the published candidate is at most attempt 3 (an original and
// two repairs under the per-kind repair budget, issue #1876), followed by
// at most externalreview.MaxRoundsLimit (3) rounds. The table's attempt
// check repeats it (0112).
const maxExternalRepairAttempt = 6

func (r ExternalRepairReservation) valid() bool {
	return externalRepairCandidateID.MatchString(r.ChildRequestID) && externalRoundID.MatchString(r.RoundID) && modelUUID.MatchString(r.WorkItemID) &&
		externalRepairCandidateID.MatchString(r.StartCandidateID) && r.StartCandidateID != r.ChildRequestID && modelUUID.MatchString(r.ChildAllocationID) &&
		r.Attempt >= 2 && r.Attempt <= maxExternalRepairAttempt && modelDigest.MatchString(r.HandoffDigest) && len(r.Payload) >= 1 && len(r.Payload) <= 16384 &&
		validModelLimits(r.Limits, modelmailbox.MaxRequests, modelmailbox.MaxAllocationInputBytes, modelmailbox.MaxAllocationOutputBytes) && r.ResponseLimit >= 1 && int64(r.ResponseLimit) <= r.Limits.OutputBytes && !r.ExpiresAt.IsZero()
}

// InsertExternalRepairReservation inserts the child lineage and allowance in
// the caller's signed inbox transaction. The unique round, attempt and
// allocation keys refuse a second child.
func InsertExternalRepairReservation(ctx context.Context, tx *sql.Tx, r ExternalRepairReservation) error {
	if tx == nil || !r.valid() || AssertComponent(ctx, tx, "orchestrator") != nil {
		return ErrExternalReview
	}
	if _, e := tx.ExecContext(ctx, `INSERT INTO external_repair_executions(child_request_id,round_id,work_item_uuid,start_candidate_id,child_allocation_id,attempt,handoff_digest,child_payload,expires_at)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, r.ChildRequestID, r.RoundID, r.WorkItemID, r.StartCandidateID, r.ChildAllocationID, r.Attempt, r.HandoffDigest, r.Payload, r.ExpiresAt); e != nil {
		return ErrExternalReview
	}
	if _, e := tx.ExecContext(ctx, `INSERT INTO external_repair_model_budgets(allocation_id,work_item_uuid,max_calls,max_input_bytes,max_output_bytes,response_limit,expires_at)
 VALUES($1,$2,$3,$4,$5,$6,$7)`, r.ChildAllocationID, r.WorkItemID, r.Limits.Calls, r.Limits.InputBytes, r.Limits.OutputBytes, r.ResponseLimit, r.ExpiresAt); e != nil {
		return ErrExternalReview
	}
	return nil
}

// CheckExternalRepairReservation re-reads the exact reservation after the
// transaction's waits: its payload, a reserved allowance, a still planned and
// live round, and a running work item.
func CheckExternalRepairReservation(ctx context.Context, tx *sql.Tx, child string, payload []byte) error {
	if tx == nil || AssertComponent(ctx, tx, "orchestrator") != nil {
		return ErrExternalReview
	}
	var raw []byte
	if tx.QueryRowContext(ctx, `SELECT x.child_payload FROM external_repair_executions x
 JOIN external_repair_model_budgets b ON b.allocation_id=x.child_allocation_id AND b.work_item_uuid=x.work_item_uuid
 JOIN external_review_rounds r ON r.id=x.round_id JOIN work_items w ON w.uuid=x.work_item_uuid
 WHERE x.child_request_id=$1 AND x.expires_at>clock_timestamp() AND b.expires_at=x.expires_at AND b.state='reserved'
 AND r.state='planned' AND r.deadline_at>clock_timestamp() AND x.expires_at<=r.deadline_at AND w.status='running'`, child).Scan(&raw) != nil || authority.Digest(raw) != authority.Digest(payload) {
		return ErrExternalReview
	}
	return nil
}
