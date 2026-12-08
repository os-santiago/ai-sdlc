package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
)

// ReadExternalRepairPreparation exposes the sanitized items of the round an
// exact external review repair child was derived from, and the captured start
// candidate whose tree the child starts from. It reads only a child the
// orchestrator committed (external_repair_executions with the same payload),
// whose round is still open and before its deadline, whose allowance is live
// or captured, and whose work item is running. It cannot discover or create
// another round. No raw review text exists in the journal: items are the
// sanitized, size-bounded externalreview.Item values the planner recorded.
func (db *DB) ReadExternalRepairPreparation(ctx context.Context, request string, payload []byte) (externalreview.Assignment, VerificationCandidate, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	deny := func() (externalreview.Assignment, VerificationCandidate, error) {
		return externalreview.Assignment{}, VerificationCandidate{}, ErrExecution
	}
	if AssertComponent(ctx, db.Pool, "worker") != nil {
		return deny()
	}
	var round, start, lineageDigest, feedbackDigest string
	var child, lineage, items []byte
	var attempt int
	if db.Pool.QueryRowContext(ctx, `SELECT x.round_id,x.start_candidate_id,x.child_payload,x.attempt,rr.lineage,rr.lineage_sha256,rr.items,rr.feedback_sha256
 FROM external_repair_executions x JOIN external_review_rounds rr ON rr.id=x.round_id
 JOIN external_repair_model_budgets b ON b.allocation_id=x.child_allocation_id AND b.work_item_uuid=x.work_item_uuid
 JOIN execution_requests startr ON startr.id=x.start_candidate_id AND startr.work_item_uuid=x.work_item_uuid
 JOIN work_items w ON w.uuid=x.work_item_uuid
 WHERE x.child_request_id=$1 AND x.expires_at>clock_timestamp() AND b.expires_at=x.expires_at AND x.expires_at<=rr.deadline_at
 AND rr.state='planned' AND rr.deadline_at>clock_timestamp() AND rr.handoff_id IS NOT NULL
 AND startr.attempt=x.attempt-1 AND startr.state='stopped' AND startr.stop_reason='candidate-captured' AND w.status='running'
 AND (b.state IN ('reserved','active') OR (b.state='stopped' AND b.stop_reason='candidate-captured')
 OR (b.state='stopped' AND b.stop_reason='uncertain-outcome' AND EXISTS(SELECT 1 FROM execution_failures ef WHERE ef.request_id=x.child_request_id AND ef.exit_code=$2)))`, request, candidate.ModelFailureExitCode).Scan(
		&round, &start, &child, &attempt, &lineage, &lineageDigest, &items, &feedbackDigest) != nil || !bytes.Equal(child, payload) ||
		authority.Digest(lineage) != lineageDigest {
		return deny()
	}
	var a externalreview.Assignment
	if authority.DecodeStrict(lineage, &a.Lineage) != nil || authority.DecodeStrict(items, &a.Items) != nil {
		return deny()
	}
	canonical, _ := json.Marshal(a.Items)
	if !bytes.Equal(canonical, items) || a.Lineage.ID() != round || a.Lineage.FeedbackSHA256 != feedbackDigest || !a.Valid() {
		return deny()
	}
	p, e := db.ReadCapturedCandidate(ctx, start)
	if e != nil {
		return deny()
	}
	return a, p, nil
}

// ExternalRepairModelReservation reads the allowance the orchestrator
// committed for an exact external review repair child. It binds the start
// candidate's model settings (config digest), cannot create or renew a
// budget, and does not depend on the sealed original budget's counters or
// expiry: the original only has to be captured.
func (db *DB) ExternalRepairModelReservation(ctx context.Context, request, config string) (ModelBudget, ModelAllocation, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "worker") != nil {
		return ModelBudget{}, ModelAllocation{}, ErrExecution
	}
	return readExternalRepairReservation(ctx, db.Pool, request, config)
}

func readExternalRepairReservation(ctx context.Context, q Querier, request, config string) (b ModelBudget, a ModelAllocation, err error) {
	err = q.QueryRowContext(ctx, `SELECT p.work_item_uuid,p.repository,p.source_sha,p.policy_digest,p.model,
 c.max_calls,c.max_input_bytes,c.max_output_bytes,c.expires_at,c.allocation_id,c.response_limit,x.attempt
 FROM external_repair_executions x JOIN external_repair_model_budgets c ON c.work_item_uuid=x.work_item_uuid AND c.allocation_id=x.child_allocation_id
 JOIN model_budgets p ON p.work_item_uuid=x.work_item_uuid
 JOIN execution_candidates start ON start.request_id=x.start_candidate_id
 JOIN execution_requests startr ON startr.id=start.request_id AND startr.work_item_uuid=p.work_item_uuid
 JOIN execution_models m ON m.request_id=start.request_id AND m.allocation_id=start.allocation_id
 WHERE x.child_request_id=$1 AND m.config_digest=$2 AND p.state='stopped' AND p.stop_reason='candidate-captured'
 AND startr.attempt=x.attempt-1 AND start.source_sha=p.source_sha
 AND c.state='reserved' AND c.reserved_calls=0 AND c.reserved_input_bytes=0 AND c.reserved_output_bytes=0
 AND c.expires_at=x.expires_at AND c.expires_at>clock_timestamp()`, request, config).Scan(&b.WorkItem, &b.Repository, &b.SourceSHA, &b.PolicyDigest, &b.Model,
		&b.Limits.Calls, &b.Limits.InputBytes, &b.Limits.OutputBytes, &b.ExpiresAt, &a.ID, &a.ResponseLimit, &a.Attempt)
	if err != nil {
		return ModelBudget{}, ModelAllocation{}, ErrExecution
	}
	a.WorkItem, a.Limits, a.ExpiresAt = b.WorkItem, b.Limits, b.ExpiresAt
	return b, a, nil
}

// ActivateExternalRepairLifecycleModel inserts the child's allocation and
// activates its committed allowance once, under the live lifecycle owner. The
// allocation equals the allowance (limits, response limit, attempt) and ends
// no later than it; the lock order is the same as a review repair child's.
func (db *DB) ActivateExternalRepairLifecycleModel(ctx context.Context, l Lifecycle, b ModelBudget, a ModelAllocation, config string) (ModelScope, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if a.Attempt < 2 || a.Attempt > 5 || a.ExpiresAt.After(b.ExpiresAt) || a.ExpiresAt.After(l.Claim.Until) || !modelUUID.MatchString(a.PodUID) {
		return ModelScope{}, ErrExecution
	}
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if AssertComponent(ctx, tx, "worker") != nil {
			return ErrExecution
		}
		phase, _, pod, err := lockLifecycle(ctx, tx, l)
		if err != nil || phase != "source-ready" || pod != a.PodUID {
			return ErrExecution
		}
		var work string
		if tx.QueryRowContext(ctx, `SELECT work_item_uuid FROM model_budgets WHERE work_item_uuid=$1 FOR UPDATE`, b.WorkItem).Scan(&work) != nil {
			return ErrExecution
		}
		if tx.QueryRowContext(ctx, `SELECT work_item_uuid FROM external_repair_model_budgets WHERE allocation_id=$1 FOR UPDATE`, a.ID).Scan(&work) != nil || work != b.WorkItem {
			return ErrExecution
		}
		expected, allocation, err := readExternalRepairReservation(ctx, tx, l.Claim.ID, config)
		if err != nil || a.ExpiresAt.After(expected.ExpiresAt) {
			return ErrExecution
		}
		if b.ExpiresAt.After(expected.ExpiresAt) {
			return ErrExecution
		}
		expected.ExpiresAt, allocation.ExpiresAt, allocation.PodUID = b.ExpiresAt, a.ExpiresAt, a.PodUID
		if b != expected || a != allocation {
			return ErrExecution
		}
		var valid bool
		if tx.QueryRowContext(ctx, `SELECT r.work_item_uuid=$2::uuid AND r.attempt=$5 AND r.repository=$3 AND r.expires_at>=$4 FROM execution_requests r JOIN work_items w ON w.uuid=r.work_item_uuid WHERE r.id=$1 AND w.status='running' FOR SHARE OF w`, l.Claim.ID, b.WorkItem, b.Repository, a.ExpiresAt, a.Attempt).Scan(&valid) != nil || !valid {
			return ErrExecution
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO model_allocations(id,work_item_uuid,attempt,pod_uid,max_calls,max_input_bytes,max_output_bytes,response_limit,expires_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, a.ID, a.WorkItem, a.Attempt, a.PodUID, a.Limits.Calls, a.Limits.InputBytes, a.Limits.OutputBytes, a.ResponseLimit, a.ExpiresAt); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO execution_models(request_id,allocation_id,config_digest) VALUES($1,$2,$3)`, l.Claim.ID, a.ID, config); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE external_repair_model_budgets SET state='active' WHERE allocation_id=$1 AND state='reserved'`, a.ID)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return ErrExecution
		}
		if tx.QueryRowContext(ctx, `SELECT $1::timestamptz>clock_timestamp()`, a.ExpiresAt).Scan(&valid) != nil || !valid {
			return ErrExecution
		}
		return lifecycleCurrent(ctx, tx, l.Claim)
	})
	if err != nil {
		return ModelScope{}, ErrExecution
	}
	return ModelScope{AllocationID: a.ID, WorkItem: b.WorkItem, PodUID: a.PodUID, Repository: b.Repository, SourceSHA: b.SourceSHA, PolicyDigest: b.PolicyDigest, Model: b.Model, Attempt: a.Attempt, ResponseLimit: a.ResponseLimit, ExpiresAt: a.ExpiresAt}, nil
}
