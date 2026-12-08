package flowconsole

import (
	"bytes"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

const deliveryFixture = "../../components/flow-console/fixtures/delivery-outer-loop.jsonl"

const (
	villainsSHA = "0a1b2c3d4e5f60718293a4b5c6d7e8f901234567"
	heroesSHA   = villainsSHA
	olderSHA    = "fedcba9876543210fedcba9876543210fedcba98"
	villainsImg = "registry.ai-sdlc-delivery.svc.cluster.local:5000/rest-villains@sha256:f05cd7148a30fd9d39ee8d4f7e9dd2fd11ad9e953729238b73eaa44a498c34aa"
	heroesImg   = "registry.ai-sdlc-delivery.svc.cluster.local:5000/rest-heroes@sha256:bbf318a637a968418b4e75bc16ce017a47bbcce7718718f3973d5d3ac6a18e88"
)

// deliveryRun builds one run and its effects. kinds lists the effects in
// order, each "kind" (succeeded) or "kind:diagnostic" (failed); every
// effect takes 10 seconds after the previous one.
func deliveryRun(base time.Time, issue int, module, revision, image, state, stage, reason, cause string, kinds ...string) (store.FlowDelivery, []store.FlowDeliveryEffect) {
	id := store.DeliveryRunID("merge-"+strings.Repeat(revision[:1], 64), module)
	run := store.FlowDelivery{ID: id, MergeID: "merge-" + strings.Repeat(revision[:1], 64), MergedAt: base.Add(-time.Minute), FlowLink: store.FlowLink{WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 1, Repository: "example/app"},
		Issue: issue, Module: module, Revision: revision, State: state, Stage: stage, Reason: reason, Cause: cause, CreatedAt: base, UpdatedAt: base}
	var effects []store.FlowDeliveryEffect
	at := base
	for _, entry := range kinds {
		kind, diagnostic, _ := strings.Cut(entry, ":")
		created := at.Add(time.Second)
		done := created.Add(9 * time.Second)
		e := store.FlowDeliveryEffect{Run: id, Kind: kind, Outcome: store.OutcomeSucceeded, CreatedAt: created, CompletedAt: &done}
		if diagnostic != "" {
			e.Outcome, e.Diagnostic = store.OutcomeFailed, diagnostic
		}
		if kind == store.EffectPipelineRun || kind == store.EffectRelease {
			e.Image = image
		}
		effects = append(effects, e)
		at = done
	}
	if state != store.DeliveryQueued && state != store.DeliveryClaimed && state != store.DeliveryAwaitingApproval {
		finished := at.Add(time.Second)
		run.FinishedAt, run.UpdatedAt = &finished, finished
	}
	return run, effects
}

// deliveredJournal is one module delivered to production.
func deliveredJournal(base time.Time, issue int, module string) ([]store.FlowDelivery, []store.FlowDeliveryEffect) {
	run, effects := deliveryRun(base, issue, module, villainsSHA, villainsImg, store.DeliverySucceeded, store.StageProductionVerify, "", "",
		store.EffectPipelineRun, store.EffectRelease, store.EffectPatch, store.EffectRollout, store.EffectSmoke)
	return []store.FlowDelivery{run}, effects
}

// outerLoopJournal holds the three pinned scenarios: a two-module delivery
// of issue 51 (heroes delivered; villains fails its smoke checks and is
// rolled back), and issue 50's older merge, superseded by issue 51's.
func outerLoopJournal() store.FlowJournal {
	base := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	j := store.FlowJournal{ObservedAt: base.Add(time.Hour)}
	add := func(run store.FlowDelivery, effects []store.FlowDeliveryEffect) {
		j.Deliveries = append(j.Deliveries, run)
		j.DeliveryEffects = append(j.DeliveryEffects, effects...)
	}
	add(deliveryRun(base.Add(-time.Minute), 50, "rest-villains", olderSHA, "", store.DeliveryStopped, store.StageBuild, "superseded", ""))
	add(deliveryRun(base, 51, "rest-heroes", heroesSHA, heroesImg, store.DeliverySucceeded, store.StageProductionVerify, "", "",
		store.EffectPipelineRun, store.EffectRelease, store.EffectPatch, store.EffectRollout, store.EffectSmoke))
	add(deliveryRun(base, 51, "rest-villains", villainsSHA, villainsImg, store.DeliveryFailed, store.StageProductionVerify, "rolled-back", "smoke-failed",
		store.EffectPipelineRun, store.EffectRelease, store.EffectPatch, store.EffectRollout, "smoke:smoke-failed", store.EffectRollback, store.EffectRecovery))
	return j
}

// outerProgress mirrors the flow console progress bar's outer-loop rule
// (#940, factory.go): among one module's outer events, the newest decides
// where the run is (completed reaches its milestone, failed or
// stopped-safely stops there).
func outerProgress(events []flowevent.Event, module string) flowevent.Event {
	var newest flowevent.Event
	sorted := append([]flowevent.Event(nil), events...)
	flowevent.Sort(sorted)
	for _, e := range sorted {
		if e.Component == "delivery-controller" && e.Attributes["module"] == module {
			if !newest.Time.IsZero() && !e.Time.After(newest.Time) {
				// The contract never leaves the decisive event to the id order.
				newest = flowevent.Event{Step: "tie"}
				continue
			}
			newest = e
		}
	}
	return newest
}

// The v3 outer-loop contract the console relies on: owner, stages, steps,
// kinds, diagnostics and attributes of a two-module delivery, a smoke
// failure with its rollback, and a superseded run.
func TestDeliveryEventsPinTheOuterLoopContract(t *testing.T) {
	events := Derive(outerLoopJournal(), DeriveOptions{})
	var buf bytes.Buffer
	buf.WriteString("# ai-sdlc.flow-event/v3 events derived by TestDeliveryEventsPinTheOuterLoopContract: rest-heroes delivered, rest-villains rolled back after a smoke failure, and an older rest-villains merge superseded\n")
	// Each lane's events, per module (the run-start event has none), in
	// order: stage/step/kind/diagnostic, with the revision's first 4 hex
	// characters, marked no-work-item when shown on another flow's lane.
	sequences := map[string][]string{}
	var last flowevent.Event
	for _, e := range events {
		if err := e.Validate(); err != nil {
			t.Fatal(err, e)
		}
		if e.Component != "delivery-controller" || flowevent.ComponentOf(e.Stage) != "delivery-controller" || e.Work != flowevent.WorkAutomated {
			t.Fatal("outer event not owned by the delivery controller", e)
		}
		if len(e.Attributes["revision"]) != 12 || e.Repository != "example/app" || e.Issue == 0 || (e.Step == "plan") == (e.Attributes["module"] != "") {
			t.Fatal("outer event without revision, lane or module", e)
		}
		if image := e.Attributes["image"]; image != "" && len(image) != 12 {
			t.Fatal("image is not a 12-hex short digest", e)
		}
		switch e.Step {
		case "plan":
			if e.Stage != "build" || e.Kind != flowevent.KindStarted || e.Attributes["modules"] == "" {
				t.Fatal("run start", e)
			}
		case "pipeline", "push", "patch", "rollout", "smoke":
			if e.Kind != flowevent.KindStarted && e.Kind != flowevent.KindProgressed {
				t.Fatal("progress step with a terminal kind", e)
			}
		case "verdict":
			if e.Kind == flowevent.KindStarted || e.Kind == flowevent.KindProgressed {
				t.Fatal("verdict with a progress kind", e)
			}
		case "rollback":
			if e.Stage != "deploy" {
				t.Fatal("rollback outside deploy", e)
			}
		default:
			t.Fatal("step outside the contract", e)
		}
		// Same-instant events of one lane and module never exist.
		if last.Issue == e.Issue && last.Attributes["module"] == e.Attributes["module"] && last.Time.Equal(e.Time) && e.Attributes["module"] != "" {
			t.Fatal("same-instant events left to the id order", last, e)
		}
		last = e
		lane := strconv.Itoa(e.Issue) + "/" + e.Attributes["module"]
		entry := e.Attributes["revision"][:4] + " " + e.Stage + "/" + e.Step + "/" + e.Kind
		if e.Diagnostic != "" {
			entry += "/" + e.Diagnostic
		}
		if e.Step == "plan" {
			entry += " modules=" + e.Attributes["modules"]
			if n := strings.Count(e.Attributes["modules"], ":") + 1; e.Attributes["moduleCount"] != strconv.Itoa(n) {
				t.Fatal("module count", e)
			}
		}
		if e.Attributes["carries"] != "" {
			t.Fatal("carries is not part of the contract", e)
		}
		if e.WorkItem == "" {
			// A carried run on another flow's lane.
			entry += " no-work-item"
		} else if e.Attempt != 1 {
			t.Fatal("a delivery attempt other than 1", e)
		}
		sequences[lane] = append(sequences[lane], entry)
		line, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(append(line, '\n'))
	}
	delivered := func(rev, carries string) []string {
		out := []string{}
		for _, step := range []string{"build/pipeline/started", "build/push/progressed", "build/verdict/completed", "release/verdict/completed",
			"deploy/patch/started", "deploy/patch/progressed", "deploy/rollout/started", "deploy/rollout/progressed", "deploy/verdict/completed",
			"production-verify/smoke/started"} {
			out = append(out, rev+" "+step+carries)
		}
		return out
	}
	heroes := append(delivered("0a1b", ""), "0a1b production-verify/smoke/progressed", "0a1b production-verify/verdict/completed")
	villains := func(carries string) []string {
		return append(delivered("0a1b", carries), "0a1b production-verify/smoke/progressed/smoke-failed"+carries,
			"0a1b production-verify/verdict/failed/smoke-failed"+carries, "0a1b deploy/rollback/started"+carries,
			"0a1b deploy/rollback/completed/rolled-back"+carries, "0a1b deploy/verdict/failed/rolled-back"+carries)
	}
	want := map[string][]string{
		"51/":              {"0a1b build/plan/started modules=rest-heroes:rest-villains"},
		"51/rest-heroes":   heroes,
		"51/rest-villains": villains(""),
		// The superseded run, then the newer run that carries its change.
		"50/":              {"fedc build/plan/started modules=rest-villains", "0a1b build/plan/started modules=rest-heroes:rest-villains no-work-item"},
		"50/rest-villains": append([]string{"fedc build/verdict/stopped-safely/superseded"}, villains(" no-work-item")...),
		// The carrying run's whole plan: every module is shown on the lane.
		"50/rest-heroes": withSuffix(heroes, " no-work-item"),
	}
	if len(sequences) != len(want) {
		t.Fatal("lanes", sequences)
	}
	for lane, sequence := range want {
		if strings.Join(sequences[lane], "\n") != strings.Join(sequence, "\n") {
			t.Errorf("lane %s:\n%s\nwant\n%s", lane, strings.Join(sequences[lane], "\n"), strings.Join(sequence, "\n"))
		}
	}
	// What the progress bar reads from each run's newest event.
	var onLane51 []flowevent.Event
	for _, e := range events {
		if e.Issue == 51 {
			onLane51 = append(onLane51, e)
		}
	}
	if e := outerProgress(onLane51, "rest-heroes"); e.Stage != "production-verify" || e.Step != "verdict" || e.Kind != flowevent.KindCompleted || e.Attributes["image"] != "bbf318a637a9" {
		t.Fatal("heroes does not reach production-verified", e)
	}
	var lane51 []flowevent.Event
	for _, e := range events {
		if e.Issue == 51 {
			lane51 = append(lane51, e)
		}
	}
	if e := outerProgress(lane51, "rest-villains"); e.Stage != "deploy" || e.Step != "verdict" || e.Kind != flowevent.KindFailed || e.Diagnostic != "rolled-back" || e.Attributes["reason"] != "smoke-failed" ||
		e.Attributes["rollback"] != "succeeded" {
		t.Fatal("the rolled-back run does not stop at deploy", e)
	}
	if *updateFixtures {
		if err := os.WriteFile(deliveryFixture, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	committed, err := os.ReadFile(deliveryFixture)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(committed, buf.Bytes()) {
		t.Fatal("fixture out of date; run go test ./internal/flowconsole -run TestDeliveryEventsPinTheOuterLoopContract -update-fixtures")
	}
	if decoded, err := flowevent.Decode(bytes.NewReader(committed)); err != nil || len(decoded) != len(events) {
		t.Fatal(err)
	}
}

// Every other terminal outcome reads as its stage's verdict, and a
// rollback whose recovery is uncertain is quarantined.
func TestDeliveryVerdictsForEveryStop(t *testing.T) {
	base := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name, state, stage, reason, cause string
		kinds                             []string
		want                              []string
	}{
		{"build failed", store.DeliveryFailed, store.StageBuild, "build-failed", "", []string{"pipeline-run:build-failed"}, []string{"build/verdict/failed/build-failed"}},
		{"push failed", store.DeliveryFailed, store.StageBuild, "image-push-failed", "", []string{"pipeline-run:image-push-failed"}, []string{"build/verdict/failed/image-push-failed"}},
		{"digest mismatch", store.DeliveryFailed, store.StageRelease, "digest-mismatch", "", []string{"pipeline-run", "release:digest-mismatch"}, []string{"release/verdict/failed/digest-mismatch"}},
		{"patch refused", store.DeliveryFailed, store.StageDeploy, "patch-precondition", "", []string{"pipeline-run", "release", "patch:patch-precondition"}, []string{"deploy/verdict/failed/patch-precondition"}},
		{"rollout timeout rolled back", store.DeliveryFailed, store.StageDeploy, "rolled-back", "rollout-timeout", []string{"pipeline-run", "release", "patch", "rollout:rollout-timeout", "rollback", "recovery"},
			[]string{"deploy/rollout/progressed/rollout-timeout", "deploy/rollback/completed/rolled-back", "deploy/verdict/failed/rolled-back"}},
		{"rollback uncertain", store.DeliveryQuarantined, store.StageProductionVerify, "rollback-uncertain", "smoke-failed", []string{"pipeline-run", "release", "patch", "rollout", "smoke:smoke-failed", "rollback:patch-precondition"},
			[]string{"deploy/rollback/quarantined/rollback-uncertain", "deploy/verdict/failed/rollback-uncertain"}},
		{"environment mismatch", store.DeliveryStopped, store.StageBuild, "environment-mismatch", "", nil, []string{"build/verdict/stopped-safely/environment-mismatch"}},
		{"no changed paths", store.DeliveryStopped, store.StageBuild, "no-changed-paths", "", nil, []string{"build/verdict/stopped-safely/no-changed-paths"}},
		{"lapsed claim", store.DeliveryQuarantined, store.StageDeploy, "uncertain", "", []string{"pipeline-run", "release"}, []string{"deploy/verdict/quarantined/uncertain"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			run, effects := deliveryRun(base, 7, "rest-villains", villainsSHA, villainsImg, c.state, c.stage, c.reason, c.cause, c.kinds...)
			events := Derive(store.FlowJournal{ObservedAt: base.Add(time.Hour), Deliveries: []store.FlowDelivery{run}, DeliveryEffects: effects}, DeriveOptions{})
			seen := map[string]bool{}
			verdicts := 0
			for _, e := range events {
				seen[e.Stage+"/"+e.Step+"/"+e.Kind+"/"+e.Diagnostic] = true
				if e.Step == "verdict" && e.Kind != flowevent.KindCompleted {
					verdicts++
				}
			}
			for _, want := range c.want {
				if !seen[want] {
					t.Fatal("missing", want, events)
				}
			}
			newest := outerProgress(events, "rest-villains")
			if newest.Step != "verdict" || newest.Kind == flowevent.KindCompleted || verdicts != 1+strings.Count(strings.Join(c.kinds, ","), "smoke:") {
				t.Fatal("the run does not end with one stopping verdict", newest, verdicts)
			}
		})
	}
}

// outerFlowOf merges a delivered inner flow (issue, its work item) with the
// outer events this package derives from journal runs on that lane, and
// returns the factory flow with the outer loop configured.
func outerFlowOf(t *testing.T, issue int, journal func(base time.Time, lane func(*store.FlowDelivery)) ([]store.FlowDelivery, []store.FlowDeliveryEffect), extra ...func() []flowevent.Event) FactoryFlow {
	t.Helper()
	b := newFB(t, issue).admitted().stage(1, "execution", C(), "").delivered(1)
	lane := func(r *store.FlowDelivery) {
		r.Repository, r.WorkItem, r.Attempt = "example-org/service", b.item, 1
		if r.Issue == 0 {
			r.Issue = issue
		}
	}
	runs, effects := journal(b.at.Add(time.Second), lane)
	events := append(append([]flowevent.Event{}, b.events...), Derive(store.FlowJournal{ObservedAt: b.at.Add(time.Hour), Deliveries: runs, DeliveryEffects: effects}, DeriveOptions{})...)
	for _, more := range extra {
		events = append(events, more()...)
	}
	flowevent.Sort(events)
	doc := FactoryFor(events, Status{}, events[len(events)-1].Time.Add(time.Minute), DeriveOptions{OuterLoop: true})
	for _, f := range doc.Flows {
		if f.Issue == issue {
			return f
		}
	}
	t.Fatal("no flow", issue)
	return FactoryFlow{}
}

// The derived events drive the console's progress bar (#940, #944) as the
// contract says: a two-module delivery reaches production-verified, a
// villains rollback stops at deployed, and a superseded run is decided by
// the carrying run shown on its lane.
func TestDeliveryEventsDriveTheProgressBar(t *testing.T) {
	full := []string{store.EffectPipelineRun, store.EffectRelease, store.EffectPatch, store.EffectRollout, store.EffectSmoke}
	two := func(villains store.FlowDelivery, villainsEffects []store.FlowDeliveryEffect) func(time.Time, func(*store.FlowDelivery)) ([]store.FlowDelivery, []store.FlowDeliveryEffect) {
		return func(base time.Time, lane func(*store.FlowDelivery)) ([]store.FlowDelivery, []store.FlowDeliveryEffect) {
			heroes, heroesEffects := deliveryRun(base, 0, "rest-heroes", heroesSHA, heroesImg, store.DeliverySucceeded, store.StageProductionVerify, "", "", full...)
			if villains.ID == "" {
				villains, villainsEffects = deliveryRun(base, 0, "rest-villains", villainsSHA, villainsImg, store.DeliverySucceeded, store.StageProductionVerify, "", "", full...)
			}
			lane(&heroes)
			lane(&villains)
			return []store.FlowDelivery{heroes, villains}, append(heroesEffects, villainsEffects...)
		}
	}
	delivered := outerFlowOf(t, 61, two(store.FlowDelivery{}, nil))
	if bar(delivered) != "rrrrrrrrrrr" || delivered.Progress.Reached != 11 || delivered.Progress.Total != 11 || delivered.Progress.Revision != villainsSHA[:12] ||
		delivered.Progress.PlanUnknown {
		t.Fatal("two-module delivery", bar(delivered), delivered.Progress)
	}
	rolledBack := outerFlowOf(t, 62, func(base time.Time, lane func(*store.FlowDelivery)) ([]store.FlowDelivery, []store.FlowDeliveryEffect) {
		villains, effects := deliveryRun(base, 0, "rest-villains", villainsSHA, villainsImg, store.DeliveryFailed, store.StageProductionVerify, "rolled-back", "smoke-failed",
			store.EffectPipelineRun, store.EffectRelease, store.EffectPatch, store.EffectRollout, "smoke:smoke-failed", store.EffectRollback, store.EffectRecovery)
		return two(villains, effects)(base, lane)
	})
	if rolledBack.Progress.StoppedAt != MilestoneDeployed || rolledBack.Progress.Module != "rest-villains" || rolledBack.Progress.Reached != 9 ||
		rolledBack.Progress.Cause != "rolled-back" || bar(rolledBack) != "rrrrrrrrrfp" {
		t.Fatal("villains rollback", bar(rolledBack), rolledBack.Progress)
	}
	if milestoneOf(t, rolledBack, MilestoneProductionVerified).State == MilestoneReached || milestoneOf(t, rolledBack, MilestoneDeployed).State == MilestoneReached {
		t.Fatal("a rolled-back run reached deployed or production", bar(rolledBack))
	}
	// Issue 63's merge is superseded by issue 64's (both modules); its lane
	// shows the carrying run, which decides.
	superseded := func(carrying bool) FactoryFlow {
		return outerFlowOf(t, 63, func(base time.Time, lane func(*store.FlowDelivery)) ([]store.FlowDelivery, []store.FlowDeliveryEffect) {
			old, _ := deliveryRun(base, 0, "rest-villains", olderSHA, "", store.DeliveryStopped, store.StageBuild, "superseded", "")
			old.MergedAt = base.Add(-30 * time.Second)
			lane(&old)
			if !carrying {
				return []store.FlowDelivery{old}, nil
			}
			newer, effects := deliveryRun(base.Add(10*time.Second), 64, "rest-villains", villainsSHA, villainsImg, store.DeliverySucceeded, store.StageProductionVerify, "", "", full...)
			lane(&newer)
			newer.WorkItem, newer.MergedAt = "00000000-0000-4000-8000-000000000064", old.MergedAt.Add(10*time.Second)
			return []store.FlowDelivery{old, newer}, effects
		})
	}
	if f := superseded(false); !f.Progress.Superseded || f.Progress.StoppedAt != "" || f.Progress.Reached != 7 {
		t.Fatal("superseded before the carrying run", bar(f), f.Progress)
	}
	if f := superseded(true); f.Progress.Superseded || f.Progress.Reached != 11 || f.Progress.Revision != villainsSHA[:12] {
		t.Fatal("superseded run decided by the carrying run", bar(f), f.Progress)
	}
}

func withSuffix(entries []string, suffix string) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e + suffix
	}
	return out
}

// Through a chain of supersedes (A by B, B by C), every superseded lane
// shows the newest carrying run, C.
func TestSupersededLanesShowTheNewestCarrier(t *testing.T) {
	base := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	revA, revB, revC := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	a, _ := deliveryRun(base, 71, "rest-villains", revA, "", store.DeliveryStopped, store.StageBuild, "superseded", "")
	b, _ := deliveryRun(base.Add(time.Minute), 72, "rest-villains", revB, "", store.DeliveryStopped, store.StageBuild, "superseded", "")
	c, effects := deliveryRun(base.Add(2*time.Minute), 73, "rest-villains", revC, villainsImg, store.DeliverySucceeded, store.StageProductionVerify, "", "",
		store.EffectPipelineRun, store.EffectRelease, store.EffectPatch, store.EffectRollout, store.EffectSmoke)
	events := Derive(store.FlowJournal{ObservedAt: base.Add(time.Hour), Deliveries: []store.FlowDelivery{a, b, c}, DeliveryEffects: effects}, DeriveOptions{})
	for _, issue := range []int{71, 72} {
		revisions := map[string]bool{}
		for _, e := range events {
			if e.Issue == issue {
				revisions[e.Attributes["revision"]] = true
			}
		}
		if !revisions[revC[:12]] || len(revisions) != 2 {
			t.Fatal("lane", issue, revisions)
		}
	}
}

// A claim that lapses during a smoke-triggered rollback (recovery
// quarantines it as uncertain) still ends the rollback on the bar: stopped
// at deployed, never blocked by a rollback forever.
func TestLapsedRollbackEndsOnTheBar(t *testing.T) {
	f := outerFlowOf(t, 65, func(base time.Time, lane func(*store.FlowDelivery)) ([]store.FlowDelivery, []store.FlowDeliveryEffect) {
		run, effects := deliveryRun(base, 0, "rest-villains", villainsSHA, villainsImg, store.DeliveryQuarantined, store.StageProductionVerify, "uncertain", "",
			store.EffectPipelineRun, store.EffectRelease, store.EffectPatch, store.EffectRollout, "smoke:smoke-failed", store.EffectRollback)
		// The rollback intent never completed.
		effects[len(effects)-1].CompletedAt, effects[len(effects)-1].Outcome = nil, ""
		lane(&run)
		return []store.FlowDelivery{run}, effects
	})
	if f.Progress.StoppedAt != MilestoneDeployed || f.Progress.Cause != "rollback-uncertain" || f.Progress.Module != "rest-villains" || bar(f) != "rrrrrrrrrfp" &&
		bar(f) != "rrrrrrrrrsp" {
		t.Fatal(bar(f), f.Progress)
	}
}

// A newer merge refused before any claim never carries an older run's
// change: the superseded lane shows the run that entered the queue.
func TestCarrierIsARunThatEnteredTheQueue(t *testing.T) {
	base := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	revA, revB, revC := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	a, _ := deliveryRun(base, 81, "rest-villains", revA, "", store.DeliveryStopped, store.StageBuild, "superseded", "")
	b, effects := deliveryRun(base.Add(time.Minute), 82, "rest-villains", revB, villainsImg, store.DeliverySucceeded, store.StageProductionVerify, "", "",
		store.EffectPipelineRun, store.EffectRelease, store.EffectPatch, store.EffectRollout, store.EffectSmoke)
	c, _ := deliveryRun(base.Add(2*time.Minute), 83, "rest-villains", revC, "", store.DeliveryStopped, store.StageBuild, "no-changed-paths", "")
	events := Derive(store.FlowJournal{ObservedAt: base.Add(time.Hour), Deliveries: []store.FlowDelivery{a, b, c}, DeliveryEffects: effects}, DeriveOptions{})
	revisions := map[string]bool{}
	for _, e := range events {
		if e.Issue == 81 {
			revisions[e.Attributes["revision"]] = true
		}
	}
	if !revisions[revB[:12]] || revisions[revC[:12]] {
		t.Fatal(revisions)
	}
	// A newer run claimed and stopped before any effect (module-unknown)
	// did enter the queue: it is the carrier.
	revD := strings.Repeat("d", 40)
	dRun, _ := deliveryRun(base.Add(3*time.Minute), 84, "rest-villains", revD, "", store.DeliveryStopped, store.StageBuild, "module-unknown", "")
	events = Derive(store.FlowJournal{ObservedAt: base.Add(time.Hour), Deliveries: []store.FlowDelivery{a, b, c, dRun}, DeliveryEffects: effects}, DeriveOptions{})
	revisions = map[string]bool{}
	for _, e := range events {
		if e.Issue == 81 {
			revisions[e.Attributes["revision"]] = true
		}
	}
	if !revisions[revD[:12]] || revisions[revB[:12]] {
		t.Fatal("the claimed, stopped run is not the carrier", revisions)
	}
}

// With a soak window, the first passing smoke round is progress only:
// production-verify is reached when the soak ends, and a failed soak stops
// the run like a failed smoke check (its rollback stops it at deployed).
func TestSoakDecidesProductionVerify(t *testing.T) {
	soakRun := func(state, reason, cause string, kinds ...string) func(base time.Time, lane func(*store.FlowDelivery)) ([]store.FlowDelivery, []store.FlowDeliveryEffect) {
		return func(base time.Time, lane func(*store.FlowDelivery)) ([]store.FlowDelivery, []store.FlowDeliveryEffect) {
			run, effects := deliveryRun(base, 0, "rest-villains", villainsSHA, villainsImg, state, store.StageProductionVerify, reason, cause, kinds...)
			if state == store.DeliveryClaimed {
				// The soak is still running: its intent is open.
				effects[len(effects)-1].CompletedAt, effects[len(effects)-1].Outcome = nil, ""
			}
			lane(&run)
			return []store.FlowDelivery{run}, effects
		}
	}
	verified := func(f FactoryFlow) bool { return milestoneOf(t, f, MilestoneProductionVerified).State == MilestoneReached }
	until := []string{store.EffectPipelineRun, store.EffectRelease, store.EffectPatch, store.EffectRollout, store.EffectSmoke}
	soaking := outerFlowOf(t, 81, soakRun(store.DeliveryClaimed, "", "", append(until, store.EffectSoak)...))
	if verified(soaking) || soaking.Progress.StoppedAt != "" || soaking.Progress.Reached != 10 {
		t.Fatal("a soaking release is production verified", bar(soaking), soaking.Progress)
	}
	soaked := outerFlowOf(t, 82, soakRun(store.DeliverySucceeded, "", "", append(until, store.EffectSoak)...))
	if !verified(soaked) || soaked.Progress.Reached != 11 {
		t.Fatal("a soaked release is not production verified", bar(soaked), soaked.Progress)
	}
	for _, cause := range []string{"soak-smoke-failed", "soak-restart", "soak-unready"} {
		f := outerFlowOf(t, 83, soakRun(store.DeliveryFailed, "rolled-back", cause, append(until, "soak:"+cause, store.EffectRollback, store.EffectRecovery)...))
		if verified(f) || f.Progress.StoppedAt != MilestoneDeployed || f.Progress.Cause != "rolled-back" || bar(f) != "rrrrrrrrrfp" {
			t.Fatal("a failed soak", cause, bar(f), f.Progress)
		}
	}
	// The events: smoke progressed without a verdict, then the soak step
	// and its verdict (failed with the soak diagnostic).
	base := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	run, effects := deliveryRun(base, 84, "rest-villains", villainsSHA, villainsImg, store.DeliveryFailed, store.StageProductionVerify, "rolled-back", "soak-restart",
		append(until, "soak:soak-restart", store.EffectRollback, store.EffectRecovery)...)
	var steps []string
	for _, e := range Derive(store.FlowJournal{ObservedAt: base.Add(time.Hour), Deliveries: []store.FlowDelivery{run}, DeliveryEffects: effects}, DeriveOptions{}) {
		if e.Stage == "production-verify" {
			steps = append(steps, e.Step+"/"+e.Kind+"/"+e.Diagnostic)
		}
	}
	if strings.Join(steps, ",") != "smoke/started/,smoke/progressed/,soak/started/,soak/progressed/soak-restart,verdict/failed/soak-restart" {
		t.Fatal("soak events", steps)
	}
}
