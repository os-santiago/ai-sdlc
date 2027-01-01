package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"time"
)

// Dependency dispositions (migration 0102, issue #1732 stage 3,
// docs/architecture/vulnerability-intake.md#factory-routing): one row per
// repository, issue and content revision. The intake requests a row for an
// authorized dependency advisory issue once admission accepted its held
// revision and holds the issue (LaneHoldDispositionPending); the worker
// claims the row, runs the catalog's maven-dependency-disposition once and
// records the verdict; the intake then makes a not_affected verdict a
// terminal hold (LaneHoldNotAffected) with its comment intent, and releases
// anything else to generation with a named reason, in its recording
// transaction. Lock order in the intake: the issue's hold, then its rows.
const (
	DispositionPending      = "pending"
	DispositionRunning      = "running"
	DispositionDecided      = "decided"
	DispositionNotAffected  = "not-affected"
	DispositionToGeneration = "to-generation"
	DispositionSuperseded   = "superseded"
)

// Verdicts the worker records (tools/vuln_disposition.py outcomes).
const (
	VerdictNotAffected  = "not_affected"
	VerdictAffected     = "affected"
	VerdictUndetermined = "undetermined"
)

// Release reasons. A to-generation row names the verdict (affected,
// undetermined) or why no verdict applies: the row expired unclaimed or its
// lease lapsed (disposition-expired), the installation turned dispositions
// off or the issue's body no longer has a reported finding (disabled), the
// issue's authorization was definitely refused (unauthorized, migration
// 0104), or the signed policy changed since the request (policy-changed). A superseded row names a newer revision of the issue
// (revision-changed), admission's refusal of the revision
// (admission-refused), or a complete scan that no longer saw the issue
// eligible (not-renewed).
const (
	ReleaseDispositionExpired = "disposition-expired"
	ReleaseDisabled           = "disabled"
	ReleasePolicyChanged      = "policy-changed"
	ReleaseUnauthorized       = "unauthorized"
	SupersededRevision        = "revision-changed"
	SupersededAdmission       = "admission-refused"
	SupersededNotRenewed      = "not-renewed"
)

// Disposition hold reasons (migration 0102). Neither is a lane blocker: a
// held issue has no work item, which is all RepositoryLaneBlocker reads.
const (
	LaneHoldDispositionPending = "dependency-pending"
	LaneHoldNotAffected        = "dependency-not-affected"
)

// DispositionFeedbackTemplate is the only comment template of a
// not-affected issue (internal/stopfeedback renders it in stage 2c).
const DispositionFeedbackTemplate = "not-affected-v1"

// DispositionBound bounds a row from its request to its verdict: the
// pipeline's two Maven runs (900 s and 1800 s), the checkout and the queue
// behind the repository's running disposition. A row still open after it
// is released as disposition-expired. A lease never outlives it.
const DispositionBound = 60 * time.Minute

// MaxDispositionSummaryBytes bounds the stored summary (the schema's bound).
const MaxDispositionSummaryBytes = 4096

// ErrDisposition is the single error of the disposition journal: driver
// errors, SQL and row contents are never returned.
var ErrDisposition = errors.New("dependency disposition journal denied")

var (
	dispositionDigest  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	dispositionReason  = regexp.MustCompile(`^[a-z-]{0,48}$`)
	dispositionRunName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,62}$`)
)

// DispositionKey names one row: the issue's content revision and the
// request of it (1, or the next one after a superseded row of the same
// revision).
type DispositionKey struct {
	Repository      string
	Issue           int
	ContentRevision string
	Request         int
}

func (k DispositionKey) valid() bool {
	return laneRepository.MatchString(k.Repository) && k.Issue > 0 && dispositionDigest.MatchString(k.ContentRevision) && k.Request >= 1 && k.Request <= 1000
}

// Disposition is one row as the intake and the console read it.
type Disposition struct {
	DispositionKey
	BodySHA256        string
	BaseRevision      string
	AuthorityRevision string
	State             string
	Verdict           string
	Reason            string
	ReleaseReason     string
	LeaseUntil        *time.Time
	RequestedAt       time.Time
	ExpiresAt         time.Time
}

// Open reports whether the row still waits for a verdict or for the intake
// to apply one.
func (d Disposition) Open() bool {
	return d.State == DispositionPending || d.State == DispositionRunning || d.State == DispositionDecided
}

const dispositionColumns = `repository,issue_number,content_revision,request,body_sha256,base_revision,authority_revision,state,verdict,reason,release_reason,lease_until,requested_at,expires_at`

func scanDisposition(row interface{ Scan(...any) error }) (Disposition, error) {
	var d Disposition
	var lease sql.NullTime
	if err := row.Scan(&d.Repository, &d.Issue, &d.ContentRevision, &d.Request, &d.BodySHA256, &d.BaseRevision, &d.AuthorityRevision, &d.State, &d.Verdict, &d.Reason, &d.ReleaseReason, &lease, &d.RequestedAt, &d.ExpiresAt); err != nil {
		return Disposition{}, err
	}
	if lease.Valid {
		d.LeaseUntil = &lease.Time
	}
	return d, nil
}

// DispositionRequest is what the intake records for a new row.
type DispositionRequest struct {
	Repository        string
	Issue             int
	ContentRevision   string
	BodySHA256        string
	BaseRevision      string
	AuthorityRevision string
}

func (r DispositionRequest) valid() bool {
	return laneRepository.MatchString(r.Repository) && r.Issue > 0 && dispositionDigest.MatchString(r.ContentRevision) && dispositionDigest.MatchString(r.BodySHA256) && readinessRevision.MatchString(r.BaseRevision) && dispositionDigest.MatchString(r.AuthorityRevision)
}

// LockDispositionHold locks the issue's hold record, when it has one, for
// the rest of the intake's transaction: the first lock of the disposition
// gate, before any row of the issue.
func LockDispositionHold(ctx context.Context, tx *sql.Tx, repository string, issue int) error {
	if tx == nil || !laneRepository.MatchString(repository) || issue < 1 {
		return ErrDisposition
	}
	if AssertComponent(ctx, tx, "intake") != nil {
		return ErrDisposition
	}
	var held bool
	err := tx.QueryRowContext(ctx, `SELECT released_at IS NULL FROM intake_lane_holds WHERE repository=$1 AND issue_number=$2 FOR UPDATE`, repository, issue).Scan(&held)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ErrDisposition
	}
	return nil
}

// SupersedeDispositions supersedes, with reason, every open row of the
// issue except the one of keep ("" supersedes them all). It returns how
// many it superseded. The intake calls it after LockDispositionHold.
func SupersedeDispositions(ctx context.Context, tx *sql.Tx, repository string, issue int, keep, reason string) (int, error) {
	if tx == nil || !laneRepository.MatchString(repository) || issue < 1 || (keep != "" && !dispositionDigest.MatchString(keep)) ||
		(reason != SupersededRevision && reason != SupersededAdmission) {
		return 0, ErrDisposition
	}
	result, err := tx.ExecContext(ctx, `UPDATE dependency_dispositions SET state='superseded',release_reason=$4,lease_token=NULL,lease_until=NULL,finished_at=clock_timestamp()
 WHERE repository=$1 AND issue_number=$2 AND content_revision<>$3 AND state IN ('pending','running','decided')`, repository, issue, keep, reason)
	if err != nil {
		return 0, ErrDisposition
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, ErrDisposition
	}
	return int(n), nil
}

// LockDisposition locks the live (not superseded) row of the issue's
// content revision for the rest of the intake's transaction and returns it
// (false when there is none) with the database clock the gate decides on.
func LockDisposition(ctx context.Context, tx *sql.Tx, repository string, issue int, revision string) (Disposition, bool, time.Time, error) {
	if tx == nil || !laneRepository.MatchString(repository) || issue < 1 || !dispositionDigest.MatchString(revision) {
		return Disposition{}, false, time.Time{}, ErrDisposition
	}
	var now time.Time
	if err := tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return Disposition{}, false, time.Time{}, ErrDisposition
	}
	d, err := scanDisposition(tx.QueryRowContext(ctx, `SELECT `+dispositionColumns+` FROM dependency_dispositions WHERE repository=$1 AND issue_number=$2 AND content_revision=$3 AND state<>'superseded' FOR UPDATE`,
		repository, issue, revision))
	if errors.Is(err, sql.ErrNoRows) {
		return Disposition{}, false, now, nil
	}
	if err != nil {
		return Disposition{}, false, time.Time{}, ErrDisposition
	}
	return d, true, now, nil
}

// RequestDisposition records the pending row of r, due within
// DispositionBound, as the revision's next request: 1, or one more than its
// latest superseded request (the issue came back to this content). It is
// refused while the revision has a live row: the gate requests only when
// LockDisposition found none, and the intake's lock on the issue's head
// serializes requests of one issue.
func RequestDisposition(ctx context.Context, tx *sql.Tx, r DispositionRequest) (Disposition, error) {
	if tx == nil || !r.valid() {
		return Disposition{}, ErrDisposition
	}
	d, err := scanDisposition(tx.QueryRowContext(ctx, `INSERT INTO dependency_dispositions(repository,issue_number,content_revision,request,body_sha256,base_revision,authority_revision,expires_at)
 SELECT $1,$2,$3,COALESCE(MAX(request),0)+1,$4,$5,$6,clock_timestamp()+$7::bigint*interval '1 second' FROM dependency_dispositions WHERE repository=$1 AND issue_number=$2 AND content_revision=$3
 RETURNING `+dispositionColumns, r.Repository, r.Issue, r.ContentRevision, r.BodySHA256, r.BaseRevision, r.AuthorityRevision, int64(DispositionBound/time.Second)))
	if err != nil {
		return Disposition{}, ErrDisposition
	}
	return d, nil
}

// ObserveDisposition renews an open row for a complete scan
// (SupersedeUnobservedDispositions) and moves a pending row to the current
// base revision, which is the revision the worker checks out. A row that is
// no longer in state from is refused.
func ObserveDisposition(ctx context.Context, tx *sql.Tx, key DispositionKey, from, base string) error {
	if tx == nil || !key.valid() || !readinessRevision.MatchString(base) || (from != DispositionPending && from != DispositionRunning) {
		return ErrDisposition
	}
	result, err := tx.ExecContext(ctx, `UPDATE dependency_dispositions SET observed_at=clock_timestamp(),base_revision=CASE WHEN state='pending' THEN $5 ELSE base_revision END
 WHERE repository=$1 AND issue_number=$2 AND content_revision=$3 AND request=$6 AND state=$4`, key.Repository, key.Issue, key.ContentRevision, from, base, key.Request)
	return oneRow(result, err)
}

// ReleaseDisposition ends an open row, still in state from, as
// to-generation with reason: the verdict of a decided row other than
// not_affected, or ReleaseDispositionExpired, ReleaseDisabled,
// ReleaseUnauthorized or ReleasePolicyChanged for any open row. The caller records the issue's
// eligible revision in the same transaction.
func ReleaseDisposition(ctx context.Context, tx *sql.Tx, key DispositionKey, from, reason string) error {
	if tx == nil || !key.valid() {
		return ErrDisposition
	}
	switch {
	case reason == VerdictAffected || reason == VerdictUndetermined:
		if from != DispositionDecided {
			return ErrDisposition
		}
	case reason == ReleaseDispositionExpired || reason == ReleaseDisabled || reason == ReleasePolicyChanged || reason == ReleaseUnauthorized:
		if from != DispositionPending && from != DispositionRunning && from != DispositionDecided {
			return ErrDisposition
		}
	default:
		return ErrDisposition
	}
	// A verdict release keeps the verdict; any other release of a decided
	// row keeps it too (the console shows what was found), and the
	// schema's release-reason check admits it.
	result, err := tx.ExecContext(ctx, `UPDATE dependency_dispositions SET state='to-generation',release_reason=$5,lease_token=NULL,lease_until=NULL,finished_at=clock_timestamp(),observed_at=clock_timestamp()
 WHERE repository=$1 AND issue_number=$2 AND content_revision=$3 AND request=$6 AND state=$4 AND ($5 NOT IN ('affected','undetermined') OR verdict=$5)`,
		key.Repository, key.Issue, key.ContentRevision, from, reason, key.Request)
	return oneRow(result, err)
}

// SettleNotAffected makes a decided not_affected row terminal and records
// its comment intent (pending, keyed by the issue, its body digest, the
// base revision and the template), in the intake's transaction that also
// makes the issue's hold terminal (HoldIssueDisposition with
// LaneHoldNotAffected). It reports whether the intent is new: an intent
// that already exists for the same key (the same body re-labelled on the
// same base) is not recorded twice, so the author gets one comment.
func SettleNotAffected(ctx context.Context, tx *sql.Tx, key DispositionKey) (bool, error) {
	if tx == nil || !key.valid() {
		return false, ErrDisposition
	}
	var body, base string
	err := tx.QueryRowContext(ctx, `UPDATE dependency_dispositions SET state='not-affected',finished_at=clock_timestamp(),observed_at=clock_timestamp()
 WHERE repository=$1 AND issue_number=$2 AND content_revision=$3 AND request=$4 AND state='decided' AND verdict='not_affected' RETURNING body_sha256,base_revision`,
		key.Repository, key.Issue, key.ContentRevision, key.Request).Scan(&body, &base)
	if err != nil {
		return false, ErrDisposition
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO disposition_feedback(repository,issue_number,body_sha256,base_revision,template,content_revision,request) VALUES($1,$2,$3,$4,$5,$6,$7)
 ON CONFLICT DO NOTHING`, key.Repository, key.Issue, body, base, DispositionFeedbackTemplate, key.ContentRevision, key.Request)
	if err != nil {
		return false, ErrDisposition
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, ErrDisposition
	}
	return n == 1, nil
}

// HoldIssueDisposition records the issue's disposition hold with reason
// (LaneHoldDispositionPending or LaneHoldNotAffected) on base. It reports
// whether the hold is new, as HoldIssue does.
func HoldIssueDisposition(ctx context.Context, tx *sql.Tx, repository string, issue int, reason, base string) (bool, error) {
	if tx == nil || !laneRepository.MatchString(repository) || issue < 1 || !readinessRevision.MatchString(base) ||
		(reason != LaneHoldDispositionPending && reason != LaneHoldNotAffected) {
		return false, ErrLaneCheck
	}
	var active sql.NullBool
	err := tx.QueryRowContext(ctx, `SELECT released_at IS NULL FROM intake_lane_holds WHERE repository=$1 AND issue_number=$2 FOR UPDATE`, repository, issue).Scan(&active)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, ErrLaneCheck
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO intake_lane_holds AS h(repository,issue_number,blocking_issue,reason,cause,base_revision,checking_since,cause_since)
 VALUES($1,$2,NULL,$3,'',$4,NULL,NULL)
 ON CONFLICT(repository,issue_number) DO UPDATE SET blocking_issue=NULL,reason=EXCLUDED.reason,cause='',base_revision=EXCLUDED.base_revision,checking_since=NULL,cause_since=NULL,
  held_since=CASE WHEN h.released_at IS NULL THEN h.held_since ELSE now() END,
  observed_at=GREATEST(now(),h.held_since), released_at=NULL`, repository, issue, reason, base); err != nil {
		return false, ErrLaneCheck
	}
	return !(active.Valid && active.Bool), nil
}

// ReleaseDispositionHold ends the issue's active hold when its reason is a
// disposition reason (any other hold is left to its own gate).
func ReleaseDispositionHold(ctx context.Context, tx *sql.Tx, repository string, issue int) error {
	if tx == nil || !laneRepository.MatchString(repository) || issue < 1 {
		return ErrLaneCheck
	}
	if _, err := tx.ExecContext(ctx, `UPDATE intake_lane_holds SET released_at=GREATEST(clock_timestamp(),held_since)
 WHERE repository=$1 AND issue_number=$2 AND released_at IS NULL AND reason IN ($3,$4)`, repository, issue, LaneHoldDispositionPending, LaneHoldNotAffected); err != nil {
		return ErrLaneCheck
	}
	return nil
}

// AdmissionAccepted reports whether admission accepted issue's
// admission-only revision (revision and generation, as AdmissionRefused
// matches them). The disposition runs only for an accepted revision.
func AdmissionAccepted(ctx context.Context, tx *sql.Tx, repository string, issue int, revision string, generation int64) (bool, error) {
	if tx == nil || !laneRepository.MatchString(repository) || issue < 1 || !modelDigest.MatchString(revision) || generation < 1 {
		return false, ErrDisposition
	}
	var accepted bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM admissions WHERE repository=$1 AND issue_number=$2 AND issue_revision=$3 AND decision='accepted')`,
		repository, issue, revision+":"+strconv.FormatInt(generation, 10)).Scan(&accepted); err != nil {
		return false, ErrDisposition
	}
	return accepted, nil
}

// SupersedeUnobservedDispositions supersedes (not-renewed) the open rows
// of the repository that a complete scan started at since did not observe:
// the issue was closed or lost its label or authorization while its row was
// open. Together with the gate, which releases expired rows of the issues it
// sees, no open row outlives its bound. The rows of the issues in except
// (the scan skipped them: their authorization was unavailable) are left as
// they are. It returns how many it superseded.
func SupersedeUnobservedDispositions(ctx context.Context, db *DB, repository string, since time.Time, except []int) (int, error) {
	if db == nil || !laneRepository.MatchString(repository) || since.IsZero() || !validIssues(except) {
		return 0, ErrDisposition
	}
	var n int64
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := AssertComponent(ctx, tx, "intake"); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE dependency_dispositions SET state='superseded',release_reason='not-renewed',lease_token=NULL,lease_until=NULL,finished_at=clock_timestamp()
 WHERE repository=$1 AND state IN ('pending','running','decided') AND observed_at<$2 AND issue_number <> ALL($3::integer[])`, repository, since, issueArray(except))
		if err != nil {
			return err
		}
		n, err = result.RowsAffected()
		return err
	})
	if err != nil {
		return 0, ErrDisposition
	}
	return int(n), nil
}

// DispositionClaim is a claimed row: its key, the request it runs, the
// lease and the nonce that names its PipelineRun.
type DispositionClaim struct {
	DispositionKey
	BaseRevision string
	Token        string
	Nonce        string
	Until        time.Time
	ExpiresAt    time.Time
}

// MinDispositionRun is the least time left before a row's bound for the
// worker to claim it: a row closer to its bound is left to expire.
const MinDispositionRun = 5 * time.Minute

// ClaimDisposition claims the oldest pending row of the repository that was
// requested under authority (the policy the worker runs under) and has at
// least MinDispositionRun left, for one run under a lease capped at the row's
// bound and a fresh nonce. Runs of one repository go one at a time: nothing
// is claimed while another row of the repository runs under a live lease. A
// row is claimed once: a lapsed lease is never claimed again (the intake
// releases it as disposition-expired). It returns false when nothing is due.
func (db *DB) ClaimDisposition(ctx context.Context, repository, authority string, lease time.Duration) (DispositionClaim, bool, error) {
	if !laneRepository.MatchString(repository) || !dispositionDigest.MatchString(authority) || lease < time.Minute || lease > DispositionBound {
		return DispositionClaim{}, false, ErrDisposition
	}
	var claim DispositionClaim
	found := false
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := AssertComponent(ctx, tx, "worker"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('ai-sdlc.dependency-disposition:'||$1, 0))`, repository); err != nil {
			return err
		}
		token := NewID()
		nonce, err := dispositionNonce()
		if err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, `UPDATE dependency_dispositions d SET state='running',lease_token=$2,nonce=$3,lease_until=LEAST(clock_timestamp()+$4::bigint*interval '1 second',d.expires_at),
  started_at=clock_timestamp()
 WHERE (d.repository,d.issue_number,d.content_revision,d.request)=(SELECT repository,issue_number,content_revision,request FROM dependency_dispositions
  WHERE repository=$1 AND state='pending' AND authority_revision=$5 AND expires_at>clock_timestamp()+$6::bigint*interval '1 second'
  AND NOT EXISTS (SELECT 1 FROM dependency_dispositions o WHERE o.repository=$1 AND o.state='running' AND o.lease_until>clock_timestamp())
  ORDER BY requested_at LIMIT 1 FOR UPDATE SKIP LOCKED)
 RETURNING d.repository,d.issue_number,d.content_revision,d.request,d.base_revision,d.lease_until,d.expires_at`,
			repository, token, nonce, int64(lease/time.Second), authority, int64(MinDispositionRun/time.Second)).Scan(&claim.Repository, &claim.Issue, &claim.ContentRevision, &claim.Request, &claim.BaseRevision, &claim.Until, &claim.ExpiresAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		claim.Token, claim.Nonce, found = token, nonce, true
		return nil
	})
	if err != nil {
		return DispositionClaim{}, false, ErrDisposition
	}
	return claim, found, nil
}

func dispositionNonce() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (c DispositionClaim) valid() bool {
	return c.DispositionKey.valid() && c.Token != "" && len(c.Nonce) == 16
}

// RenewDisposition extends a held lease, never past the row's bound; it
// fails once the lease was lost or lapsed.
func (db *DB) RenewDisposition(ctx context.Context, claim DispositionClaim, lease time.Duration) (DispositionClaim, error) {
	if !claim.valid() || lease < time.Minute || lease > DispositionBound {
		return claim, ErrDisposition
	}
	if AssertComponent(ctx, db.Pool, "worker") != nil {
		return claim, ErrDisposition
	}
	var until time.Time
	if err := db.Pool.QueryRowContext(ctx, `UPDATE dependency_dispositions SET lease_until=LEAST(clock_timestamp()+$6::bigint*interval '1 second',expires_at)
 WHERE repository=$1 AND issue_number=$2 AND content_revision=$3 AND request=$7 AND lease_token=$4 AND nonce=$5 AND state='running' AND lease_until>clock_timestamp() RETURNING lease_until`,
		claim.Repository, claim.Issue, claim.ContentRevision, claim.Token, claim.Nonce, int64(lease/time.Second), claim.Request).Scan(&until); err != nil {
		return claim, ErrDisposition
	}
	claim.Until = until
	return claim, nil
}

// DispositionOutcome is what one run found: a verdict, the check's reason
// code of an undetermined one, the validated summary and the PipelineRun.
type DispositionOutcome struct {
	Verdict     string
	Reason      string
	Summary     json.RawMessage
	PipelineRun string
}

func (o DispositionOutcome) valid() bool {
	switch o.Verdict {
	case VerdictNotAffected, VerdictAffected:
		if o.Reason != "" {
			return false
		}
	case VerdictUndetermined:
		if o.Reason == "" || !dispositionReason.MatchString(o.Reason) {
			return false
		}
	default:
		return false
	}
	if len(o.Summary) == 0 || len(o.Summary) > MaxDispositionSummaryBytes || !json.Valid(o.Summary) || o.Summary[0] != '{' {
		return false
	}
	return dispositionRunName.MatchString(o.PipelineRun)
}

// DecideDisposition records the run's verdict on a row claimed under a live
// lease; a lost or lapsed lease records nothing (the intake releases the
// row as disposition-expired).
func (db *DB) DecideDisposition(ctx context.Context, claim DispositionClaim, o DispositionOutcome) error {
	if !claim.valid() || !o.valid() {
		return ErrDisposition
	}
	if AssertComponent(ctx, db.Pool, "worker") != nil {
		return ErrDisposition
	}
	result, err := db.Pool.ExecContext(ctx, `UPDATE dependency_dispositions SET state='decided',verdict=$6,reason=$7,summary=$8::jsonb,pipeline_run=$9,lease_token=NULL,lease_until=NULL,decided_at=clock_timestamp()
 WHERE repository=$1 AND issue_number=$2 AND content_revision=$3 AND request=$10 AND lease_token=$4 AND nonce=$5 AND state='running' AND lease_until>clock_timestamp()`,
		claim.Repository, claim.Issue, claim.ContentRevision, claim.Token, claim.Nonce, o.Verdict, o.Reason, string(o.Summary), o.PipelineRun, claim.Request)
	return oneRow(result, err)
}

func oneRow(result sql.Result, err error) error {
	if err != nil {
		return ErrDisposition
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return ErrDisposition
	}
	return nil
}
