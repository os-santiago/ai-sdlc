package intake

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/readiness"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// These tests cover the repository readiness gate (issue #1339) against a
// migrated disposable PostgreSQL through the provisioned intake role, so
// they exercise migration 0078's policies, the intake's column grants, the
// gate and the scan together. The worker's results are written as the
// bootstrap owner, exactly as the worker's FinishReadiness would leave them.

// readinessSetup binds a manifest the gate applies to (a repository-tests
// verification and a maven-build-test tool) to the fixture's policy.
func readinessSetup(t *testing.T, numbers ...int) laneFixture {
	t.Helper()
	f := laneSetup(t, numbers...)
	if _, err := f.admin.Pool.Exec(`TRUNCATE repository_readiness, readiness_feedback`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.admin.Pool.Exec(`TRUNCATE repository_readiness, readiness_feedback`) })
	m := project.Manifest{Repository: f.poller.Config.Repository, Verification: &project.Verification{TimeoutSeconds: 600},
		Tekton: &project.Tekton{Modules: map[string]project.TektonModule{"rest-heroes": {Services: []string{"none"}}},
			Tools: []project.TektonTool{{Name: "build_test", Pipeline: project.TektonMavenBuildTest}}}}
	project.SetInstalled(&m)
	original := f.policy.ProjectSHA256
	f.policy.ProjectSHA256 = m.Digest()
	t.Cleanup(func() { project.SetInstalled(nil); f.policy.ProjectSHA256 = original })
	f.poller.Readiness = true
	return f
}

// readinessHold returns issue's active hold reason, cause and base revision.
func (f laneFixture) readinessHold(t *testing.T, issue int) (string, string, string) {
	t.Helper()
	var reason, cause string
	var base sql.NullString
	err := f.admin.Pool.QueryRow(`SELECT reason,cause,base_revision FROM intake_lane_holds WHERE repository=$1 AND issue_number=$2 AND released_at IS NULL`, f.poller.Config.Repository, issue).Scan(&reason, &cause, &base)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return reason, cause, base.String
}

// finish writes a worker result for base, with the effective result
// store.FinishReadiness records (an error keeps an earlier not-ready cause).
func (f laneFixture) finish(t *testing.T, base, state, cause string) {
	t.Helper()
	if _, err := f.admin.Pool.Exec(`UPDATE repository_readiness SET state=$3,cause=$4,attempts=1,started_at=clock_timestamp(),finished_at=clock_timestamp(),
 effective_result=CASE WHEN $3='error' THEN (CASE WHEN effective_result IN ('baseline-red','cache-incomplete','verification-unrunnable') THEN effective_result ELSE 'infrastructure' END)
  WHEN $3='ready' THEN 'ready' ELSE $4 END WHERE repository=$1 AND base_revision=$2`,
		f.poller.Config.Repository, base, state, cause); err != nil {
		t.Fatal(err)
	}
}

func (f laneFixture) readinessState(t *testing.T, base string) string {
	t.Helper()
	var state string
	if err := f.admin.Pool.QueryRow(`SELECT state FROM repository_readiness WHERE repository=$1 AND base_revision=$2`, f.poller.Config.Repository, base).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

// An eligible issue of a repository with no readiness record is held as
// checking and its base revision requested (one record); each definitive
// cause holds it under that cause, the same hold episode; once the record
// is ready, the issue is recorded and the hold released.
func TestReadinessGateHoldsUntilTheBaseRevisionIsReadyThenRecords(t *testing.T) {
	f := readinessSetup(t, 70)
	base := f.lanes.main
	first := f.scan(t)
	if first.Recorded != 0 || len(first.Holds) != 1 || first.Holds[0] != (Hold{Issue: 70, Reason: store.LaneHoldNotReady, Cause: store.HoldCauseChecking, Base: base, Fresh: true}) {
		t.Fatalf("first scan %+v", first)
	}
	if reason, cause, held := f.readinessHold(t, 70); reason != store.LaneHoldNotReady || cause != store.HoldCauseChecking || held != base || f.recorded(t, 70) != "" {
		t.Fatal("not held as checking", reason, cause, held)
	}
	if f.readinessState(t, base) != store.ReadinessPending {
		t.Fatal("the base revision was not requested")
	}
	if records, events := f.dispatchCounts(t); records != 0 || events != 0 {
		t.Fatal("a held issue emitted work", records, events)
	}
	if _, queued := f.admissionOnly(t, 70); !queued || len(first.Queued) != 1 {
		t.Fatalf("the held issue was not recorded for admission %+v", first)
	}
	for _, cause := range store.ReadinessCauses {
		f.finish(t, base, store.ReadinessNotReady, cause)
		again := f.scan(t)
		if again.Recorded != 0 || len(again.Holds) != 1 || again.Holds[0].Fresh || again.Holds[0].Cause != cause || again.Held != 1 {
			t.Fatalf("%s: %+v", cause, again)
		}
		if _, got, _ := f.readinessHold(t, 70); got != cause {
			t.Fatal("hold cause", cause, got)
		}
	}
	var count int
	if err := f.admin.Pool.QueryRow(`SELECT count(*) FROM repository_readiness`).Scan(&count); err != nil || count != 1 {
		t.Fatal("one record per base revision", count, err)
	}
	f.finish(t, base, store.ReadinessReady, "")
	released := f.scan(t)
	if released.Recorded != 1 || len(released.Holds) != 0 || released.Held != 0 || len(released.ReadinessWarnings) != 0 {
		t.Fatalf("release %+v", released)
	}
	if reason, _, _ := f.readinessHold(t, 70); reason != "" || f.recorded(t, 70) != base {
		t.Fatal("not released or not recorded", reason)
	}
}

// A new base revision is a new record: the issue is held as checking for
// it, never released on the older revision's result, and the older
// unclaimed request is superseded so no run is spent on it.
func TestReadinessGateRechecksWhenTheBaseRevisionChanges(t *testing.T) {
	f := readinessSetup(t, 71)
	old := f.lanes.main
	f.scan(t)
	f.finish(t, old, store.ReadinessNotReady, store.CauseBaselineRed)
	if _, cause, _ := f.readinessHold(t, 71); cause != "" && f.scan(t).Holds[0].Cause != store.CauseBaselineRed {
		t.Fatal("not held for the red base")
	}
	// The base branch moves (the fix merged): the newer revision is checked.
	f.lanes.main = strings.Repeat("b", 40)
	moved := f.scan(t)
	if moved.Recorded != 0 || len(moved.Holds) != 1 || moved.Holds[0].Cause != store.HoldCauseChecking || moved.Holds[0].Base != f.lanes.main || moved.Holds[0].Fresh {
		t.Fatalf("moved %+v", moved)
	}
	if f.readinessState(t, f.lanes.main) != store.ReadinessPending || f.readinessState(t, old) != store.ReadinessNotReady {
		t.Fatal("the new base revision was not requested")
	}
	// The base moves again before any attempt claimed the second request:
	// it is superseded, and a later return to it requests it again.
	second := f.lanes.main
	f.lanes.main = strings.Repeat("c", 40)
	f.scan(t)
	if f.readinessState(t, second) != store.ReadinessSuperseded || f.readinessState(t, f.lanes.main) != store.ReadinessPending {
		t.Fatal("an unclaimed older request was not superseded")
	}
	f.lanes.main = second
	f.scan(t)
	if f.readinessState(t, second) != store.ReadinessPending {
		t.Fatal("a superseded revision was not requested again")
	}
	f.finish(t, second, store.ReadinessReady, "")
	if f.scan(t).Recorded != 1 || f.recorded(t, 71) != second {
		t.Fatal("not recorded on the ready revision")
	}
}

// Fail open: a record whose attempts ended in an infrastructure error, or
// that no worker claimed within the claim horizon, records the issue with a
// named warning instead of holding it silently forever.
func TestReadinessGateFailsOpenWithAWarning(t *testing.T) {
	for _, tc := range []struct {
		name    string
		apply   string
		warning string
	}{
		{"unclaimed", `UPDATE repository_readiness SET requested_at=clock_timestamp()-interval '11 minutes'`, readiness.WarnUnclaimed},
		{"error after bounded retries", `UPDATE repository_readiness SET state='error',cause='infrastructure',effective_result='infrastructure',attempts=3,started_at=clock_timestamp(),finished_at=clock_timestamp()`, readiness.WarnError},
		{"overdue", `UPDATE repository_readiness SET state='running',attempts=3,started_at=clock_timestamp(),lease_token=gen_random_uuid()::text,lease_until=clock_timestamp()+interval '5 minutes',requested_at=clock_timestamp()-interval '5 hours'`, readiness.WarnOverdue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := readinessSetup(t, 72)
			base := f.lanes.main
			if first := f.scan(t); len(first.Holds) != 1 {
				t.Fatalf("%+v", first)
			}
			if _, err := f.admin.Pool.Exec(tc.apply); err != nil {
				t.Fatal(err)
			}
			open := f.scan(t)
			if open.Recorded != 1 || len(open.Holds) != 0 || len(open.ReadinessWarnings) != 1 || open.ReadinessWarnings[0] != (ReadinessWarning{Issue: 72, Base: base, Warning: tc.warning}) {
				t.Fatalf("%+v", open)
			}
			if reason, _, _ := f.readinessHold(t, 72); reason != "" || f.recorded(t, 72) != base {
				t.Fatal("a fail-open issue stayed held")
			}
		})
	}
}

// The gate does not apply to a manifest without a maven-build-test tool:
// the issue is recorded and no readiness record is requested.
func TestReadinessGateDoesNotApplyWithoutTheCatalogTool(t *testing.T) {
	f := readinessSetup(t, 74)
	m := project.Manifest{Repository: f.poller.Config.Repository, Verification: &project.Verification{TimeoutSeconds: 600}}
	project.SetInstalled(&m)
	f.policy.ProjectSHA256 = m.Digest()
	if result := f.scan(t); result.Recorded != 1 || len(result.Holds) != 0 {
		t.Fatalf("%+v", result)
	}
	var count int
	if err := f.admin.Pool.QueryRow(`SELECT count(*) FROM repository_readiness`).Scan(&count); err != nil || count != 0 {
		t.Fatal("a record was requested", count, err)
	}
}

// The operator's re-check returns a definitive record to pending (no
// attempts) and records who asked and why; the issue stays held under the
// effective result (the prior cause) until the next attempt's result.
func TestReadinessRecheckReturnsTheRecordToPending(t *testing.T) {
	f := readinessSetup(t, 75)
	base := f.lanes.main
	if _, err := f.poller.RecheckReadiness(context.Background(), "", "operator", "cache refilled"); !errors.Is(err, ErrNoReadiness) {
		t.Fatal("re-check without a record", err)
	}
	f.scan(t)
	// A revision the intake never requested is refused (fifth audit, L1).
	if _, err := f.poller.RecheckReadiness(context.Background(), strings.Repeat("9", 40), "operator", "never requested"); !errors.Is(err, ErrNoReadiness) {
		t.Fatal("re-check of an unrequested revision", err)
	}
	f.finish(t, base, store.ReadinessNotReady, store.CauseCacheIncomplete)
	got, err := f.poller.RecheckReadiness(context.Background(), "", "operator", "cache refilled")
	if err != nil || got.BaseRevision != base || got.Before != store.ReadinessNotReady {
		t.Fatal(got, err)
	}
	var state, actor, note string
	var attempts int
	if err := f.admin.Pool.QueryRow(`SELECT state,attempts,recheck_actor,recheck_note FROM repository_readiness WHERE base_revision=$1`, base).Scan(&state, &attempts, &actor, &note); err != nil ||
		state != store.ReadinessPending || attempts != 0 || actor != "operator" || note != "cache refilled" {
		t.Fatal(state, attempts, actor, note, err)
	}
	if again := f.scan(t); len(again.Holds) != 1 || again.Holds[0].Cause != store.CauseCacheIncomplete {
		t.Fatalf("%+v", again)
	}
}

// RequestHeadReadiness requests the base-branch head without an issue.
func TestRequestHeadReadinessRequestsTheBaseBranchHead(t *testing.T) {
	f := readinessSetup(t)
	r, err := f.poller.RequestHeadReadiness(context.Background())
	if err != nil || r.BaseRevision != f.lanes.main || r.State != store.ReadinessPending {
		t.Fatal(r, err)
	}
	again, err := f.poller.RequestHeadReadiness(context.Background())
	if err != nil || again.RequestedAt != r.RequestedAt {
		t.Fatal("a second request changed the record", again, err)
	}
}

// Turning the gate off releases readiness holds at the next complete scan,
// also with concurrent lanes.
func TestReadinessGateOffReleasesItsHolds(t *testing.T) {
	for _, concurrent := range []bool{false, true} {
		f := readinessSetup(t, 76)
		f.scan(t)
		if reason, _, _ := f.readinessHold(t, 76); reason != store.LaneHoldNotReady {
			t.Fatal("not held", concurrent)
		}
		f.poller.Readiness, f.poller.ConcurrentLanes = false, concurrent
		if result := f.scan(t); result.Recorded != 1 || result.Held != 0 || result.HoldReleaseFailed {
			t.Fatalf("concurrent=%v %+v", concurrent, result)
		}
		if reason, _, _ := f.readinessHold(t, 76); reason != "" {
			t.Fatal("a readiness hold outlived the gate", concurrent)
		}
	}
}

// A held issue moves to every new base revision, and each record's own
// bounds restart with it. The issue's continuous checking period is bounded
// too: past readiness.HoldMaxFor the manifest, the issue is recorded with
// the overdue warning even though its current record is fresh, so a base
// branch that moves faster than one attempt never holds an issue forever.
func TestReadinessGateBoundsAnIssueCheckingAcrossBaseRevisions(t *testing.T) {
	f := readinessSetup(t, 77)
	f.scan(t)
	f.lanes.main = strings.Repeat("d", 40)
	if moved := f.scan(t); len(moved.Holds) != 1 || moved.Holds[0].Cause != store.HoldCauseChecking {
		t.Fatalf("moved %+v", moved)
	}
	m, _ := project.Bound(f.poller.Config.Repository, f.policy.ProjectSHA256)
	f.exec(t, `UPDATE intake_lane_holds SET checking_since=clock_timestamp()-$1::bigint*interval '1 second',held_since=clock_timestamp()-$1::bigint*interval '1 second'`,
		int64((readiness.HoldMaxFor(m)+time.Minute)/time.Second))
	f.lanes.main = strings.Repeat("e", 40)
	open := f.scan(t)
	if open.Recorded != 1 || len(open.Holds) != 0 || len(open.ReadinessWarnings) != 1 || open.ReadinessWarnings[0] != (ReadinessWarning{Issue: 77, Base: f.lanes.main, Warning: readiness.WarnOverdue}) {
		t.Fatalf("%+v", open)
	}
	if reason, _, _ := f.readinessHold(t, 77); reason != "" || f.recorded(t, 77) != f.lanes.main {
		t.Fatal("an overdue issue stayed held")
	}
}

// A cache-incomplete result is re-checked by time (the CI cache fill may
// still have been running): once store.CacheRecheckAfter old, the next scan
// requests it again; the issue stays held under cache-incomplete until the
// re-check's result, and is recorded once it is ready.
func TestReadinessGateRechecksACacheIncompleteResultByTime(t *testing.T) {
	f := readinessSetup(t, 78)
	base := f.lanes.main
	f.scan(t)
	f.finish(t, base, store.ReadinessNotReady, store.CauseCacheIncomplete)
	if held := f.scan(t); len(held.Holds) != 1 || held.Holds[0].Cause != store.CauseCacheIncomplete {
		t.Fatalf("%+v", held)
	}
	f.exec(t, `UPDATE repository_readiness SET finished_at=clock_timestamp()-$1::bigint*interval '1 second'`, int64((store.CacheRecheckAfter+time.Minute)/time.Second))
	again := f.scan(t)
	if len(again.Holds) != 1 || again.Holds[0].Cause != store.CauseCacheIncomplete || f.readinessState(t, base) != store.ReadinessPending {
		t.Fatalf("not re-checked %+v", again)
	}
	f.finish(t, base, store.ReadinessReady, "")
	if f.scan(t).Recorded != 1 {
		t.Fatal("not recorded once ready")
	}
}

// An issue whose own lane is mid-generation is never held by another
// issue's lane — but the readiness gate still applies to it: while the
// repository is not ready at the issue's base revision its new revision is
// held and recorded admission-only, so a revision that cannot dispatch is
// never planned into work (issue #1384; its in-flight lane is untouched
// until the gate opens).
func TestReadinessGateHoldsAnIssueWithAnActiveLane(t *testing.T) {
	f := readinessSetup(t, 85)
	repo := f.poller.Config.Repository
	// Issue 85's own lane is mid-generation.
	item := f.workItem(t, repo, 85, "running", 0)
	f.execution(t, repo, item, "claimed", -2)
	result := f.scan(t)
	if result.Recorded != 0 || len(result.Holds) != 1 || result.Holds[0] != (Hold{Issue: 85, Reason: store.LaneHoldNotReady, Cause: store.HoldCauseChecking, Base: f.lanes.main, Fresh: true}) {
		t.Fatalf("scan %+v", result)
	}
	if reason, cause, base := f.readinessHold(t, 85); reason != store.LaneHoldNotReady || cause != store.HoldCauseChecking || base != f.lanes.main {
		t.Fatal("not held", reason, cause, base)
	}
	if _, queued := f.admissionOnly(t, 85); !queued || f.recorded(t, 85) != "" || len(result.Queued) != 1 {
		t.Fatal("the held issue was not recorded admission-only")
	}
	if records, events := f.dispatchCounts(t); records != 0 || events != 0 {
		t.Fatal("a held issue emitted work", records, events)
	}
}

// While the lane check cannot run, recording an issue never writes a hold
// release (as before readiness): a role provisioning without the hold
// grants must not stop intake.
func TestReadinessGateDoesNotReleaseWhileTheLaneCheckIsUnavailable(t *testing.T) {
	f := readinessSetup(t, 79)
	if _, err := f.poller.RequestHeadReadiness(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.finish(t, f.lanes.main, store.ReadinessReady, "")
	f.exec(t, `REVOKE SELECT ON delivery_runs FROM aisdlc_intake`)
	f.exec(t, `REVOKE UPDATE ON intake_lane_holds FROM aisdlc_intake`)
	result := f.scan(t)
	if result.Recorded != 1 || result.LaneCheckUnavailable != 1 || len(result.ReadinessWarnings) != 0 {
		t.Fatalf("%+v", result)
	}
}

// The base-branch head is requested at start, then every ReadinessRefresh
// only while issues are eligible or held.
func TestHeadReadinessIsRefreshedOnlyWhileIssuesNeedIt(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	if !HeadReadinessDue(time.Time{}, now, false) {
		t.Fatal("not requested at start")
	}
	last := now.Add(-ReadinessRefresh)
	if HeadReadinessDue(last, now, false) || !HeadReadinessDue(last, now, true) || HeadReadinessDue(now.Add(-time.Minute), now, true) {
		t.Fatal("refresh")
	}
}

// addIssue adds an eligible issue to the fixture source.
func (f laneFixture) addIssue(n int) {
	issue := f.lanes.issues[f.anyIssue()]
	issue.ID, issue.Number, issue.Title, issue.UpdatedAt = int64(1000+n), n, "feat: lane fixture "+strconv.Itoa(n), time.Now().UTC()
	f.lanes.issues[n] = issue
}

func (f laneFixture) anyIssue() int {
	for n := range f.lanes.issues {
		return n
	}
	return 0
}

// A healthy repository does not wait a whole attempt on every base move:
// while the new base revision is checked, within one attempt bound of its
// first request, an issue is recorded on the previous base revision's ready
// result (readiness-inherited); once the new revision's own result is not
// ready, it gates later issues. A not-ready or error previous result is
// never inherited, nor past the window.
func TestReadinessGateInheritsARecentReadyResultWhileTheHeadIsChecked(t *testing.T) {
	f := readinessSetup(t, 80)
	f.poller.ConcurrentLanes = true
	m, _ := project.Bound(f.poller.Config.Repository, f.policy.ProjectSHA256)
	inherit := readiness.BoundsFor(m).Inherit
	ready := f.lanes.main
	f.scan(t)
	f.finish(t, ready, store.ReadinessReady, "")
	if f.scan(t).Recorded != 1 {
		t.Fatal("not recorded on the ready base")
	}
	f.lanes.main = strings.Repeat("b", 40)
	f.addIssue(81)
	inherited := f.scan(t)
	if inherited.Recorded != 1 || len(inherited.Holds) != 0 || len(inherited.ReadinessWarnings) != 0 || len(inherited.ReadinessInherited) != 1 ||
		inherited.ReadinessInherited[0] != (ReadinessInherited{Issue: 81, Base: f.lanes.main, Inherited: ready}) || f.recorded(t, 81) != f.lanes.main {
		t.Fatalf("%+v", inherited)
	}
	if f.readinessState(t, f.lanes.main) != store.ReadinessPending {
		t.Fatal("the head is no longer checked")
	}
	f.finish(t, f.lanes.main, store.ReadinessNotReady, store.CauseBaselineRed)
	f.addIssue(82)
	if held := f.scan(t); held.Recorded != 0 || len(held.Holds) != 1 || held.Holds[0].Issue != 82 || held.Holds[0].Cause != store.CauseBaselineRed {
		t.Fatalf("the head's own result did not gate %+v", held)
	}
	// The most recent earlier result is not ready: nothing is inherited.
	f.lanes.main = strings.Repeat("c", 40)
	if held := f.scan(t); len(held.Holds) != 1 || held.Holds[0].Cause != store.HoldCauseChecking || len(held.ReadinessInherited) != 0 {
		t.Fatalf("inherited from a not-ready record %+v", held)
	}
	// An error record is never inherited either.
	f.exec(t, `UPDATE repository_readiness SET state='error',cause='infrastructure',effective_result='infrastructure',attempts=3 WHERE base_revision=$1`, strings.Repeat("b", 40))
	if held := f.scan(t); len(held.Holds) != 1 || held.Holds[0].Cause != store.HoldCauseChecking || len(held.ReadinessInherited) != 0 {
		t.Fatalf("inherited from an error record %+v", held)
	}
	// Past one attempt bound from the head's first request, nothing is
	// inherited: the head waits for its own result.
	f.exec(t, `UPDATE repository_readiness SET state='ready',cause='',effective_result='ready' WHERE base_revision=$1`, strings.Repeat("b", 40))
	f.exec(t, `UPDATE repository_readiness SET first_requested_at=clock_timestamp()-$1::bigint*interval '1 second' WHERE base_revision=$2`,
		int64((inherit+time.Minute)/time.Second), strings.Repeat("c", 40))
	if held := f.scan(t); len(held.Holds) != 1 || held.Holds[0].Cause != store.HoldCauseChecking || len(held.ReadinessInherited) != 0 {
		t.Fatalf("inherited past the window %+v", held)
	}
	f.exec(t, `UPDATE repository_readiness SET first_requested_at=clock_timestamp() WHERE base_revision=$1`, strings.Repeat("c", 40))
	if open := f.scan(t); open.Recorded != 1 || len(open.ReadinessInherited) != 1 {
		t.Fatalf("a ready result was not inherited within the window %+v", open)
	}
}

// The window is anchored to the head's own first request (fifth audit): a
// ready result recorded long ago is inherited by a head first requested
// just now, so a healthy repository whose deliveries take longer than one
// attempt has no serial delay. The exposure stays one attempt bound from the
// head's first request.
func TestReadinessGateInheritsFromTheHeadsFirstRequest(t *testing.T) {
	f := readinessSetup(t, 88)
	f.poller.ConcurrentLanes = true
	m, _ := project.Bound(f.poller.Config.Repository, f.policy.ProjectSHA256)
	inherit := readiness.BoundsFor(m).Inherit
	ready := f.lanes.main
	f.scan(t)
	f.finish(t, ready, store.ReadinessReady, "")
	if f.scan(t).Recorded != 1 {
		t.Fatal("not recorded on the ready base")
	}
	// The ready result is older than the window when the base moves.
	f.exec(t, `UPDATE repository_readiness SET finished_at=clock_timestamp()-$1::bigint*interval '1 second' WHERE base_revision=$2`, int64((3*inherit)/time.Second), ready)
	f.lanes.main = strings.Repeat("b", 40)
	f.addIssue(89)
	inherited := f.scan(t)
	if inherited.Recorded != 1 || len(inherited.ReadinessInherited) != 1 || inherited.ReadinessInherited[0] != (ReadinessInherited{Issue: 89, Base: f.lanes.main, Inherited: ready}) {
		t.Fatalf("a fresh head did not inherit an older ready result %+v", inherited)
	}
}

// A re-checked base revision is never released onto an earlier revision's
// ready result: while it is checked again, the held issue stays held under
// its effective result (third audit, B1). Nor once the base moves on before
// the re-check finished (fourth audit, H1): the re-checked revision is
// superseded but keeps its effective result, so the new head has nothing to
// inherit and the issue is held as checking. Both re-check paths: the
// automatic cache-incomplete re-check and the operator's re-check of a red
// base.
func TestReadinessGateNeverInheritsForARecheckedBaseRevision(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cause   string
		recheck func(f laneFixture, base string)
	}{
		{"automatic cache-incomplete re-check", store.CauseCacheIncomplete, func(f laneFixture, base string) {
			f.exec(t, `UPDATE repository_readiness SET finished_at=clock_timestamp()-$1::bigint*interval '1 second' WHERE base_revision=$2`, int64((store.CacheRecheckAfter+time.Minute)/time.Second), base)
		}},
		{"operator re-check of a red base", store.CauseBaselineRed, func(f laneFixture, base string) {
			if _, err := f.poller.RecheckReadiness(context.Background(), base, "operator", "flaky fix merged"); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := readinessSetup(t, 85)
			f.poller.ConcurrentLanes = true
			ready := f.lanes.main
			f.scan(t)
			f.finish(t, ready, store.ReadinessReady, "")
			f.scan(t)
			moved := strings.Repeat("b", 40)
			f.lanes.main = moved
			if _, err := f.poller.RequestHeadReadiness(context.Background()); err != nil {
				t.Fatal(err)
			}
			f.finish(t, moved, store.ReadinessNotReady, tc.cause)
			f.exec(t, `UPDATE repository_readiness SET finished_at=clock_timestamp() WHERE base_revision=$1`, ready)
			f.addIssue(86)
			if held := f.scan(t); len(held.Holds) != 1 || held.Holds[0].Issue != 86 || held.Holds[0].Cause != tc.cause {
				t.Fatalf("%+v", held)
			}
			tc.recheck(f, moved)
			f.exec(t, `UPDATE repository_readiness SET finished_at=clock_timestamp() WHERE base_revision=$1`, ready)
			again := f.scan(t)
			if again.Recorded != 0 || len(again.ReadinessInherited) != 0 || len(again.Holds) != 1 || again.Holds[0].Cause != tc.cause || f.readinessState(t, moved) != store.ReadinessPending {
				t.Fatalf("released onto a base whose last result was not ready %+v", again)
			}
			// A fix lands before the re-check finished: the re-checked
			// revision is superseded, and the new head inherits nothing
			// across it.
			fix := strings.Repeat("c", 40)
			f.lanes.main = fix
			f.exec(t, `UPDATE repository_readiness SET finished_at=clock_timestamp() WHERE base_revision=$1`, ready)
			moved2 := f.scan(t)
			if moved2.Recorded != 0 || len(moved2.ReadinessInherited) != 0 || len(moved2.Holds) != 1 || moved2.Holds[0].Cause != store.HoldCauseChecking ||
				f.readinessState(t, moved) != store.ReadinessSuperseded {
				t.Fatalf("released across a superseded re-check of a base that was not ready %+v", moved2)
			}
		})
	}
}

// A re-check of a red base whose attempts all end in an infrastructure
// error does not fail open (fourth audit, M1): the error keeps the red
// effective result, so the issue stays held under it. An error with no
// earlier not-ready result still fails open (TestReadinessGateFailsOpenWithAWarning).
func TestReadinessGateHoldsWhenARecheckOfARedBaseEndsInError(t *testing.T) {
	f := readinessSetup(t, 87)
	base := f.lanes.main
	f.scan(t)
	f.finish(t, base, store.ReadinessNotReady, store.CauseBaselineRed)
	if held := f.scan(t); len(held.Holds) != 1 || held.Holds[0].Cause != store.CauseBaselineRed {
		t.Fatalf("%+v", held)
	}
	if _, err := f.poller.RecheckReadiness(context.Background(), base, "operator", "fix merged"); err != nil {
		t.Fatal(err)
	}
	f.finish(t, base, store.ReadinessError, store.CauseInfrastructure)
	f.exec(t, `UPDATE repository_readiness SET attempts=3 WHERE base_revision=$1`, base)
	held := f.scan(t)
	if held.Recorded != 0 || len(held.ReadinessWarnings) != 0 || len(held.Holds) != 1 || held.Holds[0].Cause != store.CauseBaselineRed {
		t.Fatalf("a re-check of a red base that ended in error failed open %+v", held)
	}
}

// A chain of base revisions that each moved on before their own result
// (sixth audit, M-A) does not inherit an old ready result forever: each
// revision's window is one attempt bound from its first request, and in
// total inheritance ends the hold bound after the last recorded ready
// result. The issue is then held as checking (and fails open as overdue
// past the hold bound like any unfinished check).
func TestReadinessGateInheritanceExpiresOnABaseThatMovesFasterThanAnAttempt(t *testing.T) {
	f := readinessSetup(t, 90)
	f.poller.ConcurrentLanes = true
	m, _ := project.Bound(f.poller.Config.Repository, f.policy.ProjectSHA256)
	holdMax := readiness.BoundsFor(m).HoldMax
	ready := f.lanes.main
	f.scan(t)
	f.finish(t, ready, store.ReadinessReady, "")
	if f.scan(t).Recorded != 1 {
		t.Fatal("not recorded on the ready base")
	}
	f.exec(t, `UPDATE repository_readiness SET finished_at=clock_timestamp()-$1::bigint*interval '1 second' WHERE base_revision=$2`, int64((holdMax+time.Hour)/time.Second), ready)
	// B, C, D and E are each requested and superseded before any result.
	for _, c := range "bcde" {
		f.lanes.main = strings.Repeat(string(c), 40)
		if _, err := f.poller.RequestHeadReadiness(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	f.lanes.main = strings.Repeat("f", 40)
	f.addIssue(91)
	held := f.scan(t)
	if held.Recorded != 0 || len(held.ReadinessInherited) != 0 || len(held.Holds) != 1 || held.Holds[0].Issue != 91 || held.Holds[0].Cause != store.HoldCauseChecking {
		t.Fatalf("inherited a ready result older than the hold bound across a chain of unfinished revisions %+v", held)
	}
	if f.readinessState(t, strings.Repeat("e", 40)) != store.ReadinessSuperseded {
		t.Fatal("the chain was not superseded")
	}
}
