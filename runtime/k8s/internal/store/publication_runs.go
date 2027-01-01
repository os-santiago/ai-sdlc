package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

var publicationIDPattern = regexp.MustCompile(`^publication-[a-f0-9]{64}$`)

type PublicationRequest struct {
	ID, ReviewID, VerificationID, CandidateID, Repository, PayloadDigest string
	Payload, Receipt                                                     []byte
	ExpiresAt                                                            time.Time
}
type PublicationClaim struct {
	ID, Token, PlanDigest string
	Until, CommitTime     time.Time
}

// InsertPublication is called only by the signed inbox, in the same transaction
// as its receipt. It also binds the verifier's committed handoff and passed proof.
func InsertPublication(ctx context.Context, tx *sql.Tx, r PublicationRequest, reviewDigest, behaviorDigest string) error {
	if tx == nil || AssertComponent(ctx, tx, "release-manager") != nil || !publicationIDPattern.MatchString(r.ID) || !project.Supported(r.Repository) || authority.Digest(r.Payload) != r.PayloadDigest || !modelDigest.MatchString(reviewDigest) || !modelDigest.MatchString(behaviorDigest) {
		return ErrExecution
	}
	var review, behavior []byte
	if tx.QueryRowContext(ctx, `SELECT r.proof,v.proof FROM review_runs r JOIN verification_requests v ON v.id=r.verification_id JOIN publication_handoffs h ON h.review_id=r.id WHERE r.id=$1 AND r.verification_id=$2 AND r.candidate_id=$3 AND h.command_id=$4 AND h.payload_digest=$5 AND r.state='passed' AND r.cleanup_state='complete' AND v.state='passed' AND v.cleanup_state='complete' AND r.expires_at>clock_timestamp() AND v.expires_at>clock_timestamp() AND $6<=r.expires_at AND $6<=v.expires_at`, r.ReviewID, r.VerificationID, r.CandidateID, r.ID, r.PayloadDigest, r.ExpiresAt).Scan(&review, &behavior) != nil || authority.Digest(review) != reviewDigest || authority.Digest(behavior) != behaviorDigest {
		return ErrExecution
	}
	result, e := tx.ExecContext(ctx, `INSERT INTO publication_requests(id,review_id,verification_id,candidate_id,repository,payload_digest,payload,receipt,expires_at) SELECT $1,$2,$3,$4,$5,$6,$7,$8,$9 WHERE $9>clock_timestamp()`, r.ID, r.ReviewID, r.VerificationID, r.CandidateID, r.Repository, r.PayloadDigest, r.Payload, r.Receipt, r.ExpiresAt)
	if e != nil {
		return ErrExecution
	}
	n, e := result.RowsAffected()
	if e != nil || n != 1 {
		return ErrExecution
	}
	return nil
}
func (db *DB) ReadPublication(ctx context.Context, id string) (PublicationRequest, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var r PublicationRequest
	if e := AssertComponent(ctx, db.Pool, "release-manager"); e != nil {
		return r, identityObservationError(e)
	}
	e := db.Pool.QueryRowContext(ctx, `SELECT id,review_id,verification_id,candidate_id,repository,payload_digest,payload,receipt,expires_at FROM publication_requests WHERE id=$1`, id).Scan(&r.ID, &r.ReviewID, &r.VerificationID, &r.CandidateID, &r.Repository, &r.PayloadDigest, &r.Payload, &r.Receipt, &r.ExpiresAt)
	if e != nil {
		return PublicationRequest{}, observationError(e)
	}
	return r, nil
}
func (db *DB) ClaimPublication(ctx context.Context, id, planDigest string) (PublicationClaim, error) {
	c := PublicationClaim{ID: id, Token: NewID(), PlanDigest: planDigest}
	if !publicationIDPattern.MatchString(id) || !modelDigest.MatchString(planDigest) {
		return PublicationClaim{}, ErrExecution
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	e := db.WithTx(ctx, func(tx *sql.Tx) error {
		if AssertComponent(ctx, tx, "release-manager") != nil {
			return ErrExecution
		}
		if _, e := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(73421025)`); e != nil {
			return ErrExecution
		}
		var blocked bool
		if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM publication_requests WHERE state='claimed') OR EXISTS(SELECT 1 FROM publication_effects e JOIN publication_requests r ON r.id=e.request_id WHERE r.state='failed' AND e.completed_at IS NULL AND e.not_sent_at IS NULL)`).Scan(&blocked) != nil || blocked {
			return ErrExecution
		}
		if tx.QueryRowContext(ctx, `UPDATE publication_requests SET state='claimed',claim_token=$2,claim_until=LEAST(expires_at,clock_timestamp()+interval '120 seconds'),plan_digest=$3,commit_time=date_trunc('second',clock_timestamp()) WHERE id=$1 AND state='queued' AND expires_at>clock_timestamp() RETURNING claim_until,commit_time`, id, c.Token, planDigest).Scan(&c.Until, &c.CommitTime) != nil {
			return ErrExecution
		}
		return checkPublicationTime(ctx, tx, c)
	})
	if e != nil {
		cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		_ = db.StopPublication(cleanup, c, "uncertain")
		return PublicationClaim{}, ErrExecution
	}
	return c, nil
}
func lockPublication(ctx context.Context, tx *sql.Tx, c PublicationClaim) error {
	if AssertComponent(ctx, tx, "release-manager") != nil || !publicationIDPattern.MatchString(c.ID) || !lifecycleUUID.MatchString(c.Token) || !modelDigest.MatchString(c.PlanDigest) {
		return ErrExecution
	}
	var ok bool
	if tx.QueryRowContext(ctx, `SELECT claim_until>clock_timestamp() AND expires_at>clock_timestamp() FROM publication_requests WHERE id=$1 AND claim_token=$2 AND plan_digest=$3 AND state='claimed' AND commit_time=$4 FOR UPDATE`, c.ID, c.Token, c.PlanDigest, c.CommitTime).Scan(&ok) != nil || !ok {
		return ErrExecution
	}
	// PostgreSQL may evaluate the SELECT expression before waiting on its row
	// lock. Only a separate observation after lock acquisition authorizes work.
	return checkPublicationTime(ctx, tx, c)
}
func checkPublicationTime(ctx context.Context, tx *sql.Tx, c PublicationClaim) error {
	var ok bool
	if tx.QueryRowContext(ctx, `SELECT claim_until>clock_timestamp() AND expires_at>clock_timestamp() FROM publication_requests WHERE id=$1 AND claim_token=$2`, c.ID, c.Token).Scan(&ok) != nil || !ok {
		return ErrExecution
	}
	return nil
}
func (db *DB) CheckPublication(ctx context.Context, c PublicationClaim) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return db.WithTx(ctx, func(tx *sql.Tx) error { return lockPublication(ctx, tx, c) })
}

// StopPublication fails a claimed publication with its reason. Every reason
// but PublicationBaseMoved is a stop whose last effect may be uncertain;
// PublicationBaseMoved (migration 0071) stops a publication whose pull
// request the forge created on a base that moved after the source was read,
// after that effect was acknowledged, so it leaves nothing uncertain.
func (db *DB) StopPublication(ctx context.Context, c PublicationClaim, reason string) error {
	if reason != "expired" && reason != "revoked" && reason != "uncertain" && reason != "rejected" && reason != PublicationBaseMoved {
		return ErrExecution
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return ErrExecution
	}
	result, e := db.Pool.ExecContext(ctx, `UPDATE publication_requests SET state='failed',reason=$3 WHERE id=$1 AND claim_token=$2 AND state='claimed'`, c.ID, c.Token, reason)
	if e != nil {
		return ErrExecution
	}
	n, e := result.RowsAffected()
	if e != nil || n != 1 {
		return ErrExecution
	}
	return nil
}

// Terminal reasons of a publication refused before its claim (migration
// 0058). Every one is deterministic for the queued command, so retrying it
// until expiry would only repeat the refusal: the candidate is outside the
// bound manifest's publication policy (project.OutOfPublicationScope,
// project.DeltaTooLarge), its tree plan is refused for another reason
// (PublicationTreePlanRefused), or its pinned source could not be fetched
// within the release manager's bounded attempts (PublicationSourceUnavailable).
//
// PublicationBaseMoved (migration 0071, issue #1265) is not a property of
// the candidate: main no longer equals the candidate's source, because
// another change merged after the source was read. The candidate is built on
// the old base, and the merge and external review expect an unchanged base,
// so it can never merge as is: the request stops at once, before any forge
// write, instead of opening a pull request it cannot merge. It is also the
// StopPublication reason of a claimed request whose pull request the forge
// created on a moved base (the race after that check).
const (
	PublicationTreePlanRefused   = "tree-plan-refused"
	PublicationSourceUnavailable = "source-unavailable"
	PublicationBaseMoved         = "base-moved"
)

// PublicationRefusals is the closed set of RefusePublication reasons.
var PublicationRefusals = []string{project.OutOfPublicationScope, project.DeltaTooLarge, PublicationTreePlanRefused, PublicationSourceUnavailable, PublicationBaseMoved}

// RefusePublication stops a queued publication with one of
// PublicationRefusals. It applies only before any claim: the request was
// never claimed, so no forge write was planned, journaled or sent, and
// nothing can be left uncertain. A claimed, published, failed or expired
// request is refused.
func (db *DB) RefusePublication(ctx context.Context, id, reason string) error {
	if !publicationIDPattern.MatchString(id) || !slices.Contains(PublicationRefusals, reason) {
		return ErrExecution
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return ErrExecution
	}
	result, e := db.Pool.ExecContext(ctx, `UPDATE publication_requests SET state='failed',reason=$2 WHERE id=$1 AND state='queued' AND claim_token IS NULL AND expires_at>clock_timestamp()
 AND NOT EXISTS(SELECT 1 FROM publication_effects e WHERE e.request_id=$1)`, id, reason)
	if e != nil {
		return ErrExecution
	}
	n, e := result.RowsAffected()
	if e != nil || n != 1 {
		return ErrExecution
	}
	return nil
}

func (db *DB) NextPublication(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if e := AssertComponent(ctx, db.Pool, "release-manager"); e != nil {
		return "", identityObservationError(e)
	}
	var id string
	e := db.Pool.QueryRowContext(ctx, `SELECT id FROM publication_requests WHERE state='queued' AND expires_at>clock_timestamp() ORDER BY created_at,id LIMIT 1`).Scan(&id)
	if errors.Is(e, sql.ErrNoRows) {
		return "", nil
	}
	if e != nil {
		return "", observationError(e)
	}
	return id, nil
}
func (db *DB) ExpirePublications(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return ErrExecution
	}
	_, e := db.Pool.ExecContext(ctx, `UPDATE publication_requests SET state='failed',reason='expired' WHERE state IN ('queued','claimed') AND (expires_at<=clock_timestamp() OR claim_until<=clock_timestamp())`)
	if e != nil {
		return ErrExecution
	}
	return nil
}
func (db *DB) PublicationBlocked(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return false, ErrExecution
	}
	var blocked bool
	e := db.Pool.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM publication_effects e JOIN publication_requests r ON r.id=e.request_id WHERE r.state='failed' AND e.completed_at IS NULL AND e.not_sent_at IS NULL)`).Scan(&blocked)
	if e != nil {
		return false, ErrExecution
	}
	return blocked, nil
}

// PublicationEffect acknowledges checked transport metadata, never API response
// bodies or generated source. Its request hash is fixed before the single POST.
type PublicationEffect struct {
	Claim                      PublicationClaim
	Kind, Token, RequestDigest string
}
type PublicationReceipt struct {
	Version     string `json:"version"`
	Kind        string `json:"kind"`
	SHA         string `json:"sha"`
	Branch      string `json:"branch,omitempty"`
	PullRequest int    `json:"pullRequest,omitempty"`
	// Observed marks a receipt recorded by reconciliation from a read-only
	// forge observation, not from the write's own response. It closes an
	// uncertain effect of a failed request and never enters a published record.
	Observed bool `json:"observed,omitempty"`
}

func validPublicationReceipt(r PublicationReceipt) bool {
	if r.Version != "ai-sdlc.publication-receipt/v1" || !regexp.MustCompile(`^[a-f0-9]{40}$`).MatchString(r.SHA) {
		return false
	}
	switch r.Kind {
	case "tree", "commit":
		return r.Branch == "" && r.PullRequest == 0
	case "branch":
		return regexp.MustCompile(`^ai-sdlc/issue-[1-9][0-9]{0,9}-[a-f0-9]{32}$`).MatchString(r.Branch) && r.PullRequest == 0
	case "pull-request", "republish":
		return regexp.MustCompile(`^ai-sdlc/issue-[1-9][0-9]{0,9}-[a-f0-9]{32}$`).MatchString(r.Branch) && r.PullRequest > 0 && r.PullRequest <= 2147483647
	}
	return false
}
func (db *DB) BeginPublicationEffect(ctx context.Context, c PublicationClaim, kind, digest string) (PublicationEffect, error) {
	order := map[string]int{"tree": 0, "commit": 1, "branch": 2, "pull-request": 3, "republish": 2}
	previous, ok := order[kind]
	if !ok || !modelDigest.MatchString(digest) {
		return PublicationEffect{}, ErrExecution
	}
	effect := PublicationEffect{c, kind, NewID(), digest}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	e := db.WithTx(ctx, func(tx *sql.Tx) error {
		if lockPublication(ctx, tx, c) != nil {
			return ErrExecution
		}
		// An external review repair republishes (tree, commit, republish);
		// every other publication creates a branch and a pull request.
		var payload []byte
		if tx.QueryRowContext(ctx, `SELECT payload FROM publication_requests WHERE id=$1`, c.ID).Scan(&payload) != nil {
			return ErrExecution
		}
		if _, _, _, external := republishBinding(payload); external != (kind == "republish") && (kind == "republish" || kind == "branch" || kind == "pull-request") {
			return ErrExecution
		}
		// Every live predecessor is acknowledged. A known-unsent row is only
		// admitted for a tree or commit (migration 0061): the first attempt of
		// a retried kind. This kind has no row yet (its first attempt), or
		// exactly one row that a lookup proved absent for this very request
		// (its single retry; publicationRetryUnlocked).
		var total, done, unsent int
		if tx.QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE not_sent_at IS NULL),count(*) FILTER(WHERE completed_at IS NOT NULL AND not_sent_at IS NULL),
 count(*) FILTER(WHERE not_sent_at IS NOT NULL AND kind NOT IN ('tree','commit'))
 FROM publication_effects WHERE request_id=$1`, c.ID).Scan(&total, &done, &unsent) != nil || total != previous || done != previous || unsent != 0 {
			return ErrExecution
		}
		if !publicationRetryUnlocked(ctx, tx, c.ID, kind, digest) {
			return ErrExecution
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO publication_effects(request_id,kind,token,request_digest) VALUES($1,$2,$3,$4)`, c.ID, kind, effect.Token, digest); e != nil {
			return ErrExecution
		}
		return checkPublicationTime(ctx, tx, c)
	})
	if e != nil {
		cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		_ = db.StopPublication(cleanup, c, "uncertain")
		return PublicationEffect{}, ErrExecution
	}
	return effect, nil
}
func (db *DB) AcknowledgePublicationEffect(ctx context.Context, effect PublicationEffect, receipt PublicationReceipt) error {
	if receipt.Kind != effect.Kind || receipt.Observed || !validPublicationReceipt(receipt) {
		return ErrExecution
	}
	raw, _ := json.Marshal(receipt)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		if lockPublication(ctx, tx, effect.Claim) != nil {
			return ErrExecution
		}
		result, e := tx.ExecContext(ctx, `UPDATE publication_effects SET receipt=$5,receipt_digest=$6,completed_at=clock_timestamp() WHERE request_id=$1 AND kind=$2 AND token=$3 AND request_digest=$4 AND completed_at IS NULL AND not_sent_at IS NULL`, effect.Claim.ID, effect.Kind, effect.Token, effect.RequestDigest, raw, authority.Digest(raw))
		if e != nil {
			return ErrExecution
		}
		n, e := result.RowsAffected()
		if e != nil || n != 1 {
			return ErrExecution
		}
		return checkPublicationTime(ctx, tx, effect.Claim)
	})
}

// SealPublicationNotSent applies only when the trusted caller knows it did not
// enter the transport at all. It never converts an observed HTTP failure into a
// known no-send outcome, nor can it change an acknowledged effect.
func (db *DB) SealPublicationNotSent(ctx context.Context, effect PublicationEffect) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if AssertComponent(ctx, db.Pool, "release-manager") != nil {
		return ErrExecution
	}
	result, e := db.Pool.ExecContext(ctx, `UPDATE publication_effects e SET not_sent_at=clock_timestamp() FROM publication_requests r WHERE e.request_id=$1 AND e.kind=$2 AND e.token=$3 AND e.request_digest=$4 AND e.completed_at IS NULL AND e.not_sent_at IS NULL AND r.id=e.request_id AND r.claim_token=$5`, effect.Claim.ID, effect.Kind, effect.Token, effect.RequestDigest, effect.Claim.Token)
	if e != nil {
		return ErrExecution
	}
	n, e := result.RowsAffected()
	if e != nil || n != 1 {
		return ErrExecution
	}
	return nil
}

// retriable reports whether an effect kind may be retried once after its
// first attempt is known unsent: only the content-addressed Git objects.
// Writing the identical tree or commit again creates the same object, so a
// late first attempt and the retry can never disagree.
func retriable(kind string) bool { return kind == "tree" || kind == "commit" }

// PublicationAbsence is the record of a lookup that proved the expected
// object of a tree or commit attempt absent (RecordPublicationEffectAbsent).
// It is stored in the not-sent row's receipt column (migration 0061 admits a
// receipt on a known-unsent row), never in a live receipt or the evidence: it
// only distinguishes a lookup-proven absence, which unlocks the single retry,
// from a pre-send seal (SealPublicationNotSent), which never does.
type PublicationAbsence struct {
	Version string `json:"version"`
	Kind    string `json:"kind"`
	SHA     string `json:"sha"`
}

const publicationAbsenceVersion = "ai-sdlc.publication-absence/v1"

var gitObjectSHA = regexp.MustCompile(`^[a-f0-9]{40}$`)

// publicationRetryUnlocked reports whether kind may be begun now with digest:
// either it has no row yet (a first attempt), or it is a tree or commit with
// exactly one row, known unsent, carrying a valid absence record for this
// kind, and journaled with the identical request digest.
func publicationRetryUnlocked(ctx context.Context, tx *sql.Tx, id, kind, digest string) bool {
	rows, e := tx.QueryContext(ctx, `SELECT not_sent_at IS NOT NULL,request_digest,receipt_digest,receipt FROM publication_effects WHERE request_id=$1 AND kind=$2`, id, kind)
	if e != nil {
		return false
	}
	defer rows.Close()
	n, ok := 0, false
	for rows.Next() {
		n++
		var notSent bool
		var requestDigest string
		var receiptDigest sql.NullString
		var raw []byte
		if rows.Scan(&notSent, &requestDigest, &receiptDigest, &raw) != nil {
			return false
		}
		var absence PublicationAbsence
		ok = notSent && retriable(kind) && requestDigest == digest && raw != nil && receiptDigest.Valid && authority.Digest(raw) == receiptDigest.String &&
			authority.DecodeStrict(raw, &absence) == nil && absence.Version == publicationAbsenceVersion && absence.Kind == kind && gitObjectSHA.MatchString(absence.SHA)
	}
	if rows.Err() != nil {
		return false
	}
	return n == 0 || (n == 1 && ok)
}

// RecordPublicationEffectAbsent records that the first attempt of an
// ambiguous tree or commit write is not sent, from a read made under the
// same live claim: the forge answered 404 for the expected object sha while
// the publication's parent commit stayed readable (publication.Reader). It
// stores a PublicationAbsence naming sha with the not-sent mark, which
// authorizes exactly one retry of the identical request, admitted as a fresh
// effect (BeginPublicationEffect). It never applies to a branch, pull
// request or republish, to an acknowledged or already resolved effect, to a
// retry (a kind with more than one row), or after the claim ended. A late
// first attempt can only create the same content-addressed object the retry
// writes, so the record cannot hide a different effect.
func (db *DB) RecordPublicationEffectAbsent(ctx context.Context, effect PublicationEffect, sha string) error {
	if !retriable(effect.Kind) || !lifecycleUUID.MatchString(effect.Token) || !modelDigest.MatchString(effect.RequestDigest) || !gitObjectSHA.MatchString(sha) {
		return ErrExecution
	}
	raw, _ := json.Marshal(PublicationAbsence{publicationAbsenceVersion, effect.Kind, sha})
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		if lockPublication(ctx, tx, effect.Claim) != nil {
			return ErrExecution
		}
		result, e := tx.ExecContext(ctx, `UPDATE publication_effects SET not_sent_at=clock_timestamp(),receipt=$5,receipt_digest=$6 WHERE request_id=$1 AND kind=$2 AND token=$3 AND request_digest=$4 AND completed_at IS NULL AND not_sent_at IS NULL AND receipt IS NULL
 AND (SELECT count(*) FROM publication_effects o WHERE o.request_id=$1 AND o.kind=$2)=1`, effect.Claim.ID, effect.Kind, effect.Token, effect.RequestDigest, raw, authority.Digest(raw))
		if e != nil {
			return ErrExecution
		}
		if n, e := result.RowsAffected(); e != nil || n != 1 {
			return ErrExecution
		}
		return checkPublicationTime(ctx, tx, effect.Claim)
	})
}

type PublicationEvidence struct {
	Kind, RequestDigest, ReceiptDigest string
	Receipt                            PublicationReceipt
}

func readPublicationEffects(ctx context.Context, tx *sql.Tx, id string) ([]PublicationEvidence, error) {
	rows, e := tx.QueryContext(ctx, `SELECT kind,request_digest,receipt_digest,receipt FROM publication_effects WHERE request_id=$1 AND completed_at IS NOT NULL AND not_sent_at IS NULL ORDER BY CASE kind WHEN 'tree' THEN 1 WHEN 'commit' THEN 2 WHEN 'branch' THEN 3 WHEN 'republish' THEN 3 ELSE 4 END`, id)
	if e != nil {
		return nil, ErrExecution
	}
	defer rows.Close()
	result := []PublicationEvidence{}
	for rows.Next() {
		var v PublicationEvidence
		var raw []byte
		if rows.Scan(&v.Kind, &v.RequestDigest, &v.ReceiptDigest, &raw) != nil || authority.Digest(raw) != v.ReceiptDigest || authority.DecodeStrict(raw, &v.Receipt) != nil || !validPublicationReceipt(v.Receipt) || v.Kind != v.Receipt.Kind {
			return nil, ErrExecution
		}
		result = append(result, v)
	}
	if rows.Err() != nil {
		return nil, ErrExecution
	}
	return result, nil
}
func (db *DB) ReadPublicationEffects(ctx context.Context, c PublicationClaim) ([]PublicationEvidence, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var result []PublicationEvidence
	e := db.WithTx(ctx, func(tx *sql.Tx) error {
		if lockPublication(ctx, tx, c) != nil {
			return ErrExecution
		}
		var e error
		result, e = readPublicationEffects(ctx, tx, c.ID)
		return e
	})
	if e != nil {
		return nil, ErrExecution
	}
	return result, nil
}
func (db *DB) FinishPublication(ctx context.Context, c PublicationClaim, proof []byte) error {
	var p PublicationProof
	if len(proof) > 32768 || authority.DecodeStrict(proof, &p) != nil || p.Version != "ai-sdlc.publication-proof/v1" || p.PublicationID != c.ID || p.PlanSHA256 != c.PlanDigest || !modelDigest.MatchString(p.EffectsSHA256) || p.MergeAuthorized || p.DeploymentAuthorized {
		return ErrExecution
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		if lockPublication(ctx, tx, c) != nil {
			return ErrExecution
		}
		effects, e := readPublicationEffects(ctx, tx, c.ID)
		if e != nil || len(effects) != 4 {
			return ErrExecution
		}
		raw, _ := json.Marshal(effects)
		if authority.Digest(raw) != p.EffectsSHA256 {
			return ErrExecution
		}
		for i, kind := range []string{"tree", "commit", "branch", "pull-request"} {
			if effects[i].Kind != kind || effects[i].Receipt.Observed {
				return ErrExecution
			}
		}
		commit, branch, pr := effects[1].Receipt, effects[2].Receipt, effects[3].Receipt
		if commit.SHA != branch.SHA || commit.SHA != pr.SHA || commit.SHA != p.CommitSHA || branch.Branch != pr.Branch || branch.Branch != p.Branch || pr.PullRequest != p.PullRequest {
			return ErrExecution
		}
		// Snapshot evidence in the same transaction as the terminal transition.
		// Database time cannot be supplied/backdated by the operational identity.
		result, e := tx.ExecContext(ctx, `INSERT INTO published_records(publication_id,payload_digest,payload,receipt,proof_digest,proof,effects_digest,effects,authority_expires_at) SELECT id,payload_digest,payload,receipt,$2,$3,$4,$5,expires_at FROM publication_requests WHERE id=$1 AND state='claimed' AND claim_token=$6 AND expires_at>clock_timestamp() AND claim_until>clock_timestamp()`, c.ID, authority.Digest(proof), proof, authority.Digest(raw), raw, c.Token)
		if e != nil {
			return ErrExecution
		}
		if count, e := result.RowsAffected(); e != nil || count != 1 {
			return ErrExecution
		}
		if _, e = tx.ExecContext(ctx, `UPDATE publication_requests SET state='published',proof=$2 WHERE id=$1`, c.ID, proof); e != nil {
			return ErrExecution
		}
		return checkPublicationTime(ctx, tx, c)
	})
}
