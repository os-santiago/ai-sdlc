package flowconsole

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// heldJournal is issue 50's rest-villains run quarantined (a lapsed claim
// after its patch intent) and issue 51's newer rest-villains run, queued
// behind it.
func heldJournal(base time.Time) (store.FlowJournal, store.FlowDelivery, store.FlowDelivery) {
	quarantined, effects := deliveryRun(base, 50, "rest-villains", olderSHA, villainsImg, store.DeliveryQuarantined, store.StageDeploy, "uncertain", "",
		store.EffectPipelineRun, store.EffectRelease, store.EffectPatch)
	held, _ := deliveryRun(base.Add(10*time.Minute), 51, "rest-villains", villainsSHA, "", store.DeliveryQueued, store.StageBuild, "", "")
	held.HeldSince = quarantined.FinishedAt
	return store.FlowJournal{ObservedAt: base.Add(time.Hour), Deliveries: []store.FlowDelivery{quarantined, held}, DeliveryEffects: effects}, quarantined, held
}

func findEvent(events []flowevent.Event, issue int, stage, step, kind, diagnostic string) *flowevent.Event {
	for i, e := range events {
		if e.Issue == issue && e.Stage == stage && e.Step == step && e.Kind == kind && e.Diagnostic == diagnostic {
			return &events[i]
		}
	}
	return nil
}

func incidentOf(doc FactoryDocument, issue int, kind string) *FactoryIncident {
	for i, item := range doc.Incidents.Items {
		if item.Issue == issue && item.Kind == kind {
			return &doc.Incidents.Items[i]
		}
	}
	return nil
}

// A queued run a quarantine holds is build/hold blocked (module-quarantined)
// on its lane, and the module reads blocked there; the factory andon marks
// the quarantine as blocking its module and lists the module as held.
func TestQuarantineHoldIsOnTheAndon(t *testing.T) {
	base := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
	j, quarantined, held := heldJournal(base)
	events := Derive(j, DeriveOptions{})
	for _, e := range events {
		if err := e.Validate(); err != nil {
			t.Fatal(err, e)
		}
	}
	hold := findEvent(events, 51, "build", "hold", flowevent.KindBlocked, DiagnosticModuleQuarantined)
	// At the run's creation (1 ms after its run start, as every later event).
	if hold == nil || hold.Time.Before(held.CreatedAt) || hold.Time.Sub(held.CreatedAt) > time.Millisecond || hold.Attributes["module"] != "rest-villains" || hold.Component != "delivery-controller" {
		t.Fatal("hold event", hold)
	}
	// A run queued before the quarantine ended is held from the quarantine.
	early := j
	early.Deliveries = []store.FlowDelivery{j.Deliveries[0], j.Deliveries[1]}
	early.Deliveries[1].CreatedAt = quarantined.CreatedAt
	if hold := findEvent(Derive(early, DeriveOptions{}), 51, "build", "hold", flowevent.KindBlocked, DiagnosticModuleQuarantined); hold == nil || !hold.Time.Equal(*quarantined.FinishedAt) {
		t.Fatal("early hold", hold)
	}
	doc := FactoryFor(events, Status{}, base.Add(time.Hour), DeriveOptions{OuterLoop: true})
	q := incidentOf(doc, 50, flowevent.KindQuarantined)
	if q == nil || !q.Blocking || q.Resolved || q.Module != "rest-villains" || q.Diagnostic != "uncertain" {
		t.Fatal("quarantine incident", q)
	}
	h := incidentOf(doc, 51, flowevent.KindBlocked)
	if h == nil || h.Blocking || h.Resolved || h.Module != "rest-villains" || h.Diagnostic != DiagnosticModuleQuarantined {
		t.Fatal("hold incident", h)
	}
	if len(doc.Incidents.Blocked) != 1 || doc.Incidents.Blocked[0].Module != "rest-villains" || doc.Incidents.Blocked[0].Incident != q.ID ||
		doc.Incidents.Blocked[0].Issue != 50 || doc.Incidents.Blocked[0].Repository != "example/app" {
		t.Fatal("blocked modules", doc.Incidents.Blocked)
	}
}

// The operator's clear is a quarantine/progressed quarantine-cleared event
// on the quarantined run's lane, at the clear time: the incident is
// resolved and no longer blocking, the hold is gone and nothing is listed
// as held.
func TestQuarantineClearResolvesTheAndon(t *testing.T) {
	base := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
	j, quarantined, _ := heldJournal(base)
	clearedAt := base.Add(30 * time.Minute)
	j.Deliveries[1].HeldSince = nil
	j.DeliveryClears = []store.FlowDeliveryClear{{Run: quarantined.ID, ClearedAt: clearedAt}}
	events := Derive(j, DeriveOptions{})
	cleared := findEvent(events, 50, "deploy", "quarantine", flowevent.KindProgressed, DiagnosticQuarantineCleared)
	if cleared == nil || !cleared.Time.Equal(clearedAt) || cleared.Attributes["module"] != "rest-villains" {
		t.Fatal("clear event", cleared, events)
	}
	if hold := findEvent(events, 51, "build", "hold", flowevent.KindBlocked, DiagnosticModuleQuarantined); hold != nil {
		t.Fatal("a cleared module is still held", hold)
	}
	doc := FactoryFor(events, Status{}, base.Add(time.Hour), DeriveOptions{OuterLoop: true})
	q := incidentOf(doc, 50, flowevent.KindQuarantined)
	if q == nil || q.Blocking || !q.Resolved || q.ResolvedAt == nil || !q.ResolvedAt.Equal(clearedAt) {
		t.Fatal("cleared quarantine incident", q)
	}
	if doc.Incidents.Blocked != nil {
		t.Fatal("a cleared module is listed held", doc.Incidents.Blocked)
	}
	// A clear of a run that is not quarantined emits nothing.
	j.DeliveryClears = []store.FlowDeliveryClear{{Run: j.Deliveries[1].ID, ClearedAt: clearedAt}}
	j.DeliveryClears = append(j.DeliveryClears, store.FlowDeliveryClear{Run: "delivery-unknown", ClearedAt: clearedAt})
	for _, e := range Derive(j, DeriveOptions{}) {
		if e.Step == "quarantine" {
			t.Fatal("a clear without a quarantined run", e)
		}
	}
}

// A later passed production verification of the module, on any lane, means
// the quarantine no longer holds it (a quarantine recorded before
// quarantines held anything); a later run that only started, or failed,
// does not.
func TestLaterDeliveryUnblocksAnOlderQuarantine(t *testing.T) {
	base := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
	j, _, _ := heldJournal(base)
	failed, failedEffects := deliveryRun(base.Add(10*time.Minute), 51, "rest-villains", villainsSHA, villainsImg, store.DeliveryFailed, store.StageBuild, "build-failed", "",
		"pipeline-run:build-failed")
	fj := j
	fj.Deliveries = []store.FlowDelivery{j.Deliveries[0], failed}
	fj.DeliveryEffects = append(append([]store.FlowDeliveryEffect{}, j.DeliveryEffects...), failedEffects...)
	if doc := FactoryFor(Derive(fj, DeriveOptions{}), Status{}, base.Add(time.Hour), DeriveOptions{OuterLoop: true}); len(doc.Incidents.Blocked) != 1 {
		t.Fatal("a later failed run unblocked the module", doc.Incidents.Blocked)
	}
	later, effects := deliveryRun(base.Add(10*time.Minute), 51, "rest-villains", villainsSHA, villainsImg, store.DeliverySucceeded, store.StageProductionVerify, "", "",
		store.EffectPipelineRun, store.EffectRelease, store.EffectPatch, store.EffectRollout, store.EffectSmoke)
	j.Deliveries[1] = later
	j.DeliveryEffects = append(j.DeliveryEffects, effects...)
	doc := FactoryFor(Derive(j, DeriveOptions{}), Status{}, base.Add(time.Hour), DeriveOptions{OuterLoop: true})
	q := incidentOf(doc, 50, flowevent.KindQuarantined)
	if q == nil || q.Blocking || q.Module != "rest-villains" || doc.Incidents.Blocked != nil {
		t.Fatal("an older quarantine still blocks", q, doc.Incidents.Blocked)
	}
	// Another module's quarantine is unaffected by this module's delivery.
	other, otherEffects := deliveryRun(base.Add(20*time.Minute), 52, "rest-heroes", "1111111111111111111111111111111111111111", heroesImg, store.DeliveryQuarantined, store.StageProductionVerify,
		"rollback-uncertain", "smoke-failed", store.EffectPipelineRun, store.EffectRelease, store.EffectPatch, store.EffectRollout, "smoke:smoke-failed", "rollback:patch-precondition")
	j.Deliveries = append(j.Deliveries, other)
	j.DeliveryEffects = append(j.DeliveryEffects, otherEffects...)
	doc = FactoryFor(Derive(j, DeriveOptions{}), Status{}, base.Add(time.Hour), DeriveOptions{OuterLoop: true})
	if len(doc.Incidents.Blocked) != 1 || doc.Incidents.Blocked[0].Module != "rest-heroes" || doc.Incidents.Blocked[0].Issue != 52 {
		t.Fatal("the other module's quarantine", doc.Incidents.Blocked)
	}
}

// A consumer that kept the hold event (the hub keeps every published event)
// sees the module move once the held run is claimed: the run's pipeline ends
// the module-quarantined block, and the delivery reaches production.
func TestRetainedHoldEndsAtTheClaim(t *testing.T) {
	full := []string{store.EffectPipelineRun, store.EffectRelease, store.EffectPatch, store.EffectRollout, store.EffectSmoke}
	var retained flowevent.Event
	f := outerFlowOf(t, 61, func(base time.Time, lane func(*store.FlowDelivery)) ([]store.FlowDelivery, []store.FlowDeliveryEffect) {
		held, _ := deliveryRun(base, 0, "rest-villains", villainsSHA, "", store.DeliveryQueued, store.StageBuild, "", "")
		lane(&held)
		since := base.Add(-time.Minute)
		held.HeldSince = &since
		for _, e := range Derive(store.FlowJournal{ObservedAt: base.Add(time.Hour), Deliveries: []store.FlowDelivery{held}}, DeriveOptions{}) {
			if e.Step == "hold" {
				retained = e
			}
		}
		// The same run, claimed later and delivered.
		delivered, effects := deliveryRun(base.Add(time.Minute), 0, "rest-villains", villainsSHA, villainsImg, store.DeliverySucceeded, store.StageProductionVerify, "", "", full...)
		lane(&delivered)
		delivered.CreatedAt = base
		return []store.FlowDelivery{delivered}, effects
	}, func() []flowevent.Event { return []flowevent.Event{retained} })
	if retained.Step != "hold" {
		t.Fatal("no hold derived")
	}
	for _, m := range f.Modules {
		if m.Module == "rest-villains" && m.State != "reached" {
			t.Fatal("the retained hold still blocks", m)
		}
	}
	if len(f.Modules) == 0 || f.Progress.Reached != f.Progress.Total {
		t.Fatal("the delivery did not reach production", f.Modules, f.Progress)
	}
}
