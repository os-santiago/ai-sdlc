package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
)

// Verification repair ledger (docs/operations/verification-repair.md). The
// verifier records a refusal fact with a "candidate-failed" or missing-tests
// ("no-test-change", "no-failing-test") refusal, then
// decides once per refusal (forwarded or a terminal outcome); the
// orchestrator derives the one child in its signed inbox transaction. The
// verifier never reads a failure record; only the orchestrator does, and only
// for a forwarded refusal.

// VerificationRefusal is a repairable refusal fact: the refused verification
// and the payload and summary digests of its failure record.
type VerificationRefusal struct {
	VerificationID string
	PayloadDigest  string
	FailureDigest  string
	RecordedAt     time.Time
}

// NextVerificationRefusal returns the oldest refusal fact without a decision
// whose verification is cleaned up: no repair decision runs before the
// refused candidate's verification pods are retired. It reads only the
// policy repository's generations (#1642): another repository's refusal,
// left by a repository rotation, is never decided under this policy.
func (db *DB) NextVerificationRefusal(ctx context.Context, repository string) (VerificationRefusal, error) {
	if !laneRepository.MatchString(repository) {
		return VerificationRefusal{}, ErrExecution
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "verifier") != nil {
		return VerificationRefusal{}, ErrExecution
	}
	var r VerificationRefusal
	err := db.Pool.QueryRowContext(ctx, `SELECT f.verification_id,f.payload_digest,f.failure_digest,f.created_at FROM verification_refusals f JOIN verification_requests v ON v.id=f.verification_id
 WHERE v.state='failed' AND v.reason='comparison-failed' AND v.cleanup_state='complete' AND v.payload_digest=f.payload_digest
 AND NOT EXISTS(SELECT 1 FROM verification_repair_handoffs h WHERE h.verification_id=f.verification_id)
 AND EXISTS(SELECT 1 FROM execution_requests e WHERE e.id=v.candidate_id AND e.repository=$1)
 ORDER BY f.created_at,f.verification_id LIMIT 1`, repository).Scan(&r.VerificationID, &r.PayloadDigest, &r.FailureDigest, &r.RecordedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return VerificationRefusal{}, nil
	}
	if err != nil {
		return VerificationRefusal{}, observationError(err)
	}
	return r, nil
}

// ReadVerificationRefusal returns one refusal fact (for a stop of an
// already decided refusal).
func (db *DB) ReadVerificationRefusal(ctx context.Context, id string) (VerificationRefusal, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "verifier") != nil {
		return VerificationRefusal{}, ErrExecution
	}
	var r VerificationRefusal
	if err := db.Pool.QueryRowContext(ctx, `SELECT verification_id,payload_digest,failure_digest,created_at FROM verification_refusals WHERE verification_id=$1`, id).Scan(&r.VerificationID, &r.PayloadDigest, &r.FailureDigest, &r.RecordedAt); err != nil {
		return VerificationRefusal{}, observationError(err)
	}
	return r, nil
}

// RecordVerificationRepairHandoff records the verifier's one decision for a
// refusal: "forwarded" with the signed command, or a terminal outcome
// without one. Unique keys allow one decision per refusal and one forwarded
// handoff per work item.
func RecordVerificationRepairHandoff(ctx context.Context, tx *sql.Tx, id, work, failureDigest, outcome string, payload []byte) error {
	if AssertComponent(ctx, tx, "verifier") != nil || !modelDigest.MatchString(failureDigest) {
		return ErrExecution
	}
	var digest, body any
	if outcome == "forwarded" {
		if len(payload) < 1 || len(payload) > 16384 {
			return ErrExecution
		}
		digest, body = authority.Digest(payload), payload
	} else if !repair.VerificationTerminalReason(outcome) || len(payload) != 0 {
		return ErrExecution
	}
	r, e := tx.ExecContext(ctx, `INSERT INTO verification_repair_handoffs(verification_id,work_item_uuid,outcome,payload,payload_digest)
 SELECT $1,$2,$4,$5,$6 WHERE EXISTS(SELECT 1 FROM verification_refusals f JOIN verification_requests v ON v.id=f.verification_id JOIN execution_requests e ON e.id=v.candidate_id
 WHERE f.verification_id=$1 AND f.failure_digest=$3 AND e.work_item_uuid=$2 AND v.state='failed' AND v.reason='comparison-failed' AND v.cleanup_state='complete')`, id, work, failureDigest, outcome, body, digest)
	if e != nil {
		return ErrExecution
	}
	if n, e := r.RowsAffected(); e != nil || n != 1 {
		return ErrExecution
	}
	return nil
}

// NextVerificationRejectedStop returns the oldest decision that needs a
// signed rejection fact: a terminal outcome, or a forwarded repair whose
// child can no longer reach the worker (repairUnreachableFor). No execution
// is manufactured. Only decisions of repository (the policy repository)
// are returned.
func (db *DB) NextVerificationRejectedStop(ctx context.Context, repository string) (id, reason, child string, err error) {
	if !laneRepository.MatchString(repository) {
		return "", "", "", ErrExecution
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "verifier") != nil {
		return "", "", "", ErrExecution
	}
	err = db.Pool.QueryRowContext(ctx, `SELECT h.verification_id,CASE WHEN h.outcome='forwarded' THEN 'expired' ELSE h.outcome END,COALESCE(r.child_request_id,'')
 FROM verification_repair_handoffs h JOIN model_budgets b ON b.work_item_uuid=h.work_item_uuid
 LEFT JOIN execution_repairs r ON r.work_item_uuid=h.work_item_uuid AND r.parent_verification_id=h.verification_id
 WHERE NOT EXISTS(SELECT 1 FROM verification_repair_stops s WHERE s.verification_id=h.verification_id)
 AND (h.outcome<>'forwarded' OR (`+repairUnreachableFor(verificationParentCandidate("h.verification_id"))+` AND NOT EXISTS(SELECT 1 FROM execution_requests e WHERE e.id=r.child_request_id)))
 AND EXISTS(SELECT 1 FROM verification_requests q JOIN execution_requests e ON e.id=q.candidate_id WHERE q.id=h.verification_id AND e.repository=$1)
 ORDER BY h.created_at,h.verification_id LIMIT 1`, repository).Scan(&id, &reason, &child)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", nil
	}
	if err != nil {
		return "", "", "", ErrObservationUnavailable
	}
	if reason != "expired" {
		child = ""
	}
	return
}

// RecordVerificationRejectedStop records the canonical signed rejection fact
// of a decision, once.
func RecordVerificationRejectedStop(ctx context.Context, tx *sql.Tx, s repair.VerificationStop, raw []byte) error {
	if AssertComponent(ctx, tx, "verifier") != nil || !repair.VerificationTerminalReason(s.Reason) {
		return ErrExecution
	}
	canonical, _ := json.Marshal(s)
	if !bytes.Equal(raw, canonical) {
		return ErrExecution
	}
	var outcome string
	if tx.QueryRowContext(ctx, `SELECT h.outcome FROM verification_repair_handoffs h JOIN verification_refusals f ON f.verification_id=h.verification_id
 WHERE h.verification_id=$1 AND h.work_item_uuid=$2 AND f.failure_digest=$3`, s.VerificationID, s.WorkItemID, s.FailureSHA256).Scan(&outcome) != nil {
		return ErrExecution
	}
	if outcome != s.Reason {
		if outcome != "forwarded" || s.Reason != "expired" {
			return ErrExecution
		}
		var eligible bool
		if tx.QueryRowContext(ctx, `SELECT `+repairUnreachableFor(verificationParentCandidate("$3"))+` AND COALESCE(r.child_request_id,'')=$2
 AND NOT EXISTS(SELECT 1 FROM execution_requests e WHERE e.id=r.child_request_id)
 FROM model_budgets b LEFT JOIN execution_repairs r ON r.work_item_uuid=b.work_item_uuid AND r.parent_verification_id=$3 WHERE b.work_item_uuid=$1`, s.WorkItemID, s.UnstartedChildID, s.VerificationID).Scan(&eligible) != nil || !eligible {
			return ErrExecution
		}
	}
	if _, e := tx.ExecContext(ctx, `INSERT INTO verification_repair_stops(verification_id,work_item_uuid,payload,payload_digest) VALUES($1,$2,$3,$4)`, s.VerificationID, s.WorkItemID, raw, authority.Digest(raw)); e != nil {
		return ErrExecution
	}
	return nil
}

// CloseRejectedVerificationWork is CloseRejectedWork for a committed
// verification repair stop: it accepts only the verifier's stored fact and
// already retired resources, and cannot cancel an active child, unblock work
// or touch budgets.
func CloseRejectedVerificationWork(ctx context.Context, tx *sql.Tx, s repair.VerificationStop, raw []byte, candidate string, issue int, generation int64) (string, error) {
	if AssertComponent(ctx, tx, "orchestrator") != nil {
		return "", ErrExecution
	}
	var stored []byte
	if tx.QueryRowContext(ctx, `SELECT payload FROM verification_repair_stops WHERE verification_id=$1 AND work_item_uuid=$2 AND payload_digest=$3`, s.VerificationID, s.WorkItemID, authority.Digest(raw)).Scan(&stored) != nil || !bytes.Equal(stored, raw) {
		return "", ErrExecution
	}
	// A refused child whose work already has a publication (an external
	// review repair child of a published candidate) is never closed here:
	// the publication and merge flow owns that work. The stop is then a
	// no-op instead of a closure the outbox would retry.
	var published bool
	if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM publication_handoffs p JOIN review_runs r ON r.id=p.review_id WHERE r.work_item_uuid=$1)`, s.WorkItemID).Scan(&published) != nil {
		return "", ErrExecution
	}
	if published {
		return "published", nil
	}
	return closeRejectedWork(ctx, tx, s.WorkItemID, s.Repository, candidate, s.UnstartedChildID, issue, generation)
}

// RepairRefusal is what the orchestrator authenticates for a forwarded
// verification repair: the refusal fact, the forwarded handoff's digest and
// the refused verification's signed command.
type RepairRefusal struct {
	Refusal      VerificationRefusal
	WorkItemID   string
	HandoffSHA   string
	Verification VerificationRequest
}

// ReadRepairRefusal returns a forwarded refusal for the orchestrator's signed
// derivation transaction: the verification ended as a refusal and is cleaned
// up, and the refusal fact still names its signed payload.
func ReadRepairRefusal(ctx context.Context, tx *sql.Tx, id string) (RepairRefusal, error) {
	var r RepairRefusal
	if tx == nil || AssertComponent(ctx, tx, "orchestrator") != nil {
		return r, ErrExecution
	}
	if err := tx.QueryRowContext(ctx, `SELECT f.verification_id,f.payload_digest,f.failure_digest,h.work_item_uuid,h.payload_digest,f.created_at,v.id,v.candidate_id,v.payload_digest,v.payload,v.receipt,v.expires_at
 FROM verification_refusals f JOIN verification_repair_handoffs h ON h.verification_id=f.verification_id JOIN verification_requests v ON v.id=f.verification_id
 WHERE f.verification_id=$1 AND h.outcome='forwarded' AND v.state='failed' AND v.reason='comparison-failed' AND v.cleanup_state='complete' AND v.payload_digest=f.payload_digest`, id).Scan(
		&r.Refusal.VerificationID, &r.Refusal.PayloadDigest, &r.Refusal.FailureDigest, &r.WorkItemID, &r.HandoffSHA, &r.Refusal.RecordedAt,
		&r.Verification.ID, &r.Verification.CandidateID, &r.Verification.PayloadDigest, &r.Verification.Payload, &r.Verification.Receipt, &r.Verification.ExpiresAt); err != nil {
		return RepairRefusal{}, observationError(err)
	}
	if authority.Digest(r.Verification.Payload) != r.Verification.PayloadDigest {
		return RepairRefusal{}, ErrExecution
	}
	return r, nil
}

// ReadRejectedVerificationRefusal is ReadRepairRefusal for the closure of a
// stopped decision of any outcome.
func ReadRejectedVerificationRefusal(ctx context.Context, tx *sql.Tx, id string) (VerificationRefusal, VerificationRequest, error) {
	var f VerificationRefusal
	var v VerificationRequest
	if tx == nil || AssertComponent(ctx, tx, "orchestrator") != nil {
		return f, v, ErrExecution
	}
	if err := tx.QueryRowContext(ctx, `SELECT f.verification_id,f.payload_digest,f.failure_digest,f.created_at,v.id,v.candidate_id,v.payload_digest,v.payload,v.receipt,v.expires_at
 FROM verification_refusals f JOIN verification_requests v ON v.id=f.verification_id
 WHERE f.verification_id=$1 AND v.state='failed' AND v.reason='comparison-failed' AND v.cleanup_state='complete' AND v.payload_digest=f.payload_digest`, id).Scan(
		&f.VerificationID, &f.PayloadDigest, &f.FailureDigest, &f.RecordedAt, &v.ID, &v.CandidateID, &v.PayloadDigest, &v.Payload, &v.Receipt, &v.ExpiresAt); err != nil {
		return VerificationRefusal{}, VerificationRequest{}, observationError(err)
	}
	if authority.Digest(v.Payload) != v.PayloadDigest {
		return VerificationRefusal{}, VerificationRequest{}, ErrExecution
	}
	return f, v, nil
}

// MaxVerificationRepairSummaryBytes bounds the filtered summary a child reads.
const MaxVerificationRepairSummaryBytes = 4096

// InsertVerificationRepairReservation is InsertRepairReservation for a
// verification repair: in the caller's authenticated inbox transaction it
// inserts the child lineage (parent_verification_id), the child allowance
// and the filtered summary the child reads, with the refusal's reason (a
// missing-tests reason only with the empty summary; schema 55 binds the
// reason to the failure record's). The lineage keys keep one repair per kind
// and attempt of an issue, and the chain key keeps one repair of either kind
// under the shared budget (0112).
func InsertVerificationRepairReservation(ctx context.Context, tx *sql.Tx, work, verification, failureDigest, parent, parentAllocation, child, childAllocation, handoffDigest string, payload []byte, a RepairAllowance, reason string, summary []byte, chain RepairChain) error {
	if AssertComponent(ctx, tx, "orchestrator") != nil || len(payload) < 1 || len(payload) > 16384 || !modelDigest.MatchString(handoffDigest) || !modelDigest.MatchString(failureDigest) ||
		len(summary) < 1 || len(summary) > MaxVerificationRepairSummaryBytes || !repairFeedback(reason, summary) || !chain.valid() {
		return ErrExecution
	}
	var found string
	if tx.QueryRowContext(ctx, `SELECT verification_id FROM verification_repair_handoffs WHERE verification_id=$1 AND work_item_uuid=$2 AND outcome='forwarded' AND payload_digest=$3`, verification, work, handoffDigest).Scan(&found) != nil {
		return ErrExecution
	}
	if _, e := tx.ExecContext(ctx, `INSERT INTO execution_repairs(work_item_uuid,parent_verification_id,parent_candidate_id,parent_allocation_id,child_request_id,child_allocation_id,handoff_digest,child_payload,expires_at,attempt,repair_budget,parent_repair_child) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, work, verification, parent, parentAllocation, child, childAllocation, handoffDigest, payload, a.ExpiresAt, chain.Attempt, chain.Budget, chain.parentChild(parent)); e != nil {
		return ErrExecution
	}
	if _, e := tx.ExecContext(ctx, `INSERT INTO repair_model_budgets(work_item_uuid,allocation_id,max_calls,max_input_bytes,max_output_bytes,response_limit,expires_at) VALUES($1,$2,$3,$4,$5,$6,$7)`, work, childAllocation, a.Limits.Calls, a.Limits.InputBytes, a.Limits.OutputBytes, a.ResponseLimit, a.ExpiresAt); e != nil {
		return ErrExecution
	}
	if _, e := tx.ExecContext(ctx, `INSERT INTO verification_repair_feedback(child_request_id,verification_id,failure_digest,reason,summary,summary_digest) VALUES($1,$2,$3,$4,$5,$6)`, child, verification, failureDigest, reason, summary, authority.Digest(summary)); e != nil {
		return ErrExecution
	}
	return nil
}

// repairFeedback reports whether a child's feedback row is well formed: a
// "candidate-failed" or "candidate-analysis" summary, or a fixed-feedback reason with exactly the
// canonical empty summary (its child gets fixed feedback and nothing
// candidate-derived).
func repairFeedback(reason string, summary []byte) bool {
	if repair.SummaryRefusal(reason) {
		// A valid summary of the shape its reason admits: a candidate-failed
		// summary never lists analysis failures, a candidate-analysis one
		// only them (repair.SummaryShape, issue #1872).
		var s failuresummary.Summary
		return authority.DecodeStrict(summary, &s) == nil && failuresummary.Valid(s) && repair.SummaryShape(reason, s)
	}
	empty, _ := json.Marshal(failuresummary.Empty())
	return repair.FixedFeedbackRefusal(reason) && bytes.Equal(summary, empty)
}

// ReadVerificationRepairPreparation exposes the filtered summary only for an
// exact child the orchestrator committed. It cannot discover or create
// another repair. The caller filters the summary again with the manifest's
// secret literals.
func (db *DB) ReadVerificationRepairPreparation(ctx context.Context, request string, payload []byte) (repair.Assignment, VerificationCandidate, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	deny := func() (repair.Assignment, VerificationCandidate, error) {
		return repair.Assignment{}, VerificationCandidate{}, ErrExecution
	}
	if AssertComponent(ctx, db.Pool, "worker") != nil {
		return deny()
	}
	var parent, verification, failure, reason, digest string
	var child, summary []byte
	var calls int
	if db.Pool.QueryRowContext(ctx, `SELECT r.parent_candidate_id,r.parent_verification_id,f.failure_digest,f.reason,r.child_payload,f.summary,f.summary_digest,b.max_calls
 FROM execution_repairs r JOIN repair_model_budgets b ON b.work_item_uuid=r.work_item_uuid AND b.allocation_id=r.child_allocation_id
 JOIN verification_repair_feedback f ON f.child_request_id=r.child_request_id AND f.verification_id=r.parent_verification_id
 JOIN execution_requests original ON original.id=r.parent_candidate_id AND original.work_item_uuid=r.work_item_uuid
 JOIN work_items w ON w.uuid=r.work_item_uuid
 WHERE r.child_request_id=$1 AND r.parent_review_id IS NULL AND r.expires_at>clock_timestamp() AND b.expires_at=r.expires_at
 AND original.attempt=r.attempt-1 AND original.state='stopped' AND original.stop_reason='candidate-captured' AND w.status='running'
 AND (b.state IN ('reserved','active') OR (b.state='stopped' AND b.stop_reason='candidate-captured')
 OR (b.state='stopped' AND b.stop_reason='uncertain-outcome' AND EXISTS(SELECT 1 FROM execution_failures ef WHERE ef.request_id=r.child_request_id AND ef.exit_code=$2)))`, request, candidate.ModelFailureExitCode).Scan(&parent, &verification, &failure, &reason, &child, &summary, &digest, &calls) != nil ||
		!bytes.Equal(child, payload) || len(summary) < 1 || len(summary) > MaxVerificationRepairSummaryBytes || authority.Digest(summary) != digest || !repairFeedback(reason, summary) {
		return deny()
	}
	var s failuresummary.Summary
	if authority.DecodeStrict(summary, &s) != nil || !failuresummary.Valid(s) || !repair.SummaryShape(reason, s) {
		return deny()
	}
	if canonical, _ := json.Marshal(s); !bytes.Equal(canonical, summary) {
		return deny()
	}
	p, e := db.ReadCapturedCandidate(ctx, parent)
	if e != nil {
		return deny()
	}
	a := repair.Assignment{Reference: repair.Reference{ParentCandidateID: parent, VerificationID: verification, FailureSHA256: failure, ParentTreeSHA256: p.Record.CandidateTreeSHA256, OriginalTreeSHA256: p.Record.SourceTreeSHA256},
		VerificationFailure: &s, RemainingCalls: calls}
	if !repair.SummaryRefusal(reason) {
		// A missing-tests refusal: the child gets the reason of its fixed
		// feedback and no summary (repairFeedback checked it is empty). A
		// candidate-analysis child keeps its analysis summary, which
		// selects its own prompt section (issue #1872).
		a.VerificationFailure, a.Refusal = nil, reason
	}
	return a, p, nil
}
