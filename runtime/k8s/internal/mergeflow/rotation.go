package mergeflow

import (
	"sort"
	"sync"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Park reasons: why a publication is not selected for a while.
const (
	ParkClosed        = "closed"
	ParkMergedOutside = "merged-outside"
	// ParkRefusalDenied: the gate observed a required check failed for
	// good, but the journal refused to record the stop (for example a
	// binary running before migration 0053). The same backoff keeps the
	// stop log and metric from repeating every poll.
	ParkRefusalDenied = "refusal-denied"
)

// ParkReasons is the closed set of park reasons.
var ParkReasons = []string{ParkClosed, ParkMergedOutside, ParkRefusalDenied}

// Park durations. A publication observed closed (or merged outside the
// controller) is parked for ParkFirst; each further consecutive observation
// of the same doubles the park, up to ParkBackoffCap; after that it is parked
// for ParkFinal, so a pull request that stays closed is not observed again
// for a week (or until the release manager restarts). Any other observation
// ends the backoff, so a reopened pull request resumes.
const (
	ParkFirst      = 30 * time.Minute
	ParkBackoffCap = 16 * time.Hour
	ParkFinal      = 7 * 24 * time.Hour
)

// parkFor is the park after the n-th consecutive closed observation (n >= 1).
func parkFor(n int) time.Duration {
	d := ParkFirst
	for i := 1; i < n; i++ {
		d *= 2
		if d > ParkBackoffCap {
			return ParkFinal
		}
	}
	return d
}

// Rotation remembers, in the release manager's memory only, which
// publication the last poll selected, so the next selection continues after
// it in publication order and wraps around (store.MergeRotation): one
// publication whose gate stays unready cannot hold later ones, and every
// eligible publication is reached in turn however many there are, with O(1)
// state. It also parks publications whose pull request was observed closed
// and keeps each publication's latest wait for the metrics. That
// per-publication state holds IDs, times and bounded waits only, is bounded
// by store.MaxMergeRotation, forgets unparked entries a day old, and never
// affects which publication comes next except by parking. Losing it on
// restart is safe: selection starts again from the oldest. The zero value is
// ready.
type Rotation struct {
	mu      sync.Mutex
	last    string
	entries map[string]rotationEntry
	now     func() time.Time
	// lastAt and gap estimate the time between polls that select a
	// publication, so a wait counts for as long as a full cycle takes.
	lastAt time.Time
	gap    time.Duration
}

type rotationEntry struct {
	observed, parkedUntil time.Time
	parkReason            string
	parkCount             int
	// wait is the latest wait the gate reported for the publication, and
	// waitAt when it was observed.
	wait   *Wait
	waitAt time.Time
}

// WaitMemory is the least time a publication's latest wait counts in
// WaitSummary without being observed again. With many publications the
// memory grows to three estimated selection cycles (see waitMemory), so a
// waiting publication still counts between its turns.
const WaitMemory = 30 * time.Minute

const rotationMemory = 24 * time.Hour

// NewRotation returns a rotation on the given clock (nil uses time.Now).
func NewRotation(clock func() time.Time) *Rotation { return &Rotation{now: clock} }

func (r *Rotation) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// forget drops unparked entries not observed for a day. Callers hold mu.
func (r *Rotation) forget(now time.Time) {
	for id, e := range r.entries {
		if !e.parkedUntil.After(now) && now.Sub(e.observed) > rotationMemory {
			delete(r.entries, id)
		}
	}
}

// snapshot returns the selection cursor and the publications still parked.
func (r *Rotation) snapshot() store.MergeRotation {
	if r == nil {
		return store.MergeRotation{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.clock()
	r.forget(now)
	out := store.MergeRotation{After: r.last, Parked: []string{}}
	for id, e := range r.entries {
		if e.parkedUntil.After(now) {
			out.Parked = append(out.Parked, id)
		}
	}
	sort.Strings(out.Parked)
	return out
}

// observed records that a selected publication was just observed. park is a
// park reason ("" for none). When gateObserved, wait replaces the
// publication's latest wait (nil clears it); otherwise the previous wait is
// kept.
func (r *Rotation) observed(id string, park string, gateObserved bool, wait *Wait) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entries == nil {
		r.entries = map[string]rotationEntry{}
	}
	now := r.clock()
	if !r.lastAt.IsZero() && now.After(r.lastAt) {
		step := now.Sub(r.lastAt)
		if r.gap == 0 {
			r.gap = step
		} else {
			r.gap += (step - r.gap) / 8
		}
	}
	r.last, r.lastAt = id, now
	previous, known := r.entries[id]
	if !known && len(r.entries) >= store.MaxMergeRotation {
		// Full: forget the least recently observed unparked entry (its wait
		// stops counting; selection order does not depend on it). A full
		// table of parked entries leaves the new one untracked: it is then
		// neither parked nor counted, and still selected in turn.
		oldest, at := "", now
		for k, e := range r.entries {
			if !e.parkedUntil.After(now) && e.observed.Before(at) {
				oldest, at = k, e.observed
			}
		}
		if oldest == "" {
			return
		}
		delete(r.entries, oldest)
	}
	e := rotationEntry{observed: now, wait: previous.wait, waitAt: previous.waitAt}
	if park != "" {
		e.parkReason, e.parkCount = park, 1
		if previous.parkReason == park {
			e.parkCount = previous.parkCount + 1
		}
		e.parkedUntil = now.Add(parkFor(e.parkCount))
	}
	if gateObserved {
		e.wait, e.waitAt = nil, time.Time{}
		if wait != nil {
			copied := *wait
			copied.Reasons = append([]string{}, wait.Reasons...)
			e.wait, e.waitAt = &copied, now
		}
	}
	r.entries[id] = e
}

// waitMemory is how long a wait counts: WaitMemory, or three estimated
// selection cycles (tracked publications times the poll gap) when longer,
// capped at a day. Callers hold mu.
func (r *Rotation) waitMemory() time.Duration {
	memory := WaitMemory
	if cycle := time.Duration(len(r.entries)) * r.gap; 3*cycle > memory {
		memory = 3 * cycle
	}
	if memory > rotationMemory {
		memory = rotationMemory
	}
	return memory
}

// WaitSummary counts the publications whose latest wait is still current
// (waitMemory): per gate reason, and their known unresolved review threads.
// Parked counts the publications parked now, per park reason. Polls that
// handle a queued request or a reconciliation change nothing, so the counts
// do not drop while a publication still waits.
type WaitSummary struct {
	Reasons           map[string]int
	UnresolvedThreads int
	Parked            map[string]int
}

// Waits returns the current WaitSummary. A nil rotation has none.
func (r *Rotation) Waits() WaitSummary {
	out := WaitSummary{Reasons: map[string]int{}, Parked: map[string]int{}}
	if r == nil {
		return out
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.clock()
	memory := r.waitMemory()
	for _, e := range r.entries {
		if e.parkedUntil.After(now) {
			out.Parked[e.parkReason]++
		}
		if e.wait == nil || now.Sub(e.waitAt) > memory {
			continue
		}
		for _, reason := range e.wait.Reasons {
			out.Reasons[reason]++
		}
		out.UnresolvedThreads += e.wait.UnresolvedThreads
	}
	return out
}
