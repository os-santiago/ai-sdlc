package store

import (
	"context"
	"database/sql"
	"regexp"
	"time"
)

// An unresolved verification effect (begun, neither acknowledged nor known
// unsent) turns its request's cleanup uncertain, and an uncertain cleanup
// blocks every later verification. Reconciliation may resolve such an effect
// only from a read-only observation of its deterministic resource name, and
// only once the original attempt can no longer be in flight: the request's
// claim has ended (each create is bound to the claim) and a further settle
// window has passed for a POST the API server accepted but had not yet
// answered. The window is fixed here, not supplied by the caller, and equals
// the merge and publication settle windows.
const verificationSettle = `interval '120 seconds'`

// verificationReconcilePace spaces the observations of an effect that stayed
// unresolved, so a lasting API failure is not read every poll.
const verificationReconcilePace = `interval '60 seconds'`

// reconcileScanFactor bounds the rows a reconciliation listing reads per
// effect it may return, so malformed rows are skipped without starving it.
const reconcileScanFactor = 4

// VerificationReconciliations lists up to limit unresolved effects of failed
// requests whose cleanup is uncertain and whose original attempt has
// settled, oldest first, and the request of each malformed row it skipped (a
// row whose resource name is not its request's deterministic name, or that
// cannot be read; "" when the request is unknown). A malformed row never
// blocks the rest of the batch; its caller logs it, paced per request. It reads up to reconcileScanFactor rows per listed effect, so a
// few malformed rows cannot starve the batch either. It grants no write.
func (db *DB) VerificationReconciliations(ctx context.Context, limit int) ([]VerificationEffect, []string, error) {
	if limit < 1 || limit > 16 {
		return nil, nil, ErrExecution
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "verifier") != nil {
		return nil, nil, ErrExecution
	}
	rows, err := db.Pool.QueryContext(ctx, `SELECT r.id,r.claim_token,r.claim_until,e.kind,e.token,e.resource_name
 FROM verification_effects e JOIN verification_requests r ON r.id=e.request_id
 WHERE r.state='failed' AND r.cleanup_state='uncertain' AND r.claim_token IS NOT NULL AND r.claim_until IS NOT NULL
 AND r.claim_until+`+verificationSettle+`<clock_timestamp() AND r.cleanup_next_at<=clock_timestamp()
 AND e.resource_uid IS NULL AND e.not_sent_at IS NULL
 ORDER BY e.created_at,r.id,e.kind LIMIT $1`, limit*reconcileScanFactor)
	if err != nil {
		return nil, nil, ErrExecution
	}
	defer rows.Close()
	var result []VerificationEffect
	var skipped []string
	for rows.Next() && len(result) < limit {
		var e VerificationEffect
		if rows.Scan(&e.Claim.ID, &e.Claim.Token, &e.Claim.Until, &e.Kind, &e.Token, &e.Name) != nil || e.Name == "" || e.Name != verificationResourceName(e.Claim.ID, e.Kind) || !lifecycleUUID.MatchString(e.Token) {
			skipped = append(skipped, skippedID(e.Claim.ID))
			continue
		}
		result = append(result, e)
	}
	if rows.Err() != nil {
		return nil, nil, ErrExecution
	}
	return result, skipped, nil
}

// ResolveVerificationEffect records the observed outcome of one settled,
// unresolved effect: with uid the object found under the effect's name (an
// acknowledgement, so cleanup deletes exactly that UID), with an empty uid
// the observed absence (no object can remain, recorded as not sent, as the
// merge and publication reconciliations record an observed no-send). Under
// the request's row lock it re-checks that the request is the same failed,
// settled, uncertain one and the effect still unresolved. Once no unresolved
// effect remains, the request's cleanup is reopened with fresh attempts: the
// normal bounded cleanup then deletes every acknowledged UID and completes.
func (db *DB) ResolveVerificationEffect(ctx context.Context, e VerificationEffect, uid string) error {
	if e.Name == "" || e.Name != verificationResourceName(e.Claim.ID, e.Kind) || !lifecycleUUID.MatchString(e.Token) || (uid != "" && !lifecycleUUID.MatchString(uid)) {
		return ErrExecution
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		if AssertComponent(ctx, tx, "verifier") != nil {
			return ErrExecution
		}
		var id string
		if tx.QueryRowContext(ctx, `SELECT id FROM verification_requests WHERE id=$1 AND claim_token=$2 AND claim_until=$3
 AND state='failed' AND cleanup_state='uncertain' AND claim_until+`+verificationSettle+`<clock_timestamp() FOR UPDATE`, e.Claim.ID, e.Claim.Token, e.Claim.Until).Scan(&id) != nil {
			return ErrExecution
		}
		var result sql.Result
		var err error
		if uid == "" {
			result, err = tx.ExecContext(ctx, `UPDATE verification_effects SET not_sent_at=clock_timestamp() WHERE request_id=$1 AND kind=$2 AND token=$3 AND resource_name=$4 AND resource_uid IS NULL AND completed_at IS NULL AND not_sent_at IS NULL`, e.Claim.ID, e.Kind, e.Token, e.Name)
		} else {
			result, err = tx.ExecContext(ctx, `UPDATE verification_effects SET resource_uid=$5,completed_at=clock_timestamp() WHERE request_id=$1 AND kind=$2 AND token=$3 AND resource_name=$4 AND resource_uid IS NULL AND not_sent_at IS NULL`, e.Claim.ID, e.Kind, e.Token, e.Name, uid)
		}
		if err != nil {
			return ErrExecution
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return ErrExecution
		}
		if _, err = tx.ExecContext(ctx, `UPDATE verification_requests SET cleanup_state='pending',cleanup_attempts=0,cleanup_next_at=clock_timestamp()
 WHERE id=$1 AND NOT EXISTS(SELECT 1 FROM verification_effects WHERE request_id=$1 AND resource_uid IS NULL AND not_sent_at IS NULL)`, e.Claim.ID); err != nil {
			return ErrExecution
		}
		return nil
	})
}

// PaceVerificationReconciliation defers the next observation of a request's
// unresolved effects after an observation that resolved nothing.
func (db *DB) PaceVerificationReconciliation(ctx context.Context, c VerificationClaim) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "verifier") != nil {
		return ErrExecution
	}
	r, err := db.Pool.ExecContext(ctx, `UPDATE verification_requests SET cleanup_next_at=clock_timestamp()+`+verificationReconcilePace+` WHERE id=$1 AND claim_token=$2 AND claim_until=$3 AND state='failed' AND cleanup_state='uncertain'`, c.ID, c.Token, c.Until)
	if err != nil {
		return ErrExecution
	}
	if n, err := r.RowsAffected(); err != nil || n != 1 {
		return ErrExecution
	}
	return nil
}

// skippedID is a skipped row's request identifier when it is a well-formed
// verification or review identifier, else "": only bounded identifiers
// reach a log.
func skippedID(id string) string {
	if verificationIDPattern.MatchString(id) || reviewIDPattern.MatchString(id) {
		return id
	}
	return ""
}

var reviewIDPattern = regexp.MustCompile(`^review-[a-f0-9]{64}$`)
