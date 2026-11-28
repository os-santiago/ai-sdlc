package mergeflow

import (
	"sort"
	"sync"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// ParkClosed is how long a publication whose pull request was observed closed
// (or merged outside the controller) is not selected again. After it the
// publication is observed once more, so a reopened pull request resumes.
const ParkClosed = 30 * time.Minute

// Rotation remembers, in the release manager's memory only, which
// publication the last poll selected, so the next selection continues after
// it in publication order and wraps around (store.MergeRotation): one
// publication whose gate stays unready cannot hold later ones, and every
// eligible publication is reached in turn however many there are. It also
// parks publications whose pull request was observed closed and keeps each
// publication's latest wait for the metrics. That per-publication state holds
// IDs, times and bounded waits only, is bounded by store.MaxMergeRotation and
// forgets entries a day old; it never affects which publication comes next
// except by parking. Losing it on restart is safe: selection starts again
// from the oldest. The zero value is ready.
type Rotation struct {
	mu      sync.Mutex
	last    string
	entries map[string]rotationEntry
	now     func() time.Time
}

type rotationEntry struct {
	observed, parkedUntil time.Time
	// wait is the latest wait the gate reported for the publication, and
	// waitAt when it was observed.
	wait   *Wait
	waitAt time.Time
}

// WaitMemory is how long a publication's latest wait counts in WaitSummary
// without being observed again.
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

// snapshot returns the selection cursor and the publications still parked.
func (r *Rotation) snapshot() store.MergeRotation {
	if r == nil {
		return store.MergeRotation{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.clock()
	out := store.MergeRotation{After: r.last, Parked: []string{}}
	for id, e := range r.entries {
		if now.Sub(e.observed) > rotationMemory {
			delete(r.entries, id)
			continue
		}
		if e.parkedUntil.After(now) {
			out.Parked = append(out.Parked, id)
		}
	}
	sort.Strings(out.Parked)
	return out
}

// observed records that a publication was just observed; park also keeps it
// out of selection for that long. When gateObserved, wait replaces the
// publication's latest wait (nil clears it); otherwise the previous wait is
// kept.
func (r *Rotation) observed(id string, park time.Duration, gateObserved bool, wait *Wait) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entries == nil {
		r.entries = map[string]rotationEntry{}
	}
	now := r.clock()
	r.last = id
	if _, known := r.entries[id]; !known && len(r.entries) >= store.MaxMergeRotation {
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
	e := rotationEntry{observed: now, wait: r.entries[id].wait, waitAt: r.entries[id].waitAt}
	if park > 0 {
		e.parkedUntil = now.Add(park)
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

// WaitSummary counts the publications whose latest wait was observed within
// WaitMemory: per gate reason, and their known unresolved review threads.
// Polls that handle a queued request or a reconciliation change nothing, so
// the counts do not drop while a publication still waits.
type WaitSummary struct {
	Reasons           map[string]int
	UnresolvedThreads int
}

// Waits returns the current WaitSummary. A nil rotation has none.
func (r *Rotation) Waits() WaitSummary {
	out := WaitSummary{Reasons: map[string]int{}}
	if r == nil {
		return out
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.clock()
	for _, e := range r.entries {
		if e.wait == nil || now.Sub(e.waitAt) > WaitMemory {
			continue
		}
		for _, reason := range e.wait.Reasons {
			out.Reasons[reason]++
		}
		out.UnresolvedThreads += e.wait.UnresolvedThreads
	}
	return out
}
