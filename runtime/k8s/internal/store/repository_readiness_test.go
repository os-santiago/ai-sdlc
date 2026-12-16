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
	recorded, err := f.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessError, Cause: CauseInfrastructure, Runs: []ReadinessRun{{Pipeline: "maven-build-test", Module: "rest-heroes", Run: 1, State: "error"}}})
	if err != nil || recorded != ReadinessPending {
		t.Fatal("retry", recorded, err)
	}
	if _, err := f.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessReady}); err == nil {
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
		recorded, err = f.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessError, Cause: CauseInfrastructure})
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
	flaky := []string{"io.example.FlakyTest.sometimes"}
	if recorded, err = f.worker.FinishReadiness(ctx, claim, ReadinessOutcome{State: ReadinessNotReady, Cause: CauseBaselineFlaky, FlakyTests: flaky, FailingTests: 1}); err != nil || recorded != ReadinessNotReady {
		t.Fatal(recorded, err)
	}
	latest, found, err := LatestReadiness(ctx, f.intake, f.repository)
	if err != nil || !found || latest.Cause != CauseBaselineFlaky || len(latest.FlakyTests) != 1 || latest.FlakyTests[0] != flaky[0] || latest.FailingTests != 1 {
		t.Fatal(latest, found, err)
	}
	// An outcome outside the closed sets is refused.
	for _, o := range []ReadinessOutcome{{State: ReadinessNotReady, Cause: "other"}, {State: ReadinessReady, Cause: CauseBaselineRed}, {State: ReadinessNotReady, Cause: CauseBaselineFlaky, FlakyTests: []string{"a b"}}} {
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
	if _, err := f.admin.Pool.Exec(`INSERT INTO intake_lane_holds(repository,issue_number,blocking_issue,reason,cause,base_revision) VALUES($1,11,3,'repository-not-ready','baseline-red',$2)`, f.repository, readinessBase('a')); err == nil {
		t.Fatal("a readiness hold with a blocker was accepted")
	}
}

// The release manager journals one comment per hold episode with a
// definitive cause, settled and renewed, and sends it under a write fence.
func TestReadinessFeedbackJournalOncePerHold(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	seed := func(issue int, cause string, since float64) {
		if _, err := f.admin.Pool.Exec(`INSERT INTO intake_lane_holds(repository,issue_number,blocking_issue,reason,cause,base_revision,held_since,observed_at) VALUES($1,$2,NULL,'repository-not-ready',$3,$4,`+minutesAgo(since)+`,clock_timestamp())`,
			f.repository, issue, cause, readinessBase('a')); err != nil {
			t.Fatal(err)
		}
	}
	seed(20, CauseCacheIncomplete, 5)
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
	if _, err := f.admin.Pool.Exec(`UPDATE intake_lane_holds SET held_since=`+minutesAgo(5)+` WHERE repository=$1 AND issue_number=22`, f.repository); err != nil {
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
	// Neither the intake nor the worker can touch the journal.
	if _, err := f.intake.Pool.Exec(`SELECT count(*) FROM readiness_feedback`); err == nil {
		t.Fatal("the intake read the readiness feedback journal")
	}
	if _, err := f.sender.Pool.Exec(`DELETE FROM readiness_feedback`); err == nil {
		t.Fatal("the release manager deleted journal rows")
	}
}
