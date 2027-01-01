package flowconsole

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

const doraFixture = "../../components/flow-console/fixtures/delivery-dora.jsonl"

// doraBase is the first merge-side time of the DORA journal.
var doraBase = time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

// doraJournal is a day of deliveries with every DORA case:
//   - #61 rest-heroes rev 1111: merged 1 min before its run, verified 50 s
//     into it (lead time 110 s);
//   - #62 rest-villains rev 2222 (1 h): the soak finds a restart and the
//     release is rolled back (change failure at the soak verdict, 1 h 60 s);
//   - #63 rest-villains rev 3333 (3 h): merged 10 min before, verified 50 s
//     into its run (lead time 650 s), restoring rest-villains 7,190 s after
//     #62 failed;
//   - #64 rest-heroes rev 4444 (5 h): smoke fails and the release is rolled
//     back; no later rest-heroes verification (open failure);
//   - #65 rest-heroes rev 5555 (6 h): smoke fails and the recovery fails
//     (quarantined, recovery-failed; open failure);
//   - #66 rest-api rev 6666 (7 h): the build fails (no production change);
//   - #67 rest-api rev 7777 (8 h): patch sent, rollout still running
//     (pending change);
//   - #68 rest-fights rev 8888 (9 h): verified, but its merge is not in the
//     journal (lead time unmeasured).
func doraJournal() store.FlowJournal {
	j := store.FlowJournal{ObservedAt: doraBase.Add(10 * time.Hour)}
	sha := func(c string) string { return strings.Repeat(c, 40) }
	image := func(module, c string) string {
		return "registry.ai-sdlc-delivery.svc.cluster.local:5000/" + module + "@sha256:" + strings.Repeat(c, 64)
	}
	merge := func(issue int, at time.Time) {
		done := at
		item := fmt.Sprintf("8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a%02d", issue)
		j.WorkItems = append(j.WorkItems, store.FlowWorkItem{UUID: item, Repository: "example/app", Issues: []int{issue}, Status: "done", CreatedAt: at.Add(-time.Hour), UpdatedAt: at})
		j.Merges = append(j.Merges, store.FlowVerdict{ID: fmt.Sprintf("merge-%d", issue), State: "merged", CreatedAt: at.Add(-time.Second), ExpiresAt: at.Add(time.Hour), FinishedAt: &done,
			FlowLink: store.FlowLink{WorkItem: item, Attempt: 1, Repository: "example/app"}})
	}
	add := func(run store.FlowDelivery, effects []store.FlowDeliveryEffect) {
		j.Deliveries = append(j.Deliveries, run)
		j.DeliveryEffects = append(j.DeliveryEffects, effects...)
	}
	until := []string{store.EffectPipelineRun, store.EffectRelease, store.EffectPatch, store.EffectRollout}
	smoke := append(append([]string{}, until...), store.EffectSmoke)

	merge(61, doraBase.Add(-time.Minute))
	add(deliveryRun(doraBase, 61, "rest-heroes", sha("1"), image("rest-heroes", "1"), store.DeliverySucceeded, store.StageProductionVerify, "", "", smoke...))

	at := doraBase.Add(time.Hour)
	merge(62, at.Add(-time.Minute))
	add(deliveryRun(at, 62, "rest-villains", sha("2"), image("rest-villains", "2"), store.DeliveryFailed, store.StageProductionVerify, "rolled-back", "soak-restart",
		append(append([]string{}, smoke...), "soak:soak-restart", store.EffectRollback, store.EffectRecovery)...))

	at = doraBase.Add(3 * time.Hour)
	merge(63, at.Add(-10*time.Minute))
	add(deliveryRun(at, 63, "rest-villains", sha("3"), image("rest-villains", "3"), store.DeliverySucceeded, store.StageProductionVerify, "", "", smoke...))

	at = doraBase.Add(5 * time.Hour)
	merge(64, at.Add(-time.Minute))
	add(deliveryRun(at, 64, "rest-heroes", sha("4"), image("rest-heroes", "4"), store.DeliveryFailed, store.StageProductionVerify, "rolled-back", "smoke-failed",
		append(append([]string{}, until...), "smoke:smoke-failed", store.EffectRollback, store.EffectRecovery)...))

	at = doraBase.Add(6 * time.Hour)
	merge(65, at.Add(-time.Minute))
	add(deliveryRun(at, 65, "rest-heroes", sha("5"), image("rest-heroes", "5"), store.DeliveryQuarantined, store.StageProductionVerify, "recovery-failed", "smoke-failed",
		append(append([]string{}, until...), "smoke:smoke-failed", store.EffectRollback, "recovery:rollout-timeout")...))

	at = doraBase.Add(7 * time.Hour)
	merge(66, at.Add(-time.Minute))
	add(deliveryRun(at, 66, "rest-api", sha("6"), "", store.DeliveryFailed, store.StageBuild, "build-failed", "", "pipelinerun:build-failed"))

	at = doraBase.Add(8 * time.Hour)
	merge(67, at.Add(-time.Minute))
	run, effects := deliveryRun(at, 67, "rest-api", sha("7"), image("rest-api", "7"), store.DeliveryClaimed, store.StageDeploy, "", "", until...)
	effects[len(effects)-1].CompletedAt, effects[len(effects)-1].Outcome = nil, ""
	add(run, effects)

	at = doraBase.Add(9 * time.Hour)
	add(deliveryRun(at, 68, "rest-fights", sha("8"), image("rest-fights", "8"), store.DeliverySucceeded, store.StageProductionVerify, "", "", smoke...))
	return j
}

// The DORA journal's derived events are pinned as a fixture, and the
// factory reads the expected figure for every metric from them.
func TestDORAFiguresFromTheDeliveryJournal(t *testing.T) {
	events := Derive(doraJournal(), DeriveOptions{})
	var buf bytes.Buffer
	buf.WriteString("# ai-sdlc.flow-event/v3 events derived by TestDORAFiguresFromTheDeliveryJournal: deliveries, a soak rollback restored by a later release, two open failures, a build failure, a pending change and a merge outside the window\n")
	for _, e := range events {
		if err := e.Validate(); err != nil {
			t.Fatal(err, e)
		}
		line, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(append(line, '\n'))
	}
	if *updateFixtures {
		if err := os.WriteFile(doraFixture, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	committed, err := os.ReadFile(doraFixture)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(committed, buf.Bytes()) {
		t.Fatal("fixture out of date; run go test ./internal/flowconsole -run TestDORAFiguresFromTheDeliveryJournal -update-fixtures")
	}
	decoded, err := flowevent.Decode(bytes.NewReader(committed))
	if err != nil {
		t.Fatal(err)
	}
	now := doraBase.Add(46*time.Hour + 59*time.Minute)
	doc := FactoryFor(decoded, Status{}, now, DeriveOptions{OuterLoop: true})
	d := doc.DORA
	// The window runs from #61's work item (10:59) to the read time: 2 days.
	if d.WindowDays != 2 {
		t.Fatal("window days", d.WindowDays)
	}
	if d.Deployments != 3 || d.DeploymentFrequency == nil || *d.DeploymentFrequency != 1.5 {
		t.Fatal("deployment frequency", d.Deployments, d.DeploymentFrequency)
	}
	if d.ProductionChanges != 6 || d.ChangeFailures != 3 || d.PendingChanges != 1 || d.ChangeFailureRate == nil || *d.ChangeFailureRate != 0.5 {
		t.Fatal("change failure rate", d.ProductionChanges, d.ChangeFailures, d.PendingChanges, d.ChangeFailureRate)
	}
	if d.Restored != 1 || d.OpenFailures != 2 || d.MTTRP50Seconds == nil || *d.MTTRP50Seconds != 7190 || *d.MTTRP90Seconds != 7190 {
		t.Fatal("time to restore", d.Restored, d.OpenFailures, d.MTTRP50Seconds, d.MTTRP90Seconds)
	}
	if d.LeadChanges != 2 || d.LeadUnmeasured != 1 || *d.LeadTimeForChangesP50Seconds != 110 || *d.LeadTimeForChangesP90Seconds != 650 {
		t.Fatal("lead time for changes", d.LeadChanges, d.LeadUnmeasured, d.LeadTimeForChangesP50Seconds, d.LeadTimeForChangesP90Seconds)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"dora":{"windowDays":2,"deployments":3,"deploymentFrequency":1.5,"productionChanges":6,"changeFailures":3,"pendingChanges":1,"changeFailureRate":0.5,"restored":1,"openFailures":2,"mttrP50Seconds":7190,"mttrP90Seconds":7190,"leadChanges":2,"leadUnmeasured":1,"leadTimeForChangesP50Seconds":110,"leadTimeForChangesP90Seconds":650}`} {
		if !bytes.Contains(raw, []byte(field)) {
			t.Fatal("api field", field)
		}
	}
}

// The pinned outer-loop fixture: heroes verified, villains rolled back
// after a smoke failure with no later villains release (open), and the
// superseded run's lane repeating the carrier's events, counted once. No
// merge is in it, and a window under a day counts as one day.
func TestDORAOnTheOuterLoopFixture(t *testing.T) {
	raw, err := os.ReadFile(deliveryFixture)
	if err != nil {
		t.Fatal(err)
	}
	events, err := flowevent.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	d := Factory(events, Status{}, time.Date(2026, 12, 2, 13, 0, 0, 0, time.UTC)).DORA
	if d.Deployments != 1 || *d.DeploymentFrequency != 1 || d.WindowDays != 1 || d.ProductionChanges != 2 || d.ChangeFailures != 1 || d.PendingChanges != 0 || *d.ChangeFailureRate != 0.5 {
		t.Fatal("deployments and failures", d)
	}
	if d.Restored != 0 || d.OpenFailures != 1 || d.MTTRP50Seconds != nil || d.MTTRP90Seconds != nil {
		t.Fatal("an unrestored failure has no time to restore", d)
	}
	if d.LeadChanges != 0 || d.LeadUnmeasured != 0 || d.LeadTimeForChangesP50Seconds != nil {
		t.Fatal("a failed revision has no lead time", d)
	}
}

func TestDORAWithoutData(t *testing.T) {
	now := doraBase.Add(time.Hour)
	// No events at all: every figure is null or zero.
	empty := Factory(nil, Status{}, now).DORA
	if empty != (FactoryDORA{}) {
		t.Fatal("no events", empty)
	}
	raw, _ := json.Marshal(empty)
	if !strings.Contains(string(raw), `"deploymentFrequency":null`) || !strings.Contains(string(raw), `"changeFailureRate":null`) || !strings.Contains(string(raw), `"mttrP50Seconds":null`) {
		t.Fatal("nulls", string(raw))
	}
	// Inner-loop work only (outer loop not delivered): still no figure.
	inner := newFB(t, 70).admitted().stage(1, "execution", C(), "").delivered(1)
	if d := Factory(inner.events, Status{}, now).DORA; d.DeploymentFrequency != nil || d.WindowDays != 0 || d.ChangeFailureRate != nil || d.LeadChanges != 0 {
		t.Fatal("inner loop only", d)
	}
	// Deliveries without any failure: a zero failure rate, and no time to
	// restore (nothing failed), not an open failure. No merge is retained:
	// both issues' lead times are unmeasured.
	j := store.FlowJournal{ObservedAt: doraBase.Add(time.Hour)}
	for i, module := range []string{"rest-heroes", "rest-villains"} {
		run, effects := deliveredJournal(doraBase.Add(time.Duration(i)*time.Minute), 71+i, module)
		j.Deliveries = append(j.Deliveries, run...)
		j.DeliveryEffects = append(j.DeliveryEffects, effects...)
	}
	d := Factory(Derive(j, DeriveOptions{}), Status{}, now).DORA
	if d.Deployments != 2 || d.ProductionChanges != 2 || d.ChangeFailures != 0 || d.ChangeFailureRate == nil || *d.ChangeFailureRate != 0 ||
		d.Restored != 0 || d.OpenFailures != 0 || d.MTTRP50Seconds != nil || *d.DeploymentFrequency != 2 || d.WindowDays != 1 || d.LeadUnmeasured != 2 {
		t.Fatal("no failures", d)
	}
}

// A patch the controller refused before sending it (patch-precondition) is
// not a production change, and an outer event without a valid revision
// counts nowhere.
func TestDORACountsOnlySentPatches(t *testing.T) {
	refused, effects := deliveryRun(doraBase, 90, "rest-heroes", strings.Repeat("9", 40), villainsImg, store.DeliveryFailed, store.StageDeploy, "patch-precondition", "",
		store.EffectPipelineRun, store.EffectRelease, "patch:patch-precondition")
	events := Derive(store.FlowJournal{ObservedAt: doraBase.Add(time.Hour), Deliveries: []store.FlowDelivery{refused}, DeliveryEffects: effects}, DeriveOptions{})
	var steps []string
	for _, e := range events {
		if e.Stage == StageDeploy {
			steps = append(steps, e.Step+"/"+e.Kind+"/"+e.Diagnostic)
		}
	}
	if strings.Join(steps, ",") != "patch/started/,verdict/failed/patch-precondition" {
		t.Fatal("refused patch events", steps)
	}
	d := Factory(events, Status{}, doraBase.Add(time.Hour)).DORA
	if d.ProductionChanges != 0 || d.ChangeFailures != 0 || d.PendingChanges != 0 || d.ChangeFailureRate != nil || d.DeploymentFrequency == nil || *d.DeploymentFrequency != 0 {
		t.Fatal("a refused patch is a production change", d)
	}
	// A verified event without a revision (valid for the contract) is not a
	// deployment.
	bare := flowevent.Event{Version: flowevent.Version, ID: "0123456789abcdef01234567", Time: doraBase, Component: "delivery-controller", Repository: "example/app", Issue: 91,
		Stage: StageProductionVerify, Step: OuterStepVerdict, Kind: flowevent.KindCompleted, Work: flowevent.WorkAutomated, Attributes: map[string]string{AttributeModule: "rest-api"}}
	if err := bare.Validate(); err != nil {
		t.Fatal(err)
	}
	if d := Factory([]flowevent.Event{bare}, Status{}, doraBase.Add(time.Hour)).DORA; d.Deployments != 0 || d.ProductionChanges != 0 || d.LeadUnmeasured != 0 {
		t.Fatal("an event without a revision counted", d)
	}
}

// Runs stopped safely at deploy never sent their patch: the deployment
// could not be read (patch not sent, deployment-unavailable), or the claim
// lapsed before a patch was sent (expired, RecoverDeliveries). Neither is a
// production change; a delivered run beside them keeps the rate at 0.
func TestDORAIgnoresDeployStopsWithoutAPatch(t *testing.T) {
	j := store.FlowJournal{ObservedAt: doraBase.Add(time.Hour)}
	add := func(run store.FlowDelivery, effects []store.FlowDeliveryEffect) {
		j.Deliveries = append(j.Deliveries, run)
		j.DeliveryEffects = append(j.DeliveryEffects, effects...)
	}
	for i, reason := range []string{"deployment-unavailable", "expired"} {
		run, effects := deliveryRun(doraBase.Add(time.Duration(i)*time.Minute), 92+i, "rest-heroes", strings.Repeat(string(rune('a'+i)), 40), villainsImg,
			store.DeliveryStopped, store.StageDeploy, reason, "", store.EffectPipelineRun, store.EffectRelease, store.EffectPatch)
		effects[len(effects)-1].Outcome = store.OutcomeNotSent
		add(run, effects)
	}
	run, effects := deliveredJournal(doraBase.Add(10*time.Minute), 94, "rest-villains")
	add(run[0], effects)
	events := Derive(j, DeriveOptions{})
	var stops []string
	for _, e := range events {
		if e.Stage == StageDeploy && e.Step == OuterStepVerdict && e.Kind == flowevent.KindStoppedSafely {
			stops = append(stops, e.Diagnostic)
		}
	}
	if strings.Join(stops, ",") != "deployment-unavailable,expired" {
		t.Fatal("deploy stops", stops)
	}
	d := Factory(events, Status{}, doraBase.Add(time.Hour)).DORA
	if d.ProductionChanges != 1 || d.PendingChanges != 0 || d.ChangeFailures != 0 || d.ChangeFailureRate == nil || *d.ChangeFailureRate != 0 || d.Deployments != 1 {
		t.Fatal("a deploy stop without a patch is a production change", d)
	}
}
