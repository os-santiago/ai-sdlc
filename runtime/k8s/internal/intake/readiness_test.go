package intake

import (
	"context"
	"database/sql"
	"errors"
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

// finish writes a worker result for base.
func (f laneFixture) finish(t *testing.T, base, state, cause string) {
	t.Helper()
	if _, err := f.admin.Pool.Exec(`UPDATE repository_readiness SET state=$3,cause=$4,attempts=1,started_at=clock_timestamp(),finished_at=clock_timestamp() WHERE repository=$1 AND base_revision=$2`,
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
	if records, events := f.counts(t); records != 0 || events != 0 {
		t.Fatal("a held issue emitted work", records, events)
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
		{"error after bounded retries", `UPDATE repository_readiness SET state='error',cause='infrastructure',attempts=3,started_at=clock_timestamp(),finished_at=clock_timestamp()`, readiness.WarnError},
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
// attempts) and records who asked and why; the issue is then held as
// checking again until the next attempt's result.
func TestReadinessRecheckReturnsTheRecordToPending(t *testing.T) {
	f := readinessSetup(t, 75)
	base := f.lanes.main
	if _, err := f.poller.RecheckReadiness(context.Background(), "", "operator", "cache refilled"); !errors.Is(err, ErrNoReadiness) {
		t.Fatal("re-check without a record", err)
	}
	f.scan(t)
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
	if again := f.scan(t); len(again.Holds) != 1 || again.Holds[0].Cause != store.HoldCauseChecking {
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
// requests it again and the issue is held as checking, not on the stale
// cause until the next merge.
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
	if len(again.Holds) != 1 || again.Holds[0].Cause != store.HoldCauseChecking || f.readinessState(t, base) != store.ReadinessPending {
		t.Fatalf("not re-checked %+v", again)
	}
	f.finish(t, base, store.ReadinessReady, "")
	if f.scan(t).Recorded != 1 {
		t.Fatal("not recorded once ready")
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
