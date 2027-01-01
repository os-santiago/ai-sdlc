package intake

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/forge"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// The gate's decision is pure: it reads the row, whether the gate applies,
// admission's acceptance, the policy revision and the database clock. A
// fake clock walks every bound, including the exact instant of expiry and
// of a lapsed lease (both release).
func TestDispositionDecisionTable(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	authority := strings.Repeat("a", 64)
	lease := t0.Add(10 * time.Minute)
	row := func(state, verdict string) store.Disposition {
		d := store.Disposition{State: state, Verdict: verdict, AuthorityRevision: authority, RequestedAt: t0, ExpiresAt: t0.Add(store.DispositionBound)}
		if state == store.DispositionRunning {
			d.LeaseUntil = &lease
		}
		return d
	}
	cases := []struct {
		name   string
		in     dispositionInput
		action dispositionAction
		reason string
	}{
		{"no row, not applicable", dispositionInput{Applies: false, Accepted: true}, dispositionPass, ""},
		{"no row, admission undecided", dispositionInput{Applies: true}, dispositionWait, ""},
		{"no row, admission accepted", dispositionInput{Applies: true, Accepted: true}, dispositionRequest, ""},
		{"pending in time", dispositionInput{Found: true, Row: row(store.DispositionPending, ""), Applies: true, Now: t0.Add(59 * time.Minute)}, dispositionHoldPending, ""},
		{"pending at expiry", dispositionInput{Found: true, Row: row(store.DispositionPending, ""), Applies: true, Now: t0.Add(store.DispositionBound)}, dispositionRelease, store.ReleaseDispositionExpired},
		{"running in lease", dispositionInput{Found: true, Row: row(store.DispositionRunning, ""), Applies: true, Now: lease.Add(-time.Second)}, dispositionHoldPending, ""},
		{"running at lease end", dispositionInput{Found: true, Row: row(store.DispositionRunning, ""), Applies: true, Now: lease}, dispositionRelease, store.ReleaseDispositionExpired},
		{"running without lease", dispositionInput{Found: true, Row: store.Disposition{State: store.DispositionRunning, AuthorityRevision: authority, ExpiresAt: t0.Add(time.Hour)}, Applies: true, Now: t0}, dispositionRelease, store.ReleaseDispositionExpired},
		{"running past expiry", dispositionInput{Found: true, Row: row(store.DispositionRunning, ""), Applies: true, Now: t0.Add(store.DispositionBound)}, dispositionRelease, store.ReleaseDispositionExpired},
		{"decided not affected", dispositionInput{Found: true, Row: row(store.DispositionDecided, store.VerdictNotAffected), Applies: true, Now: t0.Add(2 * time.Hour)}, dispositionSettle, ""},
		{"decided affected", dispositionInput{Found: true, Row: row(store.DispositionDecided, store.VerdictAffected), Applies: true, Now: t0}, dispositionRelease, store.VerdictAffected},
		{"decided undetermined", dispositionInput{Found: true, Row: row(store.DispositionDecided, store.VerdictUndetermined), Applies: true, Now: t0}, dispositionRelease, store.VerdictUndetermined},
		{"open row, gate off", dispositionInput{Found: true, Row: row(store.DispositionPending, ""), Applies: false, Now: t0}, dispositionRelease, store.ReleaseDisabled},
		{"decided row, gate off", dispositionInput{Found: true, Row: row(store.DispositionDecided, store.VerdictNotAffected), Applies: false, Now: t0}, dispositionRelease, store.ReleaseDisabled},
		{"open row, policy changed", dispositionInput{Found: true, Row: row(store.DispositionRunning, ""), Applies: true, Authority: strings.Repeat("b", 64), Now: t0}, dispositionRelease, store.ReleasePolicyChanged},
		{"terminal, gate on", dispositionInput{Found: true, Row: row(store.DispositionNotAffected, store.VerdictNotAffected), Applies: true, Now: t0}, dispositionHoldTerminal, ""},
		{"terminal, gate off", dispositionInput{Found: true, Row: row(store.DispositionNotAffected, store.VerdictNotAffected), Applies: false, Now: t0.Add(48 * time.Hour)}, dispositionPass, ""},
		{"terminal, not authorized", dispositionInput{Found: true, Row: row(store.DispositionNotAffected, store.VerdictNotAffected), Applies: false, Refused: true, Now: t0}, dispositionPass, ""},
		{"open row, refused", dispositionInput{Found: true, Row: row(store.DispositionPending, ""), Refused: true, Now: t0}, dispositionRelease, store.ReleaseUnauthorized},
		{"running row, refused", dispositionInput{Found: true, Row: row(store.DispositionRunning, ""), Refused: true, Now: t0}, dispositionRelease, store.ReleaseUnauthorized},
		{"decided row, refused", dispositionInput{Found: true, Row: row(store.DispositionDecided, store.VerdictNotAffected), Refused: true, Now: t0}, dispositionRelease, store.ReleaseUnauthorized},
		{"no row, refused", dispositionInput{Refused: true, Accepted: true}, dispositionPass, ""},
		{"terminal, policy changed", dispositionInput{Found: true, Row: row(store.DispositionNotAffected, store.VerdictNotAffected), Applies: true, Authority: strings.Repeat("b", 64), Now: t0}, dispositionHoldTerminal, ""},
		{"to generation", dispositionInput{Found: true, Row: row(store.DispositionToGeneration, ""), Applies: true, Now: t0}, dispositionPass, ""},
		{"unknown state", dispositionInput{Found: true, Row: row("bogus", ""), Applies: true, Now: t0}, dispositionPass, ""},
	}
	for _, c := range cases {
		if c.in.Authority == "" {
			c.in.Authority = authority
		}
		action, reason := decideDisposition(c.in)
		if action != c.action || reason != c.reason {
			t.Errorf("%s: got %d %q, want %d %q", c.name, action, reason, c.action, c.reason)
		}
	}
}

// The tests below run the gate against a migrated disposable PostgreSQL
// through the provisioned intake role, so they exercise migration 0102's
// policies, the intake's column grants, the gate and the scan together.
// The worker's verdict is written as the bootstrap owner, exactly as
// store.DecideDisposition leaves it.

// emptyDispositions empties the disposition record between tests through
// its TRUNCATE guards (migration 0103), which refuse a plain TRUNCATE.
const emptyDispositions = `ALTER TABLE disposition_feedback DISABLE TRIGGER disposition_feedback_no_truncate;
ALTER TABLE dependency_dispositions DISABLE TRIGGER dependency_disposition_no_truncate;
TRUNCATE disposition_feedback, dependency_dispositions;
ALTER TABLE dependency_dispositions ENABLE TRIGGER dependency_disposition_no_truncate;
ALTER TABLE disposition_feedback ENABLE TRIGGER disposition_feedback_no_truncate;`

// advisoryBody is a dependency advisory body: one visible reported finding
// (reportsFinding).
const advisoryBody = "Dependency advisory fixture\n\n> rest-villains: CVE-2022-22965 critical, package org.springframework:spring-beans, fixed in 5.3.18.\n"

// dispositionSetup turns the gate on; the lane source's authorship reads
// authorize every advisory body by default.
func dispositionSetup(t *testing.T, numbers ...int) laneFixture {
	t.Helper()
	f := laneSetup(t, numbers...)
	truncate := func() error {
		_, err := f.admin.Pool.Exec(emptyDispositions)
		return err
	}
	if err := truncate(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = truncate() })
	f.poller.Dispositions = true
	return f
}

func (f laneFixture) advisory(issue int) {
	i := f.lanes.issues[issue]
	i.Body = advisoryBody
	f.lanes.issues[issue] = i
}

// disposition returns the issue's live row: state, verdict, release reason
// and request ("" when it has none).
func (f laneFixture) disposition(t *testing.T, issue int) (state, verdict, release string, request int) {
	t.Helper()
	err := f.admin.Pool.QueryRow(`SELECT state,verdict,release_reason,request FROM dependency_dispositions WHERE repository=$1 AND issue_number=$2 AND state<>'superseded'
 ORDER BY requested_at DESC LIMIT 1`, f.poller.Config.Repository, issue).Scan(&state, &verdict, &release, &request)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return
}

// workerDecides writes the worker's verdict on the issue's pending row the
// way the worker does: a claim under a live lease, then the decision under
// it (both through migration 0102's transition trigger).
func (f laneFixture) workerDecides(t *testing.T, issue int, verdict, reason string) {
	t.Helper()
	f.exec(t, `UPDATE dependency_dispositions SET state='running',nonce='0123456789abcdef',started_at=clock_timestamp(),lease_token='00000000-0000-0000-0000-000000000000',
 lease_until=LEAST(expires_at,clock_timestamp()+interval '10 minutes') WHERE repository=$1 AND issue_number=$2 AND state='pending'`, f.poller.Config.Repository, issue)
	f.exec(t, `UPDATE dependency_dispositions SET state='decided',verdict=$3,reason=$4,decided_at=clock_timestamp(),lease_token=NULL,lease_until=NULL,
 pipeline_run='ai-sdlc-disposition-fixture',summary='{"outcome":"x"}' WHERE repository=$1 AND issue_number=$2 AND state='running'`,
		f.poller.Config.Repository, issue, verdict, reason)
}

// seedPast writes a state no component can reach in a test's time (a bound or
// a lease already past) with triggers off: the transition trigger refuses
// a moved deadline or a lapsed claim, by design.
func (f laneFixture) seedPast(t *testing.T, statement string) {
	t.Helper()
	tx, err := f.admin.Pool.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`SET LOCAL session_replication_role = replica`); err == nil {
		if _, err = tx.Exec(statement); err == nil {
			err = tx.Commit()
		}
	}
	if err != nil {
		t.Fatal(err)
	}
}

func (f laneFixture) feedbackIntents(t *testing.T, issue int) int {
	t.Helper()
	var n int
	if err := f.admin.Pool.QueryRow(`SELECT count(*) FROM disposition_feedback WHERE repository=$1 AND issue_number=$2 AND state='pending' AND template=$3`,
		f.poller.Config.Repository, issue, store.DispositionFeedbackTemplate).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f laneFixture) executionRequests(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.admin.Pool.QueryRow(`SELECT count(*) FROM execution_requests`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// An authorized advisory is held pending and recorded admission-only; its
// row is requested only once admission accepted the held revision; a
// not_affected verdict ends it at intake in one transaction (terminal row,
// terminal hold, one comment intent) and it is never recorded for
// dispatch, so no execution request can ever exist for it. Later scans
// keep it held and record no second intent.
func TestDispositionNotAffectedEndsAtIntakeWithoutExecution(t *testing.T) {
	f := dispositionSetup(t, 300)
	f.advisory(300)
	first := f.scan(t)
	if first.Recorded != 0 || len(first.Holds) != 1 || first.Holds[0] != (Hold{Issue: 300, Reason: store.LaneHoldDispositionPending, Base: f.lanes.main, Fresh: true}) {
		t.Fatalf("first scan %+v", first)
	}
	if state, _, _, _ := f.disposition(t, 300); state != "" {
		t.Fatal("a row was requested before admission accepted the revision", state)
	}
	if _, queued := f.admissionOnly(t, 300); !queued {
		t.Fatal("the held advisory was not recorded for admission")
	}
	f.scan(t)
	if state, _, _, _ := f.disposition(t, 300); state != "" {
		t.Fatal("a row was requested while admission was undecided", state)
	}
	f.decide(t, 300, "accepted")
	f.scan(t)
	if state, _, _, request := f.disposition(t, 300); state != store.DispositionPending || request != 1 {
		t.Fatal("the accepted advisory was not requested", state, request)
	}
	// Complete scans while the worker runs renew the open row; none
	// supersedes it as unobserved.
	for range 2 {
		if pending := f.scan(t); pending.DispositionsSuperseded != 0 || len(pending.Holds) != 1 {
			t.Fatalf("pending scan %+v", pending)
		}
	}
	if state, _, _, _ := f.disposition(t, 300); state != store.DispositionPending {
		t.Fatal("an observed pending row was superseded", state)
	}
	f.workerDecides(t, 300, store.VerdictNotAffected, "")
	settled := f.scan(t)
	if settled.Recorded != 0 || len(settled.Dispositions) != 1 || settled.Dispositions[0] != (DispositionRelease{Issue: 300, Reason: store.DispositionNotAffected}) ||
		len(settled.Holds) != 1 || settled.Holds[0].Reason != store.LaneHoldNotAffected || settled.Holds[0].Fresh {
		t.Fatalf("settle %+v", settled)
	}
	if state, verdict, _, _ := f.disposition(t, 300); state != store.DispositionNotAffected || verdict != store.VerdictNotAffected {
		t.Fatal("row not terminal", state, verdict)
	}
	if reason, _, _ := f.readinessHold(t, 300); reason != store.LaneHoldNotAffected || f.feedbackIntents(t, 300) != 1 {
		t.Fatal("hold or intent not recorded with the terminal row", reason)
	}
	for range 2 {
		again := f.scan(t)
		if again.Recorded != 0 || len(again.Dispositions) != 0 || len(again.Holds) != 1 || again.Holds[0].Reason != store.LaneHoldNotAffected || again.Held != 1 {
			t.Fatalf("terminal hold not kept %+v", again)
		}
	}
	if records, events := f.dispatchCounts(t); records != 0 || events != 0 || f.executionRequests(t) != 0 || f.feedbackIntents(t, 300) != 1 {
		t.Fatal("a not-affected issue reached dispatch", records, events)
	}
}

// A terminal not-affected hold is never a lane blocker, and neither is a
// pending one: another eligible issue of the repository is recorded while
// one is held either way.
func TestDispositionHoldsNeverBlockTheLane(t *testing.T) {
	f := dispositionSetup(t, 310, 311)
	f.advisory(310)
	f.scan(t)
	if reason, _, _ := f.readinessHold(t, 310); reason != store.LaneHoldDispositionPending || f.recorded(t, 311) != f.lanes.main {
		t.Fatal("a pending disposition blocked the lane", reason)
	}
	f.decide(t, 310, "accepted")
	f.scan(t)
	f.workerDecides(t, 310, store.VerdictNotAffected, "")
	f.scan(t)
	// A later issue arrives while 310 is terminally held and 311's lane is
	// over (planned, no work item): it is recorded too.
	f.planned(t, 311)
	f.lanes.issues[312] = f.lanes.issues[311]
	i := f.lanes.issues[312]
	i.ID, i.Number = 1312, 312
	f.lanes.issues[312] = i
	later := f.scan(t)
	if reason, _, _ := f.readinessHold(t, 310); reason != store.LaneHoldNotAffected || f.recorded(t, 312) != f.lanes.main || later.Recorded != 1 {
		t.Fatalf("a terminal disposition hold blocked the lane %+v", later)
	}
}

// Any other verdict releases the issue to generation with the verdict as
// reason in the transaction that records its eligible revision, and ends
// the hold there.
func TestDispositionAffectedReleasesWithTheRecordedRevision(t *testing.T) {
	for _, verdict := range []string{store.VerdictAffected, store.VerdictUndetermined} {
		f := dispositionSetup(t, 320)
		f.advisory(320)
		f.scan(t)
		f.decide(t, 320, "accepted")
		f.scan(t)
		reason := ""
		if verdict == store.VerdictUndetermined {
			reason = "resolution-failed"
		}
		f.workerDecides(t, 320, verdict, reason)
		released := f.scan(t)
		if released.Recorded != 1 || len(released.Holds) != 0 || len(released.Dispositions) != 1 || released.Dispositions[0].Reason != verdict {
			t.Fatalf("%s: %+v", verdict, released)
		}
		if state, _, release, _ := f.disposition(t, 320); state != store.DispositionToGeneration || release != verdict || f.recorded(t, 320) != f.lanes.main {
			t.Fatal(verdict, "not released with the recorded revision", state, release)
		}
		if hold, _, _ := f.readinessHold(t, 320); hold != "" || f.feedbackIntents(t, 320) != 0 {
			t.Fatal(verdict, "hold kept or comment intent recorded", hold)
		}
		if again := f.scan(t); again.Recorded != 0 || len(again.Dispositions) != 0 {
			t.Fatalf("%s: released twice %+v", verdict, again)
		}
	}
}

// Every way a disposition can fail to finish releases it as
// disposition-expired at the next scan, with the recorded revision: a row
// never claimed within its bound, and a claimed row whose lease lapsed.
func TestDispositionExpiryAndLapsedLeaseRelease(t *testing.T) {
	for _, lapse := range []string{
		`UPDATE dependency_dispositions SET requested_at=clock_timestamp()-interval '2 hours',expires_at=clock_timestamp()-interval '1 second' WHERE issue_number=330`,
		`UPDATE dependency_dispositions SET state='running',lease_token='00000000-0000-0000-0000-000000000000',nonce='0123456789abcdef',started_at=clock_timestamp()-interval '20 minutes',
 lease_until=clock_timestamp()-interval '1 second' WHERE issue_number=330`,
	} {
		f := dispositionSetup(t, 330)
		f.advisory(330)
		f.scan(t)
		f.decide(t, 330, "accepted")
		f.scan(t)
		f.seedPast(t, lapse)
		released := f.scan(t)
		if released.Recorded != 1 || len(released.Dispositions) != 1 || released.Dispositions[0].Reason != store.ReleaseDispositionExpired {
			t.Fatalf("%+v", released)
		}
		if state, _, release, _ := f.disposition(t, 330); state != store.DispositionToGeneration || release != store.ReleaseDispositionExpired || f.recorded(t, 330) != f.lanes.main {
			t.Fatal("not released", state, release)
		}
	}
}

// Turning the gate off releases open rows (disabled) with the recorded
// revision and leaves terminal rows terminal: the not-affected row keeps
// its state, and its issue, no longer under the gate, is released from the
// terminal hold and recorded. A policy change releases open rows with
// policy-changed.
func TestDispositionGateOffAndPolicyChangeReleaseOnlyOpenRows(t *testing.T) {
	f := dispositionSetup(t, 340, 341)
	f.advisory(340)
	f.advisory(341)
	f.scan(t)
	f.decide(t, 340, "accepted")
	f.decide(t, 341, "accepted")
	f.scan(t)
	f.workerDecides(t, 340, store.VerdictNotAffected, "")
	f.scan(t)
	f.poller.Dispositions = false
	off := f.scan(t)
	if off.Recorded != 1 || len(off.Holds) != 1 || off.Holds[0] != (Hold{Issue: 341, Blocker: 340, Reason: store.LaneHoldReason, Fresh: true}) ||
		len(off.Dispositions) != 1 || off.Dispositions[0] != (DispositionRelease{Issue: 341, Reason: store.ReleaseDisabled}) {
		t.Fatalf("gate off %+v", off)
	}
	if state, _, _, _ := f.disposition(t, 340); state != store.DispositionNotAffected || f.feedbackIntents(t, 340) != 1 {
		t.Fatal("a terminal row or its intent changed with the gate off", state)
	}
	// 340 takes the repository's lane; 341, released, waits behind it.
	if reason, _, _ := f.readinessHold(t, 340); reason != "" || f.recorded(t, 340) != f.lanes.main {
		t.Fatal("an issue outside the gate kept its hold, or was not recorded", reason)
	}

	g := dispositionSetup(t, 342)
	g.advisory(342)
	g.scan(t)
	g.decide(t, 342, "accepted")
	g.scan(t)
	g.policy.ProjectSHA256 = strings.Repeat("c", 64)
	changed := g.scan(t)
	if len(changed.Dispositions) != 1 || changed.Dispositions[0].Reason != store.ReleasePolicyChanged || changed.Recorded != 1 {
		t.Fatalf("policy change %+v", changed)
	}
}

// The row and the hold are keyed by content revision: a new revision runs
// the gate again, and without a fresh authorization (here: an edited body
// the stand-in no longer requests) it goes to dispatch; the earlier
// revision's open row is superseded (revision-changed), a terminal one
// stays terminal. A revision the issue comes back to is requested again.
func TestDispositionNewRevisionRunsTheGateAgain(t *testing.T) {
	f := dispositionSetup(t, 350)
	f.advisory(350)
	f.scan(t)
	f.decide(t, 350, "accepted")
	f.scan(t)
	edited := f.lanes.issues[350]
	edited.Body = "Edited after the label"
	f.lanes.issues[350] = edited
	dispatched := f.scan(t)
	if dispatched.Recorded != 1 || len(dispatched.Holds) != 0 || f.recorded(t, 350) != f.lanes.main {
		t.Fatalf("new revision not dispatched %+v", dispatched)
	}
	var superseded string
	if err := f.admin.Pool.QueryRow(`SELECT release_reason FROM dependency_dispositions WHERE issue_number=350 AND state='superseded'`).Scan(&superseded); err != nil || superseded != store.SupersededRevision {
		t.Fatal("old open row not superseded", superseded, err)
	}
	if hold, _, _ := f.readinessHold(t, 350); hold != "" {
		t.Fatal("hold kept for a new revision", hold)
	}

	g := dispositionSetup(t, 351)
	g.advisory(351)
	g.scan(t)
	g.decide(t, 351, "accepted")
	g.scan(t)
	g.workerDecides(t, 351, store.VerdictNotAffected, "")
	g.scan(t)
	edited = g.lanes.issues[351]
	edited.Body = "Edited after the verdict"
	g.lanes.issues[351] = edited
	if again := g.scan(t); again.Recorded != 1 {
		t.Fatalf("an edited not-affected issue was not dispatched %+v", again)
	}
	var state string
	if err := g.admin.Pool.QueryRow(`SELECT state FROM dependency_dispositions WHERE issue_number=351`).Scan(&state); err != nil || state != store.DispositionNotAffected {
		t.Fatal("terminal row changed by a new revision", state, err)
	}

	// Back to the first content (same revision): requested again as the
	// revision's next request once admission accepts it.
	h := dispositionSetup(t, 352)
	h.advisory(352)
	h.scan(t)
	h.decide(t, 352, "accepted")
	h.scan(t)
	original := h.lanes.issues[352]
	edited = original
	edited.Body = "Edited away"
	h.lanes.issues[352] = edited
	h.scan(t)
	h.lanes.issues[352] = original
	h.scan(t)
	h.decide(t, 352, "accepted")
	h.scan(t)
	if state, _, _, request := h.disposition(t, 352); state != store.DispositionPending || request != 2 {
		t.Fatal("a revision the issue came back to was not requested again", state, request)
	}
}

// A pass ends a disposition hold in the gate's own transaction, even in a
// scan that releases no hold itself (incomplete, concurrent lanes without
// readiness): a disposition hold never outlives the gate that wrote it
// (LOW-1 of the #1796 audit).
func TestDispositionPassReleasesTheHoldWithoutACompleteScan(t *testing.T) {
	numbers := make([]int, 0, 100)
	for n := 500; n < 600; n++ {
		numbers = append(numbers, n)
	}
	f := dispositionSetup(t, numbers...)
	f.poller.ConcurrentLanes = true
	f.advisory(500)
	incomplete := func() {
		t.Helper()
		f.due(t)
		if _, err := f.poller.PollScan(context.Background(), time.Now()); err == nil {
			t.Fatal("the scan completed")
		}
	}
	incomplete()
	f.decide(t, 500, "accepted")
	incomplete()
	f.workerDecides(t, 500, store.VerdictNotAffected, "")
	incomplete()
	if reason, _, _ := f.readinessHold(t, 500); reason != store.LaneHoldNotAffected {
		t.Fatal("not held", reason)
	}
	f.poller.Dispositions = false
	incomplete()
	if reason, _, _ := f.readinessHold(t, 500); reason != "" || f.recorded(t, 500) != f.lanes.main {
		t.Fatal("a disposition hold outlived the gate", reason)
	}
	if state, _, _, _ := f.disposition(t, 500); state != store.DispositionNotAffected {
		t.Fatal("the terminal row changed", state)
	}
}

// A claimed row is observed while its worker runs: every scan keeps the
// issue held pending on the row's base and the row running, so a complete
// scan's sweep never supersedes a disposition in progress.
func TestDispositionRunningRowStaysHeldAndObserved(t *testing.T) {
	f := dispositionSetup(t, 375)
	f.advisory(375)
	f.scan(t)
	f.decide(t, 375, "accepted")
	f.scan(t)
	f.exec(t, `UPDATE dependency_dispositions SET state='running',nonce='0123456789abcdef',started_at=clock_timestamp(),lease_token='00000000-0000-0000-0000-000000000000',
 lease_until=LEAST(expires_at,clock_timestamp()+interval '10 minutes') WHERE issue_number=375 AND state='pending'`)
	for i := 0; i < 2; i++ {
		running := f.scan(t)
		if running.DispositionUnavailable != 0 || running.DispositionsSuperseded != 0 || running.Recorded != 0 || len(running.Holds) != 1 || running.Holds[0].Reason != store.LaneHoldDispositionPending {
			t.Fatalf("scan %d of a running row %+v", i, running)
		}
		if state, _, _, _ := f.disposition(t, 375); state != store.DispositionRunning {
			t.Fatal("a running row changed at a scan", state)
		}
	}
}

// A content revision the issue comes back to after an edit (A -> B -> A)
// finds A's terminal not-affected row: it holds the issue again only while
// the gate applies to A. With the authorization gone, or the switch off,
// A goes to dispatch and the row stays not-affected (P1 of the #1796
// audit).
func TestDispositionTerminalRowHoldsOnlyUnderTheGate(t *testing.T) {
	for _, c := range []struct {
		name string
		off  func(*laneFixture)
		held bool
	}{
		{"authorized", func(*laneFixture) {}, true},
		{"authorization revoked", func(f *laneFixture) {
			f.lanes.authorship[370] = func(a *forge.Authorship) { a.Author = &forge.Account{Type: "Bot"} }
		}, false},
		{"switch off", func(f *laneFixture) { f.poller.Dispositions = false }, false},
	} {
		f := dispositionSetup(t, 370)
		f.advisory(370)
		f.scan(t)
		f.decide(t, 370, "accepted")
		f.scan(t)
		f.workerDecides(t, 370, store.VerdictNotAffected, "")
		f.scan(t)
		a := f.lanes.issues[370]
		b := a
		b.Body = "Edited after the verdict"
		f.lanes.issues[370] = b
		if edited := f.scan(t); edited.Recorded != 1 {
			t.Fatalf("%s: revision B not dispatched %+v", c.name, edited)
		}
		c.off(&f)
		f.lanes.issues[370] = a
		back := f.scan(t)
		hold, _, _ := f.readinessHold(t, 370)
		if c.held {
			if back.Recorded != 0 || len(back.Holds) != 1 || back.Holds[0].Reason != store.LaneHoldNotAffected || hold != store.LaneHoldNotAffected {
				t.Fatalf("%s: revision A not held again %+v", c.name, back)
			}
		} else if back.Recorded != 1 || len(back.Holds) != 0 || hold != "" {
			t.Fatalf("%s: revision A held outside the gate %+v (%s)", c.name, back, hold)
		}
		var states []string
		rows, err := f.admin.Pool.Query(`SELECT state FROM dependency_dispositions WHERE issue_number=370 ORDER BY requested_at`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			states = append(states, s)
		}
		rows.Close()
		if len(states) != 1 || states[0] != store.DispositionNotAffected || f.feedbackIntents(t, 370) != 1 || f.executionRequests(t) != 0 {
			t.Fatalf("%s: rows %v changed", c.name, states)
		}
	}
}

// Admission's refusal of the held revision supersedes its open row
// (admission-refused) with the hold's release; a complete scan that no
// longer sees an issue supersedes its open row (not-renewed), so no open
// row outlives its issue.
func TestDispositionRefusalAndUnobservedIssueSupersede(t *testing.T) {
	f := dispositionSetup(t, 360, 361)
	f.advisory(360)
	f.advisory(361)
	f.scan(t)
	f.decide(t, 361, "accepted")
	f.scan(t)
	// 360 has no row yet; give it one, then refuse its held revision.
	f.decide(t, 360, "accepted")
	f.scan(t)
	_, revision, generation := f.head(t, 360)
	f.exec(t, `UPDATE admissions SET decision='needs-human' WHERE repository=$1 AND issue_number=360 AND issue_revision=$2`, f.poller.Config.Repository, revision+":"+strconv.FormatInt(generation, 10))
	refused := f.scan(t)
	var release string
	if err := f.admin.Pool.QueryRow(`SELECT release_reason FROM dependency_dispositions WHERE issue_number=360`).Scan(&release); err != nil || release != store.SupersededAdmission || len(refused.Refused) != 1 {
		t.Fatalf("refused revision's row not superseded %q %v %+v", release, err, refused)
	}
	delete(f.lanes.issues, 361)
	swept := f.scan(t)
	if err := f.admin.Pool.QueryRow(`SELECT release_reason FROM dependency_dispositions WHERE issue_number=361`).Scan(&release); err != nil || release != store.SupersededNotRenewed || swept.DispositionsSuperseded != 1 {
		t.Fatalf("unobserved row not superseded %q %v %+v", release, err, swept)
	}
}

// The gate runs before readiness: a pending or not-affected advisory is
// held for its disposition (never as a readiness hold) and requests no
// readiness record; once released to generation, readiness applies.
func TestDispositionGateRunsBeforeReadiness(t *testing.T) {
	f := readinessSetup(t, 370)
	if _, err := f.admin.Pool.Exec(emptyDispositions); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.admin.Pool.Exec(emptyDispositions) })
	f.poller.Dispositions = true
	f.advisory(370)
	first := f.scan(t)
	if len(first.Holds) != 1 || first.Holds[0].Reason != store.LaneHoldDispositionPending {
		t.Fatalf("%+v", first)
	}
	var records int
	if err := f.admin.Pool.QueryRow(`SELECT count(*) FROM repository_readiness`).Scan(&records); err != nil || records != 0 {
		t.Fatal("a held advisory requested readiness", records, err)
	}
	f.decide(t, 370, "accepted")
	f.scan(t)
	f.workerDecides(t, 370, store.VerdictAffected, "")
	released := f.scan(t)
	if len(released.Dispositions) != 1 || len(released.Holds) != 1 || released.Holds[0].Reason != store.LaneHoldNotReady || released.Recorded != 0 {
		t.Fatalf("readiness did not apply after the release %+v", released)
	}
	if state, _, release, _ := f.disposition(t, 370); state != store.DispositionToGeneration || release != store.VerdictAffected {
		t.Fatal("release not kept under the readiness hold", state, release)
	}
	f.finish(t, f.lanes.main, store.ReadinessReady, "")
	if ready := f.scan(t); ready.Recorded != 1 || len(ready.Dispositions) != 0 {
		t.Fatalf("not recorded once ready %+v", ready)
	}
}

// The release ends the hold in the recording transaction itself, not only
// through a complete scan's stale-hold release: with concurrent lanes and
// readiness off (dispatch then releases no hold) and scans that never
// complete (a listing past the pagination bound), a released advisory is
// still not held.
func TestDispositionReleaseEndsTheHoldWithoutACompleteScan(t *testing.T) {
	numbers := make([]int, 0, 100)
	for n := 400; n < 500; n++ {
		numbers = append(numbers, n)
	}
	f := dispositionSetup(t, numbers...)
	f.poller.ConcurrentLanes = true
	f.advisory(400)
	incomplete := func() {
		t.Helper()
		f.due(t)
		if _, err := f.poller.PollScan(context.Background(), time.Now()); err == nil {
			t.Fatal("the scan completed")
		}
	}
	incomplete()
	f.decide(t, 400, "accepted")
	incomplete()
	f.workerDecides(t, 400, store.VerdictAffected, "")
	incomplete()
	if state, _, _, _ := f.disposition(t, 400); state != store.DispositionToGeneration || f.recorded(t, 400) != f.lanes.main {
		t.Fatal("not released", state)
	}
	if reason, _, _ := f.readinessHold(t, 400); reason != "" {
		t.Fatal("the release left the hold active", reason)
	}
}
