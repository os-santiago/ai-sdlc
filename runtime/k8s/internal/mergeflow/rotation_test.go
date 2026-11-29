package mergeflow

import (
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

func pub(c string) string { return "publication-" + strings.Repeat(c, 64) }

// The cursor is the last selected publication; parked ones are listed until
// their park ends; a nil rotation selects in publication order.
func TestRotationCursorAndParking(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	r := &Rotation{now: func() time.Time { return now }}
	if got := (*Rotation)(nil).snapshot(); got.After != "" || len(got.Parked) != 0 {
		t.Fatal("nil rotation", got)
	}
	r.observed(pub("a"), "", false, nil)
	r.observed(pub("c"), ParkClosed, true, nil)
	r.observed(pub("b"), "", false, nil)
	got := r.snapshot()
	if got.After != pub("b") || strings.Join(got.Parked, ",") != pub("c") {
		t.Fatal("snapshot", got)
	}
	now = now.Add(ParkFirst)
	if got = r.snapshot(); len(got.Parked) != 0 {
		t.Fatal("park did not end", got)
	}
	now = now.Add(rotationMemory + time.Minute)
	if got = r.snapshot(); len(r.entries) != 0 || got.After != pub("b") {
		t.Fatal("old entries kept or cursor lost", got)
	}
}

// The per-publication state never grows past what the store accepts, and
// evicting it never changes the cursor.
func TestRotationIsBounded(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	r := &Rotation{now: func() time.Time { return now }}
	hex := "0123456789abcdef"
	id := func(prefix string, i int) string {
		return "publication-" + strings.Repeat(prefix, 60) + string(hex[i/256%16]) + string(hex[i/16%16]) + string(hex[i%16]) + "0"
	}
	for i := 0; i < store.MaxMergeRotation+40; i++ {
		now = now.Add(time.Second)
		r.observed(id("0", i), "", true, &Wait{Reasons: []string{"checks-not-passed"}})
	}
	if len(r.entries) != store.MaxMergeRotation || r.snapshot().After != id("0", store.MaxMergeRotation+39) {
		t.Fatal("rotation size or cursor", len(r.entries))
	}
	if _, kept := r.entries[id("0", store.MaxMergeRotation+39)]; !kept {
		t.Fatal("newest entry dropped")
	}
	if _, kept := r.entries[id("0", 0)]; kept {
		t.Fatal("oldest entry kept")
	}
	// A table full of parked entries leaves a new one untracked but still
	// moves the cursor.
	p := &Rotation{now: func() time.Time { return now }}
	for i := 0; i < store.MaxMergeRotation; i++ {
		now = now.Add(time.Second) // distinct times, so evicting a parked entry would be visible
		p.observed(id("1", i), ParkClosed, true, nil)
	}
	p.observed(pub("e"), "", false, nil)
	if _, tracked := p.entries[pub("e")]; tracked || len(p.entries) != store.MaxMergeRotation || p.snapshot().After != pub("e") {
		t.Fatal("parked entries evicted or cursor not moved")
	}
}

// Wait counts follow each publication's latest gate observation: a poll that
// could not observe the gate keeps the last wait, a ready or closed gate
// clears it, and an old wait stops counting.
func TestRotationSummarizesLatestWaits(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	r := &Rotation{now: func() time.Time { return now }}
	threads := &Wait{State: "merge-waiting-for-review-threads", Reasons: []string{"review-threads-unresolved", "native-merge-not-ready"}, UnresolvedThreads: 2}
	checks := &Wait{State: "merge-waiting-for-checks", Reasons: []string{"checks-not-passed", "review-threads-unresolved"}, UnresolvedThreads: 1}
	r.observed(pub("a"), "", true, threads)
	r.observed(pub("b"), "", true, checks)
	threads.Reasons[0] = "mutated"
	got := r.Waits()
	if got.Reasons["review-threads-unresolved"] != 2 || got.Reasons["checks-not-passed"] != 1 || got.Reasons["native-merge-not-ready"] != 1 || got.UnresolvedThreads != 3 {
		t.Fatal("summary", got)
	}
	r.observed(pub("a"), "", false, nil) // gate unavailable: wait kept
	if r.Waits().UnresolvedThreads != 3 {
		t.Fatal("unobserved gate cleared a wait")
	}
	r.observed(pub("b"), "", true, nil) // ready or closed: cleared
	if got = r.Waits(); got.Reasons["checks-not-passed"] != 0 || got.UnresolvedThreads != 2 {
		t.Fatal("observed gate kept a wait", got)
	}
	now = now.Add(WaitMemory + time.Second)
	if got = r.Waits(); len(got.Reasons) != 0 || got.UnresolvedThreads != 0 {
		t.Fatal("old wait counted", got)
	}
	if got = (*Rotation)(nil).Waits(); len(got.Reasons) != 0 {
		t.Fatal("nil rotation", got)
	}
}

// A pull request that stays closed is parked for longer each time, then for a
// week, and is never forgotten while parked; any other observation ends the
// backoff. Parked publications are counted by reason.
func TestRotationParkBackoff(t *testing.T) {
	if parkFor(1) != ParkFirst || parkFor(2) != 2*ParkFirst || parkFor(6) != ParkBackoffCap || parkFor(7) != ParkFinal || parkFor(40) != ParkFinal {
		t.Fatal("backoff", parkFor(1), parkFor(2), parkFor(6), parkFor(7))
	}
	now := time.Unix(1_800_000_000, 0)
	r := &Rotation{now: func() time.Time { return now }}
	for n := 1; n <= 7; n++ {
		r.observed(pub("a"), ParkClosed, true, nil)
		if got := r.entries[pub("a")].parkedUntil.Sub(now); got != parkFor(n) {
			t.Fatalf("observation %d parked for %v", n, got)
		}
		now = now.Add(parkFor(n) + time.Second)
	}
	r.observed(pub("a"), ParkClosed, true, nil)
	now = now.Add(2 * rotationMemory)
	if got := r.snapshot(); len(got.Parked) != 1 || r.Waits().Parked[ParkClosed] != 1 {
		t.Fatal("a parked publication was forgotten", got)
	}
	r.observed(pub("a"), "", true, nil) // reopened
	r.observed(pub("a"), ParkClosed, true, nil)
	if got := r.entries[pub("a")].parkedUntil.Sub(now); got != ParkFirst {
		t.Fatal("backoff survived a reopen", got)
	}
	// The backoff count does not carry across park reasons.
	for range 3 {
		r.observed(pub("c"), ParkClosed, true, nil)
	}
	r.observed(pub("c"), ParkMergedOutside, true, nil)
	if got := r.entries[pub("c")].parkedUntil.Sub(now); got != ParkFirst {
		t.Fatal("backoff carried across park reasons", got)
	}
	r.observed(pub("c"), "", true, nil)
	r.observed(pub("b"), ParkMergedOutside, true, nil)
	if w := r.Waits(); w.Parked[ParkClosed] != 1 || w.Parked[ParkMergedOutside] != 1 {
		t.Fatal("parked counts", w.Parked)
	}
}

// With many publications each is observed only once per cycle, so a wait
// counts for three estimated cycles rather than a fixed half hour.
func TestRotationWaitMemoryFollowsTheBacklog(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	r := &Rotation{now: func() time.Time { return now }}
	hex := "0123456789abcdef"
	wait := &Wait{Reasons: []string{"review-threads-unresolved"}, UnresolvedThreads: 1}
	for i := 0; i < 100; i++ {
		r.observed("publication-"+strings.Repeat("7", 61)+string(hex[i/16%16])+string(hex[i%16])+"0", "", true, wait)
		now = now.Add(time.Minute)
	}
	// The first publication was observed 100 minutes ago, beyond the base
	// memory, but within three cycles of 100 one-minute polls.
	if w := r.Waits(); w.Reasons["review-threads-unresolved"] != 100 || w.UnresolvedThreads != 100 {
		t.Fatal("backlog waits undercounted", w)
	}
	now = now.Add(5 * time.Hour)
	if w := r.Waits(); w.Reasons["review-threads-unresolved"] != 0 {
		t.Fatal("stale waits counted", w)
	}
	small := &Rotation{now: func() time.Time { return now }}
	small.observed(pub("a"), "", true, wait)
	now = now.Add(WaitMemory + time.Second)
	if w := small.Waits(); w.Reasons["review-threads-unresolved"] != 0 {
		t.Fatal("base memory not applied", w)
	}
}
