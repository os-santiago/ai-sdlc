package store

import (
	"context"
	"time"
)

// ModelScope contains immutable bindings, not execution authority. Operational
// callers must still hold reviewed controller authority; no role is granted
// access to this hidden ledger by this read method.
type ModelScope struct {
	AllocationID, WorkItem, PodUID, Repository, SourceSHA, PolicyDigest, Model string
	Attempt, ResponseLimit                                                     int
	ExpiresAt                                                                  time.Time
}

func (db *DB) ReadModelScope(ctx context.Context, allocation string) (ModelScope, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if !modelUUID.MatchString(allocation) {
		return ModelScope{}, errModelPolicy
	}
	var s ModelScope
	// A repair child's scope (review or external review) is bounded by its own
	// allowance, not by the sealed original budget's expiry. A review or
	// verification repair child's attempt is its lineage row's (2, or 3 for a
	// second repair under the per-kind budget).
	err := db.Pool.QueryRowContext(ctx, `SELECT a.id,a.work_item_uuid,a.pod_uid,b.repository,b.source_sha,b.policy_digest,b.model,a.attempt,a.response_limit,
 CASE WHEN rb.allocation_id IS NOT NULL THEN LEAST(a.expires_at,rb.expires_at) WHEN xb.allocation_id IS NOT NULL THEN LEAST(a.expires_at,xb.expires_at) ELSE LEAST(a.expires_at,b.expires_at) END
 FROM model_allocations a JOIN model_budgets b ON b.work_item_uuid=a.work_item_uuid
 LEFT JOIN execution_repairs r ON r.child_allocation_id=a.id
 LEFT JOIN repair_model_budgets rb ON rb.allocation_id=a.id
 LEFT JOIN external_repair_executions x ON x.child_allocation_id=a.id
 LEFT JOIN external_repair_model_budgets xb ON xb.allocation_id=a.id
 WHERE a.id=$1 AND ((r.child_allocation_id IS NULL AND rb.allocation_id IS NULL AND x.child_allocation_id IS NULL AND xb.allocation_id IS NULL)
 OR (r.work_item_uuid=a.work_item_uuid AND rb.work_item_uuid=a.work_item_uuid AND rb.expires_at=r.expires_at AND a.attempt=r.attempt AND a.response_limit=rb.response_limit AND a.expires_at<=rb.expires_at AND x.child_allocation_id IS NULL AND xb.allocation_id IS NULL)
 OR (r.child_allocation_id IS NULL AND rb.allocation_id IS NULL AND x.work_item_uuid=a.work_item_uuid AND xb.work_item_uuid=a.work_item_uuid AND xb.expires_at=x.expires_at AND a.attempt=x.attempt AND a.response_limit=xb.response_limit AND a.expires_at<=xb.expires_at))`, allocation).Scan(&s.AllocationID, &s.WorkItem, &s.PodUID, &s.Repository, &s.SourceSHA, &s.PolicyDigest, &s.Model, &s.Attempt, &s.ResponseLimit, &s.ExpiresAt)
	if err != nil {
		return ModelScope{}, err
	}
	return s, nil
}
