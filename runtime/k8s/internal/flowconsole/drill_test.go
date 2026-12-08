package flowconsole

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// drillJournal is issue 72's merge: rest-villains passed its real smoke
// checks, failed an operator's drill and was rolled back (state, reason as
// given, cause drill-smoke-failed); rest-heroes, in the same merge, failed
// its real smoke checks and was rolled back.
func drillJournal(base time.Time, state, reason string, recovery string) store.FlowJournal {
	j := store.FlowJournal{ObservedAt: base.Add(4 * time.Hour)}
	item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a72"
	merged := base.Add(-time.Minute)
	j.WorkItems = []store.FlowWorkItem{{UUID: item, Repository: "example/app", Issues: []int{72}, Status: "done", CreatedAt: merged.Add(-time.Hour), UpdatedAt: merged}}
	j.Merges = []store.FlowVerdict{{ID: "merge-72", State: "merged", CreatedAt: merged.Add(-time.Second), ExpiresAt: merged.Add(time.Hour), FinishedAt: &merged,
		FlowLink: store.FlowLink{WorkItem: item, Attempt: 1, Repository: "example/app"}}}
	villains, effects := deliveryRun(base, 72, "rest-villains", villainsSHA, villainsImg, state, store.StageProductionVerify, reason, store.DrillSmokeFailed,
		store.EffectPipelineRun, store.EffectRelease, store.EffectPatch, store.EffectRollout, store.EffectSmoke, store.EffectDrill+":"+store.DrillSmokeFailed,
		store.EffectRollback, recovery)
	heroes, heroEffects := deliveryRun(base, 72, "rest-heroes", villainsSHA, heroesImg, store.DeliveryFailed, store.StageProductionVerify, "rolled-back", "smoke-failed",
		store.EffectPipelineRun, store.EffectRelease, store.EffectPatch, store.EffectRollout, store.EffectSmoke+":smoke-failed", store.EffectRollback, store.EffectRecovery)
	villains.WorkItem, heroes.WorkItem = item, item
	j.Deliveries = []store.FlowDelivery{villains, heroes}
	j.DeliveryEffects = append(effects, heroEffects...)
	return j
}

// A drilled release reads smoke progressed (the real checks passed), then
// production-verify/drill progressed drill-smoke-failed, the failed
// production-verify verdict and the rollback labelled with the drill. The
// drill is a resolved andon incident labelled drill, and the change is
// left out of the change failure rate and time to restore, counted as a
// drill; the real failure of the other module still counts.
func TestDrillIsLabelledAndExcludedFromDORA(t *testing.T) {
	base := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	events := Derive(drillJournal(base, store.DeliveryFailed, "rolled-back", store.EffectRecovery), DeriveOptions{})
	drill := findEvent(events, 72, StageProductionVerify, OuterStepDrill, flowevent.KindProgressed, DiagnosticDrillSmokeFailed)
	if drill == nil || drill.Attributes["module"] != "rest-villains" || drill.Component != "delivery-controller" {
		t.Fatal("drill event", drill)
	}
	if findEvent(events, 72, StageProductionVerify, "smoke", flowevent.KindProgressed, "") == nil ||
		findEvent(events, 72, StageProductionVerify, OuterStepVerdict, flowevent.KindFailed, DiagnosticDrillSmokeFailed) == nil {
		t.Fatal("smoke or verdict", events)
	}
	for _, e := range events {
		if e.Attributes["module"] == "rest-villains" && productionVerified(e) {
			t.Fatal("a drilled release was production verified", e)
		}
	}
	reasons := map[string]string{}
	for _, e := range events {
		if e.Stage == StageDeploy && e.Step == OuterStepRollback && e.Kind == flowevent.KindCompleted && e.Diagnostic == DiagnosticRolledBack {
			reasons[e.Attributes["module"]] = e.Attributes["reason"]
		}
	}
	if reasons["rest-villains"] != DiagnosticDrillSmokeFailed || reasons["rest-heroes"] != "smoke-failed" {
		t.Fatal("rollbacks", reasons)
	}
	doc := FactoryFor(events, Status{}, base.Add(4*time.Hour), DeriveOptions{OuterLoop: true})
	var incident *FactoryIncident
	for i, item := range doc.Incidents.Items {
		if item.Issue == 72 && item.Diagnostic == DiagnosticDrillSmokeFailed {
			incident = &doc.Incidents.Items[i]
		}
		if item.Drill && item.Diagnostic != DiagnosticDrillSmokeFailed {
			t.Fatal("another incident labelled drill", item)
		}
	}
	if incident == nil || !incident.Drill || !incident.Resolved || incident.Blocking || incident.Module != "rest-villains" {
		t.Fatal("drill incident", incident)
	}
	d := doc.DORA
	if d.Drills != 1 || d.DrillsRolledBack != 1 || d.ProductionChanges != 1 || d.ChangeFailures != 1 || d.PendingChanges != 0 || d.Deployments != 0 {
		t.Fatal("dora", d)
	}
}

// A drill whose rollback is not verified quarantines its module: the
// quarantine is a blocking incident labelled drill, still no change failure.
func TestDrillWithAFailedRecoveryIsABlockingDrillIncident(t *testing.T) {
	base := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	events := Derive(drillJournal(base, store.DeliveryQuarantined, "recovery-failed", store.EffectRecovery+":smoke-failed"), DeriveOptions{})
	doc := FactoryFor(events, Status{}, base.Add(4*time.Hour), DeriveOptions{OuterLoop: true})
	var quarantine *FactoryIncident
	for i, item := range doc.Incidents.Items {
		if item.Kind == flowevent.KindQuarantined && item.Module == "rest-villains" {
			quarantine = &doc.Incidents.Items[i]
		}
	}
	if quarantine == nil || !quarantine.Drill || !quarantine.Blocking || quarantine.Resolved {
		t.Fatal("drill quarantine", quarantine)
	}
	if len(doc.Incidents.Blocked) != 1 || doc.Incidents.Blocked[0].Module != "rest-villains" {
		t.Fatal("blocked", doc.Incidents.Blocked)
	}
	if d := doc.DORA; d.Drills != 1 || d.DrillsRolledBack != 0 || d.ChangeFailures != 1 || d.ProductionChanges != 1 {
		t.Fatal("dora", d)
	}
}
