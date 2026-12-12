package store

import (
	"context"
	"database/sql"
	"time"
)

// An unresolved review create effect (config or pod: begun, neither
// acknowledged nor known unsent) turns its run's cleanup uncertain, and an
// uncertain cleanup blocks every later review. As for verification
// (verification_reconciliation.go), reconciliation may resolve such an
// effect only from a read-only observation of its deterministic resource
// name, once the run's claim has ended (each create is bound to the claim)
// and the same fixed settle window has passed.

// ReviewReconciliation is one settled, unresolved review create effect with
// the run identity its observed object must carry (podtransport.ObserveReview).
type ReviewReconciliation struct {
	Effect               ReviewEffect
	WorkItem, Assignment string
}

// ReviewReconciliations lists up to limit unresolved config and pod effects
// of failed runs whose cleanup is uncertain and whose original attempt has
// settled, oldest first, and the run of each malformed row it skipped ("" when
// unknown). A malformed row never blocks the rest of the batch. It grants no write.
func (db *DB) ReviewReconciliations(ctx context.Context, limit int) ([]ReviewReconciliation, []string, error) {
	if limit < 1 || limit > 16 {
		return nil, nil, ErrExecution
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "verifier") != nil {
		return nil, nil, ErrExecution
	}
	rows, err := db.Pool.QueryContext(ctx, `SELECT r.id,r.claim_token,r.claim_until,r.work_item_uuid,r.assignment_digest,e.kind,e.token,e.resource_name
 FROM review_effects e JOIN review_runs r ON r.id=e.run_id
 WHERE r.state='failed' AND r.cleanup_state='uncertain' AND r.claim_token IS NOT NULL AND r.claim_until IS NOT NULL
 AND r.claim_until+`+verificationSettle+`<clock_timestamp() AND r.cleanup_next_at<=clock_timestamp()
 AND e.kind IN ('config','pod') AND e.resource_uid IS NULL AND e.not_sent_at IS NULL
 ORDER BY e.created_at,r.id,e.kind LIMIT $1`, limit*reconcileScanFactor)
	if err != nil {
		return nil, nil, ErrExecution
	}
	defer rows.Close()
	var result []ReviewReconciliation
	var skipped []string
	for rows.Next() && len(result) < limit {
		var r ReviewReconciliation
		e := &r.Effect
		if rows.Scan(&e.Claim.ID, &e.Claim.Token, &e.Claim.Until, &r.WorkItem, &r.Assignment, &e.Kind, &e.Token, &e.Name) != nil || !lifecycleUUID.MatchString(e.Token) || e.Name == "" || e.Name != reviewResourceName(e.Kind, r.WorkItem, r.Assignment) {
			skipped = append(skipped, skippedID(e.Claim.ID))
			continue
		}
		result = append(result, r)
	}
	if rows.Err() != nil {
		return nil, nil, ErrExecution
	}
	return result, skipped, nil
}

// reviewResourceName is the deterministic name of a review create effect
// (reviewEffectName), or "" for any other kind or identity.
func reviewResourceName(kind, work, assignment string) string {
	if !modelUUID.MatchString(work) || !modelDigest.MatchString(assignment) {
		return ""
	}
	switch kind {
	case "config":
		return "assignment-" + assignment[:32]
	case "pod":
		return "executor-" + work + "-1"
	}
	return ""
}

// ResolveReviewEffect records the observed outcome of one settled,
// unresolved review create effect: with uid the object found under its name
// (an acknowledgement, so cleanup deletes exactly that UID), with an empty
// uid the observed absence (recorded as not sent). Under the run's row lock
// it re-checks that the run is the same failed, settled, uncertain one and
// the effect still unresolved. Once no unresolved config or pod effect
// remains, the run's cleanup is reopened with fresh attempts: the normal
// bounded cleanup then deletes every acknowledged UID and completes.
func (db *DB) ResolveReviewEffect(ctx context.Context, r ReviewReconciliation, uid string) error {
	e := r.Effect
	if e.Name == "" || e.Name != reviewResourceName(e.Kind, r.WorkItem, r.Assignment) || !lifecycleUUID.MatchString(e.Token) || (uid != "" && !lifecycleUUID.MatchString(uid)) {
		return ErrExecution
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		if AssertComponent(ctx, tx, "verifier") != nil {
			return ErrExecution
		}
		var id string
		if tx.QueryRowContext(ctx, `SELECT id FROM review_runs WHERE id=$1 AND claim_token=$2 AND claim_until=$3 AND work_item_uuid=$4 AND assignment_digest=$5
 AND state='failed' AND cleanup_state='uncertain' AND claim_until+`+verificationSettle+`<clock_timestamp() FOR UPDATE`, e.Claim.ID, e.Claim.Token, e.Claim.Until, r.WorkItem, r.Assignment).Scan(&id) != nil {
			return ErrExecution
		}
		var result sql.Result
		var err error
		if uid == "" {
			result, err = tx.ExecContext(ctx, `UPDATE review_effects SET not_sent_at=clock_timestamp() WHERE run_id=$1 AND kind=$2 AND token=$3 AND resource_name=$4 AND kind IN ('config','pod') AND resource_uid IS NULL AND completed_at IS NULL AND not_sent_at IS NULL`, e.Claim.ID, e.Kind, e.Token, e.Name)
		} else {
			result, err = tx.ExecContext(ctx, `UPDATE review_effects SET resource_uid=$5,completed_at=clock_timestamp() WHERE run_id=$1 AND kind=$2 AND token=$3 AND resource_name=$4 AND kind IN ('config','pod') AND resource_uid IS NULL AND not_sent_at IS NULL`, e.Claim.ID, e.Kind, e.Token, e.Name, uid)
		}
		if err != nil {
			return ErrExecution
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return ErrExecution
		}
		if _, err = tx.ExecContext(ctx, `UPDATE review_runs SET cleanup_state='pending',cleanup_attempts=0,cleanup_next_at=clock_timestamp()
 WHERE id=$1 AND NOT EXISTS(SELECT 1 FROM review_effects WHERE run_id=$1 AND kind IN ('config','pod') AND resource_uid IS NULL AND not_sent_at IS NULL)`, e.Claim.ID); err != nil {
			return ErrExecution
		}
		return nil
	})
}

// PaceReviewReconciliation defers the next observation of a run's
// unresolved effects after an observation that resolved nothing.
func (db *DB) PaceReviewReconciliation(ctx context.Context, c ReviewClaim) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "verifier") != nil {
		return ErrExecution
	}
	r, err := db.Pool.ExecContext(ctx, `UPDATE review_runs SET cleanup_next_at=clock_timestamp()+`+verificationReconcilePace+` WHERE id=$1 AND claim_token=$2 AND claim_until=$3 AND state='failed' AND cleanup_state='uncertain'`, c.ID, c.Token, c.Until)
	if err != nil {
		return ErrExecution
	}
	if n, err := r.RowsAffected(); err != nil || n != 1 {
		return ErrExecution
	}
	return nil
}
