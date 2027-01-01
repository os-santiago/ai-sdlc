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

// A hold the capacity bound evicted is appended again when it changes, so
// its renewal and release still reach a page; an unchanged retained hold is
// left alone and an event never published is left to Publish.
func TestHubRefreshRepublishesAnEvictedHold(t *testing.T) {
	hub := NewHub(2, "journal")
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	held := func(at time.Time, kind string) []flowevent.Event {
		h := store.FlowIntakeHold{Repository: "example/app", Issue: 65, Reason: "repository-busy", HeldSince: now.Add(-time.Hour), ObservedAt: at}
		if kind == flowevent.KindCompleted {
			h.ReleasedAt = &at
		}
		return Derive(store.FlowJournal{ObservedAt: at, IntakeHolds: []store.FlowIntakeHold{h}}, DeriveOptions{})
	}
	first := held(now, flowevent.KindWaiting)
	if len(first) != 1 || hub.Refresh(first, intakeHold) != 0 || hub.Publish(first) != 1 {
		t.Fatal("a new hold is published, not refreshed")
	}
	others := Derive(store.FlowJournal{ObservedAt: now, Intake: []store.FlowIntake{
		{Repository: "example/app", Issue: 7, Generation: 1, ObservedAt: now},
		{Repository: "example/app", Issue: 8, Generation: 1, ObservedAt: now}}}, DeriveOptions{})
	hub.Publish(others)
	for _, e := range hub.Events() {
		if intakeHold(e) {
			t.Fatal("the hold was not evicted")
		}
	}
	if hub.Publish(first) != 0 {
		t.Fatal("Publish re-published a seen id")
	}
	released := held(now.Add(time.Minute), flowevent.KindCompleted)
	if hub.Refresh(released, intakeHold) != 1 {
		t.Fatal("an evicted hold's release was not appended again")
	}
	var found []flowevent.Event
	for _, e := range hub.Events() {
		if intakeHold(e) {
			found = append(found, e)
		}
	}
	if len(found) != 1 || found[0].ID != first[0].ID || found[0].Kind != flowevent.KindCompleted {
		t.Fatalf("refreshed hold %+v", found)
	}
	if hub.Refresh(released, intakeHold) != 0 {
		t.Fatal("an unchanged retained hold was refreshed")
	}
}

// A hold that ended and began again (a new held_since) is the same event, so
// the page never keeps an earlier wait open.
func TestRenewedHoldKeepsItsEventID(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	derive := func(since time.Time) flowevent.Event {
		events := Derive(store.FlowJournal{ObservedAt: now, IntakeHolds: []store.FlowIntakeHold{{Repository: "example/app", Issue: 65, Reason: "repository-busy", HeldSince: since, ObservedAt: now}}}, DeriveOptions{})
		if len(events) != 1 {
			t.Fatalf("events %+v", events)
		}
		return events[0]
	}
	if a, b := derive(now.Add(-time.Hour)), derive(now.Add(-time.Minute)); a.ID != b.ID || a.Attributes["waitedMs"] == b.Attributes["waitedMs"] {
		t.Fatal("a renewed hold changed its event id", a.ID, b.ID)
	}
}

// A lane hold reads as admitted and waiting for the lane only when admission
// accepted the held revision itself (issue #1384), matched in the database
// by the exact revision and generation the admission row names
// ("revision:generation"), never by the order or timing of the decisions:
//   - #81 was edited while held (generation 2 at -10m) and admission decided
//     generation 1 only at -5m (its first delivery was delayed): stale;
//   - #82's generation 2 was accepted at the same instant as generation 1;
//   - #83's generation 2 is refused, its generation 1 accepted later;
//   - #84's hold was released when the lane ended: the dispatch revision the
//     intake then recorded is not admission-only, even though its issue body
//     quotes the marker, so the released wait still reads the held
//     revision's acceptance.
//
// A console provisioned before the helper's grant reads plain holds and says
// the journal is partial.
func TestJournalMatchesTheHeldRevisionsAdmission(t *testing.T) {
	f := newJournalFixture(t)
	ctx := context.Background()
	revision := func(issue, generation int, admissionOnly bool, observed float64) string {
		payload := `{"issue":{"body":"quotes \"admissionOnly\":true"}}`
		if admissionOnly {
			payload = `{"issue":{"body":"held"},"admissionOnly":true}`
		}
		return fmt.Sprintf(`INSERT INTO intake_revisions(repository,issue_number,revision,generation,config_digest,event_id,payload,observed_at) VALUES('%s',%d,'%s',%d,'%s','%s',convert_to('%s','UTF8'),%s)`,
			f.repository, issue, digest(f.repository, issue, generation, "revision"), generation, digest(1), digest(f.repository, issue, generation), payload, f.at(observed))
	}
	admission := func(issue, generation int, decision string, at float64) string {
		return fmt.Sprintf(`INSERT INTO admissions(repository,issue_number,issue_revision,decision,risk,policy_version,correlation_id,created_at,updated_at) VALUES('%s',%d,'%s:%d','%s','low','v1','c',%s,%s)`,
			f.repository, issue, digest(f.repository, issue, generation, "revision"), generation, decision, f.at(at), f.at(at))
	}
	hold := func(issue int, released string) string {
		if released == "" {
			return fmt.Sprintf(`INSERT INTO intake_lane_holds(repository,issue_number,blocking_issue,held_since,observed_at) VALUES('%s',%d,80,%s,%s)`, f.repository, issue, f.at(-30), f.at(-1))
		}
		return fmt.Sprintf(`INSERT INTO intake_lane_holds(repository,issue_number,blocking_issue,held_since,observed_at,released_at) VALUES('%s',%d,80,%s,%s,%s)`, f.repository, issue, f.at(-30), released, released)
	}
	f.seed(t,
		revision(81, 1, true, -30), revision(81, 2, true, -10), admission(81, 1, "accepted", -5), hold(81, ""),
		revision(82, 1, true, -30), revision(82, 2, true, -10), admission(82, 1, "accepted", -5), admission(82, 2, "accepted", -5), hold(82, ""),
		revision(83, 1, true, -30), revision(83, 2, true, -10), admission(83, 2, "needs-clarification", -8), admission(83, 1, "accepted", -5), hold(83, ""),
		revision(84, 1, true, -30), admission(84, 1, "accepted", -29), revision(84, 2, false, -3), admission(84, 2, "accepted", -2), hold(84, f.at(-3)))
	byIssue := func() map[int]flowevent.Event {
		out := map[int]flowevent.Event{}
		for _, e := range f.derive(t)["intake"] {
			if intakeHold(e) {
				out[e.Issue] = e
			}
		}
		return out
	}
	holds := byIssue()
	for issue, want := range map[int]string{81: store.LaneHoldReason, 82: DiagnosticAdmittedWaitingForLane, 83: store.LaneHoldReason, 84: DiagnosticAdmittedWaitingForLane} {
		e := holds[issue]
		decision := ""
		if want == DiagnosticAdmittedWaitingForLane {
			decision = "accepted"
		}
		if e.Diagnostic != want || e.Attributes["decision"] != decision {
			t.Fatalf("hold of #%d: %+v", issue, e)
		}
	}
	if holds[84].Kind != flowevent.KindCompleted || holds[82].Kind != flowevent.KindWaiting {
		t.Fatalf("hold kinds %+v %+v", holds[82], holds[84])
	}
	j, err := store.ReadFlowJournal(ctx, f.console, f.now.Add(-24*time.Hour), 5000)
	if err != nil || j.Partial {
		t.Fatal("complete journal", err, j.Partial)
	}
	if doc := Factory(Derive(j, DeriveOptions{}), Status{Source: "fixture"}, f.now); doc.Funnel.Total.WaitingForLane < 1 {
		t.Fatalf("funnel %+v", doc.Funnel.Total)
	}
	// The helper returns only the decision: the revision it matches by is
	// never readable by the console.
	if _, err := f.console.Pool.ExecContext(ctx, `SELECT issue_revision FROM admissions LIMIT 1`); err == nil {
		t.Fatal("console read the admission revision")
	}
	// Roles provisioned before the helper's grant: plain holds, partial.
	if _, err := f.admin.Pool.ExecContext(ctx, `REVOKE EXECUTE ON FUNCTION public.flow_console_held_decision(text,integer) FROM `+store.FlowConsoleRole); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.admin.Pool.ExecContext(context.Background(), `GRANT EXECUTE ON FUNCTION public.flow_console_held_decision(text,integer) TO `+store.FlowConsoleRole)
	})
	if j, err = store.ReadFlowJournal(ctx, f.console, f.now.Add(-24*time.Hour), 5000); err != nil || !j.Partial {
		t.Fatal("journal read without the helper", err, j.Partial)
	}
	for _, e := range byIssue() {
		if e.Diagnostic != store.LaneHoldReason || e.Attributes["decision"] != "" {
			t.Fatalf("hold without the helper %+v", e)
		}
	}
}
