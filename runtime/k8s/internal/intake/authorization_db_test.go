package intake

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/forge"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// These tests run the authorization (authorization.go) through the scan and
// the disposition gate against a migrated disposable PostgreSQL, with the
// lane source's authorship reads (issue #1732 stage 3 part 2b).

// pendingAdvisory takes issue to a pending disposition row under a
// disposition hold: authorized, held, accepted by admission, requested.
func (f laneFixture) pendingAdvisory(t *testing.T, issue int) {
	t.Helper()
	f.advisory(issue)
	f.scan(t)
	f.decide(t, issue, "accepted")
	f.scan(t)
	if state, _, _, _ := f.disposition(t, issue); state != store.DispositionPending {
		t.Fatal("advisory not requested", issue, state)
	}
}

// observedAt is the issue's last observation time.
func (f laneFixture) observedAt(t *testing.T, issue int) time.Time {
	t.Helper()
	var at time.Time
	if err := f.admin.Pool.QueryRow(`SELECT observed_at FROM intake_observations WHERE repository=$1 AND issue_number=$2`, f.poller.Config.Repository, issue).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

// An authorized advisory is held for its disposition; each definite
// refusal sends the same advisory to generation (recorded, never held) and
// requests no row; a body without a visible finding makes no authorship
// read at all.
func TestAuthorizationDecidesWhichAdvisoryIsHeld(t *testing.T) {
	edited := func(editor *forge.Account, after time.Duration) func(*forge.Authorship) {
		return func(a *forge.Authorship) {
			at := time.Now().UTC().Add(after)
			a.LastEditedAt, a.Editor = &at, editor
		}
	}
	for _, tc := range []struct {
		name   string
		facts  func(*forge.Authorship)
		held   bool
		reason string
	}{
		{"authorized", nil, true, ""},
		{"edited earlier by an allowlisted user", edited(&forge.Account{Type: "User", DatabaseID: 42}, -time.Hour), true, ""},
		{"author is a Bot", func(a *forge.Authorship) { a.Author = &forge.Account{Type: "Bot"} }, false, ""},
		{"author outside the allowlist", func(a *forge.Authorship) { a.Author = &forge.Account{Type: "User", DatabaseID: 44} }, false, ""},
		{"edited after the label", edited(&forge.Account{Type: "User", DatabaseID: 42}, time.Hour), false, ""},
		{"edited by a user outside the allowlist", edited(&forge.Account{Type: "User", DatabaseID: 44}, -time.Hour), false, ""},
		{"edited, null editor", edited(nil, -time.Hour), false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := dispositionSetup(t, 380)
			f.advisory(380)
			if tc.facts != nil {
				f.lanes.authorship[380] = tc.facts
			}
			result := f.scan(t)
			if tc.held {
				if result.Recorded != 0 || len(result.Holds) != 1 || result.Holds[0].Reason != store.LaneHoldDispositionPending {
					t.Fatalf("authorized advisory not held %+v", result)
				}
				return
			}
			if result.Recorded != 1 || len(result.Holds) != 0 || f.recorded(t, 380) != f.lanes.main || len(result.AuthorizationUnavailable) != 0 {
				t.Fatalf("refused advisory not sent to generation %+v", result)
			}
			if state, _, _, _ := f.disposition(t, 380); state != "" {
				t.Fatal("a refused advisory requested a disposition", state)
			}
		})
	}
	// An allowlisted Bot applied the label (#1811 audit LOW-1): eligible,
	// but it endorses nothing, so the advisory goes to generation.
	bot := dispositionSetup(t, 379)
	bot.advisory(379)
	bot.lanes.labelType[379] = "Bot"
	if result := bot.scan(t); result.Recorded != 1 || len(result.Holds) != 0 || len(result.AuthorizationUnavailable) != 0 {
		t.Fatalf("a Bot labeler endorsed an advisory %+v", result)
	}
	f := dispositionSetup(t, 381)
	if result := f.scan(t); result.Recorded != 1 || f.lanes.reads != 0 {
		t.Fatalf("a body without a finding was read for authorship %+v reads=%d", result, f.lanes.reads)
	}
}

// Revocation with the content unchanged (design v1.1, M2): the operator
// removes the author's id from Config.AuthorizedActorIDs while the
// labeler's id stays, so the issues stay eligible but are no longer
// authorized. The configuration digest changes with the allowlist, so the
// held heads are re-gated under it: the next scan releases the open row as
// unauthorized and records the issue, and ends the terminal row's hold
// while the row stays not-affected history (#1811 audit LOW-4).
func TestAuthorizationRevocationReleasesTheIssue(t *testing.T) {
	const author, labeler = 44, 42 // the lane source labels as 42
	f := dispositionSetup(t, 382, 383)
	f.poller.Config.AuthorizedActorIDs = []int64{labeler, author}
	for _, n := range []int{382, 383} {
		issue := f.lanes.issues[n]
		issue.User = forge.Actor{ID: author, Login: "author"}
		f.lanes.issues[n] = issue
	}
	// Both are released in one scan: neither waits for the other's lane.
	f.poller.ConcurrentLanes = true
	f.pendingAdvisory(t, 382)
	f.pendingAdvisory(t, 383)
	f.workerDecides(t, 383, store.VerdictNotAffected, "")
	f.scan(t)
	if reason, _, _ := f.readinessHold(t, 383); reason != store.LaneHoldNotAffected {
		t.Fatal("383 not terminally held", reason)
	}
	digest := f.poller.Config.Digest()
	f.poller.Config.AuthorizedActorIDs = []int64{labeler}
	if f.poller.Config.Digest() == digest {
		t.Fatal("revoking the author left the configuration digest unchanged")
	}
	result := f.scan(t)
	if state, _, release, _ := f.disposition(t, 382); state != store.DispositionToGeneration || release != store.ReleaseUnauthorized {
		t.Fatal("open row not released as unauthorized", state, release)
	}
	if state, verdict, _, _ := f.disposition(t, 383); state != store.DispositionNotAffected || verdict != store.VerdictNotAffected {
		t.Fatal("terminal row changed", state, verdict)
	}
	for _, issue := range []int{382, 383} {
		if reason, _, _ := f.readinessHold(t, issue); reason != "" || f.recorded(t, issue) != f.lanes.main {
			t.Fatalf("issue %d not released and recorded %+v", issue, result)
		}
	}
	if len(result.Dispositions) != 1 || result.Dispositions[0] != (DispositionRelease{Issue: 382, Reason: store.ReleaseUnauthorized}) {
		t.Fatalf("release not reported %+v", result)
	}
}

// An unavailable authorization skips one issue (design v1.2, M1): issue
// 384's GraphQL read fails while 385 was closed holding a pending row and
// 386 is an ordinary issue. The scan records 386, releases 385's hold and
// supersedes its row (not-renewed), and leaves 384's hold, row and
// observation as they were; the next scan that reads 384 decides it. A
// failed label event read is skipped the same way.
func TestAuthorizationUnavailableSkipsOneIssueAndSweepsTheRest(t *testing.T) {
	f := dispositionSetup(t, 384, 385)
	f.pendingAdvisory(t, 384)
	f.pendingAdvisory(t, 385)
	observed := f.observedAt(t, 384)
	f.addIssue(386)
	ordinary := f.lanes.issues[386]
	ordinary.Body = "Fixture body"
	f.lanes.issues[386] = ordinary
	closed := f.lanes.issues[385]
	closed.State = "closed"
	f.lanes.issues[385] = closed
	for _, fail := range []func(){
		func() { f.lanes.authFail[384] = forge.ErrInvalidResponse },
		func() { delete(f.lanes.authFail, 384); f.lanes.labelFail[384] = forge.ErrTransport },
	} {
		fail()
		result := f.scan(t)
		want := UnavailableAuthorship
		if f.lanes.labelFail[384] != nil {
			want = UnavailableLabelEvent
		}
		if len(result.AuthorizationUnavailable) != 1 || result.AuthorizationUnavailable[0] != (AuthorizationUnavailable{Issue: 384, Reason: want}) || result.DispositionSweepFailed || result.HoldReleaseFailed {
			t.Fatalf("unavailable issue not reported %+v", result)
		}
		if state, _, _, _ := f.disposition(t, 384); state != store.DispositionPending {
			t.Fatal("the skipped issue's row changed", state)
		}
		if reason, _, _ := f.readinessHold(t, 384); reason != store.LaneHoldDispositionPending || !f.observedAt(t, 384).Equal(observed) {
			t.Fatal("the skipped issue's hold or observation changed", reason)
		}
		if result.Held != 1 || f.recorded(t, 386) != f.lanes.main {
			t.Fatalf("the rest of the scan did not go on %+v", result)
		}
	}
	if reason, _, _ := f.readinessHold(t, 385); reason != "" {
		t.Fatal("the closed issue's hold was not released", reason)
	}
	var superseded string
	if err := f.admin.Pool.QueryRow(`SELECT release_reason FROM dependency_dispositions WHERE repository=$1 AND issue_number=385`, f.poller.Config.Repository).Scan(&superseded); err != nil || superseded != store.SupersededNotRenewed {
		t.Fatal("the closed issue's row was not superseded", superseded, err)
	}
	delete(f.lanes.labelFail, 384)
	f.workerDecides(t, 384, store.VerdictAffected, "")
	// Decided and released to generation (386's lane then holds it).
	if read := f.scan(t); len(read.AuthorizationUnavailable) != 0 || len(read.Dispositions) != 1 || read.Dispositions[0] != (DispositionRelease{Issue: 384, Reason: store.VerdictAffected}) {
		t.Fatalf("the readable issue was not decided %+v", read)
	}
}

// A rate limit on the authorship reads is GitHub's, not the issue's: the
// whole scan stops and backs off at least until the reset, and nothing of
// the issue changes.
func TestAuthorizationRateLimitStopsTheScan(t *testing.T) {
	for _, read := range []string{"label event", "authorship"} {
		t.Run(read, func(t *testing.T) { authorizationRateLimit(t, read) })
	}
}

func authorizationRateLimit(t *testing.T, read string) {
	f := dispositionSetup(t, 387)
	f.pendingAdvisory(t, 387)
	limited := &forge.APIError{Status: 403, RetryAfter: 17 * time.Minute, RateLimited: true}
	if read == "label event" {
		f.lanes.labelFail[387] = limited
	} else {
		f.lanes.authFail[387] = limited
	}
	f.due(t)
	_, err := f.poller.PollScan(context.Background(), time.Now())
	if err == nil || ScanStep(err) != "snapshot-authorship-status-403" {
		t.Fatal("rate limit did not stop the scan", err, ScanStep(err))
	}
	if _, delay, ok := ScanBackoff(err); !ok || delay < 17*time.Minute {
		t.Fatal("the scan did not back off until the reset", delay, ok)
	}
	if state, _, _, _ := f.disposition(t, 387); state != store.DispositionPending {
		t.Fatal("a rate limit changed the row", state)
	}
	var api *forge.APIError
	if !errors.As(err, &api) || !forge.RateLimited(err) {
		t.Fatal("rate limit not kept in the scan failure", err)
	}
}

// A dispatched issue never re-enters the gate unless it is delivered again
// (design v1.2; TestAuthorizationGatesARedeliveredIssue): after the gate
// passed it and it was recorded for dispatch, its authorization is not read
// again (#1811 audit LOW-2: no call, and a failing read is never counted
// unavailable), it is neither held nor requested a row, and it is still
// observed every scan.
func TestAuthorizationNeverRegatesADispatchedIssue(t *testing.T) {
	f := dispositionSetup(t, 388)
	f.pendingAdvisory(t, 388)
	f.workerDecides(t, 388, store.VerdictAffected, "")
	if released := f.scan(t); released.Recorded != 1 || f.recorded(t, 388) != f.lanes.main {
		t.Fatalf("affected advisory not dispatched %+v", released)
	}
	_, revision, generation := f.head(t, 388)
	var streaks AuthorizationStreaks
	for name, change := range map[string]func(){
		"refused":     func() { f.lanes.authorship[388] = func(a *forge.Authorship) { a.Author = &forge.Account{Type: "Bot"} } },
		"unavailable": func() { f.lanes.authFail[388] = forge.ErrInvalidResponse },
	} {
		change()
		before, reads := f.observedAt(t, 388), f.lanes.reads
		result := f.scan(t)
		if f.lanes.reads != reads || len(result.AuthorizationUnavailable) != 0 {
			t.Fatalf("%s: a dispatched issue's authorization was read or counted %+v", name, result)
		}
		if _, alerting := streaks.Observe(result, true); alerting != 0 || len(streaks.counts) != 0 {
			t.Fatal(name, "a dispatched issue advanced the streak")
		}
		_, nowRevision, nowGeneration := f.head(t, 388)
		if result.Recorded != 0 || len(result.Holds) != 0 || len(result.Dispositions) != 0 || nowRevision != revision || nowGeneration != generation {
			t.Fatalf("%s: dispatched issue re-gated %+v", name, result)
		}
		if state, _, release, _ := f.disposition(t, 388); state != store.DispositionToGeneration || release != store.VerdictAffected {
			t.Fatal(name, "row changed", state, release)
		}
		if !f.observedAt(t, 388).After(before) {
			t.Fatal(name, "dispatched issue not observed")
		}
	}
	// record keeps the order itself, whatever authorization it is handed:
	// a dispatched head returns at its dispatch key, observed, before any
	// refused or unavailable authorization can hold, release or skip it.
	ctx := context.Background()
	f.due(t)
	lease, err := f.poller.reserve(ctx, time.Now())
	if err != nil || lease == nil {
		t.Fatal("fixture lease unavailable")
	}
	snapshot, _, err := f.poller.snapshot(ctx, 388)
	if err != nil {
		t.Fatal(err)
	}
	for _, auth := range []authorization{{state: authorizationRefused}, {state: authorizationUnavailable, reason: UnavailableAuthorship}} {
		before := f.observedAt(t, 388)
		outcome, err := f.poller.record(ctx, snapshot, auth, lease.token, time.Now())
		_, nowRevision, nowGeneration := f.head(t, 388)
		if err != nil || outcome.skipped || outcome.created || outcome.held != nil || outcome.disposition.released != "" || nowRevision != revision || nowGeneration != generation {
			t.Fatalf("record re-gated a dispatched head under %+v: %+v %v", auth, outcome, err)
		}
		if !f.observedAt(t, 388).After(before) {
			t.Fatal("record did not observe the dispatched head under", auth)
		}
	}
}

// A dispatched issue delivered again enters the gate like any other
// (#1811 audit LOW-5): an advisory dispatched while the gate was off, whose
// pull request an upgrade stranded and the release manager superseded
// after the gate was turned on, is read and held for its disposition, not
// recorded to generation past the gate. Its twin, the same dispatched
// issue before the supersession (only stranded), makes no read.
func TestAuthorizationGatesARedeliveredIssue(t *testing.T) {
	f := dispositionSetup(t, 389)
	f.advisory(389)
	f.poller.Dispositions = false
	if first := f.scan(t); first.Recorded != 1 || f.recorded(t, 389) != f.lanes.main {
		t.Fatalf("advisory not dispatched with the gate off %+v", first)
	}
	f.poller.Dispositions = true
	_, publication := f.publishedLane(t, 389, 45)
	f.strand(t, publication, 389, "stranded", "")
	reads := f.lanes.reads
	if twin := f.scan(t); f.lanes.reads != reads || twin.Recorded != 0 || len(twin.Holds) != 0 || len(twin.Redelivered) != 0 {
		t.Fatalf("a dispatched, only stranded issue was read or gated %+v", twin)
	}
	if state, _, _, _ := f.disposition(t, 389); state != "" {
		t.Fatal("a dispatched issue was requested a disposition", state)
	}
	f.strand(t, publication, 389, "superseded", "clock_timestamp()")
	r := f.scan(t)
	if f.lanes.reads != reads+1 {
		t.Fatal("the redelivered issue's authorization was not read", f.lanes.reads-reads)
	}
	if r.Recorded != 0 || len(r.Holds) != 1 || r.Holds[0].Issue != 389 || r.Holds[0].Reason != store.LaneHoldDispositionPending {
		t.Fatalf("the redelivered advisory passed the gate %+v", r)
	}
	// Admission accepts the held revision: the gate requests its row.
	f.decide(t, 389, "accepted")
	f.scan(t)
	if state, _, _, _ := f.disposition(t, 389); state != store.DispositionPending {
		t.Fatal("the redelivered advisory was not requested its disposition", state)
	}
}

// A supersession the snapshot did not see (it committed after the head
// check, so the authorization was not read) is deferred to the next scan,
// never delivered in this one past the gate: record leaves the head, its
// observation, hold and row as they are, and the next scan reads and holds.
func TestAuthorizationDefersARedeliveryItDidNotRead(t *testing.T) {
	f := dispositionSetup(t, 390)
	f.advisory(390)
	f.poller.Dispositions = false
	f.scan(t)
	f.poller.Dispositions = true
	_, publication := f.publishedLane(t, 390, 45)
	_, revision, generation := f.head(t, 390)
	ctx := context.Background()
	f.due(t)
	lease, err := f.poller.reserve(ctx, time.Now())
	if err != nil || lease == nil {
		t.Fatal("fixture lease unavailable")
	}
	reads := f.lanes.reads
	snapshot, auth, err := f.poller.snapshot(ctx, 390)
	if err != nil || auth.state != authorizationNotRequested || f.lanes.reads != reads {
		t.Fatal("the dispatched head was read", auth, err, f.lanes.reads-reads)
	}
	f.strand(t, publication, 390, "superseded", "clock_timestamp()")
	before := f.observedAt(t, 390)
	outcome, err := f.poller.record(ctx, snapshot, auth, lease.token, time.Now())
	_, nowRevision, nowGeneration := f.head(t, 390)
	if err != nil || !outcome.deferred || outcome.redelivered || outcome.created || outcome.held != nil || nowRevision != revision || nowGeneration != generation {
		t.Fatalf("an unread redelivery was not deferred %+v %v", outcome, err)
	}
	if !f.observedAt(t, 390).Equal(before) {
		t.Fatal("the deferred issue's observation moved")
	}
	f.exec(t, `UPDATE intake_cursors SET lease_token=NULL,lease_until=NULL`)
	if r := f.scan(t); len(r.Holds) != 1 || r.Holds[0].Reason != store.LaneHoldDispositionPending || f.lanes.reads != reads+1 {
		t.Fatalf("the deferred redelivery was not gated on the next scan %+v", r)
	}
}

// policyFlip changes the signed-policy revision intake reads right after
// the second REST read of one issue: between the snapshot's head check and
// record (#1811 audit LOW-6).
type policyFlip struct {
	*laneSource
	issue, calls int
	flip         func()
}

func (s *policyFlip) Issue(ctx context.Context, n int) (forge.Issue, error) {
	issue, err := s.laneSource.Issue(ctx, n)
	if n == s.issue {
		if s.calls++; s.calls == 2 && s.flip != nil {
			s.flip()
		}
	}
	return issue, err
}

// A policy revision that changes between the head check and record leaves
// a dispatched advisory unread under a new dispatch key: the scan defers it
// (no record, hold or row, not counted unavailable), and the next scan
// reads it and holds it for its disposition (#1811 audit LOW-6).
func TestAuthorizationDefersAnIssueWhosePolicyChangedMidSnapshot(t *testing.T) {
	f := dispositionSetup(t, 392)
	f.advisory(392)
	f.poller.Dispositions = false
	if first := f.scan(t); first.Recorded != 1 {
		t.Fatalf("advisory not dispatched with the gate off %+v", first)
	}
	f.poller.Dispositions = true
	policy, identity, err := f.poller.Authority()
	if err != nil {
		t.Fatal(err)
	}
	current := policy
	f.poller.Authority = func() (authority.Policy, authority.Identity, error) { return current, identity, nil }
	changed := policy
	changed.ProjectSHA256 = strings.Repeat("c", 64)
	source := &policyFlip{laneSource: f.lanes, issue: 392, flip: func() { current = changed }}
	f.poller.Source = source
	_, revision, generation := f.head(t, 392)
	reads := f.lanes.reads
	r := f.scan(t)
	if source.calls != 2 || current.Revision() != changed.Revision() {
		t.Fatal("the policy did not change between the reads", source.calls)
	}
	_, nowRevision, nowGeneration := f.head(t, 392)
	if !slices.Equal(r.AuthorizationDeferred, []int{392}) || len(r.AuthorizationUnavailable) != 0 || r.Recorded != 0 || len(r.Holds) != 0 || f.lanes.reads != reads || nowRevision != revision || nowGeneration != generation {
		t.Fatalf("an unread advisory under a changed policy was not deferred %+v", r)
	}
	if state, _, _, _ := f.disposition(t, 392); state != "" {
		t.Fatal("a deferred advisory was requested a disposition", state)
	}
	next := f.scan(t)
	if f.lanes.reads != reads+1 || len(next.AuthorizationDeferred) != 0 || len(next.Holds) != 1 || next.Holds[0].Reason != store.LaneHoldDispositionPending {
		t.Fatalf("the deferred advisory was not gated on the next scan %+v", next)
	}
}

// A head lookup that fails stops the scan at revision-lookup (#1811 audit
// N12): the issue is never taken for dispatched, nor read.
func TestAuthorizationHeadLookupFailureStopsTheScan(t *testing.T) {
	f := dispositionSetup(t, 391)
	f.pendingAdvisory(t, 391)
	ctx := context.Background()
	lock, err := f.admin.Pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	if _, err := lock.Exec(`LOCK TABLE intake_heads IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	reads := f.lanes.reads
	short, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	_, auth, err := f.poller.snapshot(short, 391)
	if err == nil || ScanStep(err) != "revision-lookup" || auth.state != authorizationNotRequested || f.lanes.reads != reads {
		t.Fatal("a failing head lookup did not stop the scan", ScanStep(err), err, auth, f.lanes.reads-reads)
	}
}

// plainSource is a Source without the authorship reads.
type plainSource struct{ Source }

// A Source without the authorship reads never requests a disposition, so
// its advisory is never deferred as unread: it is recorded as with the gate
// off, every scan (#1811 audit LOW-6 guard).
func TestAuthorizationSourceWithoutAuthorshipIsNeverDeferred(t *testing.T) {
	f := dispositionSetup(t, 393)
	f.advisory(393)
	f.poller.Source = plainSource{f.lanes}
	r := f.scan(t)
	if len(r.AuthorizationDeferred) != 0 || r.Recorded != 1 || len(r.Holds) != 0 || f.recorded(t, 393) != f.lanes.main {
		t.Fatalf("an advisory from a Source without authorship reads was deferred or held %+v", r)
	}
	if again := f.scan(t); len(again.AuthorizationDeferred) != 0 {
		t.Fatalf("a recorded advisory was deferred %+v", again)
	}
}
