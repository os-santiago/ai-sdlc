package intake

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// These tests cover admission before the lane queue (issue #1355) against a
// migrated disposable PostgreSQL, through the provisioned intake role: a
// held issue is recorded admission-only in the scan that holds it, so
// admission decides it at once; the lane applies only to the revision
// planning dispatches.

// decide records admission's decision on issue's newest intake revision, as
// the admission controller does (store.UpsertAdmission keys it by revision
// and generation).
func (f laneFixture) decide(t *testing.T, issue int, decision string) {
	t.Helper()
	event, revision, generation := f.head(t, issue)
	risk := "low"
	if decision != "accepted" {
		risk = "medium"
	}
	f.exec(t, `INSERT INTO admissions(repository,issue_number,issue_revision,decision,risk,policy_version,correlation_id) VALUES($1,$2,$3,$4,$5,'1.0.0',$6)`,
		f.poller.Config.Repository, issue, fmt.Sprintf("%s:%d", revision, generation), decision, risk, event)
}

// planned records that planning processed issue's newest intake revision
// without creating work (a refusal, or an admission-only revision), which
// ends a lane that has no work item.
func (f laneFixture) planned(t *testing.T, issue int) {
	t.Helper()
	_, _, generation := f.head(t, issue)
	f.exec(t, `INSERT INTO planning_heads(repository,issue_number,generation,event_id,payload) VALUES($1,$2,$3,'e','\x01')
 ON CONFLICT(repository,issue_number) DO UPDATE SET generation=EXCLUDED.generation`, f.poller.Config.Repository, issue, generation)
}

// admissionHandOff reports whether the intake handed issue's newest
// revision to admission (its signed admit-issue command is in the outbox).
func (f laneFixture) admissionHandOff(t *testing.T, issue int) bool {
	t.Helper()
	event, _, _ := f.head(t, issue)
	var n int
	if err := f.admin.Pool.QueryRow(`SELECT count(*) FROM authorized_outbox WHERE producer='intake' AND operation='admit-issue' AND event_id=$1`, event).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

// With a lane busy, a newly labelled issue is handed to admission in the
// scan that holds it, so a refusal (and its comment, journaled with the
// decision) arrives within one intake scan, not after the lane frees. The
// refused issue's hold ends at the next scan, it is never recorded for
// dispatch, and it never holds another issue.
func TestBusyLaneRefusedIssueIsDecidedWithinOneScanAndNeverTakesTheLane(t *testing.T) {
	f := laneSetup(t, 92, 93)
	first := f.scan(t)
	if first.Recorded != 1 || !slices.Equal(first.Queued, []int{93}) || len(first.Holds) != 1 || first.Holds[0].Issue != 93 || first.Holds[0].Blocker != 92 {
		t.Fatalf("first scan %+v", first)
	}
	queued, ok := f.admissionOnly(t, 93)
	if !ok || !queued.Eligible || queued.BaseSHA != f.lanes.main || !f.admissionHandOff(t, 93) {
		t.Fatal("the held issue was not handed to admission in the scan that held it", queued)
	}
	// Admission refuses it (criteria not observable) while #92's lane is
	// still busy: the next scan releases the hold without waiting.
	f.decide(t, 93, "needs-clarification")
	second := f.scan(t)
	if !slices.Equal(second.Refused, []int{93}) || len(second.Holds) != 0 || second.Held != 0 || second.Recorded != 0 || len(second.Queued) != 0 || f.hold(t, 93) != 0 {
		t.Fatalf("refused issue still waits %+v", second)
	}
	// A refused issue is released once: later scans neither log it again
	// nor record it, and it does not hold the lane.
	if again := f.scan(t); len(again.Refused) != 0 || again.Recorded != 0 || len(again.Holds) != 0 {
		t.Fatalf("refused issue reprocessed %+v", again)
	}
	// #92's lane ends and main moves: the refused issue is still not
	// recorded for dispatch, and a newly labelled issue is not held by it.
	f.decide(t, 92, "accepted")
	f.planned(t, 92)
	f.lanes.main = strings.Repeat("b", 40)
	f.lanes.issues[94] = f.lanes.issues[92]
	issue := f.lanes.issues[94]
	issue.ID, issue.Number, issue.Title = 1094, 94, "feat: lane fixture 94"
	f.lanes.issues[94] = issue
	freed := f.scan(t)
	if freed.Recorded != 1 || f.recorded(t, 94) != strings.Repeat("b", 40) || f.recorded(t, 93) != "" || len(freed.Holds) != 0 {
		t.Fatalf("scan after the lane ended %+v", freed)
	}
	if _, still := f.admissionOnly(t, 93); !still {
		t.Fatal("the refused issue was recorded again")
	}
	// The author edits the refused issue while #94's lane is busy: the new
	// content is decided again at once, admission-only.
	edited := f.lanes.issues[93]
	edited.Body = "Fixture body with observable criteria"
	f.lanes.issues[93] = edited
	_, _, before := f.head(t, 93)
	retry := f.scan(t)
	if !slices.Equal(retry.Queued, []int{93}) || len(retry.Holds) != 1 || retry.Holds[0].Blocker != 94 || !retry.Holds[0].Fresh {
		t.Fatalf("edited issue %+v", retry)
	}
	if again, ok := f.admissionOnly(t, 93); !ok || again.Generation != before+1 || !f.admissionHandOff(t, 93) {
		t.Fatal("the edited issue was not handed to admission again", again)
	}
}

// With a lane busy, accepted issues wait for it, admitted: each is recorded
// for dispatch from the current main only when the lane ends, one lane at a
// time, in issue order. An accepted admission-only revision planning has not
// processed never holds the repository.
func TestBusyLaneAcceptedIssuesWaitAndAreDispatchedInOrder(t *testing.T) {
	f := laneSetup(t, 100, 101, 102)
	first := f.scan(t)
	if first.Recorded != 1 || !slices.Equal(first.Queued, []int{101, 102}) || len(first.Holds) != 2 {
		t.Fatalf("first scan %+v", first)
	}
	f.decide(t, 101, "accepted")
	f.decide(t, 102, "accepted")
	// Accepted while #100's lane is busy: still held, not refused, and not
	// recorded again.
	waiting := f.scan(t)
	if waiting.Recorded != 0 || len(waiting.Queued) != 0 || len(waiting.Refused) != 0 || len(waiting.Holds) != 2 || waiting.Holds[0].Fresh || waiting.Holds[1].Fresh {
		t.Fatalf("accepted issues while the lane is busy %+v", waiting)
	}
	if f.hold(t, 101) != 100 || f.hold(t, 102) != 100 || f.recorded(t, 101) != "" || f.recorded(t, 102) != "" {
		t.Fatal("an accepted issue was dispatched while the lane was busy")
	}
	if records, events := f.dispatchCounts(t); records != 1 || events != 1 {
		t.Fatal("held issues emitted work", records, events)
	}
	// #100's lane ends and main moves: #101 is recorded from the current
	// main and its hold ends; #102 now waits for #101's lane.
	f.decide(t, 100, "accepted")
	f.planned(t, 100)
	f.lanes.main = strings.Repeat("b", 40)
	next := f.scan(t)
	if next.Recorded != 1 || f.recorded(t, 101) != strings.Repeat("b", 40) || f.hold(t, 101) != 0 || f.recorded(t, 102) != "" || f.hold(t, 102) != 101 {
		t.Fatalf("scan after the first lane ended %+v", next)
	}
	if len(next.Holds) != 1 || next.Holds[0] != (Hold{Issue: 102, Blocker: 101, Reason: store.LaneHoldReason}) {
		t.Fatalf("second issue's hold %+v", next.Holds)
	}
	// #101's dispatch revision is decided and planned without work (its
	// lane ends): #102 is recorded from the current main.
	f.decide(t, 101, "accepted")
	f.planned(t, 101)
	f.lanes.main = strings.Repeat("c", 40)
	last := f.scan(t)
	if last.Recorded != 1 || f.recorded(t, 102) != strings.Repeat("c", 40) || f.hold(t, 102) != 0 || len(last.Holds) != 0 {
		t.Fatalf("scan after the second lane ended %+v", last)
	}
}

// A held issue whose admission-only revision is still undecided when the
// lane ends is recorded for dispatch anyway (issue #1384): the lane gate
// decided nothing about admission, so the intake records the issue again
// from the current main as a dispatchable revision and hands it to admission
// like any revision.
func TestUndecidedAdmissionOnlyRevisionIsRecordedForDispatchWhenTheLaneFrees(t *testing.T) {
	f := laneSetup(t, 110, 111)
	if first := f.scan(t); first.Recorded != 1 || !slices.Equal(first.Queued, []int{111}) || len(first.Holds) != 1 || first.Holds[0].Blocker != 110 {
		t.Fatalf("first scan %+v", first)
	}
	if _, queued := f.admissionOnly(t, 111); !queued {
		t.Fatal("the held issue was not recorded admission-only")
	}
	// #110's lane ends while #111's admission is still undecided.
	f.decide(t, 110, "accepted")
	f.planned(t, 110)
	f.lanes.main = strings.Repeat("b", 40)
	freed := f.scan(t)
	if freed.Recorded != 1 || len(freed.Holds) != 0 || f.hold(t, 111) != 0 || f.recorded(t, 111) != strings.Repeat("b", 40) {
		t.Fatalf("scan after the lane freed %+v", freed)
	}
	if s, queued := f.admissionOnly(t, 111); queued || s.Generation != 2 || !f.admissionHandOff(t, 111) {
		t.Fatal("the undecided issue was not recorded for dispatch", s)
	}
}

// An admission-only snapshot is valid only while eligible, and its content
// key differs from the dispatchable one only by the mark, so the
// dispatchable key is unchanged by the upgrade.
func TestAdmissionOnlySnapshotIsEligibleAndKeyedApart(t *testing.T) {
	snapshot, _, err := Poller{Config: config(), Source: fakeSource()}.snapshot(context.Background(), 3)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Generation = 1
	snapshot.AuthorityRevision = strings.Repeat("a", 64)
	snapshot.AdmissionOnly = true
	if snapshot.Validate(config()) != nil {
		t.Fatal("an eligible admission-only snapshot was refused")
	}
	ineligible := snapshot
	ineligible.Eligible = false
	if ineligible.Validate(config()) == nil {
		t.Fatal("an ineligible admission-only snapshot was accepted")
	}
	before := authority.Digest([]byte(snapshot.Revision + "\x00true\x00" + snapshot.ConfigDigest + "\x00" + snapshot.AuthorityRevision))
	if contentKey(snapshot, false) != before || contentKey(snapshot, true) == before {
		t.Fatal("content keys", contentKey(snapshot, false), contentKey(snapshot, true))
	}
}
