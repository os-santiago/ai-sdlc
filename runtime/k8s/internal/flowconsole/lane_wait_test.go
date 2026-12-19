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

// An issue edited while still held is recorded again, so until admission
// decides the new revision the earlier acceptance is stale and the hold
// stays a plain lane hold (issue #1384): the shown acceptance is the newest
// decided admission at or after the held revision — the issue's newest
// intake revision — not just the newest admission since the hold began.
func TestAdmittedLaneHoldMatchesTheHeldRevision(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	at := func(minutes int) time.Time { return now.Add(time.Duration(minutes) * time.Minute) }
	repo := "example/project"
	journal := store.FlowJournal{ObservedAt: now,
		Intake: []store.FlowIntake{
			{Repository: repo, Issue: 93, Generation: 1, ObservedAt: at(-30)},
			{Repository: repo, Issue: 93, Generation: 2, ObservedAt: at(-10)},
			{Repository: repo, Issue: 94, Generation: 1, ObservedAt: at(-30)},
			{Repository: repo, Issue: 95, Generation: 1, ObservedAt: at(-30)},
			{Repository: repo, Issue: 95, Generation: 2, ObservedAt: at(-10)},
		},
		IntakeHolds: []store.FlowIntakeHold{
			{Repository: repo, Issue: 93, Reason: store.LaneHoldReason, HeldSince: at(-30), ObservedAt: at(-1)},
			{Repository: repo, Issue: 94, Reason: store.LaneHoldReason, HeldSince: at(-30), ObservedAt: at(-1)},
			{Repository: repo, Issue: 95, Reason: store.LaneHoldReason, HeldSince: at(-30), ObservedAt: at(-1)},
		},
		Admissions: []store.FlowAdmission{
			// #93's acceptance decided the content before the edit: stale.
			{Repository: repo, Issue: 93, Decision: "accepted", Risk: "low", CreatedAt: at(-29), UpdatedAt: at(-29)},
			// #94's acceptance decided its held revision.
			{Repository: repo, Issue: 94, Decision: "accepted", Risk: "low", CreatedAt: at(-20), UpdatedAt: at(-20)},
			// #95's earlier acceptance is stale too, but admission accepted
			// the held revision as well.
			{Repository: repo, Issue: 95, Decision: "accepted", Risk: "low", CreatedAt: at(-29), UpdatedAt: at(-29)},
			{Repository: repo, Issue: 95, Decision: "accepted", Risk: "low", CreatedAt: at(-5), UpdatedAt: at(-5)},
		},
	}
	events := Derive(journal, DeriveOptions{})
	byIssue := map[int]flowevent.Event{}
	for _, e := range events {
		if intakeHold(e) {
			byIssue[e.Issue] = e
		}
	}
	if e := byIssue[93]; e.Diagnostic != store.LaneHoldReason || e.Attributes["decision"] != "" {
		t.Fatalf("a stale acceptance showed as admitted %+v", e)
	}
	for _, issue := range []int{94, 95} {
		if e := byIssue[issue]; e.Diagnostic != DiagnosticAdmittedWaitingForLane || e.Attributes["decision"] != "accepted" {
			t.Fatalf("the held revision's acceptance not shown %+v", e)
		}
	}
	doc := Factory(events, Status{Source: "fixture"}, now.Add(time.Second))
	if doc.Funnel.Total.WaitingForLane != 2 {
		t.Fatalf("funnel %+v", doc.Funnel.Total)
	}
}
