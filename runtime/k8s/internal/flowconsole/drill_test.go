package flowconsole

import (
	"strings"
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

// A drill whose rollback is not verified is a real production incident
// found by the drill: the quarantine blocks its module and is labelled as a
// failed rollback during a drill (never as an injected failure), and the
// change counts as a change failure from the failed rollback, open until a
// later verification.
const laterSHA = "1b2c3d4e5f60718293a4b5c6d7e8f9012345678a"

func TestDrillWithAFailedRecoveryIsARealIncident(t *testing.T) {
	base := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	events := Derive(drillJournal(base, store.DeliveryQuarantined, "recovery-failed", store.EffectRecovery+":smoke-failed"), DeriveOptions{})
	doc := FactoryFor(events, Status{}, base.Add(4*time.Hour), DeriveOptions{OuterLoop: true})
	var quarantine, drill *FactoryIncident
	for i, item := range doc.Incidents.Items {
		if item.Module != "rest-villains" {
			continue
		}
		switch {
		case item.Kind == flowevent.KindQuarantined:
			quarantine = &doc.Incidents.Items[i]
		case item.Diagnostic == DiagnosticDrillSmokeFailed:
			drill = &doc.Incidents.Items[i]
		}
	}
	if quarantine == nil || quarantine.Drill || !quarantine.DrillRollbackFailed || !quarantine.Blocking || quarantine.Resolved {
		t.Fatal("drill quarantine", quarantine)
	}
	if drill == nil || drill.Drill || !drill.DrillRollbackFailed {
		t.Fatal("drill step incident", drill)
	}
	for _, item := range doc.Incidents.Items {
		if item.Drill {
			t.Fatal("an incident of a failed drill rollback labelled as injected", item)
		}
	}
	if len(doc.Incidents.Blocked) != 1 || doc.Incidents.Blocked[0].Module != "rest-villains" {
		t.Fatal("blocked", doc.Incidents.Blocked)
	}
	if d := doc.DORA; d.Drills != 0 || d.DrillsRolledBack != 0 || d.ChangeFailures != 2 || d.ProductionChanges != 2 || d.OpenFailures != 2 {
		t.Fatal("dora", d)
	}
	// Restored by a later verification of the module (another revision), from the failed
	// rollback (not from the injected failure).
	j := drillJournal(base, store.DeliveryQuarantined, "recovery-failed", store.EffectRecovery+":smoke-failed")
	later, laterEffects := deliveryRun(base.Add(time.Hour), 72, "rest-villains", laterSHA, villainsImg, store.DeliverySucceeded, store.StageProductionVerify, "", "",
		store.EffectPipelineRun, store.EffectRelease, store.EffectPatch, store.EffectRollout, store.EffectSmoke)
	later.WorkItem = j.Deliveries[0].WorkItem
	laterRuns := []store.FlowDelivery{later}
	j.Deliveries, j.DeliveryEffects = append(j.Deliveries, laterRuns...), append(j.DeliveryEffects, laterEffects...)
	events = Derive(j, DeriveOptions{})
	var failedAt, verifiedAt time.Time
	for _, e := range events {
		if e.Attributes["module"] != "rest-villains" {
			continue
		}
		if e.Step == OuterStepRollback && e.Kind == flowevent.KindQuarantined && e.Attributes["revision"] == short(villainsSHA) {
			failedAt = e.Time
		}
		if productionVerified(e) && e.Attributes["revision"] == short(laterSHA) {
			verifiedAt = e.Time
		}
	}
	d := FactoryFor(events, Status{}, base.Add(4*time.Hour), DeriveOptions{OuterLoop: true}).DORA
	if failedAt.IsZero() || verifiedAt.IsZero() || d.Restored != 1 || d.MTTRP50Seconds == nil || *d.MTTRP50Seconds != int64(verifiedAt.Sub(failedAt)/time.Second) {
		t.Fatal("time to restore", d.Restored, d.MTTRP50Seconds, failedAt, verifiedAt)
	}
}

// While a run is still claimed after its passing smoke round (the drill or
// soak may still follow), production-verify is not completed yet.
func TestPassingSmokeOfAClaimedRunIsNotYetVerified(t *testing.T) {
	base := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	j := drillJournal(base, store.DeliveryFailed, "rolled-back", store.EffectRecovery)
	run, effects := deliveryRun(base, 72, "rest-villains", laterSHA, villainsImg, store.DeliveryClaimed, store.StageProductionVerify, "", "",
		store.EffectPipelineRun, store.EffectRelease, store.EffectPatch, store.EffectRollout, store.EffectSmoke)
	run.WorkItem = j.Deliveries[0].WorkItem
	j.Deliveries, j.DeliveryEffects = []store.FlowDelivery{run}, effects
	for _, e := range Derive(j, DeriveOptions{}) {
		if productionVerified(e) {
			t.Fatal("a claimed run was production verified", e)
		}
	}
	j.Deliveries[0].State = store.DeliverySucceeded
	finished := effects[len(effects)-1].CompletedAt.Add(time.Second)
	j.Deliveries[0].FinishedAt = &finished
	verified := false
	for _, e := range Derive(j, DeriveOptions{}) {
		verified = verified || productionVerified(e)
	}
	if !verified {
		t.Fatal("a succeeded run was not production verified")
	}
}

// A drilled run whose claim lapsed (before or during its rollback) is
// recovered as uncertain: its quarantine is a blocking incident labelled as
// a real failed rollback during a drill, and a change failure.
func TestDrilledRunRecoveredAsUncertainIsARealIncident(t *testing.T) {
	base := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	for name, kinds := range map[string][]string{
		"before the rollback": {store.EffectPipelineRun, store.EffectRelease, store.EffectPatch, store.EffectRollout, store.EffectSmoke,
			store.EffectDrill + ":" + store.DrillSmokeFailed},
		"during the rollback": {store.EffectPipelineRun, store.EffectRelease, store.EffectPatch, store.EffectRollout, store.EffectSmoke,
			store.EffectDrill + ":" + store.DrillSmokeFailed, store.EffectRollback},
	} {
		t.Run(name, func(t *testing.T) {
			j := drillJournal(base, store.DeliveryFailed, "rolled-back", store.EffectRecovery)
			run, effects := deliveryRun(base, 72, "rest-villains", laterSHA, villainsImg, store.DeliveryQuarantined, store.StageProductionVerify, "uncertain", "", kinds...)
			if kinds[len(kinds)-1] == store.EffectRollback {
				effects[len(effects)-1].Outcome, effects[len(effects)-1].CompletedAt = "", nil
			}
			run.WorkItem = j.Deliveries[0].WorkItem
			j.Deliveries, j.DeliveryEffects = []store.FlowDelivery{run}, effects
			doc := FactoryFor(Derive(j, DeriveOptions{}), Status{}, base.Add(4*time.Hour), DeriveOptions{OuterLoop: true})
			var quarantine *FactoryIncident
			for i, item := range doc.Incidents.Items {
				if item.Kind == flowevent.KindQuarantined {
					quarantine = &doc.Incidents.Items[i]
				}
				if item.Drill {
					t.Fatal("labelled as injected", item)
				}
			}
			if quarantine == nil || !quarantine.Blocking || !quarantine.DrillRollbackFailed || len(doc.Incidents.Blocked) != 1 {
				t.Fatal("quarantine", quarantine, doc.Incidents.Blocked)
			}
			if d := doc.DORA; d.Drills != 0 || d.ChangeFailures != 1 || d.ProductionChanges != 1 {
				t.Fatal("dora", d)
			}
		})
	}
}

// The drill labels follow the drilled run, not its module and revision: a
// later run of the same revision (another merge of the same commit) that
// fails for real is a real incident, carries neither label, does not turn
// the earlier drill into a failed drill rollback, and makes the change a
// change failure from its own failure.
func TestDrillLabelsFollowTheDrilledRunOnly(t *testing.T) {
	base := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	for name, quarantined := range map[string]bool{"rolled back": false, "quarantined": true} {
		t.Run(name, func(t *testing.T) {
			j := drillJournal(base, store.DeliveryFailed, "rolled-back", store.EffectRecovery)
			state, reason, recovery := store.DeliveryFailed, "rolled-back", store.EffectRecovery
			if quarantined {
				state, reason, recovery = store.DeliveryQuarantined, "recovery-failed", store.EffectRecovery+":smoke-failed"
			}
			later, effects := deliveryRun(base.Add(time.Hour), 72, "rest-villains", villainsSHA, villainsImg, state, store.StageProductionVerify,
				reason, "smoke-failed", store.EffectPipelineRun, store.EffectRelease, store.EffectPatch, store.EffectRollout,
				store.EffectSmoke+":smoke-failed", store.EffectRollback, recovery)
			later.MergeID = "merge-" + strings.Repeat("e", 64)
			later.ID = store.DeliveryRunID(later.MergeID, later.Module)
			for i := range effects {
				effects[i].Run = later.ID
			}
			if later.ID == j.Deliveries[0].ID {
				t.Fatal("the later run reuses the drilled run's id")
			}
			later.WorkItem = j.Deliveries[0].WorkItem
			j.Merges = append(j.Merges, store.FlowVerdict{ID: later.MergeID, State: "merged", CreatedAt: later.MergedAt.Add(-time.Second),
				ExpiresAt: later.MergedAt.Add(time.Hour), FinishedAt: &later.MergedAt, FlowLink: j.Merges[0].FlowLink})
			j.Deliveries, j.DeliveryEffects = append(j.Deliveries, later), append(j.DeliveryEffects, effects...)
			events := Derive(j, DeriveOptions{})
			runs := map[string]bool{}
			var laterFailed time.Time
			for _, e := range events {
				if e.Attributes[AttributeModule] == "rest-villains" && e.Attributes[AttributeRevision] == short(villainsSHA) {
					runs[e.Attributes[AttributeRun]] = true
					if e.Time.After(base.Add(time.Hour)) && changeFailure(e) && laterFailed.IsZero() {
						laterFailed = e.Time
					}
				}
			}
			if len(runs) != 2 || runs[""] || laterFailed.IsZero() {
				t.Fatal("run attributes", runs, laterFailed)
			}
			doc := FactoryFor(events, Status{}, base.Add(4*time.Hour), DeriveOptions{OuterLoop: true})
			var drill, quarantine *FactoryIncident
			for i, item := range doc.Incidents.Items {
				if item.Module != "rest-villains" {
					continue
				}
				switch {
				case item.Diagnostic == DiagnosticDrillSmokeFailed && item.Kind == flowevent.KindProgressed:
					drill = &doc.Incidents.Items[i]
				case item.Kind == flowevent.KindQuarantined:
					quarantine = &doc.Incidents.Items[i]
				}
				if item.Time.After(base.Add(time.Hour)) && (item.Drill || item.DrillRollbackFailed) {
					t.Fatal("the later run's real failure carries a drill label", item)
				}
			}
			if drill == nil || !drill.Drill || drill.DrillRollbackFailed {
				t.Fatal("drill incident", drill)
			}
			if quarantined != (quarantine != nil) || (quarantine != nil && !quarantine.Blocking) {
				t.Fatal("the later run's quarantine", quarantine)
			}
			// Both modules' changes failed: rest-heroes' real smoke failure, and
			// rest-villains' revision through its later run, from that run's
			// first failure (open: no later verification).
			if d := doc.DORA; d.Drills != 0 || d.ChangeFailures != 2 || d.ProductionChanges != 2 || d.OpenFailures != 2 {
				t.Fatal("dora", d)
			}
		})
	}
}
