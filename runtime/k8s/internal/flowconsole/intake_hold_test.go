package flowconsole

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// An issue the intake holds because another issue's lane of the repository
// is not terminal (issue #1267) reads as waiting at intake with the bounded
// reason, dated at its latest renewal; a hold released inside the window
// reads as the same wait closed.
func TestJournalDerivesActiveIntakeHoldAsWaiting(t *testing.T) {
	f := newJournalFixture(t)
	f.seed(t,
		fmt.Sprintf(`INSERT INTO intake_lane_holds(repository,issue_number,blocking_issue,held_since,observed_at) VALUES('%s',65,64,%s,%s)`, f.repository, f.at(-20), f.at(-1)),
		fmt.Sprintf(`INSERT INTO intake_lane_holds(repository,issue_number,blocking_issue,held_since,observed_at,released_at) VALUES('%s',66,64,%s,%s,%s)`, f.repository, f.at(-30), f.at(-10), f.at(-9)))
	events := f.derive(t)["intake"]
	if len(events) != 2 {
		t.Fatalf("intake events %+v", events)
	}
	held := must(t, events, flowevent.KindWaiting, "held", "repository-busy")
	if held.Issue != 65 || held.Component != "intake" || !held.Time.Equal(f.now.Add(-1*time.Minute)) || held.Attributes["waitedMs"] != "1140000" || held.WorkItem != "" {
		t.Fatalf("hold %+v", held)
	}
	released := must(t, events, flowevent.KindCompleted, "held", "repository-busy")
	if released.Issue != 66 || !released.Time.Equal(f.now.Add(-9*time.Minute)) || released.Attributes["waitedMs"] != "1260000" {
		t.Fatalf("released hold %+v", released)
	}
}

// The collector revises a hold in place: a renewal updates its time and
// waitedMs (so a hold longer than the window is never pruned while it is
// active), and a release closes it, always as one event with one id.
func TestCollectorRevisesAnIntakeHoldInPlace(t *testing.T) {
	hub := NewHub(100, "journal")
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	since := now.Add(-30 * time.Hour)
	hold := store.FlowIntakeHold{Repository: "example/app", Issue: 65, Reason: "repository-busy", HeldSince: since, ObservedAt: now.Add(-time.Minute)}
	journal := store.FlowJournal{ObservedAt: now, IntakeHolds: []store.FlowIntakeHold{hold}}
	c := Collector{Hub: hub, Window: 24 * time.Hour, Limit: 10, Read: func(context.Context, time.Time, int) (store.FlowJournal, error) { return journal, nil }}
	only := func() flowevent.Event {
		t.Helper()
		events := hub.Events()
		if len(events) != 1 {
			t.Fatalf("hold events %+v", events)
		}
		return events[0]
	}
	if n, err := c.Poll(context.Background(), now); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	first := only()
	if first.Kind != flowevent.KindWaiting || !first.Time.Equal(hold.ObservedAt) || first.Attributes["waitedMs"] != "107940000" {
		t.Fatalf("first hold %+v", first)
	}
	// A later scan renewed it.
	journal.IntakeHolds[0].ObservedAt = now.Add(4 * time.Minute)
	journal.ObservedAt = now.Add(5 * time.Minute)
	if _, err := c.Poll(context.Background(), now.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	renewed := only()
	if renewed.ID != first.ID || renewed.Kind != flowevent.KindWaiting || !renewed.Time.Equal(now.Add(4*time.Minute)) || renewed.Attributes["waitedMs"] != "108240000" {
		t.Fatalf("renewed hold %+v", renewed)
	}
	// Released: the same event closes.
	released := now.Add(6 * time.Minute)
	journal.IntakeHolds[0].ReleasedAt = &released
	if _, err := c.Poll(context.Background(), now.Add(7*time.Minute)); err != nil {
		t.Fatal(err)
	}
	closed := only()
	if closed.ID != first.ID || closed.Kind != flowevent.KindCompleted || !closed.Time.Equal(released) {
		t.Fatalf("released hold %+v", closed)
	}
}
