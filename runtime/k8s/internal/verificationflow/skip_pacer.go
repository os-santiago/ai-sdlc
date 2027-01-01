package verificationflow

import (
	"strconv"
	"sync"
	"time"
)

// SkipLogWindow is how often a malformed reconciliation row of one request
// is logged again: such a row stays until an operator removes it, and every
// poll would otherwise log it.
const SkipLogWindow = 10 * time.Minute

// skipPacerLimit bounds the requests a SkipPacer remembers.
const skipPacerLimit = 256

// SkipPacer paces the malformed-row log of reconciliation per request. The
// zero value is ready; it is safe for concurrent use.
type SkipPacer struct {
	mu   sync.Mutex
	last map[string]time.Time
}

// Due reports whether id's malformed rows should be logged at now, and if so
// records it. Entries older than the window are forgotten; when the memory
// is full, an unknown request is logged without being remembered.
func (p *SkipPacer) Due(id string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.last == nil {
		p.last = map[string]time.Time{}
	}
	if at, ok := p.last[id]; ok && now.Sub(at) < SkipLogWindow {
		return false
	}
	for key, at := range p.last {
		if now.Sub(at) >= SkipLogWindow {
			delete(p.last, key)
		}
	}
	if len(p.last) < skipPacerLimit {
		p.last[id] = now
	}
	return true
}

// dueGroups groups skipped rows by request in first-seen order with their
// counts, and returns the requests due for a log line.
func (p *SkipPacer) dueGroups(skipped []string, now time.Time) ([]string, map[string]int) {
	counts := map[string]int{}
	var order []string
	for _, id := range skipped {
		if counts[id] == 0 {
			order = append(order, id)
		}
		counts[id]++
	}
	var due []string
	for _, id := range order {
		if p.Due(id, now) {
			due = append(due, id)
		}
	}
	return due, counts
}

// LogSkipped returns the bounded log lines for the due malformed rows of one
// reconciliation listing, for example
// "verification cleanup reconciliation: skipped=1 malformed request=verification-…".
func (p *SkipPacer) LogSkipped(prefix string, skipped []string, now time.Time) []string {
	due, counts := p.dueGroups(skipped, now)
	lines := make([]string, 0, len(due))
	for _, id := range due {
		request := id
		if request == "" {
			request = "unknown"
		}
		lines = append(lines, prefix+" cleanup reconciliation: skipped="+strconv.Itoa(counts[id])+" malformed request="+request)
	}
	return lines
}
