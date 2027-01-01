package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
)

type ReviewModelCall struct {
	Claim                        ReviewClaim
	Sequence                     int
	Token, PodUID, RequestDigest string
}
type ReviewModelEvidence struct {
	Sequence                      int
	RequestDigest, ResponseDigest string
	InputBytes, OutputBytes       int
	Observation                   []byte
}

// BeginReviewModelCall returns a reservation ONLY after a fresh durable insert
// commits. Current signed authority must still be checked before dispatch.
// Existing/uncertain calls are never adopted, replayed or refunded.
func (db *DB) BeginReviewModelCall(ctx context.Context, c ReviewClaim, pod string, sequence int, request []byte) (ReviewModelCall, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	call := ReviewModelCall{Claim: c, Sequence: sequence, Token: NewID(), PodUID: pod, RequestDigest: authority.Digest(request)}
	// Refusals of the arguments or of the review's input budget are
	// deterministic (ModelRefusal); every other error stays ErrExecution.
	if len(request) > modelmailbox.MaxRequestBytes {
		return ReviewModelCall{}, ModelRefusal{RefusalRequestTooLarge}
	}
	if !modelUUID.MatchString(pod) || sequence < 1 || sequence > 8 || len(request) < 1 || !json.Valid(request) {
		return ReviewModelCall{}, ModelRefusal{RefusalModelPolicy}
	}
	budgetExhausted := false
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if lockReview(ctx, tx, c) != nil || reviewPending(ctx, tx, c) != nil {
			return ErrExecution
		}
		var original string
		if tx.QueryRowContext(ctx, `SELECT resource_uid FROM review_effects WHERE run_id=$1 AND kind='start' AND completed_at IS NOT NULL`, c.ID).Scan(&original) != nil || original != pod {
			return ErrExecution
		}
		var calls, used int
		var blocked bool
		if tx.QueryRowContext(ctx, `SELECT reserved_calls,reserved_input_bytes,EXISTS(SELECT 1 FROM review_model_calls m WHERE m.run_id=$1 AND m.state<>'handed-off') OR EXISTS(SELECT 1 FROM review_effects WHERE run_id=$1 AND kind='export') FROM review_runs WHERE id=$1`, c.ID).Scan(&calls, &used, &blocked) != nil || blocked || calls+1 != sequence {
			return ErrExecution
		}
		if used+len(request) > 1048576 {
			budgetExhausted = true
			return ErrExecution
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO review_model_calls(run_id,sequence,token,pod_uid,request_digest,input_bytes) VALUES($1,$2,$3,$4,$5,$6)`, c.ID, sequence, call.Token, pod, call.RequestDigest, len(request)); e != nil {
			return ErrExecution
		}
		if _, e := tx.ExecContext(ctx, `UPDATE review_runs SET reserved_calls=reserved_calls+1,reserved_input_bytes=reserved_input_bytes+$2 WHERE id=$1`, c.ID, len(request)); e != nil {
			return ErrExecution
		}
		return checkReviewTime(ctx, tx, c)
	})
	if budgetExhausted {
		// Refused before any write; the transaction rolled back.
		return ReviewModelCall{}, ModelRefusal{RefusalBudgetExhausted}
	}
	if err != nil {
		return ReviewModelCall{}, ErrExecution
	}
	return call, nil
}

// ReserveReviewReask durably adds a re-asked request's bytes to the review's
// input budget before the broker re-sends a started call. The call keeps its
// token and request identity (column grants forbid rewriting them); the
// re-sent request's digest is bound in the completed observation. It adds no
// model call: the re-ask answers the same worker turn. A request the
// review's remaining input budget cannot hold is refused before any write
// with ModelRefusal{RefusalBudgetExhausted}; every other error stays
// ErrExecution.
func (db *DB) ReserveReviewReask(ctx context.Context, c ReviewModelCall, request []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if len(request) < 1 || len(request) > 131072 || !json.Valid(request) {
		return ErrExecution
	}
	budgetExhausted := false
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if lockReview(ctx, tx, c.Claim) != nil || reviewPending(ctx, tx, c.Claim) != nil {
			return ErrExecution
		}
		// At most one re-ask per review: no recorded observation holds one,
		// and none is in flight. Only BeginReviewModelCall and this function
		// add to reserved_input_bytes, so a review without a re-ask has
		// exactly the sum of its calls' input bytes reserved; a re-ask already
		// reserved on the started call (in flight, or after a lost commit
		// reply) breaks that equality and is refused, as is a replay.
		var started, reasked, unbalanced bool
		if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_model_calls WHERE run_id=$1 AND sequence=$2 AND token=$3 AND pod_uid=$4 AND request_digest=$5 AND state='started'),
 EXISTS(SELECT 1 FROM review_model_calls WHERE run_id=$1 AND observation IS NOT NULL AND (convert_from(observation,'UTF8')::jsonb->'reask') IS NOT NULL),
 (SELECT reserved_input_bytes FROM review_runs WHERE id=$1)<>(SELECT COALESCE(SUM(input_bytes),0) FROM review_model_calls WHERE run_id=$1)`, c.Claim.ID, c.Sequence, c.Token, c.PodUID, c.RequestDigest).Scan(&started, &reasked, &unbalanced) != nil || !started || reasked || unbalanced {
			return ErrExecution
		}
		var used int
		if tx.QueryRowContext(ctx, `SELECT reserved_input_bytes FROM review_runs WHERE id=$1`, c.Claim.ID).Scan(&used) != nil {
			return ErrExecution
		}
		if used+len(request) > 1048576 {
			budgetExhausted = true
			return ErrExecution
		}
		r, e := tx.ExecContext(ctx, `UPDATE review_runs SET reserved_input_bytes=reserved_input_bytes+$2 WHERE id=$1 AND reserved_input_bytes+$2<=1048576`, c.Claim.ID, len(request))
		if e != nil {
			return ErrExecution
		}
		if n, e := r.RowsAffected(); e != nil || n != 1 {
			return ErrExecution
		}
		return checkReviewTime(ctx, tx, c.Claim)
	})
	if budgetExhausted {
		// Refused before any write; the transaction rolled back.
		return ModelRefusal{RefusalBudgetExhausted}
	}
	return err
}

// CompleteReviewModelCall stores bounded trusted-controller observations, not
// source-authored SCC summaries. No response body is retained in the journal.
func (db *DB) CompleteReviewModelCall(ctx context.Context, c ReviewModelCall, response, observation []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if len(response) < 1 || len(response) > 32768 || !json.Valid(response) || len(observation) < 1 || len(observation) > 4096 || !json.Valid(observation) {
		return ErrExecution
	}
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		if lockReview(ctx, tx, c.Claim) != nil || reviewPending(ctx, tx, c.Claim) != nil {
			return ErrExecution
		}
		r, e := tx.ExecContext(ctx, `UPDATE review_model_calls SET state='completed',response_digest=$6,output_bytes=$7,observation=$8 WHERE run_id=$1 AND sequence=$2 AND token=$3 AND pod_uid=$4 AND request_digest=$5 AND state='started'`, c.Claim.ID, c.Sequence, c.Token, c.PodUID, c.RequestDigest, authority.Digest(response), len(response), observation)
		if e != nil {
			return ErrExecution
		}
		n, e := r.RowsAffected()
		if e != nil || n != 1 {
			return ErrExecution
		}
		return checkReviewTime(ctx, tx, c.Claim)
	})
}
func (db *DB) AcknowledgeReviewModelCall(ctx context.Context, c ReviewModelCall, responseDigest string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if !modelDigest.MatchString(responseDigest) {
		return ErrExecution
	}
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		if lockReview(ctx, tx, c.Claim) != nil || reviewPending(ctx, tx, c.Claim) != nil {
			return ErrExecution
		}
		r, e := tx.ExecContext(ctx, `UPDATE review_model_calls SET state='handed-off',handed_off_at=clock_timestamp() WHERE run_id=$1 AND sequence=$2 AND token=$3 AND pod_uid=$4 AND request_digest=$5 AND state='completed' AND response_digest=$6 AND handed_off_at IS NULL`, c.Claim.ID, c.Sequence, c.Token, c.PodUID, c.RequestDigest, responseDigest)
		if e != nil {
			return ErrExecution
		}
		n, e := r.RowsAffected()
		if e != nil || n != 1 {
			return ErrExecution
		}
		return checkReviewTime(ctx, tx, c.Claim)
	})
}
func (db *DB) ReadReviewModelEvidence(ctx context.Context, c ReviewClaim) ([]ReviewModelEvidence, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var result []ReviewModelEvidence
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if lockReview(ctx, tx, c) != nil {
			return ErrExecution
		}
		rows, e := tx.QueryContext(ctx, `SELECT sequence,request_digest,COALESCE(response_digest,''),input_bytes,COALESCE(output_bytes,0),observation,state FROM review_model_calls WHERE run_id=$1 ORDER BY sequence LIMIT 9`, c.ID)
		if e != nil {
			return ErrExecution
		}
		defer rows.Close()
		for rows.Next() {
			var v ReviewModelEvidence
			var state string
			if rows.Scan(&v.Sequence, &v.RequestDigest, &v.ResponseDigest, &v.InputBytes, &v.OutputBytes, &v.Observation, &state) != nil || state != "handed-off" || v.Sequence != len(result)+1 {
				return ErrExecution
			}
			result = append(result, v)
		}
		if rows.Err() != nil || len(result) < 1 || len(result) > 8 {
			return ErrExecution
		}
		return nil
	})
	if err != nil || !c.live() {
		return nil, ErrExecution
	}
	return result, nil
}
