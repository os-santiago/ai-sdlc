package intake

import (
	"fmt"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// These tests cover stranded publications at intake (issue #1508): the
// lane check and the recording read the release manager's stranding record
// through the provisioned intake role (migration 0084's policy and the
// intake's column grant).

// strand records publication as the release manager does: stranded, or in
// a later supersession state finished at finished (an SQL time).
func (f laneFixture) strand(t *testing.T, publication string, issue int, state, finished string) {
	t.Helper()
	started := "clock_timestamp()-interval '1 minute'"
	if state == "stranded" {
		started, finished = "NULL", "NULL"
	}
	f.seed(t, fmt.Sprintf(`INSERT INTO merge_strandings(publication_id,repository,issue_number,pull_request,branch,reason,state,first_observed_at,observed_at,started_at,finished_at)
 VALUES('%s','%s',%d,17,'ai-sdlc/issue-%d-%s','review-configuration','%s',clock_timestamp()-interval '40 minutes',clock_timestamp()-interval '40 minutes',%s,%s)
 ON CONFLICT(publication_id) DO UPDATE SET state=EXCLUDED.state,started_at=EXCLUDED.started_at,finished_at=EXCLUDED.finished_at`,
		publication, f.poller.Config.Repository, issue, issue, strings.Repeat("b", 32), state, started, finished))
}

// publishedLane plans issue's work item with a published pull request the
// merge loop may select (as far as the intake can tell), idle for minutes.
func (f laneFixture) publishedLane(t *testing.T, issue int, minutes float64) (string, string) {
	t.Helper()
	repo := f.poller.Config.Repository
	item := f.workItem(t, repo, issue, "running", minutes)
	candidate := f.execution(t, repo, item, "stopped", minutes)
	f.exec(t, `UPDATE execution_requests SET claim_until=clock_timestamp()-interval '1 hour' WHERE id=$1`, candidate)
	f.reviewed(t, item, candidate, minutes)
	return item, f.publication(t, repo, candidate, "published", true, minutes)
}

// A publication the release manager recorded stranded no longer holds the
// repository: the lane predicate excludes what the merge selection
// excludes, instead of holding up to LaneMergeWait. A stranded lane that
// is still settling (recent activity) holds as any stopped lane does.
func TestStrandedPublicationReleasesTheRepositoryAtOnce(t *testing.T) {
	f := laneSetup(t)
	_, publication := f.publishedLane(t, 160, 45)
	if f.blocker(t, 161) != 160 {
		t.Fatal("a published pull request the merge loop may select did not hold the repository")
	}
	f.strand(t, publication, 160, "stranded", "")
	if f.blocker(t, 161) != 0 {
		t.Fatal("a stranded pull request held the repository")
	}
	for _, state := range []string{"intent", "superseded", "uncertain", "merged"} {
		f.strand(t, publication, 160, state, map[bool]string{true: "NULL", false: "clock_timestamp()"}[state == "intent"])
		if f.blocker(t, 161) != 0 {
			t.Fatalf("a %s stranding held the repository", state)
		}
	}
	// Removed again (a rollback made it selectable): it holds again.
	f.exec(t, `DELETE FROM merge_strandings`)
	if f.blocker(t, 161) != 160 {
		t.Fatal("a publication selectable again did not hold the repository")
	}
	// Recent activity: a stranded lane still settles like a stopped one.
	g := laneSetup(t)
	_, fresh := g.publishedLane(t, 170, 1)
	g.strand(t, fresh, 170, "stranded", "")
	if g.blocker(t, 171) != 170 {
		t.Fatal("a stranded lane with activity inside LaneSettle released the repository")
	}
}

// Once the release manager superseded the stranded pull request, the next
// scan records the unchanged issue again as a new generation, under the
// current configuration, exactly once. A publication only stranded (not
// yet superseded), one superseded before the issue's current revision was
// recorded, a withdrawn work item and a merged lane are not delivered again.
func TestSupersededStrandedIssueIsDeliveredAgainOnce(t *testing.T) {
	f := laneSetup(t, 180)
	first := f.scan(t)
	if first.Recorded != 1 || f.recorded(t, 180) == "" {
		t.Fatalf("first scan %+v", first)
	}
	generation := func() int64 {
		var g int64
		if err := f.admin.Pool.QueryRow(`SELECT generation FROM intake_heads WHERE repository=$1 AND issue_number=180`, f.poller.Config.Repository).Scan(&g); err != nil {
			t.Fatal(err)
		}
		return g
	}
	item, publication := f.publishedLane(t, 180, 45)
	// Only stranded: the pull request may still be open; nothing is recorded.
	f.strand(t, publication, 180, "stranded", "")
	if r := f.scan(t); r.Recorded != 0 || len(r.Redelivered) != 0 || generation() != 1 {
		t.Fatalf("a stranded, not superseded issue was delivered again %+v", r)
	}
	// Superseded before the current revision was recorded: not this
	// generation's pull request.
	f.strand(t, publication, 180, "superseded", "clock_timestamp()-interval '2 hours'")
	if r := f.scan(t); r.Recorded != 0 || generation() != 1 {
		t.Fatalf("an older supersession delivered the issue again %+v", r)
	}
	// Withdrawn work item: planning already moved on.
	f.strand(t, publication, 180, "superseded", "clock_timestamp()")
	f.exec(t, `UPDATE work_items SET status='blocked' WHERE uuid=$1`, item)
	if r := f.scan(t); r.Recorded != 0 || generation() != 1 {
		t.Fatalf("a withdrawn lane was delivered again %+v", r)
	}
	f.exec(t, `UPDATE work_items SET status='running' WHERE uuid=$1`, item)
	// Superseded now: delivered again once, as the next generation.
	r := f.scan(t)
	if r.Recorded != 1 || len(r.Redelivered) != 1 || r.Redelivered[0] != 180 || generation() != 2 {
		t.Fatalf("a superseded stranded issue was not delivered again %+v", r)
	}
	if s, queued := f.admissionOnly(t, 180); queued || s.Generation != 2 {
		t.Fatal("the new generation is not dispatchable", s.Generation, queued)
	}
	if records, events := f.dispatchCounts(t); records != 2 || events != 2 {
		t.Fatal("re-delivery did not emit exactly one new admission hand-off", records, events)
	}
	// The work item still runs until planning processes the new
	// generation; later scans record nothing more.
	for range 2 {
		if r := f.scan(t); r.Recorded != 0 || len(r.Redelivered) != 0 || generation() != 2 {
			t.Fatalf("a superseded issue was delivered again twice %+v", r)
		}
	}
}

// A merge of the issue's work ends it: a superseded stranding of an issue
// whose work merged is not delivered again.
func TestMergedIssueIsNotDeliveredAgainAfterASupersession(t *testing.T) {
	f := laneSetup(t, 190)
	f.scan(t)
	_, publication := f.publishedLane(t, 190, 45)
	f.merged(t, publication, 30)
	f.strand(t, publication, 190, "superseded", "clock_timestamp()")
	if r := f.scan(t); r.Recorded != 0 || len(r.Redelivered) != 0 {
		t.Fatalf("a merged issue was delivered again %+v", r)
	}
}

// Another issue's lane holds the re-delivered issue like any eligible
// revision: it is recorded admission-only and waits for the lane.
func TestRedeliveredIssueWaitsForAnotherLane(t *testing.T) {
	f := laneSetup(t, 200)
	f.scan(t)
	_, publication := f.publishedLane(t, 200, 45)
	f.strand(t, publication, 200, "superseded", "clock_timestamp()")
	// Another issue's lane is pending (generating).
	repo := f.poller.Config.Repository
	other := f.workItem(t, repo, 201, "running", 0)
	f.execution(t, repo, other, "claimed", -2)
	r := f.scan(t)
	if r.Recorded != 0 || len(r.Holds) != 1 || r.Holds[0].Blocker != 201 || len(r.Queued) != 1 || r.Queued[0] != 200 {
		t.Fatalf("a re-delivered issue did not wait for another lane %+v", r)
	}
	if _, queued := f.admissionOnly(t, 200); !queued {
		t.Fatal("the held re-delivery was not recorded admission-only")
	}
	if r.Holds[0].Reason != store.LaneHoldReason {
		t.Fatal("hold reason", r.Holds[0].Reason)
	}
}
