package flowconsole

import (
	"maps"
	"sync"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
)

// Entry is an event with its cursor: a process-local sequence number
// assigned on first observation. Cursors increase strictly; an SSE client
// resumes with Last-Event-ID or ?since= and receives every later entry still
// retained.
type Entry struct {
	Cursor uint64
	Event  flowevent.Event
}

// Status describes the event source for the UI banner. Source errors are a
// fixed vocabulary; driver or SQL text is never exposed.
type Status struct {
	Source     string    `json:"source"`
	Healthy    bool      `json:"healthy"`
	Problem    string    `json:"problem,omitempty"`
	ObservedAt time.Time `json:"observedAt,omitempty"`
	Truncated  bool      `json:"truncated,omitempty"`
	Window     string    `json:"window,omitempty"`
	// BoundRepository is the repository the installation serves (issue
	// #1757), as the chart passes it: the authority policy's repository, or
	// empty when the installation is unbound. The console scopes nothing by
	// it (#1647).
	BoundRepository string `json:"boundRepository,omitempty"`
	// Unbound is set only on the explicit signal (the chart's
	// runtime.unbound): the page then shows "no bound repository". An empty
	// BoundRepository alone (an older chart, or a console started without
	// the setting) is an unknown binding and shows nothing.
	Unbound bool `json:"unbound,omitempty"`
}

// ValidBinding reports whether a bound repository and the explicit unbound
// signal agree: an unbound installation names no repository.
func ValidBinding(repository string, unbound bool) bool {
	return ValidBoundRepository(repository) && !(unbound && repository != "")
}

// ValidBoundRepository reports whether raw is empty (no bound repository)
// or one owner/name repository the authority policy admits: the chart passes
// the policy's repository, so the console accepts exactly what the policy
// does (authority.ValidRepository), example/.github included.
func ValidBoundRepository(raw string) bool {
	return raw == "" || authority.ValidRepository(raw)
}

// ProblemConnecting is the status problem while the console has not yet
// reached the journal database at startup (for example on a fresh install,
// before PostgreSQL or the console's role is ready). It is retried with
// bounded backoff; readiness stays false until the first successful read.
const ProblemConnecting = "journal-connecting"

// Hub retains at most capacity entries, de-duplicates by event id, and wakes
// subscribers on every append or status change.
type Hub struct {
	mu          sync.Mutex
	capacity    int
	entries     []Entry
	cursor      uint64
	seen        map[string]time.Time
	status      Status
	bound       string // Status.BoundRepository, kept across SetStatus
	unbound     bool   // Status.Unbound, kept across SetStatus
	partial     bool
	evicted     uint64 // highest cursor dropped by the capacity bound
	subscribers map[chan struct{}]struct{}
}

// NewHub creates a hub. capacity bounds memory and replay size.
func NewHub(capacity int, source string) *Hub {
	if capacity < 1 {
		capacity = 1
	}
	return &Hub{capacity: capacity, seen: map[string]time.Time{}, subscribers: map[chan struct{}]struct{}{}, status: Status{Source: source}}
}

// Publish appends events not seen before, in the given order, and returns
// how many were new. Events must already be valid.
func (h *Hub) Publish(events []flowevent.Event) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	added := 0
	for _, e := range events {
		if _, ok := h.seen[e.ID]; ok {
			continue
		}
		h.cursor++
		h.seen[e.ID] = e.Time
		h.entries = append(h.entries, Entry{Cursor: h.cursor, Event: e})
		added++
	}
	if over := len(h.entries) - h.capacity; over > 0 {
		for _, e := range h.entries[:over] {
			h.evicted = max(h.evicted, e.Cursor)
		}
		h.entries = append([]Entry(nil), h.entries[over:]...)
	}
	if added > 0 {
		h.notify()
	}
	return added
}

// Revise replaces each retained event that events carry again under the same
// id with different content, when revisable admits it: the old entry is
// removed and the new one appended with a new cursor, so a connected page
// receives it (and replaces its copy by id). It returns how many were
// replaced. Publish never does this: an id is published once, and only the
// collector revises, for the reads that a partial journal left incomplete
// (see Collector.Poll).
func (h *Hub) Revise(events []flowevent.Event, revisable func(flowevent.Event) bool) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	index := make(map[string]int, len(h.entries))
	for i, e := range h.entries {
		index[e.Event.ID] = i
	}
	drop := map[int]bool{}
	var revised []flowevent.Event
	for _, e := range events {
		i, ok := index[e.ID]
		if !ok || drop[i] || !revisable(e) || sameEvent(h.entries[i].Event, e) {
			continue
		}
		drop[i] = true
		revised = append(revised, e)
	}
	if len(revised) == 0 {
		return 0
	}
	kept := make([]Entry, 0, len(h.entries))
	for i, e := range h.entries {
		if !drop[i] {
			kept = append(kept, e)
		}
	}
	for _, e := range revised {
		h.cursor++
		h.seen[e.ID] = e.Time
		kept = append(kept, Entry{Cursor: h.cursor, Event: e})
	}
	h.entries = kept
	h.notify()
	return len(revised)
}

// Refresh keeps each event refreshable admits current in the buffer: a
// retained copy with different content is replaced (as Revise does), and an
// event whose id was published before but is no longer retained (the
// capacity bound evicted it) is appended again rather than dropped as seen.
// An event never published is left to Publish. It returns how many entries
// were replaced or appended. The collector refreshes intake holds, whose
// renewals and release must reach a page even after a burst of other events
// pushed the hold out of the buffer.
func (h *Hub) Refresh(events []flowevent.Event, refreshable func(flowevent.Event) bool) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	index := make(map[string]int, len(h.entries))
	for i, e := range h.entries {
		index[e.Event.ID] = i
	}
	drop := map[int]bool{}
	var fresh []flowevent.Event
	queued := map[string]bool{}
	for _, e := range events {
		if !refreshable(e) || queued[e.ID] {
			continue
		}
		if i, ok := index[e.ID]; ok {
			if drop[i] || sameEvent(h.entries[i].Event, e) {
				continue
			}
			drop[i] = true
		} else if _, seen := h.seen[e.ID]; !seen {
			continue
		}
		queued[e.ID] = true
		fresh = append(fresh, e)
	}
	if len(fresh) == 0 {
		return 0
	}
	kept := make([]Entry, 0, len(h.entries)+len(fresh))
	for i, e := range h.entries {
		if !drop[i] {
			kept = append(kept, e)
		}
	}
	for _, e := range fresh {
		h.cursor++
		h.seen[e.ID] = e.Time
		kept = append(kept, Entry{Cursor: h.cursor, Event: e})
	}
	if over := len(kept) - h.capacity; over > 0 {
		for _, e := range kept[:over] {
			h.evicted = max(h.evicted, e.Cursor)
		}
		kept = append([]Entry(nil), kept[over:]...)
	}
	h.entries = kept
	h.notify()
	return len(fresh)
}

func sameEvent(a, b flowevent.Event) bool {
	return a.Time.Equal(b.Time) && a.Kind == b.Kind && a.Step == b.Step && a.Diagnostic == b.Diagnostic && a.DurationMs == b.DurationMs &&
		a.LatencyMs == b.LatencyMs && maps.Equal(a.Attributes, b.Attributes)
}

// markPartial records whether the latest journal read was partial and
// returns whether the read before it was.
func (h *Hub) markPartial(partial bool) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	was := h.partial
	h.partial = partial
	return was
}

// Forget drops de-duplication memory for events older than cutoff, so the
// id set stays bounded by the collector window, but never for an id in
// current: the ids the latest poll derived. An event time can lie before the
// window while its row is still selected (for example a work item created
// long ago that changed today); forgetting it would re-publish it with a new
// cursor on every poll and push real history out of the buffer.
func (h *Hub) Forget(cutoff time.Time, current map[string]bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, at := range h.seen {
		if at.Before(cutoff) && !current[id] {
			delete(h.seen, id)
		}
	}
}

// SetBinding sets the binding every later status names
// (Status.BoundRepository and Status.Unbound) and wakes subscribers when it
// changes. The source's own status updates never change it.
func (h *Hub) SetBinding(repository string, unbound bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.bound, h.unbound = repository, unbound
	if h.status.BoundRepository != repository || h.status.Unbound != unbound {
		h.status.BoundRepository, h.status.Unbound = repository, unbound
		h.notify()
	}
}

// SetStatus records the source state and wakes subscribers when it changes.
// The binding is the hub's (SetBinding), whatever s names.
func (h *Hub) SetStatus(s Status) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s.BoundRepository, s.Unbound = h.bound, h.unbound
	changed := s.Healthy != h.status.Healthy || s.Problem != h.status.Problem || s.Truncated != h.status.Truncated
	h.status = s
	if changed {
		h.notify()
	}
}

// Status returns the current source state.
func (h *Hub) Status() Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.status
}

// Events returns every retained event, oldest first.
func (h *Hub) Events() []flowevent.Event {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]flowevent.Event, len(h.entries))
	for i, e := range h.entries {
		out[i] = e.Event
	}
	return out
}

// Since returns retained entries after cursor (at most limit), the current
// cursor, and whether entries after cursor were already evicted (a gap).
func (h *Hub) Since(cursor uint64, limit int) ([]Entry, uint64, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	// Only capacity evictions open a gap: a revised entry (Revise) moved to
	// the end under a new cursor is not missing.
	gap := cursor > 0 && cursor < h.evicted
	start := len(h.entries)
	for i, e := range h.entries {
		if e.Cursor > cursor {
			start = i
			break
		}
	}
	out := h.entries[start:]
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return append([]Entry(nil), out...), h.cursor, gap
}

// Tail returns the newest n retained entries (the replay of recent history).
func (h *Hub) Tail(n int) []Entry {
	h.mu.Lock()
	defer h.mu.Unlock()
	start := 0
	if n > 0 && len(h.entries) > n {
		start = len(h.entries) - n
	}
	return append([]Entry(nil), h.entries[start:]...)
}

// Subscribe returns a channel that receives a signal (coalesced) after each
// change, and a function that unsubscribes.
func (h *Hub) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	h.subscribers[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subscribers, ch)
		h.mu.Unlock()
	}
}

func (h *Hub) notify() {
	for ch := range h.subscribers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}
