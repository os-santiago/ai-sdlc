package store

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// readinessFixture is a feedback fixture (candidate mode "verification", so
// the worker holds the readiness grants, and admission feedback enabled, so
// the release manager holds the readiness feedback grants) with the worker
// and intake connections.
type readinessFixture struct {
	feedbackFixture
	worker, intake *DB
}

func newReadinessFixture(t *testing.T) readinessFixture {
	f := newFeedbackFixture(t)
	connect := func(component string) *DB {
		u, err := url.Parse(os.Getenv("AI_SDLC_TEST_DATABASE_URL"))
		if err != nil {
			t.Fatal(err)
		}
		role, _ := ComponentRole(component)
		u.User = url.UserPassword(role, f.passwords[component])
		db, err := Open(context.Background(), u.String())
		if err != nil {
			t.Fatal("component connection failed")
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	return readinessFixture{feedbackFixture: f, worker: connect("worker"), intake: connect("intake")}
}

func (f readinessFixture) request(base string) Readiness {
	f.t.Helper()
	r, err := RequestBaseReadiness(context.Background(), f.intake, f.repository, base)
	if err != nil {
		f.t.Fatal("request", err)
	}
	return r
}

func (f readinessFixture) record(base string) (state, cause string, attempts int) {
	f.t.Helper()
	if err := f.admin.Pool.QueryRow(`SELECT state,cause,attempts FROM repository_readiness WHERE repository=$1 AND base_revision=$2`, f.repository, base).Scan(&state, &cause, &attempts); err != nil {
		f.t.Fatal(err)
	}
	return
}

func readinessBase(c byte) string { return strings.Repeat(string(c), 40) }

// The worker claims the newest due record, renews and finishes it once
// under its lease; an infrastructure error returns it to pending with
// backoff until the last attempt records error.
func TestReadinessJournalClaimFinishAndBoundedRetry(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	base := readinessBase('a')
	if r := f.request(base); r.State != ReadinessPending || r.Attempts != 0 || r.BaseRevision != base {
		t.Fatal(r)
	}
	if again := f.request(base); again.State != ReadinessPending {
		t.Fatal("a second request changed the record", again)
	}
	claim, found, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if err != nil || !found || claim.Attempt != 1 || claim.BaseRevision != base {
		t.Fatal(claim, found, err)
	}
	if _, found, _ := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute); found {
		t.Fatal("a running record was claimed twice")
	}
	if _, err := f.worker.RenewReadiness(ctx, claim, 30*time.Minute); err != nil {
		t.Fatal("renew", err)
	}
	stale := claim
	stale.Token = NewID()
	if _, err := f.worker.RenewReadiness(ctx, stale, 30*time.Minute); err == nil {
		t.Fatal("a foreign lease renewed")
	}
	recorded, _, err := f.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessError, Cause: CauseInfrastructure, Runs: []ReadinessRun{{Pipeline: "maven-build-test", Module: "rest-heroes", Run: 1, State: "error"}}})
	if err != nil || recorded != ReadinessPending {
		t.Fatal("retry", recorded, err)
	}
	if _, _, err := f.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessReady}); err == nil {
		t.Fatal("finished twice")
	}
	// Backoff: not due before ReadinessBackoff(1).
	if _, found, _ := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute); found {
		t.Fatal("claimed during backoff")
	}
	for attempt := 2; attempt <= ReadinessMaxAttempts; attempt++ {
		if _, err := f.admin.Pool.Exec(`UPDATE repository_readiness SET next_attempt_at=clock_timestamp() WHERE repository=$1`, f.repository); err != nil {
			t.Fatal(err)
		}
		claim, found, err = f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
		if err != nil || !found || claim.Attempt != attempt {
			t.Fatal(attempt, claim, found, err)
		}
		recorded, _, err = f.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessError, Cause: CauseInfrastructure})
		want := ReadinessPending
		if attempt == ReadinessMaxAttempts {
			want = ReadinessError
		}
		if err != nil || recorded != want {
			t.Fatal(attempt, recorded, err)
		}
	}
	if state, cause, attempts := f.record(base); state != ReadinessError || cause != CauseInfrastructure || attempts != ReadinessMaxAttempts {
		t.Fatal(state, cause, attempts)
	}
	// An operator re-check returns it to pending with no attempts.
	before, err := RecheckReadiness(ctx, f.intake, f.repository, base, "operator", "tekton fixed")
	if err != nil || before != ReadinessError {
		t.Fatal(before, err)
	}
	claim, found, err = f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if err != nil || !found || claim.Attempt != 1 {
		t.Fatal("re-checked record not claimed", claim, found, err)
	}
	// Flaky tests are recorded on a ready record, never as a cause.
	flaky := []string{"io.example.FlakyTest.sometimes"}
	if recorded, _, err = f.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessReady, FlakyTests: flaky, FailingTests: 1}); err != nil || recorded != ReadinessReady {
		t.Fatal(recorded, err)
	}
	latest, found, err := LatestReadiness(ctx, f.intake, f.repository)
	if err != nil || !found || latest.State != ReadinessReady || latest.Cause != "" || len(latest.FlakyTests) != 1 || latest.FlakyTests[0] != flaky[0] || latest.FailingTests != 1 {
		t.Fatal(latest, found, err)
	}
	// An outcome outside the closed sets is refused, and so is the former
	// baseline-flaky cause (the schema refuses it too).
	for _, o := range []ReadinessOutcome{{State: ReadinessNotReady, Cause: "other"}, {State: ReadinessNotReady, Cause: "baseline-flaky"}, {State: ReadinessReady, Cause: CauseBaselineRed},
		{State: ReadinessNotReady, Cause: CauseBaselineRed, FlakyTests: []string{"a b"}}} {
		if o.valid() {
			t.Fatal("invalid outcome accepted", o)
		}
	}
}

// A worker that crashed leaves its lease to lapse: the record is claimed
// again (the attempt counts), and a lapse on the last attempt records error
// so a record never stays running.
func TestReadinessJournalLapsedLeases(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	base := readinessBase('b')
	f.request(base)
	if _, _, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	lapse := func() {
		if _, err := f.admin.Pool.Exec(`UPDATE repository_readiness SET lease_until=clock_timestamp()-interval '1 second' WHERE repository=$1`, f.repository); err != nil {
			t.Fatal(err)
		}
	}
	lapse()
	claim, found, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if err != nil || !found || claim.Attempt != 2 {
		t.Fatal(claim, found, err)
	}
	lapse()
	if claim, found, err = f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute); err != nil || !found || claim.Attempt != 3 {
		t.Fatal(claim, found, err)
	}
	lapse()
	if _, found, err = f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute); err != nil || found {
		t.Fatal("claimed past the attempt bound", found, err)
	}
	if state, cause, _ := f.record(base); state != ReadinessError || cause != CauseInfrastructure {
		t.Fatal(state, cause)
	}
}

// A newer base revision supersedes an older unclaimed request, never a
// running or finished one; a running attempt of another revision is
// reported so the gate does not fail open while it waits.
func TestReadinessRequestSupersedesOnlyUnclaimedOlderRequests(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	f.request(readinessBase('1'))
	f.request(readinessBase('2'))
	if state, _, _ := f.record(readinessBase('1')); state != ReadinessSuperseded {
		t.Fatal("older unclaimed request not superseded", state)
	}
	if _, _, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	third := f.request(readinessBase('3'))
	if state, _, _ := f.record(readinessBase('2')); state != ReadinessRunning || !third.RepositoryRunning {
		t.Fatal("a running attempt was superseded or not reported", state, third)
	}
	// The intake can never write a result.
	if _, err := f.intake.Pool.Exec(`UPDATE repository_readiness SET state='ready' WHERE repository=$1`, f.repository); err == nil {
		t.Fatal("the intake wrote a result")
	}
	// The worker can never request.
	if _, err := f.worker.Pool.Exec(`INSERT INTO repository_readiness(repository,base_revision) VALUES($1,$2)`, f.repository, readinessBase('4')); err == nil {
		t.Fatal("the worker requested a record")
	}
	// The release manager cannot read it.
	var n int
	if err := f.sender.Pool.QueryRow(`SELECT count(*) FROM repository_readiness`).Scan(&n); err == nil {
		t.Fatal("the release manager read readiness records")
	}
}

// Attempts of one repository run one at a time: while a record runs under a
// live lease, no other record of the repository is claimed, even a newer
// one; once its lease lapses, the newest due record is claimed.
func TestReadinessClaimWaitsForALiveAttemptOfTheRepository(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	f.request(readinessBase('a'))
	first, found, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if err != nil || !found || first.BaseRevision != readinessBase('a') {
		t.Fatal(first, found, err)
	}
	f.request(readinessBase('b'))
	if claim, found, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute); err != nil || found {
		t.Fatal("a second attempt of the repository was claimed while one runs", claim, err)
	}
	if _, err := f.admin.Pool.Exec(`UPDATE repository_readiness SET lease_until=clock_timestamp()-interval '1 second' WHERE repository=$1 AND base_revision=$2`, f.repository, readinessBase('a')); err != nil {
		t.Fatal(err)
	}
	next, found, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if err != nil || !found || next.BaseRevision != readinessBase('b') {
		t.Fatal("the newest due record was not claimed after the lease lapsed", next, found, err)
	}
	if _, found, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute); err != nil || found {
		t.Fatal("the lapsed older record was claimed while the newer one runs", found, err)
	}
}

// A running attempt yields once a newer base revision is requested: its
// record returns to pending as never claimed, the next request of the newer
// revision supersedes it, and the newer record is claimed at once.
func TestReadinessAttemptYieldsToANewerRequest(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	f.request(readinessBase('a'))
	claim, _, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if yielded, err := f.worker.YieldReadiness(ctx, claim); err != nil || yielded {
		t.Fatal("yielded without a newer request", yielded, err)
	}
	f.request(readinessBase('b'))
	stale := claim
	stale.Token = NewID()
	if yielded, _ := f.worker.YieldReadiness(ctx, stale); yielded {
		t.Fatal("a foreign lease yielded")
	}
	if yielded, err := f.worker.YieldReadiness(ctx, claim); err != nil || !yielded {
		t.Fatal("did not yield", yielded, err)
	}
	if state, _, attempts := f.record(readinessBase('a')); state != ReadinessPending || attempts != 0 {
		t.Fatal("yielded record", state, attempts)
	}
	if _, _, err := f.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessReady}); err == nil {
		t.Fatal("a yielded attempt recorded a result")
	}
	f.request(readinessBase('b'))
	if state, _, _ := f.record(readinessBase('a')); state != ReadinessSuperseded {
		t.Fatal("the yielded record was not superseded", state)
	}
	next, found, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if err != nil || !found || next.BaseRevision != readinessBase('b') || next.Attempt != 1 {
		t.Fatal(next, found, err)
	}
}

// A cache-incomplete result can predate the end of the background CI cache
// fill: the intake's request returns it to pending once it is
// CacheRecheckAfter old, at most MaxCacheRechecks times; an operator
// re-check resets the count. Other causes are never re-checked by time.
func TestReadinessCacheIncompleteIsRecheckedByTimeWithinABound(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	finish := func(base, cause string) {
		t.Helper()
		claim, found, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
		if err != nil || !found || claim.BaseRevision != base {
			t.Fatal("claim", claim, found, err)
		}
		if _, _, err := f.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessNotReady, Cause: cause}); err != nil {
			t.Fatal(err)
		}
	}
	age := func(base string, d time.Duration) {
		t.Helper()
		if _, err := f.admin.Pool.Exec(`UPDATE repository_readiness SET finished_at=clock_timestamp()-$3::bigint*interval '1 second' WHERE repository=$1 AND base_revision=$2`,
			f.repository, base, int64(d/time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	base := readinessBase('c')
	f.request(base)
	for recheck := 1; recheck <= MaxCacheRechecks; recheck++ {
		finish(base, CauseCacheIncomplete)
		if r := f.request(base); r.State != ReadinessNotReady {
			t.Fatal("re-checked before CacheRecheckAfter", recheck, r.State)
		}
		age(base, CacheRecheckAfter+time.Minute)
		if r := f.request(base); r.State != ReadinessPending || r.Attempts != 0 {
			t.Fatal("not re-checked", recheck, r)
		}
	}
	finish(base, CauseCacheIncomplete)
	age(base, CacheRecheckAfter+time.Minute)
	if r := f.request(base); r.State != ReadinessNotReady || r.Cause != CauseCacheIncomplete {
		t.Fatal("re-checked past MaxCacheRechecks", r)
	}
	if _, err := RecheckReadiness(ctx, f.intake, f.repository, base, "operator", "cache refilled"); err != nil {
		t.Fatal(err)
	}
	finish(base, CauseCacheIncomplete)
	age(base, CacheRecheckAfter+time.Minute)
	if r := f.request(base); r.State != ReadinessPending {
		t.Fatal("the operator re-check did not reset the bound", r)
	}
	finish(base, CauseBaselineRed)
	age(base, 10*CacheRecheckAfter)
	if r := f.request(base); r.State != ReadinessNotReady || r.Cause != CauseBaselineRed {
		t.Fatal("a red baseline was re-checked by time", r)
	}
	// A base branch that moves away and back keeps the count: a superseded
	// automatic re-check requested again does not extend the bound.
	g := newReadinessFixture(t)
	f = g
	other := readinessBase('d')
	f.request(base)
	for recheck := 1; recheck <= MaxCacheRechecks; recheck++ {
		finish(base, CauseCacheIncomplete)
		age(base, CacheRecheckAfter+time.Minute)
		if r := f.request(base); r.State != ReadinessPending {
			t.Fatal("not re-checked", recheck, r.State)
		}
	}
	f.request(other)
	if r := f.request(base); r.State != ReadinessPending {
		t.Fatal("the superseded head was not requested again", r.State)
	}
	finish(base, CauseCacheIncomplete)
	age(base, CacheRecheckAfter+time.Minute)
	if r := f.request(base); r.State != ReadinessNotReady || r.Cause != CauseCacheIncomplete {
		t.Fatal("moving away and back extended the automatic re-check bound", r.State)
	}
}

// A module result is accepted for every path the manifest's Tekton contract
// admits, also one longer than 200 bytes.
func TestReadinessRunAcceptsEveryTektonModulePath(t *testing.T) {
	long := strings.Repeat("a", 67) + "/" + strings.Repeat("b", 66) + "/" + strings.Repeat("c", 66)
	for _, module := range []string{".", "rest-heroes", long} {
		if !(ReadinessRun{Pipeline: "maven-build-test", Module: module, Run: 1, State: "passed"}).valid() {
			t.Fatal("refused", module)
		}
	}
	for _, module := range []string{"", "../x", "a/./b", "/abs", "a b"} {
		if (ReadinessRun{Pipeline: "maven-build-test", Module: module, Run: 1, State: "passed"}).valid() {
			t.Fatal("accepted", module)
		}
	}
}

// checking_since is the start of an issue's continuous checking hold: kept
// across base revisions, cleared by a definitive cause or a lane hold, and
// restarted when checking begins again.
func TestReadinessCheckingSinceSpansBaseRevisions(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	inTx := func(fn func(tx *sql.Tx) error) {
		t.Helper()
		if err := f.intake.WithTx(ctx, fn); err != nil {
			t.Fatal(err)
		}
	}
	hold := func(cause, base string) {
		inTx(func(tx *sql.Tx) error {
			_, err := HoldIssueNotReady(ctx, tx, f.repository, 12, cause, base)
			return err
		})
	}
	since := func() time.Time {
		var at time.Time
		inTx(func(tx *sql.Tx) error {
			var err error
			at, err = ReadinessCheckingSince(ctx, tx, f.repository, 12)
			return err
		})
		return at
	}
	if !since().IsZero() {
		t.Fatal("an issue without a hold has a checking start")
	}
	hold(HoldCauseChecking, readinessBase('a'))
	first := since()
	if first.IsZero() {
		t.Fatal("no checking start")
	}
	if _, err := f.admin.Pool.Exec(`UPDATE intake_lane_holds SET checking_since=checking_since-interval '1 hour',held_since=held_since-interval '1 hour' WHERE repository=$1 AND issue_number=12`, f.repository); err != nil {
		t.Fatal(err)
	}
	hold(HoldCauseChecking, readinessBase('b'))
	if got := since(); !got.Equal(first.Add(-time.Hour)) {
		t.Fatal("a new base revision restarted the checking period", got, first)
	}
	hold(CauseBaselineRed, readinessBase('b'))
	if !since().IsZero() {
		t.Fatal("a definitive cause kept a checking start")
	}
	hold(HoldCauseChecking, readinessBase('c'))
	if got := since(); got.IsZero() || !got.After(first.Add(-time.Hour)) {
		t.Fatal("checking after a definitive cause did not restart", got)
	}
	inTx(func(tx *sql.Tx) error { _, err := HoldIssue(ctx, tx, f.repository, 12, 3); return err })
	var checking sql.NullTime
	if err := f.admin.Pool.QueryRow(`SELECT checking_since FROM intake_lane_holds WHERE repository=$1 AND issue_number=12`, f.repository).Scan(&checking); err != nil || checking.Valid {
		t.Fatal("a lane hold kept a checking start", checking, err)
	}
}

// A readiness hold keeps its start while its cause changes, and is not
// renewed into a lane hold's blocker; a lane hold over it resets the cause.
func TestReadinessHoldShape(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	hold := func(cause string) bool {
		var fresh bool
		if err := f.intake.WithTx(ctx, func(tx *sql.Tx) error {
			var err error
			fresh, err = HoldIssueNotReady(ctx, tx, f.repository, 9, cause, readinessBase('a'))
			return err
		}); err != nil {
			t.Fatal(cause, err)
		}
		return fresh
	}
	if !hold(HoldCauseChecking) || hold(CauseBaselineRed) {
		t.Fatal("hold freshness")
	}
	var reason, cause string
	var blocker sql.NullInt64
	if err := f.admin.Pool.QueryRow(`SELECT reason,cause,blocking_issue FROM intake_lane_holds WHERE repository=$1 AND issue_number=9`, f.repository).Scan(&reason, &cause, &blocker); err != nil ||
		reason != LaneHoldNotReady || cause != CauseBaselineRed || blocker.Valid {
		t.Fatal(reason, cause, blocker, err)
	}
	if err := f.intake.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := HoldIssueNotReady(ctx, tx, f.repository, 9, "other", readinessBase('a'))
		return err
	}); !errors.Is(err, ErrLaneCheck) {
		t.Fatal("unknown cause accepted")
	}
	if _, err := f.admin.Pool.Exec(`INSERT INTO intake_lane_holds(repository,issue_number,blocking_issue,reason,cause) VALUES($1,10,NULL,'repository-busy','')`, f.repository); err == nil {
		t.Fatal("a lane hold without a blocker was accepted")
	}
	if _, err := f.admin.Pool.Exec(`INSERT INTO intake_lane_holds(repository,issue_number,blocking_issue,reason,cause,base_revision,cause_since) VALUES($1,11,3,'repository-not-ready','baseline-red',$2,clock_timestamp())`, f.repository, readinessBase('a')); err == nil {
		t.Fatal("a readiness hold with a blocker was accepted")
	}
}

// The release manager journals one comment per hold episode with a
// definitive cause, settled and renewed, and sends it under a write fence.
func TestReadinessFeedbackJournalOncePerHold(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	seed := func(issue int, cause string, since float64) {
		if _, err := f.admin.Pool.Exec(`INSERT INTO intake_lane_holds(repository,issue_number,blocking_issue,reason,cause,base_revision,held_since,observed_at,checking_since,cause_since)
 VALUES($1,$2,NULL,'repository-not-ready',$3,$4,`+minutesAgo(since)+`,clock_timestamp(),CASE WHEN $3='checking' THEN `+minutesAgo(since)+` END,`+minutesAgo(since)+`)`,
			f.repository, issue, cause, readinessBase('a')); err != nil {
			t.Fatal(err)
		}
	}
	seed(20, CauseCacheIncomplete, 40)
	seed(21, HoldCauseChecking, 5)
	seed(22, CauseBaselineRed, 1)
	candidates, err := f.sender.ReadinessFeedbackCandidates(ctx, f.repository)
	if err != nil || len(candidates) != 1 || candidates[0].IssueNumber != 20 || candidates[0].Cause != CauseCacheIncomplete {
		t.Fatal("candidates", candidates, err)
	}
	h := candidates[0]
	if ok, err := f.sender.RecordReadinessFeedback(ctx, h); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, _ := f.sender.RecordReadinessFeedback(ctx, h); ok {
		t.Fatal("recorded twice")
	}
	if again, _ := f.sender.ReadinessFeedbackCandidates(ctx, f.repository); len(again) != 0 {
		t.Fatal("a journaled hold is still a candidate")
	}
	begun, found, err := f.sender.BeginReadinessFeedback(ctx, f.repository)
	if err != nil || !found || begun.IssueNumber != 20 {
		t.Fatal(begun, found, err)
	}
	if live, err := f.sender.ReadinessFeedbackLive(ctx, begun); err != nil || !live {
		t.Fatal("fence", live, err)
	}
	if err := f.sender.FinishReadinessFeedback(ctx, begun, "sent", 77); err != nil {
		t.Fatal(err)
	}
	if err := f.sender.FinishReadinessFeedback(ctx, begun, "sent", 77); err == nil {
		t.Fatal("finished twice")
	}
	// A released hold's pending row is superseded, never sent late.
	if _, err := f.admin.Pool.Exec(`UPDATE intake_lane_holds SET held_since=`+minutesAgo(5)+`,cause_since=`+minutesAgo(5)+` WHERE repository=$1 AND issue_number=22`, f.repository); err != nil {
		t.Fatal(err)
	}
	c, _ := f.sender.ReadinessFeedbackCandidates(ctx, f.repository)
	if len(c) != 1 || c[0].IssueNumber != 22 {
		t.Fatal(c)
	}
	if ok, err := f.sender.RecordReadinessFeedback(ctx, c[0]); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, err := f.admin.Pool.Exec(`UPDATE intake_lane_holds SET released_at=clock_timestamp() WHERE repository=$1 AND issue_number=22`, f.repository); err != nil {
		t.Fatal(err)
	}
	if n, err := f.sender.SweepReadinessFeedback(ctx, f.repository); err != nil || n != 1 {
		t.Fatal("sweep", n, err)
	}
	if _, found, _ := f.sender.BeginReadinessFeedback(ctx, f.repository); found {
		t.Fatal("a superseded row was begun")
	}
	// A pending row whose hold no scan renewed within
	// ReadinessFeedbackRenewed is never begun; it is superseded, and the
	// hold is journaled again once a scan renews it.
	seed(23, CauseBaselineRed, 15)
	c, _ = f.sender.ReadinessFeedbackCandidates(ctx, f.repository)
	if len(c) != 1 || c[0].IssueNumber != 23 {
		t.Fatal(c)
	}
	if ok, err := f.sender.RecordReadinessFeedback(ctx, c[0]); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, err := f.admin.Pool.Exec(`UPDATE intake_lane_holds SET observed_at=`+minutesAgo(11)+` WHERE repository=$1 AND issue_number=23`, f.repository); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := f.sender.BeginReadinessFeedback(ctx, f.repository); found {
		t.Fatal("a row whose hold was not renewed was begun")
	}
	if n, err := f.sender.SweepReadinessFeedback(ctx, f.repository); err != nil || n != 1 {
		t.Fatal("sweep of a hold not renewed", n, err)
	}
	if _, err := f.admin.Pool.Exec(`UPDATE intake_lane_holds SET observed_at=clock_timestamp() WHERE repository=$1 AND issue_number=23`, f.repository); err != nil {
		t.Fatal(err)
	}
	if c, _ = f.sender.ReadinessFeedbackCandidates(ctx, f.repository); len(c) != 1 || c[0].IssueNumber != 23 {
		t.Fatal("a renewed hold is not a candidate again", c)
	}
	// The same cause coming back after the row was journaled (baseline-red,
	// then checking, then baseline-red again) starts a new cause period: the
	// row is superseded, and the hold is journaled again once the new period
	// settles.
	if ok, err := f.sender.RecordReadinessFeedback(ctx, c[0]); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, err := f.admin.Pool.Exec(`UPDATE intake_lane_holds SET cause_since=clock_timestamp() WHERE repository=$1 AND issue_number=23`, f.repository); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := f.sender.BeginReadinessFeedback(ctx, f.repository); found {
		t.Fatal("a row of an earlier cause period was begun")
	}
	if n, err := f.sender.SweepReadinessFeedback(ctx, f.repository); err != nil || n != 1 {
		t.Fatal("sweep of an earlier cause period", n, err)
	}
	if c, _ = f.sender.ReadinessFeedbackCandidates(ctx, f.repository); len(c) != 0 {
		t.Fatal("a new cause period is a candidate before it settled", c)
	}
	if _, err := f.admin.Pool.Exec(`UPDATE intake_lane_holds SET cause_since=`+minutesAgo(3)+` WHERE repository=$1 AND issue_number=23`, f.repository); err != nil {
		t.Fatal(err)
	}
	if c, _ = f.sender.ReadinessFeedbackCandidates(ctx, f.repository); len(c) != 1 || c[0].IssueNumber != 23 {
		t.Fatal("a settled new cause period is not a candidate", c)
	}
	// Neither the intake nor the worker can touch the journal.
	if _, err := f.intake.Pool.Exec(`SELECT count(*) FROM readiness_feedback`); err == nil {
		t.Fatal("the intake read the readiness feedback journal")
	}
	if _, err := f.sender.Pool.Exec(`DELETE FROM readiness_feedback`); err == nil {
		t.Fatal("the release manager deleted journal rows")
	}
}

// A record waiting for a retry after an infrastructure error (started_at
// set) is superseded by a newer request like an unclaimed one, so it never
// runs after the newer revision.
func TestReadinessRequestSupersedesARecordWaitingForARetry(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	f.request(readinessBase('a'))
	claim, _, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if recorded, _, err := f.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessError, Cause: CauseInfrastructure}); err != nil || recorded != ReadinessPending {
		t.Fatal(recorded, err)
	}
	f.request(readinessBase('b'))
	if state, _, _ := f.record(readinessBase('a')); state != ReadinessSuperseded {
		t.Fatal("a record waiting for a retry was not superseded", state)
	}
}

// A lapsed running record of an older base revision is never claimed again
// once a newer record exists, not even after the newer one finished: it is
// returned to pending as never claimed, and the next request supersedes it.
// The most recent earlier record with an effective result is reported for the gate to inherit.
func TestReadinessLapsedOlderRecordNeverRunsAfterANewerOne(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	f.request(readinessBase('a'))
	if _, _, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	f.request(readinessBase('b'))
	if _, err := f.admin.Pool.Exec(`UPDATE repository_readiness SET lease_until=clock_timestamp()-interval '1 second' WHERE repository=$1 AND base_revision=$2`, f.repository, readinessBase('a')); err != nil {
		t.Fatal(err)
	}
	claim, found, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if err != nil || !found || claim.BaseRevision != readinessBase('b') {
		t.Fatal(claim, found, err)
	}
	if state, _, attempts := f.record(readinessBase('a')); state != ReadinessPending || attempts != 0 {
		t.Fatal("the lapsed older record was not returned to pending", state, attempts)
	}
	if _, _, err := f.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessReady}); err != nil {
		t.Fatal(err)
	}
	if stale, found, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute); err != nil || found {
		t.Fatal("the stale older record ran after the newer one", stale, err)
	}
	head := f.request(readinessBase('b'))
	if state, _, _ := f.record(readinessBase('a')); state != ReadinessSuperseded || head.Previous != nil {
		t.Fatal("not superseded, or a previous record for the head itself", state, head.Previous)
	}
	next := f.request(readinessBase('c'))
	if next.Previous == nil || next.Previous.BaseRevision != readinessBase('b') || next.Previous.EffectiveResult != ReadinessReady || next.Previous.ReadyAt == nil {
		t.Fatal("previous finished record", next.Previous)
	}
}

// Readiness feedback settles from the first observation of the hold's
// current cause, and a cache-incomplete cause only once it outlasted an
// automatic re-check. A pending row superseded because the cause changed
// leaves room for the later definitive cause of the same hold, still at most
// one live comment per hold.
func TestReadinessFeedbackSettlesPerCauseAndAllowsALaterCause(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	hold := func(cause string) {
		t.Helper()
		if err := f.intake.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := HoldIssueNotReady(ctx, tx, f.repository, 30, cause, readinessBase('a'))
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	age := func(minutes float64) {
		t.Helper()
		if _, err := f.admin.Pool.Exec(`UPDATE intake_lane_holds SET cause_since=`+minutesAgo(minutes)+`,held_since=LEAST(held_since,`+minutesAgo(minutes)+`) WHERE repository=$1 AND issue_number=30`, f.repository); err != nil {
			t.Fatal(err)
		}
	}
	candidates := func() []ReadinessHold {
		t.Helper()
		c, err := f.sender.ReadinessFeedbackCandidates(ctx, f.repository)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	hold(CauseCacheIncomplete)
	age(10)
	if c := candidates(); len(c) != 0 {
		t.Fatal("cache-incomplete commented before its automatic re-check", c)
	}
	age(CacheRecheckAfter.Minutes() + 5)
	c := candidates()
	if len(c) != 1 || c[0].Cause != CauseCacheIncomplete {
		t.Fatal("cache-incomplete past its re-check", c)
	}
	if ok, err := f.sender.RecordReadinessFeedback(ctx, c[0]); err != nil || !ok {
		t.Fatal(ok, err)
	}
	// The cause changes before the send: the pending row is superseded and
	// the new cause settles from its own first observation.
	hold(CauseBaselineRed)
	if n, err := f.sender.SweepReadinessFeedback(ctx, f.repository); err != nil || n != 1 {
		t.Fatal("sweep", n, err)
	}
	if c := candidates(); len(c) != 0 {
		t.Fatal("the new cause did not settle from its first observation", c)
	}
	age(5)
	c = candidates()
	if len(c) != 1 || c[0].Cause != CauseBaselineRed {
		t.Fatal("a later definitive cause of the same hold", c)
	}
	if ok, err := f.sender.RecordReadinessFeedback(ctx, c[0]); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, _ := f.sender.RecordReadinessFeedback(ctx, c[0]); ok {
		t.Fatal("two live rows for one hold")
	}
	if c := candidates(); len(c) != 0 {
		t.Fatal("a hold with a live row is still a candidate", c)
	}
}

// The base branch moves back to a revision whose attempt yielded to a newer
// request (third audit, B2): the current base revision is requested again,
// the later revision's attempt runs to its end (it yields only to a
// revision first requested after it, fourth audit L1), and the current one
// is claimed next, never starved. The later revision is never its
// "previous" result to inherit: only revisions first requested before.
func TestReadinessCurrentBaseRevisionWinsAfterARevert(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	a, b := readinessBase('a'), readinessBase('b')
	f.request(a)
	claimA, _, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if err != nil || claimA.BaseRevision != a {
		t.Fatal(claimA, err)
	}
	f.request(b)
	if yielded, err := f.worker.YieldReadiness(ctx, claimA); err != nil || !yielded {
		t.Fatal("A did not yield to B", yielded, err)
	}
	claimB, found, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if err != nil || !found || claimB.BaseRevision != b {
		t.Fatal(claimB, found, err)
	}
	// The base branch moves back to A while B runs.
	f.request(a)
	if yielded, err := f.worker.YieldReadiness(ctx, claimB); err != nil || yielded {
		t.Fatal("B yielded to an earlier revision", yielded, err)
	}
	if _, _, err := f.worker.FinishReadiness(ctx, claimB, ReadinessOutcome{State: ReadinessReady}); err != nil {
		t.Fatal(err)
	}
	f.request(a)
	claim, found, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if err != nil || !found || claim.BaseRevision != a {
		t.Fatal("the current revision A was not claimed", claim, found, err)
	}
	// A revision first requested after the current one is never its
	// previous result, even when it finished ready.
	g := newReadinessFixture(t)
	g.request(a)
	g.request(b)
	cb, _, err := g.worker.ClaimReadiness(ctx, g.repository, 30*time.Minute)
	if err != nil || cb.BaseRevision != b {
		t.Fatal(cb, err)
	}
	if _, _, err := g.worker.FinishReadiness(ctx, cb, ReadinessOutcome{State: ReadinessReady}); err != nil {
		t.Fatal(err)
	}
	if back := g.request(a); back.State != ReadinessPending || back.Previous != nil {
		t.Fatal("a later revision became the previous result of the reverted one", back.State, back.Previous)
	}
}

// An operator re-check of an old revision while the current one is pending
// (third audit, B2) never starves the current revision: the re-check does not
// move the old revision ahead in the claim's order, so the current one is
// claimed, and the intake's next request supersedes the old one.
func TestReadinessRecheckOfAnOldRevisionDoesNotStarveTheCurrentOne(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	x, b := readinessBase('d'), readinessBase('e')
	f.request(x)
	cx, _, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.worker.FinishReadiness(ctx, cx, ReadinessOutcome{State: ReadinessReady}); err != nil {
		t.Fatal(err)
	}
	f.request(b)
	if _, err := RecheckReadiness(ctx, f.intake, f.repository, x, "operator", "old revision"); err != nil {
		t.Fatal(err)
	}
	claim, found, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if err != nil || !found || claim.BaseRevision != b {
		t.Fatal("the current revision was starved", claim, found, err)
	}
	f.request(b)
	if state, _, _ := f.record(x); state != ReadinessSuperseded {
		t.Fatal("the old re-check was not superseded", state)
	}
}

// A crash of the current revision's attempt does not let a re-checked
// earlier revision run ahead of it (fifth audit, L2): the lapsed attempt is
// claimed again.
func TestReadinessLapsedCurrentAttemptRunsBeforeARecheckedEarlierRevision(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	x, h := readinessBase('d'), readinessBase('e')
	f.request(x)
	cx, _, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.worker.FinishReadiness(ctx, cx, ReadinessOutcome{State: ReadinessReady}); err != nil {
		t.Fatal(err)
	}
	f.request(h)
	if ch, found, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute); err != nil || !found || ch.BaseRevision != h {
		t.Fatal(ch, found, err)
	}
	if _, err := RecheckReadiness(ctx, f.intake, f.repository, x, "operator", "old revision"); err != nil {
		t.Fatal(err)
	}
	// The current attempt's worker crashes: its lease lapses.
	if _, err := f.admin.Pool.Exec(`UPDATE repository_readiness SET lease_until=clock_timestamp()-interval '1 second' WHERE repository=$1 AND base_revision=$2`, f.repository, h); err != nil {
		t.Fatal(err)
	}
	claim, found, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if err != nil || !found || claim.BaseRevision != h || claim.Attempt != 2 {
		t.Fatal("a re-checked earlier revision ran ahead of the current one", claim, found, err)
	}
}

// A re-check applies to a revision the intake requested only (fifth audit,
// L1): a base revision without a record is refused and nothing is written.
func TestReadinessRecheckRefusesARevisionWithoutARecord(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	f.request(readinessBase('a'))
	if _, err := RecheckReadiness(ctx, f.intake, f.repository, readinessBase('b'), "operator", "never requested"); !errors.Is(err, ErrNoReadinessRecord) {
		t.Fatal("re-check of an unrequested revision", err)
	}
	var n int
	if err := f.admin.Pool.QueryRow(`SELECT count(*) FROM repository_readiness WHERE repository=$1`, f.repository).Scan(&n); err != nil || n != 1 {
		t.Fatal("a refused re-check wrote a record", n, err)
	}
}

// A cache-incomplete re-check whose attempts all end in an infrastructure
// error keeps cache-incomplete as its effective result and is re-checked by
// time again, within the same bound (fifth audit, M1): the hold never
// outlives the bound.
func TestReadinessCacheRecheckEndingInErrorIsRecheckedAgainWithinTheBound(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	base := readinessBase('c')
	age := func() {
		t.Helper()
		if _, err := f.admin.Pool.Exec(`UPDATE repository_readiness SET finished_at=clock_timestamp()-$2::bigint*interval '1 second' WHERE repository=$1`,
			f.repository, int64((CacheRecheckAfter+time.Minute)/time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	fail := func() {
		t.Helper()
		for attempt := 1; attempt <= ReadinessMaxAttempts; attempt++ {
			if _, err := f.admin.Pool.Exec(`UPDATE repository_readiness SET next_attempt_at=clock_timestamp() WHERE repository=$1`, f.repository); err != nil {
				t.Fatal(err)
			}
			claim, found, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
			if err != nil || !found {
				t.Fatal(attempt, found, err)
			}
			if _, _, err := f.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessError, Cause: CauseInfrastructure}); err != nil {
				t.Fatal(err)
			}
		}
	}
	f.request(base)
	claim, _, _ := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if _, _, err := f.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessNotReady, Cause: CauseCacheIncomplete}); err != nil {
		t.Fatal(err)
	}
	for recheck := 1; recheck <= MaxCacheRechecks; recheck++ {
		age()
		if r := f.request(base); r.State != ReadinessPending || r.EffectiveResult != CauseCacheIncomplete {
			t.Fatal("not re-checked", recheck, r.State, r.EffectiveResult)
		}
		fail()
		if r := f.request(base); r.State != ReadinessError || r.EffectiveResult != CauseCacheIncomplete {
			t.Fatal("error after the cache re-check", recheck, r.State, r.EffectiveResult)
		}
	}
	age()
	if r := f.request(base); r.State != ReadinessError || r.EffectiveResult != CauseCacheIncomplete {
		t.Fatal("re-checked past MaxCacheRechecks", r.State, r.EffectiveResult)
	}
	// An error with no not-ready result is never re-checked by time.
	g := newReadinessFixture(t)
	g.request(base)
	for attempt := 1; attempt <= ReadinessMaxAttempts; attempt++ {
		if _, err := g.admin.Pool.Exec(`UPDATE repository_readiness SET next_attempt_at=clock_timestamp() WHERE repository=$1`, g.repository); err != nil {
			t.Fatal(err)
		}
		claim, _, err := g.worker.ClaimReadiness(ctx, g.repository, 30*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := g.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessError, Cause: CauseInfrastructure}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.admin.Pool.Exec(`UPDATE repository_readiness SET finished_at=clock_timestamp()-interval '10 hours' WHERE repository=$1`, g.repository); err != nil {
		t.Fatal(err)
	}
	if r := g.request(base); r.State != ReadinessError || r.EffectiveResult != CauseInfrastructure {
		t.Fatal("an infrastructure error was re-checked by time", r.State, r.EffectiveResult)
	}
}

// A running attempt of the current revision never yields to an operator
// re-check of an earlier revision (fourth audit, L1): the re-check is
// superseded by the intake's next request instead.
func TestReadinessRecheckOfAnOldRevisionNeverPreemptsTheRunningCurrentOne(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	x, b := readinessBase('d'), readinessBase('e')
	f.request(x)
	cx, _, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.worker.FinishReadiness(ctx, cx, ReadinessOutcome{State: ReadinessReady}); err != nil {
		t.Fatal(err)
	}
	f.request(b)
	claimB, found, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if err != nil || !found || claimB.BaseRevision != b {
		t.Fatal(claimB, found, err)
	}
	if _, err := RecheckReadiness(ctx, f.intake, f.repository, x, "operator", "old revision"); err != nil {
		t.Fatal(err)
	}
	if yielded, err := f.worker.YieldReadiness(ctx, claimB); err != nil || yielded {
		t.Fatal("the running current revision yielded to a re-check of an earlier one", yielded, err)
	}
	f.request(b)
	if state, _, _ := f.record(x); state != ReadinessSuperseded {
		t.Fatal("the old re-check was not superseded", state)
	}
	if recorded, _, err := f.worker.FinishReadiness(ctx, claimB, ReadinessOutcome{State: ReadinessReady}); err != nil || recorded != ReadinessReady {
		t.Fatal(recorded, err)
	}
}

// The effective result is written only by a recorded result: both re-check
// paths keep it, a supersede keeps it, and an error keeps an earlier
// not-ready cause (fourth audit, M1) but is infrastructure otherwise. The
// next revision's previous record is the superseded re-check (fourth
// audit, H1).
func TestReadinessEffectiveResultSurvivesRechecksSupersedesAndErrors(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	base := readinessBase('f')
	f.request(base)
	claim, _, _ := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if _, _, err := f.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessNotReady, Cause: CauseCacheIncomplete}); err != nil {
		t.Fatal(err)
	}
	if r := f.request(base); r.EffectiveResult != CauseCacheIncomplete {
		t.Fatal("effective result before a re-check", r.EffectiveResult)
	}
	if _, err := f.admin.Pool.Exec(`UPDATE repository_readiness SET finished_at=clock_timestamp()-interval '31 minutes' WHERE repository=$1`, f.repository); err != nil {
		t.Fatal(err)
	}
	if r := f.request(base); r.State != ReadinessPending || r.EffectiveResult != CauseCacheIncomplete {
		t.Fatal("automatic re-check", r.State, r.EffectiveResult)
	}
	claim, _, _ = f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if _, _, err := f.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessNotReady, Cause: CauseBaselineRed}); err != nil {
		t.Fatal(err)
	}
	if _, err := RecheckReadiness(ctx, f.intake, f.repository, base, "operator", "fixed"); err != nil {
		t.Fatal(err)
	}
	if r := f.request(base); r.State != ReadinessPending || r.EffectiveResult != CauseBaselineRed {
		t.Fatal("operator re-check", r.State, r.EffectiveResult)
	}
	// Every attempt of the re-check ends in an infrastructure error.
	for attempt := 1; attempt <= ReadinessMaxAttempts; attempt++ {
		if _, err := f.admin.Pool.Exec(`UPDATE repository_readiness SET next_attempt_at=clock_timestamp() WHERE repository=$1`, f.repository); err != nil {
			t.Fatal(err)
		}
		claim, found, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
		if err != nil || !found {
			t.Fatal(attempt, found, err)
		}
		if _, _, err := f.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessError, Cause: CauseInfrastructure}); err != nil {
			t.Fatal(err)
		}
	}
	if r := f.request(base); r.State != ReadinessError || r.EffectiveResult != CauseBaselineRed {
		t.Fatal("an error after a red result", r.State, r.EffectiveResult)
	}
	// Re-checked again, then superseded by a new base revision before it
	// finished: the next revision's previous record is the red one.
	if _, err := RecheckReadiness(ctx, f.intake, f.repository, base, "operator", "again"); err != nil {
		t.Fatal(err)
	}
	next := f.request(readinessBase('9'))
	if state, _, _ := f.record(base); state != ReadinessSuperseded || next.Previous == nil || next.Previous.BaseRevision != base ||
		next.Previous.EffectiveResult != CauseBaselineRed || next.Previous.ReadyAt != nil {
		t.Fatal("previous across a superseded re-check", state, next.Previous)
	}
	// An error with no earlier not-ready result is infrastructure.
	g := newReadinessFixture(t)
	g.request(base)
	for attempt := 1; attempt <= ReadinessMaxAttempts; attempt++ {
		if _, err := g.admin.Pool.Exec(`UPDATE repository_readiness SET next_attempt_at=clock_timestamp() WHERE repository=$1`, g.repository); err != nil {
			t.Fatal(err)
		}
		claim, _, err := g.worker.ClaimReadiness(ctx, g.repository, 30*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := g.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessError, Cause: CauseInfrastructure}); err != nil {
			t.Fatal(err)
		}
	}
	if r := g.request(base); r.State != ReadinessError || r.EffectiveResult != CauseInfrastructure {
		t.Fatal("an error with no earlier result", r.State, r.EffectiveResult)
	}
	// The schema refuses an effective result that contradicts the state.
	if _, err := g.admin.Pool.Exec(`UPDATE repository_readiness SET effective_result='ready' WHERE repository=$1`, g.repository); err == nil {
		t.Fatal("an error record accepted a ready effective result")
	}
}

// recheck-readiness without a revision never targets a superseded record
// (sixth audit, L-a): after the base branch moves back to a revision, the
// later revision it superseded is not the latest record.
func TestReadinessLatestIsNeverASupersededRecord(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	x, n := readinessBase('a'), readinessBase('c')
	f.request(x)
	claim, found, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if err != nil || !found || claim.BaseRevision != x {
		t.Fatal(claim, found, err)
	}
	if _, _, err := f.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessReady}); err != nil {
		t.Fatal(err)
	}
	f.request(n)
	f.request(x)
	if state, _, _ := f.record(n); state != ReadinessSuperseded {
		t.Fatal("not superseded", state)
	}
	latest, found, err := LatestReadiness(ctx, f.intake, f.repository)
	if err != nil || !found || latest.BaseRevision != x || latest.State != ReadinessReady {
		t.Fatal("the latest record is a superseded one", latest.BaseRevision, latest.State, found, err)
	}
}

// An intake observation may predate a successful worker re-check. A stale
// request must neither requeue that revision nor consume another re-check.
func TestReadinessReadyBetweenObservationAndRequest(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	base := readinessBase('c')
	f.request(base)
	finish := func(o ReadinessOutcome) {
		t.Helper()
		claim, ok, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		if _, _, err := f.worker.FinishReadiness(ctx, claim, o); err != nil {
			t.Fatal(err)
		}
	}
	finish(ReadinessOutcome{State: ReadinessNotReady, Cause: CauseCacheIncomplete})
	age := func() {
		t.Helper()
		if _, err := f.admin.Pool.Exec(`UPDATE repository_readiness SET finished_at=clock_timestamp()-interval '31 minutes' WHERE repository=$1 AND base_revision=$2`, f.repository, base); err != nil {
			t.Fatal(err)
		}
	}
	age()
	observed, ok, err := LatestReadiness(ctx, f.intake, f.repository)
	if err != nil || !ok || observed.EffectiveResult != CauseCacheIncomplete {
		t.Fatal(ok, err, observed)
	}
	if f.request(base).State != ReadinessPending {
		t.Fatal("expected automatic re-check")
	}
	finish(ReadinessOutcome{State: ReadinessReady})
	age()
	r, err := RequestBaseReadiness(ctx, f.intake, f.repository, observed.BaseRevision)
	if err != nil || r.State != ReadinessReady || r.EffectiveResult != ReadinessReady {
		t.Fatal(r, err)
	}
	var count int
	if err := f.admin.Pool.QueryRow(`SELECT auto_rechecks FROM repository_readiness WHERE repository=$1 AND base_revision=$2`, f.repository, base).Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
}

// The worker's fill coordination (issue #1511): an attempt deferred while
// the CI cache fill runs returns to pending, not counted, due after the
// delay and still claimed for the gate; a cache-incomplete result is
// re-checked once the fill completes after the attempt that recorded it,
// exactly once per completion, and only for the repository's current
// record. Another result, or one recorded after the completion, is never
// re-checked.
func TestReadinessFillDeferralAndRecheckAfterFill(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	base := readinessBase('f')
	f.request(base)
	claim, found, err := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if err != nil || !found || claim.Attempt != 1 {
		t.Fatal(claim, found, err)
	}
	if deferred, err := f.worker.DeferReadiness(ctx, claim, time.Minute); err != nil || !deferred {
		t.Fatal("defer", deferred, err)
	}
	var started sql.NullTime
	var due bool
	if err := f.admin.Pool.QueryRow(`SELECT started_at,next_attempt_at>clock_timestamp()+interval '30 seconds' FROM repository_readiness WHERE repository=$1 AND base_revision=$2`,
		f.repository, base).Scan(&started, &due); err != nil || !started.Valid || !due {
		t.Fatal("the deferral cleared the claim or is due at once", started, due, err)
	}
	if state, _, attempts := f.record(base); state != ReadinessPending || attempts != 0 {
		t.Fatal("deferred", state, attempts)
	}
	if deferred, err := f.worker.DeferReadiness(ctx, claim, time.Minute); err != nil || deferred {
		t.Fatal("a lost lease was deferred", deferred, err)
	}
	// An expired lease is never deferred: no attempt is refunded and the
	// lapsed record stays claimable at once.
	g := newReadinessFixture(t)
	g.request(base)
	expired, found, err := g.worker.ClaimReadiness(ctx, g.repository, 30*time.Minute)
	if err != nil || !found {
		t.Fatal(expired, found, err)
	}
	if _, err := g.admin.Pool.Exec(`UPDATE repository_readiness SET lease_until=clock_timestamp()-interval '1 second' WHERE repository=$1`, g.repository); err != nil {
		t.Fatal(err)
	}
	if deferred, err := g.worker.DeferReadiness(ctx, expired, time.Minute); err != nil || deferred {
		t.Fatal("an expired lease was deferred", deferred, err)
	}
	var lease sql.NullTime
	var next bool
	if err := g.admin.Pool.QueryRow(`SELECT lease_until,next_attempt_at<=clock_timestamp() FROM repository_readiness WHERE repository=$1`, g.repository).Scan(&lease, &next); err != nil || !lease.Valid || !next {
		t.Fatal("the expired deferral changed the record", lease, next, err)
	}
	if state, _, attempts := g.record(base); state != ReadinessRunning || attempts != 1 {
		t.Fatal("the expired deferral changed the record", state, attempts)
	}
	if _, found, _ := f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute); found {
		t.Fatal("a deferred record was claimed before its delay")
	}
	if _, err := f.admin.Pool.Exec(`UPDATE repository_readiness SET next_attempt_at=clock_timestamp() WHERE repository=$1`, f.repository); err != nil {
		t.Fatal(err)
	}
	claim, found, err = f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if err != nil || !found || claim.Attempt != 1 {
		t.Fatal("the deferral was counted", claim, found, err)
	}
	if _, _, err := f.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessNotReady, Cause: CauseCacheIncomplete}); err != nil {
		t.Fatal(err)
	}
	// The attempt started a minute ago; the fill completed since.
	if _, err := f.admin.Pool.Exec(`UPDATE repository_readiness SET started_at=started_at-interval '1 minute' WHERE repository=$1`, f.repository); err != nil {
		t.Fatal(err)
	}
	attempt, found, err := f.worker.CacheIncompleteReadiness(ctx, f.repository, 3*time.Hour)
	if err != nil || !found || attempt.BaseRevision != base || attempt.StartedAt.IsZero() || attempt.FinishedAt.Before(attempt.StartedAt) {
		t.Fatal("cache-incomplete", attempt, found, err)
	}
	// A fill that completed before the attempt started re-checks nothing.
	if rechecked, err := f.worker.RecheckReadinessAfterFill(ctx, f.repository, base, attempt.StartedAt.Add(-time.Second)); err != nil || rechecked {
		t.Fatal("re-checked for an earlier fill", rechecked, err)
	}
	completed := attempt.StartedAt.Add(30 * time.Second)
	if rechecked, err := f.worker.RecheckReadinessAfterFill(ctx, f.repository, base, completed); err != nil || !rechecked {
		t.Fatal("not re-checked after the fill", rechecked, err)
	}
	if state, cause, attempts := f.record(base); state != ReadinessPending || cause != "" || attempts != 0 {
		t.Fatal("re-check", state, cause, attempts)
	}
	if r := f.request(base); r.EffectiveResult != CauseCacheIncomplete {
		t.Fatal("the re-check dropped the effective result", r)
	}
	if rechecked, _ := f.worker.RecheckReadinessAfterFill(ctx, f.repository, base, completed); rechecked {
		t.Fatal("a pending record was re-checked again")
	}
	if _, found, _ := f.worker.CacheIncompleteReadiness(ctx, f.repository, 3*time.Hour); found {
		t.Fatal("a pending record is not a cache-incomplete result")
	}
	claim, found, err = f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if err != nil || !found {
		t.Fatal(claim, found, err)
	}
	if _, _, err := f.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessNotReady, Cause: CauseCacheIncomplete}); err != nil {
		t.Fatal(err)
	}
	// The same completion never re-checks the re-check's result.
	if rechecked, err := f.worker.RecheckReadinessAfterFill(ctx, f.repository, base, completed); err != nil || rechecked {
		t.Fatal("re-checked twice for one fill completion", rechecked, err)
	}
	// An error that kept cache-incomplete is re-checked for a later
	// completion; a result older than the window is not read.
	if _, err := f.admin.Pool.Exec(`UPDATE repository_readiness SET state='error',cause='infrastructure' WHERE repository=$1 AND base_revision=$2`, f.repository, base); err != nil {
		t.Fatal(err)
	}
	if rechecked, err := f.worker.RecheckReadinessAfterFill(ctx, f.repository, base, time.Now().Add(time.Hour)); err != nil || !rechecked {
		t.Fatal("an error that kept cache-incomplete was not re-checked", rechecked, err)
	}
	claim, _, _ = f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if _, _, err := f.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessNotReady, Cause: CauseCacheIncomplete}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.Pool.Exec(`UPDATE repository_readiness SET finished_at=clock_timestamp()-interval '4 hours' WHERE repository=$1`, f.repository); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := f.worker.CacheIncompleteReadiness(ctx, f.repository, 3*time.Hour); found {
		t.Fatal("a result older than the window was read")
	}
	// Only the current record is re-checked, and only a cache-incomplete one.
	other := readinessBase('e')
	f.request(other)
	if rechecked, _ := f.worker.RecheckReadinessAfterFill(ctx, f.repository, base, time.Now().Add(2*time.Hour)); rechecked {
		t.Fatal("an earlier revision was re-checked")
	}
	claim, _, _ = f.worker.ClaimReadiness(ctx, f.repository, 30*time.Minute)
	if _, _, err := f.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessNotReady, Cause: CauseBaselineRed}); err != nil {
		t.Fatal(err)
	}
	if rechecked, _ := f.worker.RecheckReadinessAfterFill(ctx, f.repository, other, time.Now().Add(time.Hour)); rechecked {
		t.Fatal("a red baseline was re-checked after a fill")
	}
	if _, found, _ := f.worker.CacheIncompleteReadiness(ctx, f.repository, 3*time.Hour); found {
		t.Fatal("a red baseline read as cache-incomplete")
	}
	// The intake never runs the worker's fill coordination.
	if _, _, err := f.intake.CacheIncompleteReadiness(ctx, f.repository, 3*time.Hour); err == nil {
		t.Fatal("the intake read the worker's fill coordination")
	}
}
