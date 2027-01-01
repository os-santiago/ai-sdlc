package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// The caller already holds the original budget lock. Repair allowance is a
// separate one-use ledger; the original counters and sealed state never reset.
// Its calls and bytes are within the parent's unused capacity; its expiry is
// the child's own window, as for an external review repair child, not the
// sealed parent's.
func lockRepairModel(ctx context.Context, tx *sql.Tx, l *lockedModel) error {
	var child lockedModel
	var work, parentState, parentReason string
	var responseLimit int
	var expiry time.Time
	err := tx.QueryRowContext(ctx, `SELECT b.work_item_uuid,b.state,b.max_calls,b.max_input_bytes,b.max_output_bytes,
 b.reserved_calls,b.reserved_input_bytes,b.reserved_output_bytes,b.expires_at,b.response_limit
 FROM repair_model_budgets b WHERE b.allocation_id=$1 FOR UPDATE`, l.allocationID).Scan(&work, &child.state,
		&child.budget.Calls, &child.budget.InputBytes, &child.budget.OutputBytes,
		&child.budgetUsed.Calls, &child.budgetUsed.InputBytes, &child.budgetUsed.OutputBytes, &expiry, &responseLimit)
	if errors.Is(err, sql.ErrNoRows) {
		var bound bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM execution_repairs WHERE child_allocation_id=$1)`, l.allocationID).Scan(&bound); err != nil {
			return err
		}
		if bound {
			return errModelPolicy
		}
		return lockExternalRepairModel(ctx, tx, l)
	}
	if err != nil {
		return err
	}
	var linked bool
	var others ModelLimits
	// The child's attempt is its lineage row's (2, or 3 for a second repair
	// under the per-kind budget, issue #1876). Its allowance, plus what every
	// other repair allowance of the work item reserved (an earlier repair in
	// the chain), stays within the original budget's remaining capacity.
	err = tx.QueryRowContext(ctx, `SELECT b.state,b.stop_reason,
 r.work_item_uuid=$2::uuid AND c.allocation_id=r.parent_allocation_id AND e.work_item_uuid=r.work_item_uuid
 AND a.work_item_uuid=r.work_item_uuid AND a.attempt=r.attempt AND a.response_limit=$3
 AND m.request_id=r.child_request_id AND r.expires_at=$4 AND pa.response_limit=$3,
 COALESCE((SELECT sum(o.reserved_calls) FROM repair_model_budgets o WHERE o.work_item_uuid=r.work_item_uuid AND o.allocation_id<>r.child_allocation_id),0)::integer,
 COALESCE((SELECT sum(o.reserved_input_bytes) FROM repair_model_budgets o WHERE o.work_item_uuid=r.work_item_uuid AND o.allocation_id<>r.child_allocation_id),0)::bigint,
 COALESCE((SELECT sum(o.reserved_output_bytes) FROM repair_model_budgets o WHERE o.work_item_uuid=r.work_item_uuid AND o.allocation_id<>r.child_allocation_id),0)::bigint
 FROM execution_repairs r JOIN model_budgets b ON b.work_item_uuid=r.work_item_uuid
 JOIN execution_candidates c ON c.request_id=r.parent_candidate_id
 JOIN execution_requests e ON e.id=c.request_id
 JOIN model_allocations pa ON pa.id=r.parent_allocation_id
 JOIN model_allocations a ON a.id=r.child_allocation_id
 JOIN execution_models m ON m.allocation_id=a.id
 WHERE r.child_allocation_id=$1`, l.allocationID, l.workItem, responseLimit, expiry).Scan(&parentState, &parentReason, &linked, &others.Calls, &others.InputBytes, &others.OutputBytes)
	// No joined lineage row is a binding the policy refuses; any other
	// error is the database's, never reported as a policy refusal.
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err != nil || !linked || work != l.workItem || parentState != "stopped" || parentReason != "candidate-captured" ||
		child.budget.Calls > l.budget.Calls-l.budgetUsed.Calls-others.Calls || child.budget.InputBytes > l.budget.InputBytes-l.budgetUsed.InputBytes-others.InputBytes ||
		child.budget.OutputBytes > l.budget.OutputBytes-l.budgetUsed.OutputBytes-others.OutputBytes {
		return errModelPolicy
	}
	l.derived = true
	l.state, l.budget, l.budgetUsed, l.budgetExpiry = child.state, child.budget, child.budgetUsed, expiry
	return nil
}

// Both names are compile-time constants; no external identifier enters SQL.
func (l lockedModel) budgetTable() string {
	if l.external {
		return "external_repair_model_budgets"
	}
	if l.derived {
		return "repair_model_budgets"
	}
	return "model_budgets"
}

// budgetKey names the single budget row of the ledger: the work item's
// original budget, or the derived allowance of this allocation. A work item
// can hold several external allowances over time (one per round), so a
// derived row is always addressed by its allocation, never by work item.
func (l lockedModel) budgetKey() (string, string) {
	if l.derived {
		return "allocation_id", l.allocationID
	}
	return "work_item_uuid", l.workItem
}

// lockExternalRepairModel binds an external review repair child's own
// allowance (external_repair_model_budgets). The caller already holds the
// original budget lock, which must be sealed (stopped, candidate-captured);
// the original counters, limits and expiry are never used or changed: the
// allowance is a separate, bounded ledger the orchestrator derived for one
// recorded round. An allocation without such a row is the original's.
func lockExternalRepairModel(ctx context.Context, tx *sql.Tx, l *lockedModel) error {
	var child lockedModel
	var work string
	var responseLimit int
	var expiry time.Time
	err := tx.QueryRowContext(ctx, `SELECT b.work_item_uuid,b.state,b.max_calls,b.max_input_bytes,b.max_output_bytes,
 b.reserved_calls,b.reserved_input_bytes,b.reserved_output_bytes,b.expires_at,b.response_limit
 FROM external_repair_model_budgets b WHERE b.allocation_id=$1 FOR UPDATE`, l.allocationID).Scan(&work, &child.state,
		&child.budget.Calls, &child.budget.InputBytes, &child.budget.OutputBytes,
		&child.budgetUsed.Calls, &child.budgetUsed.InputBytes, &child.budgetUsed.OutputBytes, &expiry, &responseLimit)
	if errors.Is(err, sql.ErrNoRows) {
		var bound bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM external_repair_executions WHERE child_allocation_id=$1)`, l.allocationID).Scan(&bound); err != nil {
			return err
		}
		if bound {
			return errModelPolicy
		}
		return nil
	}
	if err != nil {
		return err
	}
	var linked bool
	err = tx.QueryRowContext(ctx, `SELECT x.work_item_uuid=$2::uuid AND a.work_item_uuid=x.work_item_uuid AND a.attempt=x.attempt
 AND a.response_limit=$3 AND m.request_id=x.child_request_id AND x.expires_at=$4 AND a.expires_at<=x.expires_at
 AND r.id=x.child_request_id AND r.attempt=x.attempt AND r.work_item_uuid=x.work_item_uuid
 AND p.state='stopped' AND p.stop_reason='candidate-captured'
 FROM external_repair_executions x JOIN model_budgets p ON p.work_item_uuid=x.work_item_uuid
 JOIN model_allocations a ON a.id=x.child_allocation_id
 JOIN execution_models m ON m.allocation_id=a.id
 JOIN execution_requests r ON r.id=m.request_id
 WHERE x.child_allocation_id=$1`, l.allocationID, l.workItem, responseLimit, expiry).Scan(&linked)
	// No joined lineage row is a binding the policy refuses; any other
	// error is the database's, never reported as a policy refusal.
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err != nil || !linked || work != l.workItem {
		return errModelPolicy
	}
	l.derived, l.external = true, true
	l.state, l.budget, l.budgetUsed, l.budgetExpiry = child.state, child.budget, child.budgetUsed, expiry
	return nil
}
