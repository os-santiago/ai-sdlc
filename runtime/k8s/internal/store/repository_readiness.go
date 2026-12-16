package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"time"
)

// Repository readiness (migration 0078, docs/operations/repository-readiness.md,
// issues #1339 and #1332): one record per repository and base revision with
// a named result. The intake requests and re-checks records and holds
// eligible issues while the current base revision is not ready; the worker
// claims a pending record, runs the reviewed Tekton catalog on the base
// revision and finishes it (internal/readiness).
const (
	ReadinessPending    = "pending"
	ReadinessRunning    = "running"
	ReadinessReady      = "ready"
	ReadinessNotReady   = "not-ready"
	ReadinessError      = "error"
	ReadinessSuperseded = "superseded"
)

// Readiness causes. A not-ready record names one of the four definitive
// causes; an error record names CauseInfrastructure.
const (
	CauseBaselineRed            = "baseline-red"
	CauseBaselineFlaky          = "baseline-flaky"
	CauseCacheIncomplete        = "cache-incomplete"
	CauseVerificationUnrunnable = "verification-unrunnable"
	CauseInfrastructure         = "infrastructure"
)

// ReadinessCauses are the definitive not-ready causes, in the order a run
// reports them when several apply (internal/readiness.Decide).
var ReadinessCauses = []string{CauseCacheIncomplete, CauseVerificationUnrunnable, CauseBaselineRed, CauseBaselineFlaky}

// LaneHoldNotReady is the reason of a readiness hold; HoldCauseChecking is
// its cause while the record is pending or running.
const (
	LaneHoldNotReady  = "repository-not-ready"
	HoldCauseChecking = "checking"
)

// ReadinessMaxAttempts bounds the claims of one record: an attempt that ends
// in an infrastructure error (or whose lease lapses) is retried after
// ReadinessBackoff, and the last one records ReadinessError.
const ReadinessMaxAttempts = 3

// ReadinessBackoff is the wait before attempt n+1 after n attempts ended in
// an infrastructure error: 2, 4 then 8 minutes.
func ReadinessBackoff(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	return time.Duration(1<<min(attempts, 3)) * time.Minute
}

// MaxReadinessFlakyTests bounds the known-flaky tests a record keeps.
const MaxReadinessFlakyTests = 10

// MaxReadinessRuns bounds the PipelineRuns a record lists.
const MaxReadinessRuns = 32

// ErrReadiness is the single error of the readiness journal: driver errors,
// SQL and row contents are never returned.
var ErrReadiness = errors.New("repository readiness journal denied")

var (
	readinessRevision = regexp.MustCompile(`^[0-9a-f]{40}$`)
	// ReadinessTestName is the charset a known-flaky test name must match
	// to be kept ("class.name"); others are counted, never stored.
	ReadinessTestName = regexp.MustCompile(`^[A-Za-z0-9_.$#-]{1,100}$`)
	readinessActor    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]{0,63}$`)
	readinessRunName  = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,252}$`)
	readinessModule   = regexp.MustCompile(`^[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*$`)
)

// Readiness is one record as the intake and the console read it.
type Readiness struct {
	Repository    string
	BaseRevision  string
	State         string
	Cause         string
	Attempts      int
	FlakyTests    []string
	FailingTests  int
	RequestedAt   time.Time
	StartedAt     *time.Time
	FinishedAt    *time.Time
	NextAttemptAt time.Time
	// RepositoryRunning (RequestReadiness only) is set when an attempt of
	// another base revision of the repository is running: attempts run one
	// at a time, so this record waits for it.
	RepositoryRunning bool
}

// ReadinessRun is one PipelineRun of an attempt.
type ReadinessRun struct {
	Pipeline    string `json:"pipeline"`
	Module      string `json:"module"`
	Run         int    `json:"run"`
	PipelineRun string `json:"pipelineRun,omitempty"`
	State       string `json:"state"` // passed | failed | error | timeout
}

func (r ReadinessRun) valid() bool {
	switch r.State {
	case "passed", "failed", "error", "timeout":
	default:
		return false
	}
	return (r.Pipeline == "maven-build-test") && (r.Module == "." || readinessModule.MatchString(r.Module)) && len(r.Module) <= 200 &&
		(r.Run == 1 || r.Run == 2) && (r.PipelineRun == "" || readinessRunName.MatchString(r.PipelineRun))
}

// ReadinessOutcome is what an attempt found: a named result (ready, or
// not-ready with a cause), or an infrastructure error, which the journal
// retries within ReadinessMaxAttempts.
type ReadinessOutcome struct {
	State        string // ready | not-ready | error
	Cause        string
	FlakyTests   []string
	FailingTests int
	Runs         []ReadinessRun
}

func (o ReadinessOutcome) valid() bool {
	switch o.State {
	case ReadinessReady:
		if o.Cause != "" {
			return false
		}
	case ReadinessNotReady:
		known := false
		for _, c := range ReadinessCauses {
			known = known || c == o.Cause
		}
		if !known {
			return false
		}
	case ReadinessError:
		if o.Cause != CauseInfrastructure {
			return false
		}
	default:
		return false
	}
	if len(o.FlakyTests) > MaxReadinessFlakyTests || len(o.Runs) > MaxReadinessRuns || o.FailingTests < 0 || o.FailingTests > 100000 {
		return false
	}
	for _, name := range o.FlakyTests {
		if !ReadinessTestName.MatchString(name) {
			return false
		}
	}
	for _, r := range o.Runs {
		if !r.valid() {
			return false
		}
	}
	return true
}

// ReadinessClaim is a claimed record: its key, the attempt and the lease.
type ReadinessClaim struct {
	Repository   string
	BaseRevision string
	Attempt      int
	Token        string
	Until        time.Time
}

func validReadinessKey(repository, base string) bool {
	return laneRepository.MatchString(repository) && readinessRevision.MatchString(base)
}

const readinessColumns = `repository,base_revision,state,cause,attempts,flaky_tests,failing_tests,requested_at,started_at,finished_at,next_attempt_at`

func scanReadiness(row interface{ Scan(...any) error }) (Readiness, error) {
	var r Readiness
	var flaky []byte
	var started, finished sql.NullTime
	if err := row.Scan(&r.Repository, &r.BaseRevision, &r.State, &r.Cause, &r.Attempts, &flaky, &r.FailingTests, &r.RequestedAt, &started, &finished, &r.NextAttemptAt); err != nil {
		return Readiness{}, err
	}
	if json.Unmarshal(flaky, &r.FlakyTests) != nil {
		return Readiness{}, ErrReadiness
	}
	if started.Valid {
		r.StartedAt = &started.Time
	}
	if finished.Valid {
		r.FinishedAt = &finished.Time
	}
	return r, nil
}

// RequestReadiness returns the readiness record of the repository's base
// revision, requesting it (pending) when there is none, in the intake's
// transaction. A new request supersedes every older pending record of the
// repository that no attempt has claimed yet, so at most one run per base
// revision is spent and none on a base revision that is no longer current.
// A superseded record of this base revision (the base branch moved back to
// it) is requested again.
func RequestReadiness(ctx context.Context, tx *sql.Tx, repository, base string) (Readiness, error) {
	if tx == nil || !validReadinessKey(repository, base) {
		return Readiness{}, ErrReadiness
	}
	if AssertComponent(ctx, tx, "intake") != nil {
		return Readiness{}, ErrReadiness
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO repository_readiness(repository,base_revision) VALUES($1,$2) ON CONFLICT DO NOTHING`, repository, base)
	if err != nil {
		return Readiness{}, ErrReadiness
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return Readiness{}, ErrReadiness
	}
	if inserted == 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE repository_readiness SET state='pending',attempts=0,next_attempt_at=clock_timestamp(),requested_at=clock_timestamp(),started_at=NULL,finished_at=NULL
 WHERE repository=$1 AND base_revision=$2 AND state='superseded'`, repository, base); err != nil {
			return Readiness{}, ErrReadiness
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE repository_readiness SET state='superseded',finished_at=GREATEST(clock_timestamp(),requested_at)
 WHERE repository=$1 AND base_revision<>$2 AND state='pending' AND started_at IS NULL AND requested_at<=(SELECT requested_at FROM repository_readiness WHERE repository=$1 AND base_revision=$2)`, repository, base); err != nil {
		return Readiness{}, ErrReadiness
	}
	r, err := scanReadiness(tx.QueryRowContext(ctx, `SELECT `+readinessColumns+` FROM repository_readiness WHERE repository=$1 AND base_revision=$2`, repository, base))
	if err != nil {
		return Readiness{}, ErrReadiness
	}
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM repository_readiness WHERE repository=$1 AND base_revision<>$2 AND state='running' AND lease_until>clock_timestamp())`, repository, base).Scan(&r.RepositoryRunning); err != nil {
		return Readiness{}, ErrReadiness
	}
	return r, nil
}

// RecheckReadiness is the operator's re-check (the intake's recheck-readiness
// subcommand): it returns the base revision's record to pending with no
// attempts, records who asked and why, and requests the record when there is
// none. A record that is running keeps its attempt; the re-check then applies
// to the next one. It reports the state the record had ("" when it had none).
func RecheckReadiness(ctx context.Context, db *DB, repository, base, actor, note string) (string, error) {
	if db == nil || !validReadinessKey(repository, base) || !readinessActor.MatchString(actor) || note == "" || len([]rune(note)) > 200 {
		return "", ErrReadiness
	}
	var before string
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := AssertComponent(ctx, tx, "intake"); err != nil {
			return err
		}
		err := tx.QueryRowContext(ctx, `SELECT state FROM repository_readiness WHERE repository=$1 AND base_revision=$2 FOR UPDATE`, repository, base).Scan(&before)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err = tx.ExecContext(ctx, `INSERT INTO repository_readiness(repository,base_revision) VALUES($1,$2)`, repository, base)
			if err != nil {
				return err
			}
		case err != nil:
			return err
		case before == ReadinessRunning:
			// The attempt in flight finishes and its result is what the
			// next scan reads; nothing is written, and the operator is told
			// to re-check once it has finished.
			return nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE repository_readiness SET state='pending',cause='',attempts=0,next_attempt_at=clock_timestamp(),requested_at=clock_timestamp(),
 started_at=NULL,finished_at=NULL,recheck_actor=$3,recheck_note=$4,rechecked_at=clock_timestamp() WHERE repository=$1 AND base_revision=$2`, repository, base, actor, note)
		return err
	})
	if err != nil {
		return "", ErrReadiness
	}
	return before, nil
}

// LatestReadiness returns the newest requested record of the repository
// (any state), or false when it has none: the intake's proactive request
// reads it to see whether the base-branch head already has one.
func LatestReadiness(ctx context.Context, db *DB, repository string) (Readiness, bool, error) {
	if db == nil || !laneRepository.MatchString(repository) {
		return Readiness{}, false, ErrReadiness
	}
	r, err := scanReadiness(db.Pool.QueryRowContext(ctx, `SELECT `+readinessColumns+` FROM repository_readiness WHERE repository=$1 ORDER BY requested_at DESC LIMIT 1`, repository))
	if errors.Is(err, sql.ErrNoRows) {
		return Readiness{}, false, nil
	}
	if err != nil {
		return Readiness{}, false, ErrReadiness
	}
	return r, true, nil
}

// RequestBaseReadiness requests the record of base in its own transaction
// (the intake's proactive request for the base-branch head).
func RequestBaseReadiness(ctx context.Context, db *DB, repository, base string) (Readiness, error) {
	if db == nil {
		return Readiness{}, ErrReadiness
	}
	var r Readiness
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		r, err = RequestReadiness(ctx, tx, repository, base)
		return err
	})
	if err != nil {
		return Readiness{}, ErrReadiness
	}
	return r, nil
}

// ClaimReadiness claims the newest due record of the repository for one
// attempt under a lease: a pending record whose retry time has come, or a
// running record whose lease lapsed (its attempt counts). A running record
// whose lease lapsed on its last attempt is recorded as ReadinessError
// first, so a crashed worker never leaves a record running. It returns false
// when nothing is due.
func (db *DB) ClaimReadiness(ctx context.Context, repository string, lease time.Duration) (ReadinessClaim, bool, error) {
	if !laneRepository.MatchString(repository) || lease < time.Minute || lease > 6*time.Hour {
		return ReadinessClaim{}, false, ErrReadiness
	}
	var claim ReadinessClaim
	found := false
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := AssertComponent(ctx, tx, "worker"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE repository_readiness SET state='error',cause='infrastructure',lease_token=NULL,lease_until=NULL,finished_at=clock_timestamp()
 WHERE repository=$1 AND state='running' AND lease_until<=clock_timestamp() AND attempts>=$2`, repository, ReadinessMaxAttempts); err != nil {
			return err
		}
		token := NewID()
		err := tx.QueryRowContext(ctx, `UPDATE repository_readiness r SET state='running',attempts=r.attempts+1,lease_token=$2,lease_until=clock_timestamp()+$3::bigint*interval '1 second',
  started_at=clock_timestamp(),cause=''
 WHERE (r.repository,r.base_revision)=(SELECT repository,base_revision FROM repository_readiness
  WHERE repository=$1 AND attempts<$4 AND ((state='pending' AND next_attempt_at<=clock_timestamp()) OR (state='running' AND lease_until<=clock_timestamp()))
  ORDER BY requested_at DESC LIMIT 1 FOR UPDATE SKIP LOCKED)
 RETURNING r.repository,r.base_revision,r.attempts,r.lease_until`, repository, token, int64(lease/time.Second), ReadinessMaxAttempts).Scan(&claim.Repository, &claim.BaseRevision, &claim.Attempt, &claim.Until)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		claim.Token, found = token, true
		return nil
	})
	if err != nil {
		return ReadinessClaim{}, false, ErrReadiness
	}
	return claim, found, nil
}

// RenewReadiness extends a held lease; it fails once the lease was lost.
func (db *DB) RenewReadiness(ctx context.Context, claim ReadinessClaim, lease time.Duration) (ReadinessClaim, error) {
	if !validReadinessKey(claim.Repository, claim.BaseRevision) || claim.Token == "" || lease < time.Minute || lease > 6*time.Hour {
		return claim, ErrReadiness
	}
	if AssertComponent(ctx, db.Pool, "worker") != nil {
		return claim, ErrReadiness
	}
	var until time.Time
	if err := db.Pool.QueryRowContext(ctx, `UPDATE repository_readiness SET lease_until=clock_timestamp()+$4::bigint*interval '1 second'
 WHERE repository=$1 AND base_revision=$2 AND lease_token=$3 AND state='running' AND lease_until>clock_timestamp() RETURNING lease_until`,
		claim.Repository, claim.BaseRevision, claim.Token, int64(lease/time.Second)).Scan(&until); err != nil {
		return claim, ErrReadiness
	}
	claim.Until = until
	return claim, nil
}

// FinishReadiness records an attempt's outcome under its lease, exactly once:
// a named result (ready or not-ready), or an infrastructure error, which
// returns the record to pending after ReadinessBackoff while attempts remain
// and records ReadinessError on the last one.
func (db *DB) FinishReadiness(ctx context.Context, claim ReadinessClaim, o ReadinessOutcome) (string, error) {
	if !validReadinessKey(claim.Repository, claim.BaseRevision) || claim.Token == "" || !o.valid() {
		return "", ErrReadiness
	}
	if o.FlakyTests == nil {
		o.FlakyTests = []string{}
	}
	if o.Runs == nil {
		o.Runs = []ReadinessRun{}
	}
	flaky, _ := json.Marshal(o.FlakyTests)
	runs, _ := json.Marshal(o.Runs)
	if AssertComponent(ctx, db.Pool, "worker") != nil {
		return "", ErrReadiness
	}
	state, cause := o.State, o.Cause
	query := `UPDATE repository_readiness SET state=$4,cause=$5,flaky_tests=$6,failing_tests=$7,pipeline_runs=$8,lease_token=NULL,lease_until=NULL,finished_at=clock_timestamp()
 WHERE repository=$1 AND base_revision=$2 AND lease_token=$3 AND state='running' RETURNING state`
	args := []any{claim.Repository, claim.BaseRevision, claim.Token, state, cause, flaky, o.FailingTests, runs}
	if o.State == ReadinessError && claim.Attempt < ReadinessMaxAttempts {
		query = `UPDATE repository_readiness SET state='pending',cause='',pipeline_runs=$4,lease_token=NULL,lease_until=NULL,
  next_attempt_at=clock_timestamp()+$5::bigint*interval '1 second'
 WHERE repository=$1 AND base_revision=$2 AND lease_token=$3 AND state='running' RETURNING state`
		args = []any{claim.Repository, claim.BaseRevision, claim.Token, runs, int64(ReadinessBackoff(claim.Attempt) / time.Second)}
	}
	var recorded string
	if err := db.Pool.QueryRowContext(ctx, query, args...).Scan(&recorded); err != nil {
		return "", ErrReadiness
	}
	return recorded, nil
}

// HoldIssueNotReady records that issue waits for the repository's
// readiness at base with cause (HoldCauseChecking or a definitive cause). It
// reports whether the hold is new, like HoldIssue. A hold that continues
// keeps its start (held_since), also when its cause or base revision
// changes, so a readiness feedback comment is posted once per hold.
func HoldIssueNotReady(ctx context.Context, tx *sql.Tx, repository string, issue int, cause, base string) (bool, error) {
	if tx == nil || !laneRepository.MatchString(repository) || issue < 1 || !readinessRevision.MatchString(base) || !validHoldCause(cause) {
		return false, ErrLaneCheck
	}
	var active sql.NullBool
	err := tx.QueryRowContext(ctx, `SELECT released_at IS NULL FROM intake_lane_holds WHERE repository=$1 AND issue_number=$2 FOR UPDATE`, repository, issue).Scan(&active)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, ErrLaneCheck
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO intake_lane_holds AS h(repository,issue_number,blocking_issue,reason,cause,base_revision) VALUES($1,$2,NULL,'`+LaneHoldNotReady+`',$3,$4)
 ON CONFLICT(repository,issue_number) DO UPDATE SET blocking_issue=NULL,reason=EXCLUDED.reason,cause=EXCLUDED.cause,base_revision=EXCLUDED.base_revision,
  held_since=CASE WHEN h.released_at IS NULL THEN h.held_since ELSE now() END,
  observed_at=GREATEST(now(),h.held_since), released_at=NULL`, repository, issue, cause, base); err != nil {
		return false, ErrLaneCheck
	}
	return !(active.Valid && active.Bool), nil
}

func validHoldCause(cause string) bool {
	if cause == HoldCauseChecking {
		return true
	}
	for _, c := range ReadinessCauses {
		if c == cause {
			return true
		}
	}
	return false
}
