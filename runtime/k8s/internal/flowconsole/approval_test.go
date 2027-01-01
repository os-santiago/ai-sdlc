package flowconsole

import (
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// approvalJournal is issue 71's rest-villains merge (1 min before its run)
// held for approval after its release; with approvedAfter > 0 an operator
// approved it that long after the hold started and it was delivered.
func approvalJournal(base time.Time, approvedAfter time.Duration) store.FlowJournal {
	j := store.FlowJournal{ObservedAt: base.Add(4 * time.Hour)}
	item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a71"
	merged := base.Add(-time.Minute)
	j.WorkItems = []store.FlowWorkItem{{UUID: item, Repository: "example/app", Issues: []int{71}, Status: "done", CreatedAt: merged.Add(-time.Hour), UpdatedAt: merged}}
	j.Merges = []store.FlowVerdict{{ID: "merge-71", State: "merged", CreatedAt: merged.Add(-time.Second), ExpiresAt: merged.Add(time.Hour), FinishedAt: &merged,
		FlowLink: store.FlowLink{WorkItem: item, Attempt: 1, Repository: "example/app"}}}
	if approvedAfter == 0 {
		run, effects := deliveryRun(base, 71, "rest-villains", villainsSHA, villainsImg, store.DeliveryAwaitingApproval, store.StageDeploy, "", "",
			store.EffectPipelineRun, store.EffectRelease, store.EffectApproval)
		hold := &effects[len(effects)-1]
		hold.Outcome, hold.CompletedAt, hold.Image = "", nil, villainsImg
		run.WorkItem = item
		j.Deliveries, j.DeliveryEffects = []store.FlowDelivery{run}, effects
		return j
	}
	run, effects := deliveryRun(base, 71, "rest-villains", villainsSHA, villainsImg, store.DeliverySucceeded, store.StageProductionVerify, "", "",
		store.EffectPipelineRun, store.EffectRelease, store.EffectApproval, store.EffectPatch, store.EffectRollout, store.EffectSmoke)
	// The approval came approvedAfter (not 9 s) after the hold started; every
	// later effect moves with it.
	shift := approvedAfter - 9*time.Second
	for i := 2; i < len(effects); i++ {
		if i > 2 {
			effects[i].CreatedAt = effects[i].CreatedAt.Add(shift)
		}
		done := effects[i].CompletedAt.Add(shift)
		effects[i].CompletedAt = &done
	}
	finished := run.FinishedAt.Add(shift)
	run.FinishedAt, run.UpdatedAt, run.WorkItem = &finished, finished, item
	j.Deliveries, j.DeliveryEffects = []store.FlowDelivery{run}, effects
	return j
}

// A held run is deploy/approval blocked awaiting-approval at the hold start:
// an open andon incident, listed under awaitingApproval, the deployed
// milestone blocked, and no production change for DORA (nothing patched).
func TestApprovalHoldIsOnTheAndon(t *testing.T) {
	base := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
	j := approvalJournal(base, 0)
	events := Derive(j, DeriveOptions{})
	hold := findEvent(events, 71, "deploy", OuterStepApproval, flowevent.KindBlocked, DiagnosticAwaitingApproval)
	if hold == nil || !hold.Time.Equal(j.DeliveryEffects[2].CreatedAt) || hold.Attributes["module"] != "rest-villains" || hold.Component != "delivery-controller" {
		t.Fatal("hold event", hold)
	}
	doc := FactoryFor(events, Status{}, base.Add(4*time.Hour), DeriveOptions{OuterLoop: true})
	h := incidentOf(doc, 71, flowevent.KindBlocked)
	if h == nil || h.Resolved || h.Blocking || h.Module != "rest-villains" || h.Diagnostic != DiagnosticAwaitingApproval {
		t.Fatal("hold incident", h)
	}
	if len(doc.Incidents.AwaitingApproval) != 1 || doc.Incidents.AwaitingApproval[0].Module != "rest-villains" || doc.Incidents.AwaitingApproval[0].Incident != h.ID ||
		!doc.Incidents.AwaitingApproval[0].Since.Equal(hold.Time) || doc.Incidents.Blocked != nil {
		t.Fatal("awaiting approval", doc.Incidents.AwaitingApproval, doc.Incidents.Blocked)
	}
	if len(doc.Flows) != 1 {
		t.Fatal("flows", len(doc.Flows))
	}
	if m := milestoneOf(t, doc.Flows[0], MilestoneDeployed); m.State != MilestoneBlocked || m.Diagnostic != DiagnosticAwaitingApproval {
		t.Fatal("deployed milestone", m)
	}
	if d := doc.DORA; d.ProductionChanges != 0 || d.PendingChanges != 0 || d.Deployments != 0 {
		t.Fatal("a held run is a production change", d)
	}
}

// An approved run moves on: approval progressed approved resolves the
// incident, nothing waits, production is verified, and the lead time to
// production includes the approval wait.
func TestApprovedRunCountsTheWaitInLeadTime(t *testing.T) {
	base := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
	wait := 2 * time.Hour
	j := approvalJournal(base, wait)
	events := Derive(j, DeriveOptions{})
	approved := findEvent(events, 71, "deploy", OuterStepApproval, flowevent.KindProgressed, DiagnosticApproved)
	if approved == nil || approved.DurationMs != wait.Milliseconds() {
		t.Fatal("approved event", approved)
	}
	doc := FactoryFor(events, Status{}, base.Add(4*time.Hour), DeriveOptions{OuterLoop: true})
	if h := incidentOf(doc, 71, flowevent.KindBlocked); h == nil || !h.Resolved || !h.ResolvedAt.Equal(approved.Time) {
		t.Fatal("hold incident", h)
	}
	if doc.Incidents.AwaitingApproval != nil {
		t.Fatal("an approved run still waits", doc.Incidents.AwaitingApproval)
	}
	if m := milestoneOf(t, doc.Flows[0], MilestoneProductionVerified); m.State != MilestoneReached {
		t.Fatal("production verified", m)
	}
	// Merged 1 min before the run; smoke passed 60 s into it, plus the
	// approval wait beyond the helper's 9 s.
	d := doc.DORA
	want := int64((2*time.Minute + wait - 9*time.Second).Seconds())
	if d.Deployments != 1 || d.ProductionChanges != 1 || d.LeadChanges != 1 || d.LeadTimeForChangesP50Seconds == nil || *d.LeadTimeForChangesP50Seconds != want {
		t.Fatal("lead time", d.Deployments, d.LeadChanges, d.LeadTimeForChangesP50Seconds, want)
	}
}

// An expired hold ends with approval progressed approval-expired and a
// stopped-safely deploy verdict: the incident is resolved, nothing waits,
// and it is no production change.
func TestExpiredApprovalStopsSafely(t *testing.T) {
	base := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
	j := approvalJournal(base, 0)
	j.Deliveries[0].State, j.Deliveries[0].Reason = store.DeliveryStopped, store.ApprovalExpired
	expired := base.Add(time.Hour)
	j.DeliveryEffects[2].Outcome, j.DeliveryEffects[2].Diagnostic, j.DeliveryEffects[2].CompletedAt = store.OutcomeFailed, store.ApprovalExpired, &expired
	finished := expired.Add(time.Second)
	j.Deliveries[0].FinishedAt = &finished
	events := Derive(j, DeriveOptions{})
	if findEvent(events, 71, "deploy", OuterStepApproval, flowevent.KindProgressed, store.ApprovalExpired) == nil ||
		findEvent(events, 71, "deploy", OuterStepVerdict, flowevent.KindStoppedSafely, store.ApprovalExpired) == nil {
		t.Fatal("expiry events", events)
	}
	doc := FactoryFor(events, Status{}, base.Add(4*time.Hour), DeriveOptions{OuterLoop: true})
	if h := incidentOf(doc, 71, flowevent.KindBlocked); h == nil || !h.Resolved || doc.Incidents.AwaitingApproval != nil {
		t.Fatal("hold incident", h, doc.Incidents.AwaitingApproval)
	}
	if m := milestoneOf(t, doc.Flows[0], MilestoneDeployed); m.State != MilestoneStopped || m.Diagnostic != store.ApprovalExpired {
		t.Fatal("deployed milestone", m)
	}
	if d := doc.DORA; d.ProductionChanges != 0 || d.PendingChanges != 0 || d.ChangeFailures != 0 {
		t.Fatal("an expired hold is a production change", d)
	}
	for _, e := range events {
		if e.Component == "delivery-controller" && strings.Contains(e.Step, "patch") {
			t.Fatal("an expired hold patched", e)
		}
	}
}
