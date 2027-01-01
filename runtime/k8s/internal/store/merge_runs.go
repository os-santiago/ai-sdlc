package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/merging"
)

var mergeIDPattern = regexp.MustCompile(`^merge-[a-f0-9]{64}$`)

// MergeNotSent is the failure reason of a merge request that provably sent
// nothing: it stopped before any merge effect was begun, or its only effect is
// sealed not-sent. Only the journal assigns it (StopMerge, ExpireMerges).
const MergeNotSent = "not-sent"

// MergeRequiredCheckFailed is the failure reason of a merge request recorded
// by RefuseMerge: a required check on the pull request's head concluded as
// failed (mergegate.ReasonRequiredCheckFailed). It is terminal for the
// publication, like every reason other than MergeNotSent.
const MergeRequiredCheckFailed = "required-check-failed"

// MergeRequiredCheckInfraRetry is the reason of the journal record of the
// one re-run of a pull request head's failed required jobs that the release
// manager requests when every failed required check failed on
// infrastructure (issue #1358, RecordInfraRetry). It is the only reason other
// than MergeNotSent that does not end the publication: nothing was sent and
// the merge controller observes the re-run.
const MergeRequiredCheckInfraRetry = "required-check-infra-retry"

// MergeNonRequiredCheckInfraFailure is the failure reason of a merge
// request recorded by RefuseNonRequiredMerge (issue #1502): under the
// manifest's strictChecks the head was held only by checks that are not
// required and failed for good (mergegate.Observation.NonRequiredCheckFailed),
// every one of them on infrastructure (checkretry signatures), and the
// failure could not be cleared by the head's one re-run: the forge cannot
// re-run the workflow run (CodeQL default setup), the credential lacks the
// Actions write permission, or the re-run failed again. Terminal for the
// publication, like every reason other than MergeNotSent and
// MergeRequiredCheckInfraRetry, so the issue's lane is freed at once.
const MergeNonRequiredCheckInfraFailure = "non-required-check-infra-failure"

// MergeNonRequiredCheckFailed is the failure reason of a merge request
// recorded by RefuseNonRequiredMerge when such a check failed without an
// infrastructure signature (a real finding of the candidate) and stayed
// failed for the merge controller's bounded wait
// (mergeflow.NonRequiredCheckFailedWindow). Terminal for the publication.
const MergeNonRequiredCheckFailed = "non-required-check-failed"

// MaxInfraRetriesPerHead bounds the infrastructure re-runs the journal
// admits for one pull request head (RecordInfraRetry).
const MaxInfraRetriesPerHead = 1

// MaxInfraRetryRuns bounds the workflow run attempts one infrastructure
// re-run record names (checkretry.MaxRuns failed required runs).
const MaxInfraRetryRuns = 4

// mergeOpenReasons are the SQL literals of the failure reasons that leave a
// publication selectable: nothing was sent (MergeNotSent), or the record is
// an infrastructure re-run (MergeRequiredCheckInfraRetry). Every other
// failure reason is terminal.
const mergeOpenReasons = `'` + MergeNotSent + `','` + MergeRequiredCheckInfraRetry + `'`

// ErrInfraRetrySpent refuses RecordInfraRetry for a head that already has
// its infrastructure re-run.
var ErrInfraRetrySpent = errors.New("merge infrastructure re-run already recorded for the head")

// ErrMergeRoundOpen refuses RefuseMerge while an external review round of
// the publication is planned and before its deadline: that round may still
// push a new head to the pull request, so a failed check on the current head
// is not terminal yet. The caller treats it as a wait.
var ErrMergeRoundOpen = errors.New("merge refusal waits for an open external review round")

// MergeAttempts bounds the merge requests one publication may receive. Every
// request but the last must have failed "not-sent".
const MergeAttempts = 3

// MergeRetryWaits is how long after the previous signed command expired the
// next attempt may be queued, by the number of earlier attempts: 30 s after the
// first, 2 min after the second (and 5 min after a third, should
// MergeAttempts grow). A transient forge fault gets an immediate second chance
// and a longer third one instead of three attempts spent within minutes.
var MergeRetryWaits = []time.Duration{30 * time.Second, 2 * time.Minute, 5 * time.Minute}

// mergeAttemptAllowed is the SQL predicate, over the publication id in pub,
// that admits a new merge request for it: every earlier request failed
// "not-sent", fewer than MergeAttempts exist, and the latest earlier command
// expired at least the scheduled wait ago. An infrastructure re-run record
// (MergeRequiredCheckInfraRetry) is no attempt: it is left out. An aggregate over no rows yields
// one row (count 0), so a first attempt is admitted.
func mergeAttemptAllowed(pub string) string {
	wait := "CASE count(*)"
	for i, d := range MergeRetryWaits {
		wait += " WHEN " + strconv.Itoa(i+1) + " THEN interval '" + strconv.Itoa(int(d/time.Second)) + " seconds'"
	}
	last := MergeRetryWaits[len(MergeRetryWaits)-1]
	wait += " ELSE interval '" + strconv.Itoa(int(last/time.Second)) + " seconds' END"
	return `(SELECT count(*)<` + strconv.Itoa(MergeAttempts) + ` AND bool_and(m.reason='` + MergeNotSent + `') IS NOT FALSE
  AND COALESCE(max(m.expires_at)+` + wait + `<=clock_timestamp(),true)
  FROM merge_requests m WHERE m.publication_id=` + pub + ` AND m.reason<>'` + MergeRequiredCheckInfraRetry + `')`
}

// MergeAttemptsExhausted reports whether the request failed "not-sent" as the
// last attempt its publication may receive: no further request will be
// queued for that publication, and an operator must re-deliver the issue.
func (j *MergeJournal) MergeAttemptsExhausted(ctx context.Context, id string) (bool, error) {
	if !mergeIDPattern.MatchString(id) {
		return false, ErrExecution
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, j.DB.Pool, "release-manager") != nil {
		return false, ErrExecution
	}
	var exhausted bool
	e := j.DB.Pool.QueryRowContext(ctx, `SELECT r.state='failed' AND r.reason='`+MergeNotSent+`' AND (SELECT count(*) FROM merge_requests m WHERE m.publication_id=r.publication_id AND m.reason<>'`+MergeRequiredCheckInfraRetry+`')>=`+strconv.Itoa(MergeAttempts)+` FROM merge_requests r WHERE r.id=$1`, id).Scan(&exhausted)
	if e != nil {
		return false, observationError(e)
	}
	return exhausted, nil
}

type MergeRequest struct {
	ID, PublicationID, RecordDigest, GateDigest, AuthorityRevision, PayloadDigest string
	Payload, Receipt, Gate                                                        []byte
	ExpiresAt                                                                     time.Time
}
type MergeClaim struct {
	ID, Token, RecordDigest, GateDigest string
	Until                               time.Time
}

// QueueMerge verifies fresh signed authority and binds the exact observed gate
// and immutable publication fact. It never accepts an expired generation claim.
func (j *MergeJournal) QueueMerge(ctx context.Context, r MergeRequest) error {
	return j.insertMerge(ctx, r, "")
}

// RefuseMerge records a merge request that stopped before it was queued
// because its gate observed a concluded failed required check on the
// expected head. The signed command binds that terminal observation
// (verifyGateAuthority with refusal) and the immutable publication fact,
// under the same attempt rules as QueueMerge. The request is inserted and
// failed with MergeRequiredCheckFailed in one transaction, so it is never
// claimable, has no merge effect and sends nothing. Its publication is not
// selected again.
func (j *MergeJournal) RefuseMerge(ctx context.Context, r MergeRequest) error {
	return j.insertMerge(ctx, r, MergeRequiredCheckFailed)
}

// RefuseNonRequiredMerge records a merge request that stopped before it was
// queued because, under strictChecks, its gate observed a head held only by
// checks that are not required and failed for good
// (mergegate.Observation.NonRequiredCheckFailed, issue #1502), with reason
// MergeNonRequiredCheckInfraFailure or MergeNonRequiredCheckFailed. Like
// RefuseMerge it is inserted failed in one transaction, never claimable,
// sends nothing and ends the publication. Any other reason is refused.
func (j *MergeJournal) RefuseNonRequiredMerge(ctx context.Context, r MergeRequest, reason string) error {
	if reason != MergeNonRequiredCheckInfraFailure && reason != MergeNonRequiredCheckFailed {
		return ErrExecution
	}
	return j.insertMerge(ctx, r, reason)
}

// refusalGateKind binds a refusal's reason to the kind of terminal gate its
// signed command binds: a failed required check for MergeRequiredCheckFailed,
// a head held only by failed checks that are not required for the
// non-required reasons, either for the infrastructure re-run record.
func refusalGateKind(gate []byte, reason string) bool {
	var observed mergegate.Observation
	if authority.DecodeStrict(gate, &observed) != nil {
		return false
	}
	switch reason {
	case MergeRequiredCheckFailed:
		return observed.RequiredCheckFailed && !observed.NonRequiredCheckFailed
	case MergeNonRequiredCheckInfraFailure, MergeNonRequiredCheckFailed:
		return observed.NonRequiredCheckFailed && !observed.RequiredCheckFailed
	case MergeRequiredCheckInfraRetry:
		return observed.RequiredCheckFailed != observed.NonRequiredCheckFailed
	}
	return false
}

// RecordInfraRetry records, before the forge call, the one re-run of the
// failed jobs of the head the signed command binds (issue #1358): of the
// failed required checks, or (issue #1502) of the failed checks that are not
// required when nothing else holds the head under strictChecks.
// The command binds the same terminal gate observation as a refusal and is
// inserted failed with MergeRequiredCheckInfraRetry in one transaction, so it
// is never claimable and sends nothing. At most MaxInfraRetriesPerHead such
// records exist for one publication and head, under the same lock as every
// other merge request: a second one is refused with ErrInfraRetrySpent, so a
// restart or a concurrent poll never re-runs the head again.
func (j *MergeJournal) RecordInfraRetry(ctx context.Context, r MergeRequest) error {
	return j.insertMerge(ctx, r, MergeRequiredCheckInfraRetry)
}

// InfraRetry is the infrastructure re-run record of a publication's head.
type InfraRetry struct {
	// RecordedAt is when the record was written, before the re-run was
	// requested.
	RecordedAt time.Time
	// Runs are the workflow run attempts whose failed jobs were re-run
	// (mergegate.Observation.InfraRetryRuns of the record's signed gate).
	Runs []mergegate.RunAttempt
}

// InfraRetryOf reads the infrastructure re-run record of the publication's
// head; ok is false when the head has none.
func (j *MergeJournal) InfraRetryOf(ctx context.Context, publicationID, headSHA string) (InfraRetry, bool, error) {
	if !publicationIDPattern.MatchString(publicationID) || !sha40.MatchString(headSHA) {
		return InfraRetry{}, false, ErrExecution
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, j.DB.Pool, "release-manager") != nil {
		return InfraRetry{}, false, ErrExecution
	}
	retries, e := infraRetries(ctx, j.DB.Pool, publicationID, headSHA)
	if e != nil {
		return InfraRetry{}, false, e
	}
	if len(retries) == 0 {
		return InfraRetry{}, false, nil
	}
	return retries[0], true, nil
}

var sha40 = regexp.MustCompile(`^[0-9a-f]{40}$`)

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// infraRetries lists the infrastructure re-run records of a publication's
// head, oldest first. The head is read from each signed payload.
func infraRetries(ctx context.Context, q queryer, publicationID, headSHA string) ([]InfraRetry, error) {
	rows, e := q.QueryContext(ctx, `SELECT payload,gate,created_at FROM merge_requests WHERE publication_id=$1 AND reason='`+MergeRequiredCheckInfraRetry+`' ORDER BY created_at,id LIMIT 16`, publicationID)
	if e != nil {
		return nil, observationError(e)
	}
	defer rows.Close()
	out := []InfraRetry{}
	for rows.Next() {
		var payload, gate []byte
		var at time.Time
		if rows.Scan(&payload, &gate, &at) != nil {
			return nil, ErrExecution
		}
		var c merging.Command
		var observed mergegate.Observation
		// The run attempts are trusted only from the gate the record's
		// signed command binds.
		if authority.DecodeStrict(payload, &c) != nil || authority.Digest(gate) != c.GateSHA256 || authority.DecodeStrict(gate, &observed) != nil {
			return nil, ErrExecution
		}
		if c.HeadSHA == headSHA {
			out = append(out, InfraRetry{RecordedAt: at, Runs: observed.InfraRetryRuns})
		}
	}
	if rows.Err() != nil {
		return nil, observationError(rows.Err())
	}
	return out, nil
}

// validInfraRetryRuns checks the re-run attempts of a gate: the record of an
// infrastructure re-run names one to MaxInfraRetryRuns distinct workflow run
// attempts, positive IDs and attempts; every other request names none.
func validInfraRetryRuns(gate []byte, retry bool) bool {
	var observed mergegate.Observation
	if authority.DecodeStrict(gate, &observed) != nil {
		return false
	}
	runs := observed.InfraRetryRuns
	if !retry {
		return runs == nil
	}
	if len(runs) == 0 || len(runs) > MaxInfraRetryRuns {
		return false
	}
	for i, run := range runs {
		if run.RunID <= 0 || run.Attempt <= 0 || slices.Contains(runs[:i], run) {
			return false
		}
	}
	return true
}

func (j *MergeJournal) insertMerge(ctx context.Context, r MergeRequest, reason string) error {
	refusal := reason != ""
	if !mergeIDPattern.MatchString(r.ID) || !publicationIDPattern.MatchString(r.PublicationID) || len(r.Payload) < 1 || len(r.Payload) > 16384 || len(r.Receipt) < 1 || len(r.Receipt) > 4096 || authority.Digest(r.Payload) != r.PayloadDigest {
		return ErrExecution
	}
	for _, v := range []string{r.RecordDigest, r.GateDigest, r.AuthorityRevision} {
		if !modelDigest.MatchString(v) {
			return ErrExecution
		}
	}
	var command merging.Command
	if authority.DecodeStrict(r.Payload, &command) != nil || command.Version != merging.Version || command.ID() != r.ID || command.PublicationID != r.PublicationID || command.PublicationRecordSHA256 != r.RecordDigest || command.GateSHA256 != r.GateDigest || command.AuthorityRevision != r.AuthorityRevision || !time.UnixMilli(command.ExpiresAt).Equal(r.ExpiresAt) {
		return ErrExecution
	}
	policy, e := j.currentGateAuthority(r.Payload, r.Receipt, r.Gate, time.Now(), refusal)
	if e != nil || !validInfraRetryRuns(r.Gate, reason == MergeRequiredCheckInfraRetry) || (refusal && !refusalGateKind(r.Gate, reason)) {
		return ErrExecution
	}
	archived, _ := json.Marshal(policy)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return j.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if AssertComponent(ctx, tx, "release-manager") != nil {
			return ErrExecution
		}
		fact, e := readPublishedRecord(ctx, tx, r.PublicationID)
		if e != nil || fact.Digest() != r.RecordDigest {
			return ErrExecution
		}
		var proof PublicationProof
		var effects []PublicationEvidence
		var original struct {
			Repository  string
			IssueNumber int    `json:"issueNumber"`
			SourceSHA   string `json:"sourceSHA"`
		}
		if authority.DecodeStrict(fact.Proof, &proof) != nil || authority.DecodeStrict(fact.Effects, &effects) != nil || len(effects) != 4 || json.Unmarshal(fact.Payload, &original) != nil || command.Repository != original.Repository || command.IssueNumber != original.IssueNumber || command.BaseSHA != original.SourceSHA || command.Branch != proof.Branch || command.PullRequest != proof.PullRequest {
			return ErrExecution
		}
		// The head is the published commit, or the result of the last pushed
		// external review round whose parent chain leads back to it; the
		// tree is that commit's tree and the lineage that recorded chain. No
		// other head or parentage is accepted.
		chain, e := externalReviewChain(ctx, tx, r.PublicationID, proof.CommitSHA, effects[0].Receipt.SHA)
		if e != nil || command.HeadSHA != chain.head || command.TreeSHA != chain.tree || command.Lineage != chain.lineage() {
			return ErrExecution
		}

		// The same lock as ClaimMerge serializes attempts for one publication;
		// the partial unique index (migration 0040) independently admits at
		// most one request per publication that is not "not-sent".
		if _, e := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(73421026)`); e != nil {
			return ErrExecution
		}
		if refusal {
			// A refusal is terminal, so it must bind the head the pull
			// request will keep. A round can only become pushed from
			// planned before its deadline: with none such, read again
			// after the lock, no round can move the head before this
			// transaction commits. A round planned later is fenced at its
			// push, whose write fence refuses a publication with this
			// failed request.
			var open bool
			if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM external_review_rounds WHERE publication_id=$1 AND state='planned' AND deadline_at>clock_timestamp())`, r.PublicationID).Scan(&open) != nil {
				return ErrExecution
			}
			if open {
				return ErrMergeRoundOpen
			}
			current, e := externalReviewChain(ctx, tx, r.PublicationID, proof.CommitSHA, effects[0].Receipt.SHA)
			if e != nil || command.HeadSHA != current.head || command.TreeSHA != current.tree || command.Lineage != current.lineage() {
				return ErrExecution
			}
			// One infrastructure re-run per head.
			if reason == MergeRequiredCheckInfraRetry {
				retries, e := infraRetries(ctx, tx, r.PublicationID, command.HeadSHA)
				switch {
				case e != nil:
					return ErrExecution
				case len(retries) >= MaxInfraRetriesPerHead:
					return ErrInfraRetrySpent
				}
			}
		}
		result, e := tx.ExecContext(ctx, `INSERT INTO merge_requests(id,publication_id,record_digest,gate_digest,authority_revision,payload_digest,payload,receipt,expires_at,gate,policy) SELECT $1,$2::text,$3,$4,$5,$6,$7,$8,$9,$10,$11 WHERE $9>clock_timestamp() AND $9<=clock_timestamp()+interval '120 seconds'
  AND `+mergeAttemptAllowed("$2::text"), r.ID, r.PublicationID, r.RecordDigest, r.GateDigest, r.AuthorityRevision, r.PayloadDigest, r.Payload, r.Receipt, r.ExpiresAt, r.Gate, archived)
		if e != nil {
			return ErrExecution
		}
		n, e := result.RowsAffected()
		if e != nil || n != 1 {
			return ErrExecution
		}
		if refusal {
			// Failed in the inserting transaction: no claim ever sees it
			// queued.
			result, e = tx.ExecContext(ctx, `UPDATE merge_requests SET state='failed',reason=$2 WHERE id=$1 AND state='queued' AND claim_token IS NULL`, r.ID, reason)
			if e != nil {
				return ErrExecution
			}
			if n, e = result.RowsAffected(); e != nil || n != 1 {
				return ErrExecution
			}
		}
		_, e = j.currentGateAuthority(r.Payload, r.Receipt, r.Gate, time.Now(), refusal)
		return e
	})
}
func (j *MergeJournal) ReadMerge(ctx context.Context, id string) (MergeRequest, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var r MergeRequest
	if AssertComponent(ctx, j.DB.Pool, "release-manager") != nil {
		return r, ErrExecution
	}
	e := j.DB.Pool.QueryRowContext(ctx, `SELECT id,publication_id,record_digest,gate_digest,authority_revision,payload_digest,payload,receipt,gate,expires_at FROM merge_requests WHERE id=$1`, id).Scan(&r.ID, &r.PublicationID, &r.RecordDigest, &r.GateDigest, &r.AuthorityRevision, &r.PayloadDigest, &r.Payload, &r.Receipt, &r.Gate, &r.ExpiresAt)
	if e != nil {
		return MergeRequest{}, observationError(e)
	}
	return r, nil
}
func (j *MergeJournal) ClaimMerge(ctx context.Context, id string) (MergeClaim, error) {
	c := MergeClaim{ID: id, Token: NewID()}
	if !mergeIDPattern.MatchString(id) {
		return MergeClaim{}, ErrExecution
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	e := j.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if AssertComponent(ctx, tx, "release-manager") != nil {
			return ErrExecution
		}
		if _, e := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(73421026)`); e != nil {
			return ErrExecution
		}
		var blocked bool
		if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM merge_requests WHERE state='claimed') OR EXISTS(SELECT 1 FROM merge_effects e JOIN merge_requests r ON r.id=e.request_id WHERE r.state='failed' AND e.completed_at IS NULL AND e.not_sent_at IS NULL)`).Scan(&blocked) != nil || blocked {
			return ErrExecution
		}
		if tx.QueryRowContext(ctx, `UPDATE merge_requests SET state='claimed',claim_token=$2,claim_until=LEAST(expires_at,clock_timestamp()+interval '90 seconds') WHERE id=$1 AND state='queued' AND expires_at>clock_timestamp() RETURNING record_digest,gate_digest,claim_until`, id, c.Token).Scan(&c.RecordDigest, &c.GateDigest, &c.Until) != nil {
			return ErrExecution
		}
		return j.checkMergeTime(ctx, tx, c)
	})
	if e != nil {
		cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		_ = j.StopMerge(cleanup, c, "uncertain")
		return MergeClaim{}, ErrExecution
	}
	return c, nil
}
func (j *MergeJournal) checkMergeTime(ctx context.Context, tx *sql.Tx, c MergeClaim) error {
	var ok bool
	if tx.QueryRowContext(ctx, `SELECT claim_until>clock_timestamp() AND expires_at>clock_timestamp() FROM merge_requests WHERE id=$1 AND claim_token=$2`, c.ID, c.Token).Scan(&ok) != nil || !ok {
		return ErrExecution
	}
	var payload, receipt, gate []byte
	if tx.QueryRowContext(ctx, `SELECT payload,receipt,gate FROM merge_requests WHERE id=$1`, c.ID).Scan(&payload, &receipt, &gate) != nil {
		return ErrExecution
	}
	_, e := j.currentAuthority(payload, receipt, gate, time.Now())
	return e
}
func (j *MergeJournal) lockMerge(ctx context.Context, tx *sql.Tx, c MergeClaim) error {
	if AssertComponent(ctx, tx, "release-manager") != nil || !mergeIDPattern.MatchString(c.ID) || !lifecycleUUID.MatchString(c.Token) || !modelDigest.MatchString(c.RecordDigest) || !modelDigest.MatchString(c.GateDigest) {
		return ErrExecution
	}
	var id string
	if tx.QueryRowContext(ctx, `SELECT id FROM merge_requests WHERE id=$1 AND claim_token=$2 AND record_digest=$3 AND gate_digest=$4 AND state='claimed' FOR UPDATE`, c.ID, c.Token, c.RecordDigest, c.GateDigest).Scan(&id) != nil {
		return ErrExecution
	}
	// Observe wall time after acquiring the row lock, not in its SELECT expression.
	return j.checkMergeTime(ctx, tx, c)
}
func (j *MergeJournal) CheckMerge(ctx context.Context, c MergeClaim) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return j.DB.WithTx(ctx, func(tx *sql.Tx) error { return j.lockMerge(ctx, tx, c) })
}

// StopMerge fails a claimed request. A caller may report "uncertain"; the
// journal itself decides whether that stop sent nothing: under the request's
// row lock (which BeginMergeEffect also takes before journaling an intent), a
// request with no merge effect, or whose only effect is sealed not-sent, is
// recorded as "not-sent". No caller can claim "not-sent" directly. A request
// that may have been sent keeps "uncertain" and quarantines later merges.
func (j *MergeJournal) StopMerge(ctx context.Context, c MergeClaim, reason string) error {
	if reason != "expired" && reason != "revoked" && reason != "uncertain" && reason != "rejected" {
		return ErrExecution
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return j.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if AssertComponent(ctx, tx, "release-manager") != nil {
			return ErrExecution
		}
		var id string
		if tx.QueryRowContext(ctx, `SELECT id FROM merge_requests WHERE id=$1 AND claim_token=$2 AND state='claimed' FOR UPDATE`, c.ID, c.Token).Scan(&id) != nil {
			return ErrExecution
		}
		// A separate statement after the row lock: its snapshot includes any
		// effect intent committed by a transaction that held the lock.
		if reason == "uncertain" {
			var open bool
			if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM merge_effects WHERE request_id=$1 AND not_sent_at IS NULL)`, id).Scan(&open) != nil {
				return ErrExecution
			}
			if !open {
				reason = MergeNotSent
			}
		}
		result, e := tx.ExecContext(ctx, `UPDATE merge_requests SET state='failed',reason=$3 WHERE id=$1 AND claim_token=$2 AND state='claimed'`, id, c.Token, reason)
		if e != nil {
			return ErrExecution
		}
		n, e := result.RowsAffected()
		if e != nil || n != 1 {
			return ErrExecution
		}
		return nil
	})
}

// ExpireMerges fails every queued or claimed request whose command or claim
// has expired. Each is locked first; one with no merge effect, or whose only
// effect is sealed not-sent, is recorded as "not-sent", otherwise "expired".
func (j *MergeJournal) ExpireMerges(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return j.DB.WithTx(ctx, func(tx *sql.Tx) error {
		if AssertComponent(ctx, tx, "release-manager") != nil {
			return ErrExecution
		}
		rows, e := tx.QueryContext(ctx, `SELECT id FROM merge_requests WHERE state IN ('queued','claimed') AND (expires_at<=clock_timestamp() OR claim_until<=clock_timestamp()) ORDER BY id LIMIT 64 FOR UPDATE`)
		if e != nil {
			return ErrExecution
		}
		var ids []string
		for rows.Next() {
			var id string
			if rows.Scan(&id) != nil {
				rows.Close()
				return ErrExecution
			}
			ids = append(ids, id)
		}
		readErr := rows.Err()
		rows.Close()
		if readErr != nil {
			return ErrExecution
		}
		for _, id := range ids {
			if _, e = tx.ExecContext(ctx, `UPDATE merge_requests r SET state='failed',reason=CASE WHEN EXISTS(SELECT 1 FROM merge_effects e WHERE e.request_id=r.id AND e.not_sent_at IS NULL) THEN 'expired' ELSE 'not-sent' END WHERE r.id=$1 AND r.state IN ('queued','claimed')`, id); e != nil {
				return ErrExecution
			}
		}
		return nil
	})
}
func (j *MergeJournal) MergeBlocked(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, j.DB.Pool, "release-manager") != nil {
		return false, ErrExecution
	}
	var blocked bool
	e := j.DB.Pool.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM merge_effects e JOIN merge_requests r ON r.id=e.request_id WHERE r.state='failed' AND e.completed_at IS NULL AND e.not_sent_at IS NULL)`).Scan(&blocked)
	if e != nil {
		return false, ErrExecution
	}
	return blocked, nil
}
func (j *MergeJournal) NextMerge(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, j.DB.Pool, "release-manager") != nil {
		return "", ErrExecution
	}
	var id string
	e := j.DB.Pool.QueryRowContext(ctx, `SELECT id FROM merge_requests WHERE state='queued' AND expires_at>clock_timestamp() ORDER BY created_at,id LIMIT 1`).Scan(&id)
	if errors.Is(e, sql.ErrNoRows) {
		return "", nil
	}
	if e != nil {
		return "", observationError(e)
	}
	return id, nil
}
