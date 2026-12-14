package execution

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/deliveryflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowconsole"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Failure drills (0066) against the real journal: the delivery controller
// with fake CI, registry, cluster and HTTP, as in delivery_flow_test.go.

var (
	drillNewDigest = strings.Repeat("c", 64)
	drillNewImage  = flowRegistry + "/rest-villains@sha256:" + drillNewDigest
	drillOldDigest = strings.Repeat("1", 64)
	drillOldImage  = flowRegistry + "/rest-villains@sha256:" + drillOldDigest
)

// drillRig is the controller against the fixture's journal, with a prober
// that records the digest every smoke request reached.
type drillRig struct {
	controller *deliveryflow.Controller
	cluster    *flowCluster
	probed     *[]string
}

func newDrillRig(d deliveryFixture, healthy func(running string) bool) drillRig {
	cluster := &flowCluster{image: drillOldImage, generation: 2}
	probed := &[]string{}
	record := func(running string) bool {
		*probed = append(*probed, running)
		return healthy == nil || healthy(running)
	}
	installed := deliveryflow.Installed{Repository: d.source.Repository, Environment: "ai-sdlc-production", Delivery: project.Delivery{
		Namespace: "ai-sdlc-production", Registry: flowRegistry, BaseImage: flowRegistry + "/base@sha256:" + strings.Repeat("e", 64),
		RolloutSeconds: 30, SmokeSeconds: 10, Modules: []project.DeliveryModule{{Name: "rest-villains", Paths: []string{"**"},
			Deployment: "rest-villains", Container: "rest-villains", Port: 8084, Smoke: []string{"/q/health/ready"}}}}}
	clock := time.Now()
	controller := &deliveryflow.Controller{Journal: d.delivery, Load: func() (deliveryflow.Installed, error) { return installed, nil },
		Pipelines: &flowCI{image: drillNewImage}, Registry: flowRegistryFake{deliveryflow.ImageFacts{TagDigest: "sha256:" + drillNewDigest, Revision: d.source.SourceSHA}},
		Cluster: cluster, Prober: flowProber{cluster: cluster, healthy: record},
		Settings: deliveryflow.Settings{Registry: flowRegistry, RegistryAddress: "10.96.200.50:5000", RuntimeClass: "ai-sdlc-offline", Poll: 5 * time.Second},
		Now:      func() time.Time { return clock },
		Sleep:    func(_ context.Context, step time.Duration) error { clock = clock.Add(step); return nil }}
	return drillRig{controller: controller, cluster: cluster, probed: probed}
}

func effectsByKind(t *testing.T, d deliveryFixture, runID string) map[string]store.DeliveryEffect {
	t.Helper()
	effects, err := d.delivery.ReadDeliveryEffects(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]store.DeliveryEffect{}
	for _, e := range effects {
		out[e.Kind] = e
	}
	return out
}

func drillOf(t *testing.T, d deliveryFixture, id string) store.DeliveryDrill {
	t.Helper()
	drills, err := d.delivery.DeliveryDrills(context.Background(), d.source.Repository)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range drills {
		if x.ID == id {
			return x
		}
	}
	t.Fatal("no drill", id, drills)
	return store.DeliveryDrill{}
}

// An armed drill fails the release after its real smoke checks passed; the
// real rollback restores the previous image by digest, real smoke checks
// pass against it, and the run ends rolled-back with the drill as cause.
// The drill is armed once, consumed once, labelled on the flow console and
// readable only by the controller.
func TestDeliveryDrillRollsBackToTheVerifiedPreviousImage(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	repo := d.source.Repository
	for _, bad := range []struct {
		module, kind, actor, note string
		expiry                    time.Duration
	}{
		{"Rest-Villains", "smoke", "sre", "x", time.Hour},
		{"rest-villains", "rollout", "sre", "x", time.Hour},
		{"rest-villains", "smoke", "sre oncall", "x", time.Hour},
		{"rest-villains", "smoke", "sre", "", time.Hour},
		{"rest-villains", "smoke", "sre", "line\nbreak", time.Hour},
		{"rest-villains", "smoke", "sre", "x", 30 * time.Second},
		{"rest-villains", "smoke", "sre", "x", 8 * 24 * time.Hour},
	} {
		if _, err := d.delivery.ArmDeliveryDrill(ctx, repo, bad.module, bad.kind, bad.actor, bad.note, bad.expiry); !errors.Is(err, store.ErrDeliveryDrillRefused) {
			t.Fatal("drill accepted", bad, err)
		}
	}
	// The maximum expiry is admitted exactly, every time (armed_at and the
	// expiry come from one instant).
	for i := 0; i < 20; i++ {
		max, err := d.delivery.ArmDeliveryDrill(ctx, repo, "boundary-"+string(rune('a'+i)), store.DrillKindSmoke, "sre", "max", store.MaxDrillExpiry)
		if err != nil || !max.Recorded || max.ExpiresAt.Sub(max.ArmedAt) != store.MaxDrillExpiry {
			t.Fatal("maximum expiry", i, max, err)
		}
	}
	if _, err := d.delivery.ArmDeliveryDrill(ctx, repo, "boundary-z", store.DrillKindSmoke, "sre", "max", store.MaxDrillExpiry+time.Second); !errors.Is(err, store.ErrDeliveryDrillRefused) {
		t.Fatal("past the maximum expiry", err)
	}
	armed, err := d.delivery.ArmDeliveryDrill(ctx, repo, "rest-villains", store.DrillKindSmoke, "sre-oncall", "quarterly rollback drill", time.Hour)
	if err != nil || !armed.Recorded || armed.State != store.DrillArmed || armed.Actor != "sre-oncall" || armed.ExpiresAt.Sub(armed.ArmedAt) != time.Hour {
		t.Fatal("arm", armed, err)
	}
	// Arming again while armed records nothing and returns the armed drill.
	again, err := d.reopenDelivery(t).ArmDeliveryDrill(ctx, repo, "rest-villains", store.DrillKindSmoke, "someone-else", "again", 2*time.Hour)
	if err != nil || again.Recorded || again.ID != armed.ID || again.Actor != "sre-oncall" {
		t.Fatal("re-arm", again, err)
	}
	// The journal itself keeps one armed drill per module and its own clock.
	if _, err := d.delivery.Pool.ExecContext(ctx, `INSERT INTO delivery_drills(id,repository,module,kind,actor,note,expires_at) VALUES($1::uuid,$2,'rest-villains','smoke','x','y',clock_timestamp()+interval '1 hour')`,
		store.NewID(), repo); err == nil {
		t.Fatal("a second armed drill of the module was admitted")
	}
	if _, err := d.delivery.Pool.ExecContext(ctx, `INSERT INTO delivery_drills(id,repository,module,kind,actor,note,armed_at,expires_at) VALUES($1::uuid,$2,'rest-heroes','smoke','x','y',clock_timestamp()-interval '1 hour',clock_timestamp()+interval '1 hour')`,
		store.NewID(), repo); err == nil {
		t.Fatal("a drill chose its own arming time")
	}
	rig := newDrillRig(d, nil)
	state, err := rig.controller.PollOnce(ctx)
	if err != nil || state != "delivery-failed-rolled-back" {
		t.Fatal(state, err)
	}
	runID := store.DeliveryRunID(d.mergeID, "rest-villains")
	run, err := d.delivery.ReadDeliveryRun(ctx, runID)
	if err != nil || run.State != store.DeliveryFailed || run.Reason != "rolled-back" || run.Cause != store.DrillSmokeFailed {
		t.Fatal(run, err)
	}
	// The previous image is serving again: restored by digest and rolled
	// out, and the last smoke request reached it and passed.
	if rig.cluster.patches != 2 || rig.cluster.image != drillOldImage || rig.cluster.running != drillOldDigest ||
		(*rig.probed)[0] != drillNewDigest || (*rig.probed)[len(*rig.probed)-1] != drillOldDigest {
		t.Fatal("not restored", rig.cluster.patches, rig.cluster.image, *rig.probed)
	}
	effects := effectsByKind(t, d, runID)
	if effects[store.EffectSmoke].Outcome != store.OutcomeSucceeded || effects[store.EffectDrill].Outcome != store.OutcomeFailed ||
		effects[store.EffectDrill].Diagnostic != store.DrillSmokeFailed || effects[store.EffectRollback].Outcome != store.OutcomeSucceeded ||
		effects[store.EffectRollback].PreviousImage != drillOldImage || effects[store.EffectRecovery].Outcome != store.OutcomeSucceeded {
		t.Fatal("effects", effects)
	}
	if _, soaked := effects[store.EffectSoak]; soaked {
		t.Fatal("a drilled release soaked")
	}
	used := drillOf(t, d, armed.ID)
	if used.State != store.DrillConsumed || used.RunID != runID || used.UsedAt == nil || used.RunState != store.DeliveryFailed || used.RunReason != "rolled-back" ||
		used.RunCause != store.DrillSmokeFailed {
		t.Fatal("consumed drill", used)
	}
	// Consumed exactly once: no second use of the drill, and a used drill
	// no longer blocks arming the next one.
	if _, err := d.delivery.Pool.ExecContext(ctx, `INSERT INTO delivery_drill_uses(drill_id,run_id) VALUES($1::uuid,$2)`, armed.ID, runID); err == nil {
		t.Fatal("a drill was used twice")
	}
	next, err := d.delivery.ArmDeliveryDrill(ctx, repo, "rest-villains", store.DrillKindSmoke, "sre-oncall", "next drill", time.Hour)
	if err != nil || !next.Recorded || next.ID == armed.ID {
		t.Fatal("next drill", next, err)
	}
	if again, err := rig.controller.PollOnce(ctx); err != nil || again != "delivery-idle" {
		t.Fatal("the merge was delivered twice", again, err)
	}
	// Drill rows are immutable and private to the controller.
	if _, err := d.delivery.Pool.ExecContext(ctx, `UPDATE delivery_drills SET expires_at=clock_timestamp() WHERE id=$1::uuid`, armed.ID); err == nil {
		t.Fatal("the controller rewrote a drill")
	}
	if _, err := d.delivery.Pool.ExecContext(ctx, `DELETE FROM delivery_drill_uses`); err == nil {
		t.Fatal("the controller deleted a drill use")
	}
	var n int
	if err := d.console.Pool.QueryRowContext(ctx, `SELECT count(*) FROM delivery_drills`).Scan(&n); err == nil {
		t.Fatal("the flow console read the drills")
	}
	// The flow console labels the drill and leaves it out of DORA.
	journal, err := store.ReadFlowJournal(ctx, d.console, time.Now().Add(-time.Hour), 1000)
	if err != nil {
		t.Fatal(err)
	}
	events := flowconsole.Derive(journal, flowconsole.DeriveOptions{})
	if !hasOuter(events, flowconsole.OuterStepDrill, flowevent.KindProgressed, flowconsole.DiagnosticDrillSmokeFailed) ||
		!hasOuter(events, flowconsole.OuterStepRollback, flowevent.KindCompleted, flowconsole.DiagnosticRolledBack) {
		t.Fatal("drill events", events)
	}
	doc := flowconsole.FactoryFor(events, flowconsole.Status{}, time.Now(), flowconsole.DeriveOptions{OuterLoop: true})
	if !slices.ContainsFunc(doc.Incidents.Items, func(i flowconsole.FactoryIncident) bool { return i.Drill && i.Resolved }) ||
		doc.DORA.Drills != 1 || doc.DORA.DrillsRolledBack != 1 || doc.DORA.ChangeFailures != 0 || doc.DORA.ProductionChanges != 0 {
		t.Fatal("factory", doc.Incidents.Items, doc.DORA)
	}
}

// Without an armed drill of the module (none, another module's, an
// expired one) the delivery is unchanged and records no drill.
func TestDeliveryDrillNotArmedOrExpiredChangesNothing(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	repo := d.source.Repository
	other, err := d.delivery.ArmDeliveryDrill(ctx, repo, "rest-heroes", store.DrillKindSmoke, "sre", "other module", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	expired, err := d.delivery.ArmDeliveryDrill(ctx, repo, "rest-villains", store.DrillKindSmoke, "sre", "expires", store.MinDrillExpiry)
	if err != nil {
		t.Fatal(err)
	}
	// Let it expire (fixture admin: the clock cannot be waited for here).
	if _, err := d.f.Admin.Pool.ExecContext(ctx, `UPDATE delivery_drills SET armed_at=clock_timestamp()-interval '2 hours',expires_at=clock_timestamp()-interval '1 hour' WHERE id=$1::uuid`,
		expired.ID); err != nil {
		t.Fatal(err)
	}
	if x := drillOf(t, d, expired.ID); x.State != store.DrillExpired {
		t.Fatal("not expired", x)
	}
	rig := newDrillRig(d, nil)
	if state, err := rig.controller.PollOnce(ctx); err != nil || state != "delivery-succeeded" {
		t.Fatal(state, err)
	}
	runID := store.DeliveryRunID(d.mergeID, "rest-villains")
	if _, drilled := effectsByKind(t, d, runID)[store.EffectDrill]; drilled || rig.cluster.patches != 1 || rig.cluster.image != drillNewImage {
		t.Fatal("an unarmed module was drilled")
	}
	if x := drillOf(t, d, other.ID); x.State != store.DrillArmed || x.RunID != "" {
		t.Fatal("another module's drill", x)
	}
	if x := drillOf(t, d, expired.ID); x.State != store.DrillExpired || x.RunID != "" {
		t.Fatal("expired drill", x)
	}
	// An expired drill does not hold the module: a new one can be armed.
	if fresh, err := d.delivery.ArmDeliveryDrill(ctx, repo, "rest-villains", store.DrillKindSmoke, "sre", "fresh", time.Hour); err != nil || !fresh.Recorded {
		t.Fatal("arm after expiry", fresh, err)
	}
}

// A real smoke failure while a drill is armed wins: it is recorded as such,
// no drill is used, and the drill stays armed. The journal itself refuses a
// drill after a failed smoke check and a drill cause without a drill.
func TestDeliveryDrillNeverMasksARealFailure(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	armed, err := d.delivery.ArmDeliveryDrill(ctx, d.source.Repository, "rest-villains", store.DrillKindSmoke, "sre", "drill", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	rig := newDrillRig(d, func(running string) bool { return running != drillNewDigest })
	if _, err := rig.controller.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	runID := store.DeliveryRunID(d.mergeID, "rest-villains")
	run, err := d.delivery.ReadDeliveryRun(ctx, runID)
	if err != nil || run.State != store.DeliveryFailed || run.Reason != "rolled-back" || run.Cause != "smoke-failed" {
		t.Fatal(run, err)
	}
	if _, drilled := effectsByKind(t, d, runID)[store.EffectDrill]; drilled {
		t.Fatal("a real failure recorded a drill")
	}
	if x := drillOf(t, d, armed.ID); x.State != store.DrillArmed || x.RunID != "" {
		t.Fatal("a real failure consumed the drill", x)
	}
	// A second run of the module whose smoke checks failed: the journal
	// refuses its drill, even written directly, and a drill cause.
	source := d.fakeMerge(t, "merge-"+strings.Repeat("e", 64), d.source.MergedAt.Add(time.Minute))
	if err := d.delivery.EnqueueDelivery(ctx, source, []store.DeliveryPlan{{Module: "rest-villains"}}); err != nil {
		t.Fatal(err)
	}
	second, ok, err := d.delivery.ClaimDelivery(ctx, time.Minute)
	if err != nil || !ok {
		t.Fatal("claim", ok, err)
	}
	if err := d.delivery.AdvanceDelivery(ctx, &second, store.StageProductionVerify); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.delivery.InjectDeliveryDrill(ctx, &second); !errors.Is(err, store.ErrDelivery) {
		t.Fatal("a drill before the smoke checks", err)
	}
	if err := d.delivery.BeginDeliveryEffect(ctx, &second, store.EffectSmoke, store.DeliveryIntent{}); err != nil {
		t.Fatal(err)
	}
	if err := d.delivery.CompleteDeliveryEffect(ctx, &second, store.EffectSmoke, store.DeliveryOutcome{Outcome: store.OutcomeFailed, Diagnostic: "smoke-failed"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.delivery.InjectDeliveryDrill(ctx, &second); !errors.Is(err, store.ErrDelivery) {
		t.Fatal("a drill after a failed smoke check", err)
	}
	if _, err := d.delivery.Pool.ExecContext(ctx, `INSERT INTO delivery_drill_uses(drill_id,run_id) VALUES($1::uuid,$2)`, armed.ID, second.ID); err == nil {
		t.Fatal("the journal admitted a drill after a failed smoke check")
	}
	if _, err := d.f.Admin.Pool.ExecContext(ctx, `INSERT INTO delivery_effects(run_id,kind,token) VALUES($1,'drill',$2::uuid)`, second.ID, store.NewID()); err == nil ||
		!strings.Contains(err.Error(), "needs a used drill") {
		t.Fatal("a drill effect without a drill", err)
	}
	if err := d.delivery.FinishDelivery(ctx, &second, store.DeliveryFailed, "rolled-back", store.DrillSmokeFailed); err == nil {
		t.Fatal("a drill cause without a drill")
	}
	if err := d.delivery.FinishDelivery(ctx, &second, store.DeliveryFailed, "rolled-back", "smoke-failed"); err != nil {
		t.Fatal(err)
	}
	if x := drillOf(t, d, armed.ID); x.State != store.DrillArmed {
		t.Fatal("drill", x)
	}
}

// A controller that stops (restart, lapsed claim) during the smoke checks
// leaves the drill armed; the next delivery consumes it. Once consumed, a
// drill cannot be consumed again, and its run can never succeed or answer
// another cause.
func TestDeliveryDrillSurvivesARestartAndIsConsumedOnce(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	armed, err := d.delivery.ArmDeliveryDrill(ctx, d.source.Repository, "rest-villains", store.DrillKindSmoke, "sre", "drill", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// An older merge's run reached its smoke checks after a patch, then its
	// controller stopped.
	older := d.fakeMerge(t, "merge-"+strings.Repeat("f", 64), d.source.MergedAt.Add(-time.Minute))
	if err := d.delivery.EnqueueDelivery(ctx, older, []store.DeliveryPlan{{Module: "rest-villains"}}); err != nil {
		t.Fatal(err)
	}
	crashed, ok, err := d.delivery.ClaimDelivery(ctx, time.Minute)
	if err != nil || !ok || crashed.MergeID != older.MergeID {
		t.Fatal("claim", crashed, ok, err)
	}
	step := func(kind string, intent store.DeliveryIntent, outcome *store.DeliveryOutcome) {
		t.Helper()
		if err := d.delivery.BeginDeliveryEffect(ctx, &crashed, kind, intent); err != nil {
			t.Fatal(kind, err)
		}
		if outcome != nil {
			if err := d.delivery.CompleteDeliveryEffect(ctx, &crashed, kind, *outcome); err != nil {
				t.Fatal(kind, err)
			}
		}
	}
	if err := d.delivery.AdvanceDelivery(ctx, &crashed, store.StageDeploy); err != nil {
		t.Fatal(err)
	}
	step(store.EffectPatch, store.DeliveryIntent{ResourceName: "rest-villains", PreviousImage: drillOldImage, Image: drillNewImage},
		&store.DeliveryOutcome{Outcome: store.OutcomeSucceeded})
	if err := d.delivery.AdvanceDelivery(ctx, &crashed, store.StageProductionVerify); err != nil {
		t.Fatal(err)
	}
	step(store.EffectSmoke, store.DeliveryIntent{}, nil)
	if _, err := d.f.Admin.Pool.ExecContext(ctx, `UPDATE delivery_runs SET claim_until=clock_timestamp()-interval '1 second' WHERE id=$1`, crashed.ID); err != nil {
		t.Fatal(err)
	}
	restarted := d.reopenDelivery(t)
	if n, err := restarted.RecoverDeliveries(ctx); err != nil || n != 1 {
		t.Fatal("recover", n, err)
	}
	if x := drillOf(t, d, armed.ID); x.State != store.DrillArmed {
		t.Fatal("a stopped run consumed the drill", x)
	}
	// The patch may have been sent: the run is quarantined until cleared.
	if _, err := restarted.ClearDeliveryQuarantine(ctx, d.source.Repository, crashed.ID, "sre", "drill rehearsal: production checked by hand"); err != nil {
		t.Fatal(err)
	}
	rig := newDrillRig(d, nil)
	rig.controller.Journal = restarted
	if state, err := rig.controller.PollOnce(ctx); err != nil || state != "delivery-failed-rolled-back" {
		t.Fatal(state, err)
	}
	runID := store.DeliveryRunID(d.mergeID, "rest-villains")
	if x := drillOf(t, d, armed.ID); x.State != store.DrillConsumed || x.RunID != runID || x.RunCause != store.DrillSmokeFailed {
		t.Fatal("drill", x)
	}
	// A live drilled run (driven by hand here) consumes a new drill once,
	// never succeeds and answers no other cause.
	if fresh, err := restarted.ArmDeliveryDrill(ctx, d.source.Repository, "rest-villains", store.DrillKindSmoke, "sre", "again", time.Hour); err != nil || !fresh.Recorded {
		t.Fatal("re-arm", fresh, err)
	}
	later := d.fakeMerge(t, "merge-"+strings.Repeat("9", 64), d.source.MergedAt.Add(time.Minute))
	if err := restarted.EnqueueDelivery(ctx, later, []store.DeliveryPlan{{Module: "rest-villains"}}); err != nil {
		t.Fatal(err)
	}
	live, ok, err := restarted.ClaimDelivery(ctx, time.Minute)
	if err != nil || !ok || live.MergeID != later.MergeID {
		t.Fatal("claim", live, ok, err)
	}
	if err := restarted.AdvanceDelivery(ctx, &live, store.StageProductionVerify); err != nil {
		t.Fatal(err)
	}
	if err := restarted.BeginDeliveryEffect(ctx, &live, store.EffectSmoke, store.DeliveryIntent{}); err != nil {
		t.Fatal(err)
	}
	if err := restarted.CompleteDeliveryEffect(ctx, &live, store.EffectSmoke, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded}); err != nil {
		t.Fatal(err)
	}
	if _, drilled, err := restarted.InjectDeliveryDrill(ctx, &live); err != nil || !drilled {
		t.Fatal("inject", drilled, err)
	}
	if _, _, err := restarted.InjectDeliveryDrill(ctx, &live); !errors.Is(err, store.ErrDelivery) {
		t.Fatal("a run drilled twice", err)
	}
	if err := restarted.BeginDeliveryEffect(ctx, &live, store.EffectSoak, store.DeliveryIntent{}); err != nil {
		t.Fatal(err)
	}
	if err := restarted.CompleteDeliveryEffect(ctx, &live, store.EffectSoak, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded}); err != nil {
		t.Fatal(err)
	}
	if err := restarted.FinishDelivery(ctx, &live, store.DeliverySucceeded, "", ""); err == nil {
		t.Fatal("a drilled run succeeded")
	}
	if err := restarted.FinishDelivery(ctx, &live, store.DeliveryFailed, "rolled-back", "smoke-failed"); err == nil {
		t.Fatal("a drilled run answered another cause")
	}
	if err := restarted.FinishDelivery(ctx, &live, store.DeliveryFailed, "rolled-back", store.DrillSmokeFailed); err != nil {
		t.Fatal(err)
	}
	// A drill effect never succeeds, and its diagnostic is its own.
	if _, err := d.f.Admin.Pool.ExecContext(ctx, `UPDATE delivery_effects SET outcome='succeeded',diagnostic='' WHERE run_id=$1 AND kind='drill'`, runID); err == nil {
		t.Fatal("a drill effect succeeded")
	}
	if _, err := d.f.Admin.Pool.ExecContext(ctx, `UPDATE delivery_effects SET diagnostic='drill-smoke-failed' WHERE run_id=$1 AND kind='smoke'`, runID); err == nil {
		t.Fatal("a smoke check carried the drill diagnostic")
	}
}

// Two writers arming the same module at once (direct inserts, as the
// controller's grants allow, without the subcommand's lock): the journal
// admits exactly one armed drill.
func TestDeliveryDrillConcurrentArmingAdmitsOne(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	other := d.reopenDelivery(t)
	insert := `INSERT INTO delivery_drills(id,repository,module,kind,actor,note,expires_at) VALUES($1::uuid,$2,'rest-villains','smoke','sre','race',clock_timestamp()+interval '1 hour')`
	tx, err := d.delivery.Pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, insert, store.NewID(), d.source.Repository); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	second := make(chan error, 1)
	go func() {
		_, err := other.Pool.ExecContext(ctx, insert, store.NewID(), d.source.Repository)
		second <- err
	}()
	select {
	case err := <-second:
		tx.Rollback()
		t.Fatal("the second arming did not wait for the first", err)
	case <-time.After(500 * time.Millisecond):
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-second; err == nil {
		t.Fatal("two drills of the module were armed")
	}
	drills, err := d.delivery.DeliveryDrills(ctx, d.source.Repository)
	if err != nil || len(drills) != 1 || drills[0].State != store.DrillArmed {
		t.Fatal("drills", drills, err)
	}
}
