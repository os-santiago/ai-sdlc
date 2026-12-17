package flowconsole

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// A held issue is decided by admission while it waits (issue #1355): a lane
// hold whose issue admission accepted since the hold began reads as
// admitted, waiting for the lane, and the funnel counts it as admitted and
// waiting, in progress, never as a stop. A refused held issue, or one whose
// only accepted decision predates the hold, keeps the plain lane hold.
func TestAdmittedLaneHoldIsWaitingForLaneInConsoleAndFunnel(t *testing.T) {
	now := time.Date(2026, 12, 16, 19, 30, 0, 0, time.UTC)
	at := func(minutes int) time.Time { return now.Add(time.Duration(minutes) * time.Minute) }
	repo := "example/project"
	journal := store.FlowJournal{ObservedAt: now,
		IntakeHolds: []store.FlowIntakeHold{
			{Repository: repo, Issue: 93, Reason: store.LaneHoldReason, HeldSince: at(-30), ObservedAt: at(-1)},
			{Repository: repo, Issue: 94, Reason: store.LaneHoldReason, HeldSince: at(-30), ObservedAt: at(-1)},
			{Repository: repo, Issue: 95, Reason: store.LaneHoldReason, HeldSince: at(-30), ObservedAt: at(-1)},
		},
		Admissions: []store.FlowAdmission{
			{Repository: repo, Issue: 93, Decision: "accepted", Risk: "low", CreatedAt: at(-30), UpdatedAt: at(-30)},
			{Repository: repo, Issue: 94, Decision: "needs-clarification", Risk: "medium", CreatedAt: at(-30), UpdatedAt: at(-30)},
			{Repository: repo, Issue: 95, Decision: "accepted", Risk: "low", CreatedAt: at(-90), UpdatedAt: at(-90)},
		},
	}
	events := Derive(journal, DeriveOptions{})
	waiting := must(t, events, flowevent.KindWaiting, "held", DiagnosticAdmittedWaitingForLane)
	if waiting.Issue != 93 || waiting.Attributes["decision"] != "accepted" {
		t.Fatalf("admitted hold %+v", waiting)
	}
	for _, e := range events {
		if intakeHold(e) && e.Issue != 93 && (e.Diagnostic != store.LaneHoldReason || e.Attributes["decision"] != "") {
			t.Fatalf("hold of a refused or earlier-admitted issue %+v", e)
		}
	}
	if !waitingForLane([]flowevent.Event{waiting}) {
		t.Fatal("not waiting for the lane")
	}
	released := waiting
	released.Kind = flowevent.KindCompleted
	if waitingForLane([]flowevent.Event{released}) {
		t.Fatal("a released hold still waits for the lane")
	}
	doc := Factory(events, Status{Source: "fixture"}, now.Add(time.Second))
	total := doc.Funnel.Total
	// #94's refusal is an early admission-refused stop (issue #1356), even
	// before the next scan releases its hold.
	if total.WaitingForLane != 1 || total.Held != 0 || total.EarlyStops != 1 || total.LateStops != 0 {
		t.Fatalf("funnel %+v", total)
	}
	for _, flow := range doc.Flows {
		if flow.Funnel != nil && flow.Issue == 93 && (!flow.Funnel.WaitingForLane || flow.Funnel.Reached != FunnelAdmitted || flow.Funnel.Class != "") {
			t.Fatalf("flow funnel %+v", flow.Funnel)
		}
	}
}
