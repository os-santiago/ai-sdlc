package flowconsole

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// laneWaitJournal is two issues the intake held behind #92's lane (issue
// #1355), each recorded admission-only at minute 0 and decided about a
// second later: #93 refused pending its author (its hold released by the
// next scan, half a minute later); #101 accepted, waiting until #92's lane
// ended at minute 20, when the intake recorded its dispatch revision,
// admission accepted it again and planning made its work item.
func laneWaitJournal() store.FlowJournal {
	base := time.Date(2026, 12, 16, 18, 59, 0, 0, time.UTC)
	at := func(m float64) time.Time { return base.Add(time.Duration(m * float64(time.Minute))) }
	const repo = "example/heroes"
	released := func(m float64) *time.Time { t := at(m); return &t }
	j := store.FlowJournal{ObservedAt: at(25)}
	j.Intake = []store.FlowIntake{
		{Repository: repo, Issue: 93, Generation: 1, ObservedAt: at(0)},
		{Repository: repo, Issue: 101, Generation: 1, ObservedAt: at(0)},
		{Repository: repo, Issue: 101, Generation: 2, ObservedAt: at(20)},
	}
	j.IntakeHolds = []store.FlowIntakeHold{
		{Repository: repo, Issue: 93, Reason: store.LaneHoldReason, HeldSince: at(0), ObservedAt: at(0), ReleasedAt: released(0.5), HeldDecision: "needs-clarification"},
		{Repository: repo, Issue: 101, Reason: store.LaneHoldReason, HeldSince: at(0), ObservedAt: at(19.5), ReleasedAt: released(20), HeldDecision: "accepted"},
	}
	j.Admissions = []store.FlowAdmission{
		{Repository: repo, Issue: 93, Decision: "needs-clarification", Risk: "low", CreatedAt: at(0.01), UpdatedAt: at(0.02)},
		{Repository: repo, Issue: 101, Decision: "accepted", Risk: "low", CreatedAt: at(0.01), UpdatedAt: at(0.02)},
		{Repository: repo, Issue: 101, Decision: "accepted", Risk: "low", CreatedAt: at(20.01), UpdatedAt: at(20.02)},
	}
	j.WorkItems = []store.FlowWorkItem{{UUID: "00000000-0000-4000-8000-000000000101", Repository: repo, Issues: []int{101}, Status: "ready", CreatedAt: at(20.03), UpdatedAt: at(20.03)}}
	return j
}

// A held issue's admission-only refusal reads as an early admission-refused
// stop costing about a second, not the time its released hold took; an
// accepted admission-only revision and its later dispatch revision are one
// flow and one cycle, dispatched when the issue was first recorded, counted
// once in the funnel.
func TestHeldIssueAdmissionReadsAsOneCycle(t *testing.T) {
	j := laneWaitJournal()
	doc := Factory(Derive(j, DeriveOptions{}), Status{}, j.ObservedAt)
	refused := flowOf(t, doc, 93)
	if refused.Outcome != OutcomeFailed || refused.Category != "admission-refused" || refused.Cause != "needs-clarification" {
		t.Fatalf("refused held issue %+v", refused)
	}
	if v := refused.Funnel; v == nil || v.Class != StopAdmissionRefused || v.Phase != PhaseEarly || v.WaitingForLane || v.CostMs == nil || *v.CostMs > 2000 {
		t.Fatalf("refused held issue funnel %+v", v)
	}
	accepted := flowOf(t, doc, 101)
	if accepted.Outcome != OutcomeInProgress {
		t.Fatalf("accepted held issue %+v", accepted)
	}
	v := accepted.Funnel
	if v == nil || v.WaitingForLane || v.Reached != FunnelAdmitted || v.Class != "" || !v.Dispatched.Equal(j.Intake[1].ObservedAt) {
		t.Fatalf("accepted held issue funnel %+v", v)
	}
	flows := 0
	for _, f := range doc.Flows {
		if f.Issue == 101 {
			flows++
		}
	}
	total := doc.Funnel.Total
	if flows != 1 || total.Dispatched != 2 || total.InProgress != 1 || total.Stopped != 1 || total.EarlyStops != 1 || total.WaitingForLane != 0 {
		t.Fatalf("funnel %+v (flows of #101: %d)", total, flows)
	}
	// While #101 still waits (before minute 20), it reads as admitted and
	// waiting for the lane, in progress.
	j.ObservedAt = j.ObservedAt.Add(-10 * time.Minute)
	j.Intake = j.Intake[:2]
	j.IntakeHolds[1].ReleasedAt = nil
	j.IntakeHolds[1].ObservedAt = j.ObservedAt
	j.Admissions = j.Admissions[:2]
	j.WorkItems = nil
	doc = Factory(Derive(j, DeriveOptions{}), Status{}, j.ObservedAt)
	if w := flowOf(t, doc, 101); w.Outcome != OutcomeInProgress || w.Funnel == nil || !w.Funnel.WaitingForLane || doc.Funnel.Total.WaitingForLane != 1 {
		t.Fatalf("waiting flow %+v", w.Funnel)
	}
}
