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
	r.observed(pub("a"), 0, false, nil)
	r.observed(pub("c"), ParkClosed, true, nil)
	r.observed(pub("b"), 0, false, nil)
	got := r.snapshot()
	if got.After != pub("b") || strings.Join(got.Parked, ",") != pub("c") {
		t.Fatal("snapshot", got)
	}
	now = now.Add(ParkClosed)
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
		r.observed(id("0", i), 0, true, &Wait{Reasons: []string{"checks-not-passed"}})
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
		p.observed(id("1", i), ParkClosed, true, nil)
	}
	p.observed(pub("e"), 0, false, nil)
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
	r.observed(pub("a"), 0, true, threads)
	r.observed(pub("b"), 0, true, checks)
	threads.Reasons[0] = "mutated"
	got := r.Waits()
	if got.Reasons["review-threads-unresolved"] != 2 || got.Reasons["checks-not-passed"] != 1 || got.Reasons["native-merge-not-ready"] != 1 || got.UnresolvedThreads != 3 {
		t.Fatal("summary", got)
	}
	r.observed(pub("a"), 0, false, nil) // gate unavailable: wait kept
	if r.Waits().UnresolvedThreads != 3 {
		t.Fatal("unobserved gate cleared a wait")
	}
	r.observed(pub("b"), 0, true, nil) // ready or closed: cleared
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
