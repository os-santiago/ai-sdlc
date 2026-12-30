package flowconsole

import (
	"context"
	"io"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// JournalReader is the read side of the collector; store.ReadFlowJournal in
// production, a stub in tests.
type JournalReader func(ctx context.Context, since time.Time, limit int) (store.FlowJournal, error)

// Collector polls the journal on a short interval. Each poll re-reads the
// bounded window (work that started within Window), derives events and
// publishes only ids not published before: the journal holds mutable state
// rows, so a stage's later facts appear as new events on a later poll.
type Collector struct {
	Hub      *Hub
	Read     JournalReader
	Interval time.Duration
	Window   time.Duration
	Limit    int
	Options  DeriveOptions
}

// Poll performs one read and publish. It returns the number of new events.
func (c Collector) Poll(ctx context.Context, now time.Time) (int, error) {
	j, err := c.Read(ctx, now.Add(-c.Window), c.Limit)
	if err != nil {
		c.Hub.SetStatus(Status{Source: "journal", Healthy: false, Problem: "journal-unavailable", ObservedAt: c.Hub.Status().ObservedAt, Window: c.Window.String()})
		return 0, err
	}
	events := Derive(j, c.Options)
	if c.Hub.markPartial(j.Partial) && !j.Partial {
		// The first complete read after a partial one (an optional journal
		// granted while the console runs): a verification refusal or stop
		// published from a partial read may have lacked its stop record
		// (verification_stops), so it carried the last-effect time and no
		// decision, and a failed review verdict its findings
		// (review_findings); revise them instead of waiting for a restart. A read that is
		// still partial never revises, so it can never downgrade a copy taken
		// from a complete read. Every other event keeps its first-read content
		// (see admissions in derive.go).
		c.Hub.Revise(events, stopVerdict)
	}
	// Intake holds change in place: a renewal moves the event's time and
	// waitedMs, a release closes it. Refresh them every poll so a page sees
	// the current hold instead of its first copy (Publish keeps an id's
	// first content), even after the capacity bound evicted it.
	// A stranded publication's blocked event changes in place when its
	// recorded reason changes (issue #1508).
	c.Hub.Refresh(events, func(e flowevent.Event) bool { return intakeHold(e) || strandingEvent(e) })
	added := c.Hub.Publish(events)
	current := make(map[string]bool, len(events))
	for _, e := range events {
		current[e.ID] = true
	}
	c.Hub.Forget(j.ObservedAt.Add(-c.Window-time.Hour), current)
	problem := ""
	switch {
	case j.Truncated:
		problem = "window-truncated"
	case j.Partial:
		// An optional journal (tool calls, external review, repair lineage
		// and decisions, verification stops) is not granted yet (roles
		// provisioned by an earlier release): every other stage is shown.
		problem = "journal-partial"
	}
	c.Hub.SetStatus(Status{Source: "journal", Healthy: true, Problem: problem, ObservedAt: j.ObservedAt, Truncated: j.Truncated, Window: c.Window.String()})
	return added, nil
}

// stopVerdict reports a verification refusal or stop, the events a stop
// record (verification_stops) changes, a failed review verdict, whose
// enumerated findings (review_findings, issue #1504) a partial read lacked,
// and a failed repair decision, which a read without the repair lineage
// (execution_repairs) could not name a spent repair budget (issue #1876).
func stopVerdict(e flowevent.Event) bool {
	if e.Step == "repair" && (e.Stage == "verification" || e.Stage == "review") {
		return e.Kind == flowevent.KindFailed
	}
	if e.Stage == "review" {
		return e.Step == "verdict" && e.Kind == flowevent.KindFailed
	}
	return e.Stage == "verification" && e.Step == "verdict" && (e.Kind == flowevent.KindFailed || e.Kind == flowevent.KindStoppedSafely)
}

// Fixture replays recorded events. Times are shifted so that the recording
// ends Live after start: events up to now are history, the rest are released
// as wall time reaches them, which exercises the live path of the UI without
// a cluster. Live zero publishes everything at once at its recorded time.
type Fixture struct {
	Hub    *Hub
	Events []flowevent.Event
	Live   time.Duration
}

// LoadFixture decodes and validates a fixture stream.
func LoadFixture(r io.Reader) ([]flowevent.Event, error) { return flowevent.Decode(r) }

// Run publishes the fixture until ctx ends.
func (f Fixture) Run(ctx context.Context, start time.Time) {
	events := append([]flowevent.Event(nil), f.Events...)
	if f.Live > 0 && len(events) > 0 {
		shift := start.Add(f.Live).Sub(events[len(events)-1].Time)
		for i := range events {
			events[i].Time = events[i].Time.Add(shift).Truncate(time.Millisecond)
		}
	}
	f.Hub.SetStatus(Status{Source: "fixture", Healthy: true, ObservedAt: start})
	next := 0
	release := func(now time.Time) {
		end := next
		for end < len(events) && (f.Live == 0 || !events[end].Time.After(now)) {
			end++
		}
		if end > next {
			f.Hub.Publish(events[next:end])
			next = end
		}
		f.Hub.SetStatus(Status{Source: "fixture", Healthy: true, ObservedAt: now})
	}
	release(start)
	if f.Live == 0 {
		<-ctx.Done()
		return
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			release(now)
		}
	}
}
