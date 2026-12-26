package store

import (
	"context"
	"testing"
	"time"
)

// The end-of-scan sweeps leave out the issues a scan skipped because their
// authorization was unavailable (issue #1732 stage 3 part 2b, design v1.2
// M1): their holds and open disposition rows stay, every other unrenewed
// one is released or superseded, and an empty list sweeps as before.
func TestSweepsLeaveTheSkippedIssuesOut(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	for issue := 1; issue <= 3; issue++ {
		if _, err := f.requestDisposition(issue, dispositionRevision(byte('a'+issue)), dispositionRevision('f'), dispositionRevision('e')); err != nil {
			t.Fatal(err)
		}
		f.seedDisposition(issue, `requested_at=clock_timestamp()-interval '2 hours',observed_at=clock_timestamp()-interval '1 hour'`)
		if _, err := f.admin.Pool.Exec(`INSERT INTO intake_lane_holds(repository,issue_number,blocking_issue,reason,cause,held_since,observed_at)
 VALUES($1,$2,9,'repository-busy','',clock_timestamp()-interval '1 hour',clock_timestamp()-interval '1 hour')`, f.repository, issue); err != nil {
			t.Fatal(err)
		}
	}
	since := time.Now()
	held := func() map[int]bool {
		out := map[int]bool{}
		rows, err := f.admin.Pool.Query(`SELECT issue_number FROM intake_lane_holds WHERE repository=$1 AND released_at IS NULL`, f.repository)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var n int
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			out[n] = true
		}
		return out
	}
	for _, bad := range [][]int{{0}, {-1}, make([]int, 10001)} {
		if _, err := SupersedeUnobservedDispositions(ctx, f.intake, f.repository, since, bad); err == nil {
			t.Fatal("an invalid except list was accepted", len(bad))
		}
		if _, err := ReleaseStaleHolds(ctx, f.intake, f.repository, since, bad); err == nil {
			t.Fatal("an invalid except list was accepted", len(bad))
		}
		if err := ReleaseRepositoryHolds(ctx, f.intake, f.repository, bad); err == nil {
			t.Fatal("an invalid except list was accepted", len(bad))
		}
	}
	if n, err := SupersedeUnobservedDispositions(ctx, f.intake, f.repository, since, []int{2, 3}); err != nil || n != 1 {
		t.Fatal("supersede with except", n, err)
	}
	if state, _ := f.dispositionState(2); state != DispositionPending {
		t.Fatal("a skipped issue's row was superseded", state)
	}
	if err := ReleaseRepositoryHolds(ctx, f.intake, f.repository, []int{2, 3}); err != nil {
		t.Fatal(err)
	}
	if h := held(); len(h) != 2 || !h[2] || !h[3] {
		t.Fatal("repository holds released around the except list", h)
	}
	if n, err := ReleaseStaleHolds(ctx, f.intake, f.repository, since, []int{2}); err != nil || n != 1 {
		t.Fatal("stale holds with except", n, err)
	}
	if h := held(); len(h) != 1 || !h[2] {
		t.Fatal("stale holds released around the except list", h)
	}
	if n, err := SupersedeUnobservedDispositions(ctx, f.intake, f.repository, since, nil); err != nil || n != 2 {
		t.Fatal("supersede without except", n, err)
	}
	if n, err := ReleaseStaleHolds(ctx, f.intake, f.repository, since, nil); err != nil || n != 0 {
		t.Fatal("stale holds without except", n, err)
	}
}
