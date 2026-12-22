package flowconsole

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Issue #1580: a delivery that stops after the merge (build, image push,
// release, deploy, production verification) raises an andon incident, and a
// delivered (merged) flow says whether its change reached production.

const carrierSHA = "1b2c3d4e5f60718293a4b5c6d7e8f9012345678a"

var fullDelivery = []string{store.EffectPipelineRun, store.EffectRelease, store.EffectPatch, store.EffectRollout, store.EffectSmoke}

// productionDoc is outerFlowOf's document: a delivered inner flow (issue)
// plus the outer events derived from the journal runs, read with or without
// the outer loop.
func productionDoc(t *testing.T, issue int, outer bool, journal func(base time.Time, lane func(*store.FlowDelivery)) ([]store.FlowDelivery, []store.FlowDeliveryEffect)) FactoryDocument {
	t.Helper()
	b := newFB(t, issue).admitted().stage(1, "execution", C(), "").delivered(1)
	lane := func(r *store.FlowDelivery) {
		r.Repository = "example-org/service"
		if r.Issue == 0 {
			r.Issue, r.WorkItem, r.Attempt = issue, b.item, 1
		}
	}
	runs, effects := journal(b.at.Add(time.Second), lane)
	events := append(append([]flowevent.Event{}, b.events...), Derive(store.FlowJournal{ObservedAt: b.at.Add(time.Hour), Deliveries: runs, DeliveryEffects: effects}, DeriveOptions{})...)
	flowevent.Sort(events)
	return FactoryFor(events, Status{}, events[len(events)-1].Time.Add(time.Minute), DeriveOptions{OuterLoop: outer})
}

func docFlow(t *testing.T, doc FactoryDocument, issue int) FactoryFlow {
	t.Helper()
	for _, f := range doc.Flows {
		if f.Issue == issue {
			return f
		}
	}
	t.Fatal("no flow", issue)
	return FactoryFlow{}
}

func deliveryStops(doc FactoryDocument) []FactoryIncident {
	var out []FactoryIncident
	for _, i := range doc.Incidents.Items {
		if i.DeliveryStop {
			out = append(out, i)
		}
	}
	return out
}

// villainsOnly is one rest-villains run of the flow's merge.
func villainsOnly(state, stage, reason, cause string, kinds ...string) func(time.Time, func(*store.FlowDelivery)) ([]store.FlowDelivery, []store.FlowDeliveryEffect) {
	return func(base time.Time, lane func(*store.FlowDelivery)) ([]store.FlowDelivery, []store.FlowDeliveryEffect) {
		run, effects := deliveryRun(base, 0, "rest-villains", villainsSHA, villainsImg, state, stage, reason, cause, kinds...)
		lane(&run)
		return []store.FlowDelivery{run}, effects
	}
}

// The demo v2 run 4 case: the merge is delivered (merged) but its image
// push failed. The flow stays delivered for the yield (backward
// compatible), its production state is delivery-stopped, and the stop is an
// open andon incident at build.
func TestImagePushFailedAfterMergeRaisesAnAndon(t *testing.T) {
	doc := productionDoc(t, 13, true, villainsOnly(store.DeliveryFailed, store.StageBuild, "image-push-failed", "", "pipeline-run:image-push-failed"))
	f := docFlow(t, doc, 13)
	if f.Outcome != OutcomeDelivered || f.Category != CategoryDelivered || f.Station != "merge" {
		t.Fatal("delivered keeps meaning merged", f.Outcome, f.Category, f.Station)
	}
	if f.Progress.StoppedAt != MilestoneBuilt || f.Progress.Cause != "image-push-failed" || f.Production != ProductionStopped {
		t.Fatal("production state", f.Production, f.Progress)
	}
	y := doc.Yield
	if y.Delivered != 1 || y.Terminal != 1 || y.Failed != 0 || y.InProduction != 0 || y.DeliveryInProgress != 0 || y.DeliveryStopped != 1 ||
		y.SuccessRate == nil || *y.SuccessRate != 1 {
		t.Fatalf("yield %+v", y)
	}
	if len(doc.Failures) != 0 {
		t.Fatal("a post-merge stop is no inner failure", doc.Failures)
	}
	stops := deliveryStops(doc)
	if len(stops) != 1 || doc.Incidents.Open != 1 || doc.Incidents.Total != 1 {
		t.Fatalf("incidents %+v", doc.Incidents)
	}
	i := stops[0]
	if i.Resolved || i.Station != StageBuild || i.Kind != flowevent.KindFailed || i.Diagnostic != "image-push-failed" || i.Module != "rest-villains" ||
		i.Lane != f.Lane || i.Issue != 13 || i.Blocking || i.Drill {
		t.Fatalf("incident %+v", i)
	}
}

// Every outer stop verdict other than superseded is a delivery stop; a
// quarantined run is already on the andon (no second incident); a full
// delivery and a run still under way raise none.
func TestProductionStateOfEveryDeliveryOutcome(t *testing.T) {
	for _, c := range []struct {
		name, state, stage, reason, cause string
		kinds                             []string
		production                        string
		stops, total                      int
	}{
		{"delivered", store.DeliverySucceeded, store.StageProductionVerify, "", "", fullDelivery, ProductionDelivered, 0, 0},
		{"building", store.DeliveryClaimed, store.StageBuild, "", "", nil, ProductionInProgress, 0, 0},
		{"released, rolling out", store.DeliveryClaimed, store.StageDeploy, "", "", []string{"pipeline-run", "release", "patch"}, ProductionInProgress, 0, 0},
		{"build failed", store.DeliveryFailed, store.StageBuild, "build-failed", "", []string{"pipeline-run:build-failed"}, ProductionStopped, 1, 1},
		{"digest mismatch", store.DeliveryFailed, store.StageRelease, "digest-mismatch", "", []string{"pipeline-run", "release:digest-mismatch"}, ProductionStopped, 1, 1},
		{"rolled back", store.DeliveryFailed, store.StageProductionVerify, "rolled-back", "smoke-failed",
			[]string{"pipeline-run", "release", "patch", "rollout", "smoke:smoke-failed", "rollback", "recovery"}, ProductionStopped, 1, 1},
		{"no changed paths", store.DeliveryStopped, store.StageBuild, "no-changed-paths", "", nil, ProductionStopped, 1, 1},
		{"approval expired", store.DeliveryStopped, store.StageDeploy, "approval-expired", "", []string{"pipeline-run", "release", "approval:approval-expired"}, ProductionStopped, 1, 2},
		{"lapsed claim quarantined", store.DeliveryQuarantined, store.StageDeploy, "uncertain", "", []string{"pipeline-run", "release"}, ProductionInProgress, 0, 1},
		{"rollback uncertain", store.DeliveryQuarantined, store.StageProductionVerify, "rollback-uncertain", "smoke-failed",
			[]string{"pipeline-run", "release", "patch", "rollout", "smoke:smoke-failed", "rollback:patch-precondition"}, ProductionStopped, 0, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc := productionDoc(t, 21, true, villainsOnly(c.state, c.stage, c.reason, c.cause, c.kinds...))
			f := docFlow(t, doc, 21)
			if f.Outcome != OutcomeDelivered || f.Production != c.production {
				t.Fatal("production", f.Outcome, f.Production, bar(f), f.Progress)
			}
			if got := len(deliveryStops(doc)); got != c.stops || doc.Incidents.Total != c.total {
				t.Fatalf("delivery stops %d, incidents %+v", got, doc.Incidents)
			}
			y := doc.Yield
			if y.InProduction+y.DeliveryInProgress+y.DeliveryStopped != y.Delivered {
				t.Fatalf("production states do not add up to delivered: %+v", y)
			}
		})
	}
}

// A superseded run is neither a stop nor progress: no incident, and the
// delivery is in progress until the carrying run shows.
func TestSupersededRunIsNoDeliveryStop(t *testing.T) {
	doc := productionDoc(t, 22, true, func(base time.Time, lane func(*store.FlowDelivery)) ([]store.FlowDelivery, []store.FlowDeliveryEffect) {
		old, _ := deliveryRun(base, 0, "rest-villains", olderSHA, "", store.DeliveryStopped, store.StageBuild, "superseded", "")
		lane(&old)
		return []store.FlowDelivery{old}, nil
	})
	f := docFlow(t, doc, 22)
	if !f.Progress.Superseded || f.Production != ProductionInProgress || len(deliveryStops(doc)) != 0 || doc.Incidents.Total != 0 {
		t.Fatal("superseded", f.Production, f.Progress, doc.Incidents)
	}
}

// A sibling module's progress after the stop is no recovery: the incident
// stays open while rest-heroes reaches production.
func TestSiblingProgressDoesNotResolveADeliveryStop(t *testing.T) {
	doc := productionDoc(t, 23, true, func(base time.Time, lane func(*store.FlowDelivery)) ([]store.FlowDelivery, []store.FlowDeliveryEffect) {
		villains, ve := deliveryRun(base, 0, "rest-villains", villainsSHA, villainsImg, store.DeliveryFailed, store.StageBuild, "image-push-failed", "", "pipeline-run:image-push-failed")
		heroes, he := deliveryRun(base, 0, "rest-heroes", heroesSHA, heroesImg, store.DeliverySucceeded, store.StageProductionVerify, "", "", fullDelivery...)
		lane(&villains)
		lane(&heroes)
		return []store.FlowDelivery{villains, heroes}, append(ve, he...)
	})
	f := docFlow(t, doc, 23)
	stops := deliveryStops(doc)
	if f.Production != ProductionStopped || f.Progress.Module != "rest-villains" || len(stops) != 1 || stops[0].Resolved || doc.Incidents.Open != 1 {
		t.Fatalf("sibling progress resolved the stop: %s %+v %+v", f.Production, f.Progress, doc.Incidents)
	}
}

// A passed production verification of the same module whose run started
// after the stop carries the stopped change: it resolves the incident at
// its verdict. One whose run started before the stop does not. The flow
// itself stays delivery-stopped: its own merge's run stopped.
func TestLaterVerifiedRunOfTheModuleResolvesTheStop(t *testing.T) {
	journal := func(laterStart time.Duration) func(time.Time, func(*store.FlowDelivery)) ([]store.FlowDelivery, []store.FlowDeliveryEffect) {
		return func(base time.Time, lane func(*store.FlowDelivery)) ([]store.FlowDelivery, []store.FlowDeliveryEffect) {
			stopped, se := deliveryRun(base, 0, "rest-villains", villainsSHA, villainsImg, store.DeliveryFailed, store.StageBuild, "image-push-failed", "", "pipeline-run:image-push-failed")
			lane(&stopped)
			later, le := deliveryRun(base.Add(laterStart), 24, "rest-villains", carrierSHA, villainsImg, store.DeliverySucceeded, store.StageProductionVerify, "", "", fullDelivery...)
			later.WorkItem, later.Attempt = "00000000-0000-4000-8000-000000000024", 1
			lane(&later)
			return []store.FlowDelivery{stopped, later}, append(se, le...)
		}
	}
	doc := productionDoc(t, 13, true, journal(time.Minute))
	f := docFlow(t, doc, 13)
	stops := deliveryStops(doc)
	if f.Production != ProductionStopped || len(stops) != 1 || !stops[0].Resolved || stops[0].ResolvedAt == nil || !stops[0].ResolvedAt.After(stops[0].Time) {
		t.Fatalf("a later verified run of the module did not resolve the stop: %s %+v", f.Production, stops)
	}
	if other := docFlow(t, doc, 24); other.Production != "" {
		// Issue 24's lane holds only outer events: never merged here.
		t.Fatal("a lane without a merge has a production state", other.Production)
	}
	// Started before the stop (an older merge's run): no carrier.
	doc = productionDoc(t, 13, true, journal(-5*time.Second))
	if stops := deliveryStops(doc); len(stops) != 1 || stops[0].Resolved {
		t.Fatalf("a run started before the stop resolved it: %+v", stops)
	}
}

// outerLane builds a delivered flow's lane plus hand-written outer events
// (no run attribute, like recordings from before it), for the retry and
// resolution rules.
type outerLane struct {
	t *testing.T
	b *fb
	n int
}

func newOuterLane(t *testing.T, issue int) *outerLane {
	return &outerLane{t: t, b: newFB(t, issue).admitted().stage(1, "execution", C(), "").delivered(1)}
}

// add appends an outer event dt after the previous one; revision "" leaves
// it out (an invalid event the console ignores).
func (o *outerLane) add(dt time.Duration, attempt int, stage, step, kind, diagnostic, module, revision string) time.Time {
	o.t.Helper()
	o.b.at = o.b.at.Add(dt)
	o.n++
	a := map[string]string{}
	if revision != "" {
		a[AttributeRevision] = revision[:12]
	}
	if step == OuterStepPlan {
		a[AttributeModules], a[AttributeModuleCount] = module, "1"
	} else {
		a[AttributeModule] = module
	}
	e := flowevent.Event{Version: flowevent.Version, ID: flowevent.NewID("outer-lane", strconv.Itoa(o.b.issue), strconv.Itoa(o.n)), Time: o.b.at, Component: ComponentDeliveryController,
		Repository: "example-org/service", Issue: o.b.issue, WorkItem: o.b.item, Attempt: attempt, Stage: stage, Step: step, Kind: kind, Work: flowevent.Classify(stage, step),
		Diagnostic: diagnostic, Attributes: a}
	if err := e.Validate(); err != nil {
		o.t.Fatal(err)
	}
	o.b.events = append(o.b.events, e)
	return o.b.at
}

// pushFailed is a run of rest-villains at villainsSHA whose image push
// failed at attempt 1; it returns the stop time.
func (o *outerLane) pushFailed() time.Time {
	o.add(time.Second, 1, StageBuild, OuterStepPlan, flowevent.KindStarted, "", "rest-villains", villainsSHA)
	o.add(time.Second, 1, StageBuild, OuterStepPipeline, flowevent.KindStarted, "", "rest-villains", villainsSHA)
	return o.add(time.Second, 1, StageBuild, OuterStepVerdict, flowevent.KindFailed, "image-push-failed", "rest-villains", villainsSHA)
}

func (o *outerLane) doc() FactoryDocument {
	return FactoryFor(o.b.events, Status{}, o.b.at.Add(time.Minute), DeriveOptions{OuterLoop: true})
}

// Only a retry the contract names resolves a delivery stop, and exactly
// when the progress bar clears it: kind retried, or a pipeline of a higher
// attempt of the same module and revision, at the stopped stage or an
// earlier one. Anything else leaves the incident open and the flow
// delivery-stopped.
func TestOnlyAContractRetryResolvesADeliveryStop(t *testing.T) {
	for _, c := range []struct {
		name       string
		after      func(o *outerLane)
		resolves   bool
		production string
	}{
		{"new attempt's pipeline", func(o *outerLane) {
			o.add(time.Minute, 2, StageBuild, OuterStepPipeline, flowevent.KindStarted, "", "rest-villains", villainsSHA)
		}, true, ProductionInProgress},
		{"kind retried at the stopped stage", func(o *outerLane) {
			o.add(time.Minute, 1, StageBuild, OuterStepPipeline, flowevent.KindRetried, "", "rest-villains", villainsSHA)
		}, true, ProductionInProgress},
		{"pipeline of the same attempt", func(o *outerLane) {
			o.add(time.Minute, 1, StageBuild, OuterStepPipeline, flowevent.KindStarted, "", "rest-villains", villainsSHA)
		}, false, ProductionStopped},
		{"new attempt without a revision", func(o *outerLane) {
			o.add(time.Minute, 2, StageBuild, OuterStepPipeline, flowevent.KindStarted, "", "rest-villains", "")
		}, false, ProductionStopped},
		{"retried without a revision", func(o *outerLane) {
			o.add(time.Minute, 2, StageBuild, OuterStepPipeline, flowevent.KindRetried, "", "rest-villains", "")
		}, false, ProductionStopped},
		{"sibling module's new attempt", func(o *outerLane) {
			o.add(time.Minute, 2, StageBuild, OuterStepPipeline, flowevent.KindStarted, "", "rest-heroes", villainsSHA)
		}, false, ProductionStopped},
		{"another revision's pipeline", func(o *outerLane) {
			o.add(time.Minute, 2, StageBuild, OuterStepPipeline, flowevent.KindStarted, "", "rest-villains", olderSHA)
		}, false, ProductionInProgress},
		{"retried at a later stage", func(o *outerLane) {
			o.add(time.Minute, 2, StageDeploy, "patch", flowevent.KindRetried, "", "rest-villains", villainsSHA)
		}, false, ProductionStopped},
		{"retry at a later stage, then progress at build", func(o *outerLane) {
			o.add(time.Minute, 2, StageDeploy, "patch", flowevent.KindRetried, "", "rest-villains", villainsSHA)
			o.add(time.Minute, 2, StageBuild, "push", flowevent.KindProgressed, "", "rest-villains", villainsSHA)
		}, false, ProductionStopped},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := newOuterLane(t, 25)
			stopAt := o.pushFailed()
			c.after(o)
			doc := o.doc()
			f := docFlow(t, doc, 25)
			stops := deliveryStops(doc)
			if len(stops) != 1 || !stops[0].Time.Equal(stopAt) || stops[0].Resolved != c.resolves {
				t.Fatalf("stop: %+v", stops)
			}
			// Never resolved while the bar still reads the stop. A newer
			// revision on the flow moves the bar, but only its passed
			// production verification resolves the stop.
			if f.Production != c.production || (c.resolves && f.Production == ProductionStopped) {
				t.Fatalf("resolved=%v, production=%s, want %s (%s %+v)", c.resolves, f.Production, c.production, bar(f), f.Progress)
			}
			if c.resolves && !stops[0].ResolvedAt.After(stopAt) {
				t.Fatal("resolved at", stops[0].ResolvedAt)
			}
		})
	}
}

// A failed production verification rolls back to the deploy: the attempt
// is stopped at deployed, not at the stage of its first stop verdict. A
// retry at production-verify is then after the stop and resolves nothing
// (the bar still reads delivery-stopped at deployed); a retry at the deploy
// or earlier restarts it, on the bar and on the andon alike.
func TestRetryAfterARollbackIsReadAtTheRolledBackStage(t *testing.T) {
	for _, c := range []struct {
		name, stage, step string
		resolves          bool
		production        string
	}{
		{"retried at production-verify", StageProductionVerify, "smoke", false, ProductionStopped},
		{"retried at the deploy", StageDeploy, "patch", true, ProductionInProgress},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := newOuterLane(t, 33)
			m, rev := "rest-villains", villainsSHA
			o.add(time.Second, 1, StageBuild, OuterStepPlan, flowevent.KindStarted, "", m, rev)
			o.add(time.Second, 1, StageBuild, OuterStepPipeline, flowevent.KindStarted, "", m, rev)
			o.add(time.Second, 1, StageBuild, OuterStepVerdict, flowevent.KindCompleted, "", m, rev)
			o.add(time.Second, 1, StageRelease, OuterStepVerdict, flowevent.KindCompleted, "", m, rev)
			o.add(time.Second, 1, StageDeploy, OuterStepVerdict, flowevent.KindCompleted, "", m, rev)
			stopAt := o.add(time.Second, 1, StageProductionVerify, OuterStepVerdict, flowevent.KindFailed, "smoke-failed", m, rev)
			o.add(time.Second, 1, StageDeploy, OuterStepRollback, flowevent.KindCompleted, DiagnosticRolledBack, m, rev)
			retryAt := o.add(time.Minute, 2, c.stage, c.step, flowevent.KindRetried, "", m, rev)
			doc := o.doc()
			f := docFlow(t, doc, 33)
			stops := deliveryStops(doc)
			if len(stops) != 1 || !stops[0].Time.Equal(stopAt) || stops[0].Resolved != c.resolves {
				t.Fatalf("stop: %+v", stops)
			}
			if f.Production != c.production {
				t.Fatalf("production=%s, want %s (%s %+v)", f.Production, c.production, bar(f), f.Progress)
			}
			if c.resolves {
				if !stops[0].ResolvedAt.Equal(retryAt) {
					t.Fatal("resolved at", stops[0].ResolvedAt, "want", retryAt)
				}
			} else if f.Progress.StoppedAt != MilestoneDeployed || doc.Incidents.Open != 1 {
				t.Fatalf("stopped at %q, open %d", f.Progress.StoppedAt, doc.Incidents.Open)
			}
		})
	}
}

// Events without a run attribute share their change's run key across
// attempts: each attempt (between contract retries) is its own unit, so a
// retry that fails again is a second, open incident, and an earlier
// attempt's quarantine or drill never hides or labels a later failure.
func TestEachRetriedAttemptIsItsOwnDeliveryStop(t *testing.T) {
	o := newOuterLane(t, 30)
	first := o.pushFailed()
	retryAt := o.add(time.Minute, 2, StageBuild, OuterStepPipeline, flowevent.KindStarted, "", "rest-villains", villainsSHA)
	second := o.add(time.Second, 2, StageBuild, OuterStepVerdict, flowevent.KindFailed, "image-push-failed", "rest-villains", villainsSHA)
	doc := o.doc()
	stops := deliveryStops(doc)
	if len(stops) != 2 || doc.Incidents.Open != 1 || doc.Incidents.Total != 2 {
		t.Fatalf("incidents %+v", doc.Incidents)
	}
	for _, s := range stops {
		switch {
		case s.Time.Equal(first):
			if !s.Resolved || !s.ResolvedAt.Equal(retryAt) {
				t.Fatalf("first attempt %+v", s)
			}
		case s.Time.Equal(second):
			if s.Resolved || s.Attempt != 2 {
				t.Fatalf("second attempt %+v", s)
			}
		default:
			t.Fatalf("unexpected %+v", s)
		}
	}
	if f := docFlow(t, doc, 30); f.Production != ProductionStopped {
		t.Fatal("production", f.Production, f.Progress)
	}

	// An earlier attempt quarantined: the later attempt's failure is still
	// a delivery stop.
	o = newOuterLane(t, 31)
	o.add(time.Second, 1, StageBuild, OuterStepPlan, flowevent.KindStarted, "", "rest-villains", villainsSHA)
	o.add(time.Second, 1, StageBuild, OuterStepPipeline, flowevent.KindStarted, "", "rest-villains", villainsSHA)
	o.add(time.Second, 1, StageDeploy, OuterStepVerdict, flowevent.KindQuarantined, "uncertain", "rest-villains", villainsSHA)
	o.add(time.Minute, 2, StageBuild, OuterStepPipeline, flowevent.KindStarted, "", "rest-villains", villainsSHA)
	o.add(time.Second, 2, StageBuild, OuterStepVerdict, flowevent.KindFailed, "build-failed", "rest-villains", villainsSHA)
	if stops := deliveryStops(o.doc()); len(stops) != 1 || stops[0].Diagnostic != "build-failed" || stops[0].Resolved {
		t.Fatalf("after a quarantined attempt: %+v", stops)
	}

	// An earlier attempt drilled: the later attempt's real failure is a
	// delivery stop and is not labelled as a drill.
	o = newOuterLane(t, 32)
	o.add(time.Second, 1, StageBuild, OuterStepPlan, flowevent.KindStarted, "", "rest-villains", villainsSHA)
	o.add(time.Second, 1, StageBuild, OuterStepPipeline, flowevent.KindStarted, "", "rest-villains", villainsSHA)
	o.add(time.Second, 1, StageProductionVerify, OuterStepDrill, flowevent.KindProgressed, DiagnosticDrillSmokeFailed, "rest-villains", villainsSHA)
	o.add(time.Second, 1, StageProductionVerify, OuterStepVerdict, flowevent.KindFailed, DiagnosticDrillSmokeFailed, "rest-villains", villainsSHA)
	o.add(time.Minute, 2, StageBuild, OuterStepPipeline, flowevent.KindStarted, "", "rest-villains", villainsSHA)
	o.add(time.Second, 2, StageBuild, OuterStepVerdict, flowevent.KindFailed, "build-failed", "rest-villains", villainsSHA)
	doc = o.doc()
	stops = deliveryStops(doc)
	if len(stops) != 1 || stops[0].Diagnostic != "build-failed" || stops[0].Drill || stops[0].DrillRollbackFailed {
		t.Fatalf("after a drilled attempt: %+v", doc.Incidents.Items)
	}
}

// A merge at the stop's own instant does not resolve a delivery stop (the
// stop follows its merge); a strictly later merge of the flow does.
func TestOnlyALaterMergeResolvesADeliveryStop(t *testing.T) {
	for _, c := range []struct {
		name     string
		dt       time.Duration
		resolves bool
	}{{"merge at the stop's instant", 0, false}, {"later merge", time.Minute, true}} {
		t.Run(c.name, func(t *testing.T) {
			o := newOuterLane(t, 33)
			stopAt := o.pushFailed()
			o.b.add(c.dt, 1, "merge", "verdict", flowevent.KindCompleted, "")
			doc := o.doc()
			stops := deliveryStops(doc)
			if len(stops) != 1 || stops[0].Resolved != c.resolves {
				t.Fatalf("stop: %+v", stops)
			}
			if c.resolves && !stops[0].ResolvedAt.Equal(stopAt.Add(c.dt)) {
				t.Fatal("resolved at", stops[0].ResolvedAt)
			}
		})
	}
}

// A verification of the module whose attempt has no valid start (here a
// pipeline without a revision) resolves nothing, and neither does a
// verification without a revision.
func TestVerificationWithoutAValidStartDoesNotResolve(t *testing.T) {
	o := newOuterLane(t, 34)
	o.pushFailed()
	o.add(time.Minute, 1, StageBuild, OuterStepPipeline, flowevent.KindStarted, "", "rest-villains", "")
	o.add(time.Second, 1, StageProductionVerify, OuterStepVerdict, flowevent.KindCompleted, "", "rest-villains", carrierSHA)
	o.add(time.Second, 1, StageBuild, OuterStepPipeline, flowevent.KindStarted, "", "rest-villains", carrierSHA)
	o.add(time.Second, 1, StageProductionVerify, OuterStepVerdict, flowevent.KindCompleted, "", "rest-villains", "")
	if stops := deliveryStops(o.doc()); len(stops) != 1 || stops[0].Resolved {
		t.Fatalf("an invalid start or verification resolved the stop: %+v", stops)
	}
}

// An operator's failure drill is labelled by its own andon: its rollback's
// deploy verdict adds no delivery-stop incident.
func TestDrillRunIsNoDeliveryStop(t *testing.T) {
	doc := productionDoc(t, 26, true, villainsOnly(store.DeliveryFailed, store.StageProductionVerify, "rolled-back", DiagnosticDrillSmokeFailed,
		store.EffectPipelineRun, store.EffectRelease, store.EffectPatch, store.EffectRollout, store.EffectSmoke, "drill:"+DiagnosticDrillSmokeFailed, store.EffectRollback, store.EffectRecovery))
	if stops := deliveryStops(doc); len(stops) != 0 {
		t.Fatalf("a drill raised a delivery stop: %+v", stops)
	}
	drilled := false
	for _, i := range doc.Incidents.Items {
		drilled = drilled || i.Drill
	}
	if !drilled {
		t.Fatalf("the drill's own incident is missing: %+v", doc.Incidents.Items)
	}
}

// Without the outer loop no production state is derived (the bars count 7
// milestones) and the production counts stay zero; the delivery stop is
// still an incident, like every outer-loop quarantine.
func TestProductionStateNeedsTheOuterLoop(t *testing.T) {
	doc := productionDoc(t, 27, false, villainsOnly(store.DeliveryFailed, store.StageBuild, "image-push-failed", "", "pipeline-run:image-push-failed"))
	f := docFlow(t, doc, 27)
	y := doc.Yield
	if f.Production != "" || y.InProduction != 0 || y.DeliveryInProgress != 0 || y.DeliveryStopped != 0 || y.Delivered != 1 {
		t.Fatalf("production without the outer loop: %q %+v", f.Production, y)
	}
	if len(deliveryStops(doc)) != 1 {
		t.Fatalf("incidents %+v", doc.Incidents)
	}
}

// The API fields: yield always carries the production counts; a flow
// carries production only when derived; an incident carries deliveryStop
// only when set.
func TestProductionFieldsInTheDocument(t *testing.T) {
	doc := productionDoc(t, 13, true, villainsOnly(store.DeliveryFailed, store.StageBuild, "image-push-failed", "", "pipeline-run:image-push-failed"))
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	for _, want := range []string{`"inProduction":0`, `"deliveryInProgress":0`, `"deliveryStopped":1`, `"production":"delivery-stopped"`, `"deliveryStop":true`, `"delivered":1`} {
		if !strings.Contains(body, want) {
			t.Fatal("missing", want, body)
		}
	}
	plain, err := json.Marshal(Factory(newFB(t, 5).admitted().stage(1, "execution", C(), "").delivered(1).events, Status{}, time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), `"production"`) || strings.Contains(string(plain), `"deliveryStop"`) || !strings.Contains(string(plain), `"inProduction":0`) {
		t.Fatal("inner-only document", string(plain))
	}
}

// A carrying run that stops shows on the superseded flow's lane too, but
// the one stop is one incident, on the flow whose merge it delivers; both
// flows read delivery-stopped.
func TestCarriedStopIsOneIncidentOnItsOwnFlow(t *testing.T) {
	doc := productionDoc(t, 28, true, func(base time.Time, lane func(*store.FlowDelivery)) ([]store.FlowDelivery, []store.FlowDeliveryEffect) {
		old, _ := deliveryRun(base, 0, "rest-villains", olderSHA, "", store.DeliveryStopped, store.StageBuild, "superseded", "")
		old.MergedAt = base.Add(-30 * time.Second)
		lane(&old)
		newer, effects := deliveryRun(base.Add(10*time.Second), 29, "rest-villains", villainsSHA, villainsImg, store.DeliveryFailed, store.StageBuild, "image-push-failed", "", "pipeline-run:image-push-failed")
		newer.WorkItem, newer.Attempt, newer.MergedAt = "00000000-0000-4000-8000-000000000029", 1, old.MergedAt.Add(10*time.Second)
		lane(&newer)
		return []store.FlowDelivery{old, newer}, effects
	})
	stops := deliveryStops(doc)
	if len(stops) != 1 || stops[0].Issue != 29 || stops[0].Resolved {
		t.Fatalf("carried stop: %+v", doc.Incidents)
	}
	if f := docFlow(t, doc, 28); f.Production != ProductionStopped {
		t.Fatal("the superseded flow's carrier stopped", f.Production, f.Progress)
	}
}

// A stop verdict the generic rule would also list (stopped safely with an
// uncertain diagnostic) is one delivery stop with the delivery stop's
// resolution: a sibling module's later progress does not resolve it.
func TestUncertainStopVerdictKeepsTheDeliveryStopResolution(t *testing.T) {
	o := newOuterLane(t, 35)
	o.add(time.Second, 1, StageBuild, OuterStepPlan, flowevent.KindStarted, "", "rest-villains", villainsSHA)
	o.add(time.Second, 1, StageBuild, OuterStepPipeline, flowevent.KindStarted, "", "rest-villains", villainsSHA)
	o.add(time.Second, 1, StageDeploy, OuterStepVerdict, flowevent.KindStoppedSafely, "patch-uncertain", "rest-villains", villainsSHA)
	o.add(time.Minute, 1, StageBuild, OuterStepPipeline, flowevent.KindStarted, "", "rest-heroes", villainsSHA)
	doc := o.doc()
	if stops := deliveryStops(doc); len(stops) != 1 || stops[0].Resolved || doc.Incidents.Total != 1 {
		t.Fatalf("incidents %+v", doc.Incidents)
	}
}
