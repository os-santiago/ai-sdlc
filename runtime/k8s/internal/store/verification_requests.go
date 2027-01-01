package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
)

type VerificationRequest struct {
	ID, CandidateID, PayloadDigest string
	Payload, Receipt               []byte
	ExpiresAt                      time.Time
}
type VerificationClaim struct {
	ID, Token string
	Until     time.Time
}

func InsertVerification(ctx context.Context, tx *sql.Tx, r VerificationRequest) error {
	if tx == nil || AssertComponent(ctx, tx, "verifier") != nil {
		return ErrExecution
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO verification_requests(id,candidate_id,payload_digest,payload,receipt,expires_at) SELECT $1,$2,$3,$4,$5,$6 WHERE $6>clock_timestamp() AND EXISTS(SELECT 1 FROM verification_handoffs WHERE candidate_id=$2 AND command_id=$1 AND payload_digest=$3 AND state='sent')`, r.ID, r.CandidateID, r.PayloadDigest, r.Payload, r.Receipt, r.ExpiresAt)
	if err != nil {
		return ErrExecution
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return ErrExecution
	}
	return nil
}
func (db *DB) ReadVerification(ctx context.Context, id string) (VerificationRequest, error) {
	return db.readVerification(ctx, id, "verifier")
}

func ReadVerificationTx(ctx context.Context, tx *sql.Tx, id string) (VerificationRequest, error) {
	if tx == nil || AssertComponent(ctx, tx, "verifier") != nil {
		return VerificationRequest{}, ErrExecution
	}
	return readVerification(ctx, tx, id)
}

// ReadPublicationVerification is a read-only release-manager projection.
func (db *DB) ReadPublicationVerification(ctx context.Context, id string) (VerificationRequest, error) {
	return db.readVerification(ctx, id, "release-manager")
}

func ReadRepairVerification(ctx context.Context, tx *sql.Tx, id string) (VerificationRequest, error) {
	if tx == nil || AssertComponent(ctx, tx, "orchestrator") != nil {
		return VerificationRequest{}, ErrExecution
	}
	return readVerification(ctx, tx, id)
}
func (db *DB) readVerification(ctx context.Context, id, component string) (VerificationRequest, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := AssertComponent(ctx, db.Pool, component); err != nil {
		return VerificationRequest{}, identityObservationError(err)
	}
	return readVerification(ctx, db.Pool, id)
}
func readVerification(ctx context.Context, q Querier, id string) (VerificationRequest, error) {
	var r VerificationRequest
	err := q.QueryRowContext(ctx, `SELECT id,candidate_id,payload_digest,payload,receipt,expires_at FROM verification_requests WHERE id=$1`, id).Scan(&r.ID, &r.CandidateID, &r.PayloadDigest, &r.Payload, &r.Receipt, &r.ExpiresAt)
	if err != nil {
		return VerificationRequest{}, observationError(err)
	}
	return r, nil
}
func (db *DB) NextVerification(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "verifier") != nil {
		return "", ErrExecution
	}
	var id string
	err := db.Pool.QueryRowContext(ctx, `SELECT id FROM verification_requests WHERE state='queued' AND expires_at>clock_timestamp() ORDER BY created_at,id LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", ErrExecution
	}
	return id, nil
}

// A verification claim is exclusive and nonrenewable. Lost commit replies stop
// only this token and do not authorize creation or adoption of resources.
func (db *DB) ClaimVerification(ctx context.Context, id, digest string) (VerificationClaim, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	claim := VerificationClaim{ID: id, Token: NewID()}
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if AssertComponent(ctx, tx, "verifier") != nil {
			return ErrExecution
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(73421023)`); err != nil {
			return ErrExecution
		}
		var busy bool
		if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM verification_requests WHERE state='claimed' OR (state='failed' AND cleanup_state<>'complete'))`).Scan(&busy) != nil || busy {
			return ErrExecution
		}
		var state string
		if tx.QueryRowContext(ctx, `SELECT state FROM verification_requests WHERE id=$1 AND payload_digest=$2 FOR UPDATE`, id, digest).Scan(&state) != nil || state != "queued" {
			return ErrExecution
		}
		if tx.QueryRowContext(ctx, `UPDATE verification_requests SET state='claimed',claim_token=$3,claim_until=LEAST(expires_at,clock_timestamp()+interval '180 seconds') WHERE id=$1 AND payload_digest=$2 AND state='queued' AND expires_at>clock_timestamp() RETURNING claim_until`, id, digest, claim.Token).Scan(&claim.Until) != nil {
			return ErrExecution
		}
		return nil
	})
	if err != nil {
		cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		_ = db.StopVerification(cleanup, claim, "uncertain")
		return VerificationClaim{}, ErrExecution
	}
	return claim, nil
}
func (db *DB) CheckVerificationClaim(ctx context.Context, c VerificationClaim) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "verifier") != nil {
		return ErrExecution
	}
	var valid bool
	if err := db.Pool.QueryRowContext(ctx, `SELECT state='claimed' AND claim_token=$2 AND claim_until=$3 AND claim_until>clock_timestamp() AND expires_at>clock_timestamp() FROM verification_requests WHERE id=$1`, c.ID, c.Token, c.Until).Scan(&valid); err != nil {
		return claimReadError(err)
	}
	if !valid {
		return ErrVerificationClaimLost
	}
	return nil
}

// ErrVerificationClaimLost reports that a verification claim is no longer
// held: the request is not claimed under this token and lease any more, its
// lease or its command expired, or the request is gone. Any other failure
// (identity, connection, timeout) stays plain ErrExecution. It wraps
// ErrExecution, so every caller that refused before still refuses; it only
// lets the verifier name the cause of a failed renewal (issue #1861).
var ErrVerificationClaimLost = fmt.Errorf("%w: verification claim not held", ErrExecution)

// claimReadError is ErrVerificationClaimLost when a claim's row did not
// match (no row), else ErrExecution.
func claimReadError(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrVerificationClaimLost
	}
	return ErrExecution
}

// RenewVerificationClaim extends a still-valid claim by the original lease,
// never past the command's expiry. The returned claim replaces the old one;
// a lost or expired claim cannot be renewed.
func (db *DB) RenewVerificationClaim(ctx context.Context, c VerificationClaim) (VerificationClaim, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "verifier") != nil {
		return VerificationClaim{}, ErrExecution
	}
	renewed := c
	if err := db.Pool.QueryRowContext(ctx, `UPDATE verification_requests SET claim_until=LEAST(expires_at,clock_timestamp()+interval '180 seconds') WHERE id=$1 AND claim_token=$2 AND claim_until=$3 AND state='claimed' AND claim_until>clock_timestamp() AND expires_at>clock_timestamp() RETURNING claim_until`, c.ID, c.Token, c.Until).Scan(&renewed.Until); err != nil {
		return VerificationClaim{}, claimReadError(err)
	}
	return renewed, nil
}

// StopVerification ends a claimed verification with reason, recording its
// stop time (StopVerificationWithDecision without a decision).
func (db *DB) StopVerification(ctx context.Context, c VerificationClaim, reason string) error {
	return db.StopVerificationWithDecision(ctx, c, reason, "")
}

// VerificationDecisions is the closed set of decide reasons a decision
// refusal may record (verification_stops.decision, migrations 0050, 0058,
// 0067 and 0081): the repository-tests rules, the candidate baseline, the
// publication scope check (#982) and the declared-module check (#1353).
// verificationflow keeps
// the same set (refusalReason) and a test holds them equal.
var VerificationDecisions = []string{"incomplete-evidence", "invalid-delta", "harness-changed", "test-deleted", "no-test-change", "uncertain",
	"candidate-failed", "no-cross-report", "regression", "no-failing-test", "baseline-failing", "candidate-secret", "candidate-analysis",
	project.OutOfPublicationScope, project.DeltaTooLarge, project.AlreadySatisfied, project.ModuleMismatch}

// VerificationInfrastructureDecisions is the closed set of decide reasons an
// uncertain stop may record (verification_stops.decision, migrations 0069,
// 0074 and 0108, issues #1092, #1303 and #1852): the repository-tests
// infrastructure outcomes and the verification window, which stop the
// verification without refusing the candidate. verificationflow keeps the
// same set (repositorytests.InfrastructureReason) and a test holds them
// equal. None of them is ever recorded with a refusal, and no refusal
// decision is ever recorded with an uncertain stop.
var VerificationInfrastructureDecisions = []string{project.CandidateDependenciesUnavailable, project.VerificationTimeout, project.VerificationOutOfMemory, project.VerificationWindow}

// verificationStopDecision reports whether a stop with reason may record
// decision: none, a refusal's decision on "comparison-failed", or an
// infrastructure decision on "uncertain".
func verificationStopDecision(reason, decision string) bool {
	switch {
	case decision == "":
		return true
	case reason == "comparison-failed":
		return slices.Contains(VerificationDecisions, decision)
	case reason == "uncertain":
		return slices.Contains(VerificationInfrastructureDecisions, decision)
	}
	return false
}

// StopVerificationWithDecision is StopVerification that also names the decide
// reason of a decision refusal: decision must be empty, one of
// VerificationDecisions with reason "comparison-failed", or one of
// VerificationInfrastructureDecisions with reason "uncertain" (an
// infrastructure stop, recorded like a refusal only under a live claim, so a
// lapsed claim records a plain uncertain stop instead). The stop and its
// stop record (verification_stops: the database time of the stop and the
// decision) commit together; recording the stop record is best effort inside
// the transaction (a savepoint), so it can never block the stop itself.
func (db *DB) StopVerificationWithDecision(ctx context.Context, c VerificationClaim, reason, decision string) error {
	return db.StopVerificationWithDetail(ctx, c, reason, decision, VerificationStopDetail{})
}

// StopVerificationReviews and StopVerificationEvidence are the closed sets
// of the already-satisfied detail a stop record may carry
// (verification_stops.review and evidence, migration 0079, issue #1371;
// since migration 0082 the schema admits 'confirmed' only with an
// already-satisfied decision, issue #1374).
// verificationflow keeps the same values (ReviewConfirmed and the others,
// repositorytests.EvidenceNewTests and EvidenceModifiedFiles) and a test
// holds them equal.
var (
	StopVerificationReviews  = []string{"confirmed", "disagreed", "uncertain", "not-asked"}
	StopVerificationEvidence = []string{"new-tests", "modified-files"}
)

// VerificationStopDetail is the already-satisfied detail of a stop record:
// the independent reviewer's outcome and the decision's evidence kind, the
// same values the verifier's stop log prints ("review=disagreed
// evidence=new-tests"). The release manager's stop feedback reads it to
// select its fixed template (internal/stopfeedback). The zero value records
// none.
type VerificationStopDetail struct{ Review, Evidence string }

// recordable returns the detail a stop record with decision keeps: the
// detail itself when it is from the closed sets and decision is a
// no-failing-test or already-satisfied refusal, otherwise none. A detail is
// never a reason to refuse the stop.
func (d VerificationStopDetail) recordable(decision string) VerificationStopDetail {
	if (decision != "no-failing-test" && decision != project.AlreadySatisfied) || !slices.Contains(StopVerificationReviews, d.Review) ||
		(d.Evidence != "" && !slices.Contains(StopVerificationEvidence, d.Evidence)) {
		return VerificationStopDetail{}
	}
	return d
}

// StopVerificationWithDetail is StopVerificationWithDecision that also
// records the already-satisfied detail of a no-failing-test or
// already-satisfied refusal in its stop record (VerificationStopDetail.
// recordable drops any other detail).
func (db *DB) StopVerificationWithDetail(ctx context.Context, c VerificationClaim, reason, decision string, detail VerificationStopDetail) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if !verificationStopReason(reason) || !verificationStopDecision(reason, decision) {
		return ErrExecution
	}
	query := `UPDATE verification_requests SET state='failed',reason=$3 WHERE id=$1 AND claim_token=$2 AND state='claimed'`
	if reason == "comparison-failed" || decision != "" {
		// A refusal is a decision, and so is an infrastructure stop that
		// names one; each is recorded only under a live claim.
		query += ` AND claim_until>clock_timestamp() AND expires_at>clock_timestamp()`
	}
	return db.withVerificationStop(ctx, c.ID, decision, detail, func(tx *sql.Tx) error {
		if AssertComponent(ctx, tx, "verifier") != nil {
			return ErrExecution
		}
		// Keep this UPDATE in the top-level transaction, never inside a
		// savepoint: the stop record's INSERT policy (0051) admits a row only
		// when the request row's xmin is this transaction's ID, and
		// recordVerificationStop swallows a refused INSERT, so stop records
		// would silently stop being written
		// (TestVerificationRefusalRecordsItsDecisionAndStopTime fails then).
		result, err := tx.ExecContext(ctx, query, c.ID, c.Token, reason)
		if err != nil {
			return ErrExecution
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return ErrExecution
		}
		return nil
	})
}

// verificationStopDetailDropped counts the stop records written without
// their already-satisfied detail because the insert carrying it was refused
// (issue #1374): a verifier role provisioned before the 0079 column grants
// keeps writing stops that the stop feedback then renders as the generic
// refusal. The decision label is bounded by VerificationStopDetail.recordable.
var verificationStopDetailDropped = metrics.Default.NewCounter("ai_sdlc_verification_stop_detail_dropped_total",
	"Verification stop records written without their already-satisfied review/evidence detail because the detail insert was refused.",
	metrics.OneOf("decision", "no-failing-test", project.AlreadySatisfied))

// Both stop paths update the request before attempting the optional record.
// Report a dropped detail only once the fallback row is durable.
func (db *DB) withVerificationStop(ctx context.Context, id, decision string, detail VerificationStopDetail, update func(*sql.Tx) error) error {
	var dropped bool
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := update(tx); err != nil {
			return err
		}
		var err error
		dropped, err = recordVerificationStop(ctx, tx, id, decision, detail)
		return err
	})
	if err == nil && dropped {
		verificationStopDetailDropped.Inc(decision)
		log.Printf("verification stop detail dropped verification_id=%s decision=%s review=%s evidence=%s: the detail insert was refused; the stop is recorded without it and stop feedback renders the generic refusal", id, decision, detail.Review, detail.Evidence)
	}
	return err
}

// recordVerificationStop inserts the stop record of a request the same
// transaction just stopped. A failure (for example a verifier whose grants
// predate 0050) rolls back only the record: readers then fall back to the
// request's recorded times, as for every stop before 0050. A record with an
// already-satisfied detail that is refused (a schema before 0079, or a
// verifier whose grants predate it) is recorded again without the detail,
// as before 0079: stop feedback then renders the generic refusal. The
// result reports whether the fallback wrote a row without requested detail.
func recordVerificationStop(ctx context.Context, tx *sql.Tx, id, decision string, detail VerificationStopDetail) (bool, error) {
	detail = detail.recordable(decision)
	attempt := func(query string, args ...any) (bool, error) {
		if _, err := tx.ExecContext(ctx, `SAVEPOINT verification_stop`); err != nil {
			return false, ErrExecution
		}
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT verification_stop`); err != nil {
				return false, ErrExecution
			}
			return false, nil
		}
		return true, nil
	}
	if detail.Review != "" {
		ok, err := attempt(`INSERT INTO verification_stops(verification_id,decision,review,evidence) VALUES($1,$2,$3,$4)`, id, decision, detail.Review, detail.Evidence)
		if ok || err != nil {
			return false, err
		}
	}
	ok, err := attempt(`INSERT INTO verification_stops(verification_id,decision) VALUES($1,$2)`, id, decision)
	return ok && detail.Review != "", err
}

func verificationStopReason(reason string) bool {
	switch reason {
	case "expired", "revoked", "uncertain", "rejected", "comparison-failed":
		return true
	}
	return false
}

// VerificationFailureReason is the refusal whose failure summary carries
// test and compiler detail. A "candidate-analysis" refusal
// (repair.AnalysisRefusal) records an analysis summary, and a missing-tests
// or publication scope refusal (repair.FixedFeedbackRefusal) an empty one,
// but only on an installation that enables verification repair
// (StopVerificationWithRepairableFailure).
const VerificationFailureReason = "candidate-failed"

// failureRecordReason returns the decide reason a failure record names (its
// "reason" member; verificationflow.FailureRecord owns the full shape and
// its consumers parse it). The store stays agnostic of the rest: a record
// that names no reason is a "candidate-failed" one, as before schema 55, and
// only repairable admits the fixed-feedback reasons and "candidate-analysis"
// (schema 111, issue #1872).
func failureRecordReason(record []byte, repairable bool) (string, bool) {
	var r struct {
		Reason *string `json:"reason"`
	}
	if json.Unmarshal(record, &r) != nil {
		return "", false
	}
	if r.Reason == nil {
		return VerificationFailureReason, true
	}
	return *r.Reason, *r.Reason == VerificationFailureReason || (repairable && (repair.FixedFeedbackRefusal(*r.Reason) || *r.Reason == repair.AnalysisRefusal))
}

// StopVerificationWithFailure records a refusal ("comparison-failed") and its
// bounded failure record in one transaction, under the live claim, only for
// the request whose signed payload digest is payloadDigest. The caller falls
// back to StopVerification when it fails: a summary never blocks a refusal.
func (db *DB) StopVerificationWithFailure(ctx context.Context, c VerificationClaim, payloadDigest string, record []byte) error {
	return db.stopVerificationWithFailure(ctx, c, payloadDigest, record, false, VerificationStopDetail{})
}

// StopVerificationWithFailureDetail is StopVerificationWithFailure, or with
// repairable StopVerificationWithRepairableFailure, that also records the
// already-satisfied detail of a no-failing-test refusal in its stop record
// (StopVerificationWithDetail).
func (db *DB) StopVerificationWithFailureDetail(ctx context.Context, c VerificationClaim, payloadDigest string, record []byte, repairable bool, detail VerificationStopDetail) error {
	return db.stopVerificationWithFailure(ctx, c, payloadDigest, record, repairable, detail)
}

// StopVerificationWithRepairableFailure is StopVerificationWithFailure for an
// installation that enables verification repair
// (docs/operations/verification-repair.md): the same transaction also records
// the refusal fact (verification_refusals) with the record's digests, which
// the verifier's repair handoff queues from without reading the record. It
// also admits a record of a missing-tests refusal ("no-test-change",
// "no-failing-test"; schema 55).
func (db *DB) StopVerificationWithRepairableFailure(ctx context.Context, c VerificationClaim, payloadDigest string, record []byte) error {
	return db.stopVerificationWithFailure(ctx, c, payloadDigest, record, true, VerificationStopDetail{})
}

func (db *DB) stopVerificationWithFailure(ctx context.Context, c VerificationClaim, payloadDigest string, record []byte, repairable bool, detail VerificationStopDetail) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if !modelDigest.MatchString(payloadDigest) || len(record) < 1 || len(record) > MaxVerificationFailureBytes || !json.Valid(record) {
		return ErrExecution
	}
	reason, ok := failureRecordReason(record, repairable)
	if !ok {
		return ErrExecution
	}
	return db.withVerificationStop(ctx, c.ID, reason, detail, func(tx *sql.Tx) error {
		if AssertComponent(ctx, tx, "verifier") != nil {
			return ErrExecution
		}
		var id string
		if tx.QueryRowContext(ctx, `SELECT id FROM verification_requests WHERE id=$1 AND claim_token=$2 AND state='claimed' AND payload_digest=$3 AND claim_until>clock_timestamp() AND expires_at>clock_timestamp() FOR UPDATE`, c.ID, c.Token, payloadDigest).Scan(&id) != nil {
			return ErrExecution
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO verification_failures(verification_id,payload_digest,reason,summary,summary_digest) VALUES($1,$2,$3,$4,$5)`, c.ID, payloadDigest, reason, record, authority.Digest(record)); e != nil {
			return ErrExecution
		}
		if repairable {
			if _, e := tx.ExecContext(ctx, `INSERT INTO verification_refusals(verification_id,payload_digest,failure_digest) VALUES($1,$2,$3)`, c.ID, payloadDigest, authority.Digest(record)); e != nil {
				return ErrExecution
			}
		}
		// Top-level transaction only, never a savepoint: see the same UPDATE
		// in StopVerificationWithDecision (0051 binds the stop record to the
		// request row's xmin; TestVerificationStopRecordNeverBlocksTheStop
		// fails if this path writes no record).
		r, e := tx.ExecContext(ctx, `UPDATE verification_requests SET state='failed',reason='comparison-failed' WHERE id=$1 AND claim_token=$2 AND state='claimed'`, c.ID, c.Token)
		if e != nil {
			return ErrExecution
		}
		if n, e := r.RowsAffected(); e != nil || n != 1 {
			return ErrExecution
		}
		// The failure record exists only for these decide reasons.
		return nil
	})
}

// MaxVerificationFailureBytes bounds one recorded failure record.
const MaxVerificationFailureBytes = 4096

// ReadVerificationFailure returns a refused verification's failure record,
// only when it is bound to payloadDigest, the verification ended as a
// refusal and the record's digest still matches, with that digest. It is the
// only read path of a record: only the orchestrator has a SELECT policy and
// grant (0049), and only for a refusal the verifier forwarded for repair;
// in its derivation transaction it uses ReadVerificationFailureTx.
func (db *DB) ReadVerificationFailure(ctx context.Context, id, payloadDigest string) ([]byte, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return readVerificationFailure(ctx, db.Pool, id, payloadDigest)
}

// ReadVerificationFailureTx is ReadVerificationFailure inside the
// orchestrator's signed derivation transaction.
func ReadVerificationFailureTx(ctx context.Context, tx *sql.Tx, id, payloadDigest string) ([]byte, string, error) {
	if tx == nil || AssertComponent(ctx, tx, "orchestrator") != nil {
		return nil, "", ErrExecution
	}
	return readVerificationFailure(ctx, tx, id, payloadDigest)
}

func readVerificationFailure(ctx context.Context, q Querier, id, payloadDigest string) ([]byte, string, error) {
	if !verificationIDPattern.MatchString(id) || !modelDigest.MatchString(payloadDigest) {
		return nil, "", ErrExecution
	}
	var record []byte
	var digest, state, reason string
	if q.QueryRowContext(ctx, `SELECT f.summary,f.summary_digest,r.state,r.reason FROM verification_failures f JOIN verification_requests r ON r.id=f.verification_id WHERE f.verification_id=$1 AND f.payload_digest=$2 AND r.payload_digest=$2`, id, payloadDigest).Scan(&record, &digest, &state, &reason) != nil ||
		state != "failed" || reason != "comparison-failed" || authority.Digest(record) != digest {
		return nil, "", ErrExecution
	}
	return record, digest, nil
}
