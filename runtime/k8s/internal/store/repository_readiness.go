package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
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

// Readiness causes. A not-ready record names one of the three definitive
// causes; an error record names CauseInfrastructure. Flaky tests are not a
// cause: a record whose runs disagree is ready and lists them in FlakyTests
// (verification's baseline noise rule already discards them).
const (
	CauseBaselineRed            = "baseline-red"
	CauseCacheIncomplete        = "cache-incomplete"
	CauseVerificationUnrunnable = "verification-unrunnable"
	CauseInfrastructure         = "infrastructure"
)

// ReadinessCauses are the definitive not-ready causes, in the order a run
// reports them when several apply (internal/readiness.Decide).
var ReadinessCauses = []string{CauseCacheIncomplete, CauseVerificationUnrunnable, CauseBaselineRed}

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

// CacheRecheckAfter and MaxCacheRechecks bound the automatic re-check of a
// cache-incomplete record. The CI dependency cache is filled in the
// background after an install, so the first attempt can run before the fill
// completes: RequestReadiness returns such a record to pending once it is
// CacheRecheckAfter old, at most MaxCacheRechecks times per record (about two
// hours, longer than the installer's one-hour CI cache fill wait). An
// operator re-check resets the count.
const (
	CacheRecheckAfter = 30 * time.Minute
	MaxCacheRechecks  = 4
)

// MaxReadinessFlakyTests bounds the known-flaky tests a record keeps.
const MaxReadinessFlakyTests = 10

// MaxReadinessFailingTests bounds the failing test count a record keeps
// (the schema's bound); the decision caps the count, never the result.
const MaxReadinessFailingTests = 100000

// MaxReadinessRuns bounds the PipelineRuns a record lists.
const MaxReadinessRuns = 32

// ErrReadiness is the single error of the readiness journal: driver errors,
// SQL and row contents are never returned.
var ErrReadiness = errors.New("repository readiness journal denied")

// ErrNoReadinessRecord is RecheckReadiness's refusal of a base revision the
// intake never requested: a re-check applies to an existing record only.
var ErrNoReadinessRecord = errors.New("no repository readiness record for the base revision")

var (
	readinessRevision = regexp.MustCompile(`^[0-9a-f]{40}$`)
	// ReadinessTestName is the charset a known-flaky test name must match
	// to be kept ("class.name"); others are counted, never stored.
	ReadinessTestName = regexp.MustCompile(`^[A-Za-z0-9_.$#-]{1,100}$`)
	readinessActor    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]{0,63}$`)
	readinessRunName  = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,252}$`)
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
	// EffectiveResult is the base revision's last recorded result, kept
	// across re-checks and supersedes: "ready", a not-ready cause, or
	// "infrastructure" for an error with no earlier not-ready cause; "" when
	// it never finished (see effectiveResultOnError).
	EffectiveResult  string
	FirstRequestedAt time.Time
	// RepositoryRunning (RequestReadiness only) is set when an attempt of
	// another base revision of the repository is running: attempts run one
	// at a time, so this record waits for it.
	RepositoryRunning bool
	// Previous (RequestReadiness only) is the repository's most recent
	// record, by first request, of a base revision first requested before
	// this one that has an effective result (any state, also pending or
	// superseded), or nil: the gate may inherit a recent ready result from
	// it while this record has no effective result of its own.
	Previous *PreviousReadiness
}

// PreviousReadiness is the earlier record the gate may inherit from.
type PreviousReadiness struct {
	BaseRevision    string
	EffectiveResult string
	// ReadyAt is when its ready result was recorded, set only while the
	// record is ready (a re-checked or superseded record has none): the
	// gate inherits only within the hold bound of it, so inheritance
	// expires on a base branch that moves faster than one attempt.
	ReadyAt *time.Time
}

// effectiveResultOnError is the effective result an error records: an
// earlier not-ready cause of the revision stays (a re-check of a red base
// that fails on infrastructure is still red), otherwise infrastructure.
const effectiveResultOnError = `CASE WHEN effective_result IN ('` + CauseBaselineRed + `','` + CauseCacheIncomplete + `','` + CauseVerificationUnrunnable + `') THEN effective_result ELSE '` + CauseInfrastructure + `' END`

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
	// A module is any path the manifest's Tekton contract admits (bounded
	// by project.MaxManifestBytes), so a valid module's result is never
	// refused.
	return (r.Pipeline == "maven-build-test") && project.TektonTargetPath(r.Module, true) &&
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
	if len(o.FlakyTests) > MaxReadinessFlakyTests || len(o.Runs) > MaxReadinessRuns || o.FailingTests < 0 || o.FailingTests > MaxReadinessFailingTests {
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

const readinessColumns = `repository,base_revision,state,cause,attempts,flaky_tests,failing_tests,requested_at,started_at,finished_at,next_attempt_at,effective_result,first_requested_at`

func scanReadiness(row interface{ Scan(...any) error }) (Readiness, error) {
	var r Readiness
	var flaky []byte
	var started, finished sql.NullTime
	if err := row.Scan(&r.Repository, &r.BaseRevision, &r.State, &r.Cause, &r.Attempts, &flaky, &r.FailingTests, &r.RequestedAt, &started, &finished, &r.NextAttemptAt, &r.EffectiveResult, &r.FirstRequestedAt); err != nil {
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

// RequestReadiness returns the readiness record of the repository's current
// base revision (the head), requesting it (pending) when there is none, in
// the intake's transaction. The head is the only revision that should run:
//
//   - every pending record of any other revision is superseded, whatever
//     its request time (never claimed, waiting for a retry, yielded, or an
//     operator re-check of an old revision);
//   - a pending head that is not the newest request of the repository (the
//     base branch moved back to it while a newer revision was requested) is
//     requested again (requested_at), so the claim prefers it once the
//     running attempt of the other revision ends;
//   - a superseded head is requested again.
//
// So at most one run per base revision is spent and none on a revision
// that is no longer current.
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
		// A superseded head is requested again; it keeps its automatic
		// re-check count (only an operator re-check resets it), so a base
		// branch that moves back and forth never extends the bound.
		if _, err := tx.ExecContext(ctx, `UPDATE repository_readiness SET state='pending',attempts=0,next_attempt_at=clock_timestamp(),requested_at=clock_timestamp(),started_at=NULL,finished_at=NULL
 WHERE repository=$1 AND base_revision=$2 AND state='superseded'`, repository, base); err != nil {
			return Readiness{}, ErrReadiness
		}
		// A cache-incomplete result may predate the end of the background
		// CI cache fill: it is requested again once CacheRecheckAfter old,
		// at most MaxCacheRechecks times. The hold continues under
		// cache-incomplete (the effective result) until the re-check
		// finishes. A re-check that ended in error keeps cache-incomplete as
		// its effective result and is requested again the same way, so the
		// hold never outlives the bound.
		if _, err := tx.ExecContext(ctx, `UPDATE repository_readiness SET state='pending',cause='',attempts=0,auto_rechecks=auto_rechecks+1,next_attempt_at=clock_timestamp(),
 requested_at=clock_timestamp(),started_at=NULL,finished_at=NULL
 WHERE repository=$1 AND base_revision=$2 AND state IN ('not-ready','error') AND effective_result='`+CauseCacheIncomplete+`' AND auto_rechecks<$3
 AND finished_at<=clock_timestamp()-$4::bigint*interval '1 second'`, repository, base, MaxCacheRechecks, int64(CacheRecheckAfter/time.Second)); err != nil {
			return Readiness{}, ErrReadiness
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE repository_readiness h SET requested_at=clock_timestamp()
 WHERE h.repository=$1 AND h.base_revision=$2 AND h.state='pending'
  AND EXISTS (SELECT 1 FROM repository_readiness o WHERE o.repository=$1 AND o.base_revision<>$2 AND o.state<>'superseded' AND o.requested_at>=h.requested_at)`, repository, base); err != nil {
		return Readiness{}, ErrReadiness
	}
	if _, err := tx.ExecContext(ctx, `UPDATE repository_readiness SET state='superseded',finished_at=GREATEST(clock_timestamp(),requested_at)
 WHERE repository=$1 AND base_revision<>$2 AND state='pending'`, repository, base); err != nil {
		return Readiness{}, ErrReadiness
	}
	r, err := scanReadiness(tx.QueryRowContext(ctx, `SELECT `+readinessColumns+` FROM repository_readiness WHERE repository=$1 AND base_revision=$2`, repository, base))
	if err != nil {
		return Readiness{}, ErrReadiness
	}
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM repository_readiness WHERE repository=$1 AND base_revision<>$2 AND state='running' AND lease_until>clock_timestamp())`, repository, base).Scan(&r.RepositoryRunning); err != nil {
		return Readiness{}, ErrReadiness
	}
	var previous PreviousReadiness
	err = tx.QueryRowContext(ctx, `SELECT base_revision,effective_result,CASE WHEN state='ready' THEN finished_at END FROM repository_readiness
 WHERE repository=$1 AND base_revision<>$2 AND effective_result<>'' AND first_requested_at<$3 ORDER BY first_requested_at DESC LIMIT 1`, repository, base, r.FirstRequestedAt).Scan(&previous.BaseRevision, &previous.EffectiveResult, &previous.ReadyAt)
	switch {
	case err == nil:
		r.Previous = &previous
	case !errors.Is(err, sql.ErrNoRows):
		return Readiness{}, ErrReadiness
	}
	return r, nil
}

// RecheckReadiness is the operator's re-check (the intake's recheck-readiness
// subcommand): it returns the base revision's record to pending with no
// attempts and records who asked and why. It refuses a base revision without
// a record (ErrNoReadinessRecord): only a revision the intake requested can be
// re-checked. A record that is running keeps its attempt; the re-check then
// applies to the next one. It reports the state the record had.
// The record keeps its effective result, so the gate holds under a not-ready
// one while it is checked again and never inherits an earlier revision's
// result for it. Only the current base revision runs: a re-check moves
// requested_at (the claim's order) only for the repository's latest revision
// by first request, so a re-check of an earlier revision never runs ahead of
// the current one (also after a crash of its attempt) and is superseded by
// the intake's next request; a running attempt never yields to it
// (YieldReadiness yields to later revisions only).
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
			return ErrNoReadinessRecord
		case err != nil:
			return err
		case before == ReadinessRunning:
			// The attempt in flight finishes and its result is what the
			// next scan reads; nothing is written, and the operator is told
			// to re-check once it has finished.
			return nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE repository_readiness SET state='pending',cause='',attempts=0,auto_rechecks=0,next_attempt_at=clock_timestamp(),
 requested_at=CASE WHEN EXISTS (SELECT 1 FROM repository_readiness o WHERE o.repository=$1 AND o.first_requested_at>repository_readiness.first_requested_at) THEN requested_at ELSE clock_timestamp() END,
 started_at=NULL,finished_at=NULL,recheck_actor=$3,recheck_note=$4,rechecked_at=clock_timestamp() WHERE repository=$1 AND base_revision=$2`, repository, base, actor, note)
		return err
	})
	if errors.Is(err, ErrNoReadinessRecord) {
		return "", ErrNoReadinessRecord
	}
	if err != nil {
		return "", ErrReadiness
	}
	return before, nil
}

// LatestReadiness returns the repository's newest requested record that is
// not superseded (a superseded record is never the current base revision),
// or false when it has none: recheck-readiness without a revision re-checks
// it. After the base branch moved back to a revision that already finished
// (the intake never changes a finished record), a later finished revision
// can be newer; the subcommand names the revision it re-checked, and
// --revision selects the current one.
func LatestReadiness(ctx context.Context, db *DB, repository string) (Readiness, bool, error) {
	if db == nil || !laneRepository.MatchString(repository) {
		return Readiness{}, false, ErrReadiness
	}
	r, err := scanReadiness(db.Pool.QueryRowContext(ctx, `SELECT `+readinessColumns+` FROM repository_readiness WHERE repository=$1 AND state<>'superseded' ORDER BY requested_at DESC LIMIT 1`, repository))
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
// first, so a crashed worker never leaves a record running. Only the
// repository's newest record (by request time, superseded ones aside) is
// claimed: an older pending or lapsed record is never run once a newer base
// revision was requested, even after the newer one finished. Attempts of one
// repository run one at a time: nothing is claimed while another record of
// the repository is running under a live lease, and claims of one repository
// are serialized by a transaction-scoped advisory lock. It returns false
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
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('ai-sdlc.repository-readiness:'||$1, 0))`, repository); err != nil {
			return err
		}
		// A lapsed running record of an older base revision than another
		// record of the repository is returned to pending as never claimed
		// (like a yield), for the intake's next request to supersede, and
		// is never claimed again while the newer record exists.
		if _, err := tx.ExecContext(ctx, `UPDATE repository_readiness r SET state='pending',attempts=GREATEST(r.attempts-1,0),lease_token=NULL,lease_until=NULL,started_at=NULL,next_attempt_at=clock_timestamp()
 WHERE r.repository=$1 AND r.state='running' AND r.lease_until<=clock_timestamp()
  AND EXISTS (SELECT 1 FROM repository_readiness n WHERE n.repository=$1 AND n.requested_at>r.requested_at AND n.state<>'superseded')`, repository); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE repository_readiness SET state='error',cause='infrastructure',effective_result=`+effectiveResultOnError+`,lease_token=NULL,lease_until=NULL,finished_at=clock_timestamp()
 WHERE repository=$1 AND state='running' AND lease_until<=clock_timestamp() AND attempts>=$2`, repository, ReadinessMaxAttempts); err != nil {
			return err
		}
		token := NewID()
		err := tx.QueryRowContext(ctx, `UPDATE repository_readiness r SET state='running',attempts=r.attempts+1,lease_token=$2,lease_until=clock_timestamp()+$3::bigint*interval '1 second',
  started_at=clock_timestamp(),cause=''
 WHERE (r.repository,r.base_revision)=(SELECT repository,base_revision FROM repository_readiness
  WHERE repository=$1 AND attempts<$4 AND ((state='pending' AND next_attempt_at<=clock_timestamp()) OR (state='running' AND lease_until<=clock_timestamp()))
  AND NOT EXISTS (SELECT 1 FROM repository_readiness o WHERE o.repository=$1 AND o.state='running' AND o.lease_until>clock_timestamp())
  AND NOT EXISTS (SELECT 1 FROM repository_readiness n WHERE n.repository=$1 AND n.requested_at>repository_readiness.requested_at AND n.state<>'superseded')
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

// YieldReadiness gives up a claimed attempt once a later base revision of
// the repository is pending (first requested after this one): its result
// would gate no issue, since the intake gates on the current base revision
// only. An operator re-check of an earlier revision never makes it yield.
// When the base branch moves back to an earlier revision, the attempt of
// the later one runs to its end (at most one attempt bound) and the earlier
// one, requested again by the intake, is claimed next.
// The record returns to pending as never claimed (the attempt is not
// counted), so the intake's next request of the newer revision supersedes
// it, and the newer record can be claimed at once. It reports whether it
// yielded; false means the attempt goes on.
func (db *DB) YieldReadiness(ctx context.Context, claim ReadinessClaim) (bool, error) {
	if !validReadinessKey(claim.Repository, claim.BaseRevision) || claim.Token == "" {
		return false, ErrReadiness
	}
	if AssertComponent(ctx, db.Pool, "worker") != nil {
		return false, ErrReadiness
	}
	var state string
	err := db.Pool.QueryRowContext(ctx, `UPDATE repository_readiness r SET state='pending',attempts=GREATEST(r.attempts-1,0),lease_token=NULL,lease_until=NULL,started_at=NULL,
  next_attempt_at=clock_timestamp()
 WHERE r.repository=$1 AND r.base_revision=$2 AND r.lease_token=$3 AND r.state='running'
  AND EXISTS (SELECT 1 FROM repository_readiness n WHERE n.repository=$1 AND n.base_revision<>$2 AND n.state='pending' AND n.first_requested_at>r.first_requested_at)
 RETURNING r.state`, claim.Repository, claim.BaseRevision, claim.Token).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, ErrReadiness
	}
	return true, nil
}

// DeferReadiness gives up a claimed attempt while the CI cache fill of its
// base revision has not finished (issue #1511): the record returns to
// pending, the attempt is not counted, and it is due again after delay. It
// keeps started_at, so the gate holds the record as checking (claimed) rather
// than failing open as unclaimed; its hold bound still runs from the
// request. It reports false, changing nothing, when the lease was lost or
// expired (a lapsed attempt is counted, as ClaimReadiness counts it).
func (db *DB) DeferReadiness(ctx context.Context, claim ReadinessClaim, delay time.Duration) (bool, error) {
	if !validReadinessKey(claim.Repository, claim.BaseRevision) || claim.Token == "" || delay < time.Second || delay > time.Hour {
		return false, ErrReadiness
	}
	if AssertComponent(ctx, db.Pool, "worker") != nil {
		return false, ErrReadiness
	}
	var state string
	err := db.Pool.QueryRowContext(ctx, `UPDATE repository_readiness SET state='pending',attempts=GREATEST(attempts-1,0),lease_token=NULL,lease_until=NULL,
  next_attempt_at=clock_timestamp()+$4::bigint*interval '1 second'
 WHERE repository=$1 AND base_revision=$2 AND lease_token=$3 AND state='running' AND lease_until>clock_timestamp() RETURNING state`,
		claim.Repository, claim.BaseRevision, claim.Token, int64(delay/time.Second)).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, ErrReadiness
	}
	return true, nil
}

// CacheIncompleteAttempt is the repository's current record whose effective
// result is cache-incomplete (not-ready, or an error that kept it), as the
// worker reads it to re-check after the CI cache fill completes.
type CacheIncompleteAttempt struct {
	BaseRevision string
	// StartedAt is when the attempt that recorded the result was claimed.
	StartedAt  time.Time
	FinishedAt time.Time
}

// CacheIncompleteReadiness returns the repository's newest record (by
// request, superseded ones aside) when its effective result is
// cache-incomplete and it finished within window, or false.
func (db *DB) CacheIncompleteReadiness(ctx context.Context, repository string, window time.Duration) (CacheIncompleteAttempt, bool, error) {
	if !laneRepository.MatchString(repository) || window < time.Minute || window > 24*time.Hour {
		return CacheIncompleteAttempt{}, false, ErrReadiness
	}
	if AssertComponent(ctx, db.Pool, "worker") != nil {
		return CacheIncompleteAttempt{}, false, ErrReadiness
	}
	var a CacheIncompleteAttempt
	err := db.Pool.QueryRowContext(ctx, `SELECT base_revision,started_at,finished_at FROM repository_readiness r
 WHERE r.repository=$1 AND r.state IN ('not-ready','error') AND r.effective_result='`+CauseCacheIncomplete+`' AND r.started_at IS NOT NULL
  AND r.finished_at>clock_timestamp()-$2::bigint*interval '1 second'
  AND NOT EXISTS (SELECT 1 FROM repository_readiness n WHERE n.repository=$1 AND n.requested_at>r.requested_at AND n.state<>'superseded')
 ORDER BY r.requested_at DESC LIMIT 1`, repository, int64(window/time.Second)).Scan(&a.BaseRevision, &a.StartedAt, &a.FinishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return CacheIncompleteAttempt{}, false, nil
	}
	if err != nil {
		return CacheIncompleteAttempt{}, false, ErrReadiness
	}
	return a, true, nil
}

// RecheckReadinessAfterFill is the worker's automatic re-check of a
// cache-incomplete result once the CI cache fill of its base revision
// completed (issue #1511): the record returns to pending with no attempts,
// only when it is the repository's newest record, its effective result is
// cache-incomplete and the attempt that recorded it was claimed before the
// fill completed (completed). The re-check's own attempt is claimed after
// completed, so one fill completion re-checks a record at most once; a later
// completion of the revision's fill may re-check it again. The effective
// result is kept: issues stay held under cache-incomplete until the re-check
// records another result. It reports whether the record was returned to
// pending.
func (db *DB) RecheckReadinessAfterFill(ctx context.Context, repository, base string, completed time.Time) (bool, error) {
	if !validReadinessKey(repository, base) || completed.IsZero() {
		return false, ErrReadiness
	}
	if AssertComponent(ctx, db.Pool, "worker") != nil {
		return false, ErrReadiness
	}
	var state string
	err := db.Pool.QueryRowContext(ctx, `UPDATE repository_readiness r SET state='pending',cause='',attempts=0,next_attempt_at=clock_timestamp(),started_at=NULL,finished_at=NULL
 WHERE r.repository=$1 AND r.base_revision=$2 AND r.state IN ('not-ready','error') AND r.effective_result='`+CauseCacheIncomplete+`' AND r.started_at<$3
  AND NOT EXISTS (SELECT 1 FROM repository_readiness n WHERE n.repository=$1 AND n.requested_at>r.requested_at AND n.state<>'superseded')
 RETURNING r.state`, repository, base, completed).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, ErrReadiness
	}
	return true, nil
}

// FinishReadiness records an attempt's outcome under its lease, exactly once:
// a named result (ready or not-ready), or an infrastructure error, which
// returns the record to pending after ReadinessBackoff while attempts remain
// and records ReadinessError on the last one. It returns the recorded state
// and the record's effective result (an error, or a retry, keeps an earlier
// not-ready cause: issues stay held under it).
func (db *DB) FinishReadiness(ctx context.Context, claim ReadinessClaim, o ReadinessOutcome) (string, string, error) {
	if !validReadinessKey(claim.Repository, claim.BaseRevision) || claim.Token == "" || !o.valid() {
		return "", "", ErrReadiness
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
		return "", "", ErrReadiness
	}
	state, cause := o.State, o.Cause
	query := `UPDATE repository_readiness SET state=$4,cause=$5,effective_result=CASE WHEN $4='` + ReadinessError + `' THEN ` + effectiveResultOnError + ` WHEN $4='` + ReadinessReady + `' THEN 'ready' ELSE $5 END,flaky_tests=$6,failing_tests=$7,pipeline_runs=$8,lease_token=NULL,lease_until=NULL,finished_at=clock_timestamp()
 WHERE repository=$1 AND base_revision=$2 AND lease_token=$3 AND state='running' RETURNING state,effective_result`
	args := []any{claim.Repository, claim.BaseRevision, claim.Token, state, cause, flaky, o.FailingTests, runs}
	if o.State == ReadinessError && claim.Attempt < ReadinessMaxAttempts {
		query = `UPDATE repository_readiness SET state='pending',cause='',pipeline_runs=$4,lease_token=NULL,lease_until=NULL,
  next_attempt_at=clock_timestamp()+$5::bigint*interval '1 second'
 WHERE repository=$1 AND base_revision=$2 AND lease_token=$3 AND state='running' RETURNING state,effective_result`
		args = []any{claim.Repository, claim.BaseRevision, claim.Token, runs, int64(ReadinessBackoff(claim.Attempt) / time.Second)}
	}
	var recorded, effective string
	if err := db.Pool.QueryRowContext(ctx, query, args...).Scan(&recorded, &effective); err != nil {
		return "", "", ErrReadiness
	}
	return recorded, effective, nil
}

// HoldIssueNotReady records that issue waits for the repository's
// readiness at base with cause (HoldCauseChecking or a definitive cause). It
// reports whether the hold is new, like HoldIssue. A hold that continues
// keeps its start (held_since), also when its cause or base revision
// changes, so a readiness feedback comment is posted once per hold. While
// the cause is checking, checking_since keeps the start of the continuous
// checking period across base revisions (the gate's per-issue bound,
// ReadinessCheckingSince); it is NULL for a definitive cause. cause_since
// is the first observation of the current cause (readiness feedback
// settles from it).
func HoldIssueNotReady(ctx context.Context, tx *sql.Tx, repository string, issue int, cause, base string) (bool, error) {
	if tx == nil || !laneRepository.MatchString(repository) || issue < 1 || !readinessRevision.MatchString(base) || !validHoldCause(cause) {
		return false, ErrLaneCheck
	}
	var active sql.NullBool
	err := tx.QueryRowContext(ctx, `SELECT released_at IS NULL FROM intake_lane_holds WHERE repository=$1 AND issue_number=$2 FOR UPDATE`, repository, issue).Scan(&active)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, ErrLaneCheck
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO intake_lane_holds AS h(repository,issue_number,blocking_issue,reason,cause,base_revision,checking_since,cause_since)
 VALUES($1,$2,NULL,'`+LaneHoldNotReady+`',$3,$4,CASE WHEN $3='`+HoldCauseChecking+`' THEN now() END,now())
 ON CONFLICT(repository,issue_number) DO UPDATE SET blocking_issue=NULL,reason=EXCLUDED.reason,cause=EXCLUDED.cause,base_revision=EXCLUDED.base_revision,
  checking_since=CASE WHEN EXCLUDED.cause<>'`+HoldCauseChecking+`' THEN NULL
   WHEN h.released_at IS NULL AND h.cause='`+HoldCauseChecking+`' AND h.checking_since IS NOT NULL THEN h.checking_since ELSE now() END,
  cause_since=CASE WHEN h.released_at IS NULL AND h.reason='`+LaneHoldNotReady+`' AND h.cause=EXCLUDED.cause AND h.cause_since IS NOT NULL THEN h.cause_since ELSE now() END,
  held_since=CASE WHEN h.released_at IS NULL THEN h.held_since ELSE now() END,
  observed_at=GREATEST(now(),h.held_since), released_at=NULL`, repository, issue, cause, base); err != nil {
		return false, ErrLaneCheck
	}
	return !(active.Valid && active.Bool), nil
}

// ReadinessCheckingSince returns the start of the issue's continuous
// checking period: the checking_since of its active readiness hold whose
// cause is checking, or the zero time when it has none. The gate bounds a
// hold per issue with it, since a held issue moves to every new base
// revision and each record's own bounds restart with it.
func ReadinessCheckingSince(ctx context.Context, tx *sql.Tx, repository string, issue int) (time.Time, error) {
	if tx == nil || !laneRepository.MatchString(repository) || issue < 1 {
		return time.Time{}, ErrLaneCheck
	}
	var since sql.NullTime
	err := tx.QueryRowContext(ctx, `SELECT checking_since FROM intake_lane_holds WHERE repository=$1 AND issue_number=$2 AND released_at IS NULL
 AND reason='`+LaneHoldNotReady+`' AND cause='`+HoldCauseChecking+`'`, repository, issue).Scan(&since)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, ErrLaneCheck
	}
	if !since.Valid {
		return time.Time{}, nil
	}
	return since.Time, nil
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
