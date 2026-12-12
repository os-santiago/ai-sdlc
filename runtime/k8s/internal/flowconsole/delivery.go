package flowconsole

import (
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Outer-loop stages (flow-event v3), owned by the delivery controller.
const (
	stageBuild            = "build"
	stageRelease          = "release"
	stageDeploy           = "deploy"
	stageProductionVerify = "production-verify"
)

// short returns the first 12 hex characters of a commit SHA or of an image
// reference's sha256 digest, or "" when s is neither.
func short(s string) string {
	if i := strings.LastIndex(s, "@sha256:"); i >= 0 {
		s = s[i+len("@sha256:"):]
	}
	if len(s) < 12 {
		return ""
	}
	for _, c := range s[:12] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return ""
		}
	}
	return s[:12]
}

// rollbackReasons are the run reasons of a delivery that rolled back.
var rollbackReasons = map[string]bool{"rolled-back": true, "rollback-uncertain": true, "recovery-failed": true}

// journalOuterEvent is one derived outer-loop event before it is placed on a lane.
type journalOuterEvent struct {
	stage, step, kind, diagnostic string
	at                            time.Time
	duration                      int64
	attributes                    []string
}

// deliveries maps the delivery journal (0052) to the v3 outer-loop events,
// on the merged issue's lane. The contract (docs/operations/delivery-controller.md#flow-events,
// and the console's outer-loop rules in docs/operations/flow-console.md):
//   - component delivery-controller; stages build, release, deploy,
//     production-verify;
//   - a run (one merge's revision) starts with build/plan started, carrying
//     revision, modules (the selected module names, sorted and joined by
//     ":", at most 64 characters) and moduleCount; every later event carries revision and module, and image
//     once the module's image exists;
//   - progress steps pipeline, push, patch, rollout, smoke and soak, kind
//     started or progressed (a failed rollout, smoke check or soak is
//     progressed with its diagnostic); nothing is started after a stop (no
//     retry exists); with a soak window, production-verify's verdict follows
//     the soak, not the first passing smoke round;
//   - each stage a module reaches ends with step verdict, completed or failed
//     with its closed diagnostic;
//   - a rollback is step rollback of stage deploy (started, then completed
//     with rolled-back, or quarantined with rollback-uncertain or
//     recovery-failed), followed by the module's failed deploy verdict with
//     the same diagnostic and the failure it answered as attribute reason;
//   - a run stopped without a stage verdict is a verdict stopped-safely (for
//     example superseded) or quarantined, with its reason;
//   - a superseded run's lane also shows the newer run that carries its
//     change (its run start and events), without a work item;
//   - a queued run held by a quarantine of its module (0064) is build/hold
//     blocked with diagnostic module-quarantined, at the later of its
//     creation and the quarantine; like a stale wait, the event exists only
//     while the run is held (the claim ends it);
//   - with the approval gate (0065), a run held before its patch is step
//     approval of stage deploy, blocked with diagnostic awaiting-approval at
//     the hold start, then progressed approved when an operator's approval
//     resumed it, or progressed approval-expired when its deadline passed
//     (the run's stopped-safely deploy verdict approval-expired follows);
//   - an operator's failure drill (0066) is step drill of stage
//     production-verify, progressed with diagnostic drill-smoke-failed after
//     the passing smoke step (progress only then), followed by the failed
//     production-verify verdict drill-smoke-failed and the rollback, whose
//     events carry attribute reason drill-smoke-failed;
//   - an operator's clear of a quarantined run is step quarantine of the
//     stage that quarantined, kind progressed with diagnostic
//     quarantine-cleared, at the clear time: work may move again, so the
//     quarantine's andon incident is resolved;
//   - within a run and module, event times strictly increase, so the order
//     never depends on event ids; every time is a database time of the
//     journal (or 1 ms after the previous event), so no outer event is
//     earlier than its merge.
func (d *deriver) deliveries(runs []store.FlowDelivery, effects []store.FlowDeliveryEffect, clears []store.FlowDeliveryClear) {
	d.cleared = map[string]time.Time{}
	for _, c := range clears {
		d.cleared[c.Run] = c.ClearedAt
	}
	byRun := map[string]map[string]store.FlowDeliveryEffect{}
	for _, e := range effects {
		if byRun[e.Run] == nil {
			byRun[e.Run] = map[string]store.FlowDeliveryEffect{}
		}
		byRun[e.Run][e.Kind] = e
	}
	byMerge := map[string][]store.FlowDelivery{}
	var merges []string
	for _, r := range runs {
		if r.Issue < 1 {
			continue
		}
		if byMerge[r.MergeID] == nil {
			merges = append(merges, r.MergeID)
		}
		byMerge[r.MergeID] = append(byMerge[r.MergeID], r)
	}
	sort.Strings(merges)
	for _, merge := range merges {
		group := byMerge[merge]
		plan := deliveryPlanEvent(group)
		for _, r := range group {
			l := laneOf(r)
			d.emitRun(l, plan, r, byRun[r.ID], r.ID)
		}
		d.emitPlan(laneOf(group[0]), plan, group[0].Revision, merge)
	}
	// A superseded run's lane shows the newest later run of its module
	// (which carries its change, even through a chain of supersedes): that
	// run's whole plan, every module, without a work item, once per lane.
	projected := map[string]bool{}
	for _, a := range runs {
		if a.Issue < 1 || a.Reason != "superseded" {
			continue
		}
		var carrier *store.FlowDelivery
		for i := range runs {
			b := &runs[i]
			if b.Repository == a.Repository && b.Module == a.Module && b.MergedAt.After(a.MergedAt) && b.Issue > 0 && carries(*b, byRun[b.ID]) &&
				(carrier == nil || b.MergedAt.After(carrier.MergedAt)) {
				carrier = b
			}
		}
		if carrier == nil || projected[a.Repository+"#"+strconv.Itoa(a.Issue)+"/"+carrier.MergeID] {
			continue
		}
		projected[a.Repository+"#"+strconv.Itoa(a.Issue)+"/"+carrier.MergeID] = true
		group := byMerge[carrier.MergeID]
		plan := deliveryPlanEvent(group)
		lane := laneOf(a)
		lane.workItem = ""
		d.emitPlan(lane, plan, carrier.Revision, a.Repository, strconv.Itoa(a.Issue), carrier.MergeID)
		for _, b := range group {
			d.emitRun(lane, plan, b, byRun[b.ID], a.Repository, strconv.Itoa(a.Issue), b.ID)
		}
	}
}

// runID is a delivery run's id in an event: the first 12 hex characters of
// its hash (delivery-<64 hex>), enough to tell the runs of one module and
// revision apart.
func runID(id string) string {
	return short(strings.TrimPrefix(id, "delivery-"))
}

func laneOf(r store.FlowDelivery) link {
	return link{repository: r.Repository, issue: r.Issue, workItem: r.WorkItem, attempt: 1}
}

// deliveryPlanEvent is the run-start event of one merge's runs.
func deliveryPlanEvent(group []store.FlowDelivery) journalOuterEvent {
	at := group[0].CreatedAt
	var modules []string
	for _, r := range group {
		if r.CreatedAt.Before(at) {
			at = r.CreatedAt
		}
		modules = append(modules, r.Module)
	}
	sort.Strings(modules)
	joined := strings.Join(modules, ":")
	if len(joined) > 64 {
		// Never delivered (module-plan-too-long); the console reads an unknown plan.
		joined = ""
	}
	return journalOuterEvent{stage: stageBuild, step: "plan", kind: flowevent.KindStarted, at: at, attributes: []string{"modules", joined, "moduleCount", strconv.Itoa(len(modules))}}
}

func (d *deriver) emitPlan(l link, plan journalOuterEvent, revision string, key ...string) {
	d.emit(l, plan.stage, plan.step, plan.kind, "", plan.at, 0, 0,
		attrs(append([]string{"revision", short(revision)}, plan.attributes...)...), append([]string{"plan"}, key...)...)
}

// emitRun emits one module's run after its plan event, with strictly
// increasing times.
func (d *deriver) emitRun(l link, plan journalOuterEvent, r store.FlowDelivery, effects map[string]store.FlowDeliveryEffect, key ...string) {
	last := plan.at
	for _, e := range outerEvents(r, effects, d.cleared) {
		if !e.at.After(last) {
			e.at = last.Add(time.Millisecond)
		}
		last = e.at
		pairs := append([]string{"module", r.Module, "revision", short(r.Revision), AttributeRun, runID(r.ID)}, e.attributes...)
		d.emit(l, e.stage, e.step, e.kind, e.diagnostic, e.at, e.duration, 0, attrs(pairs...), append(append([]string{}, key...), e.step, e.kind)...)
	}
}

// Held and cleared delivery runs (0064).
const (
	outerStepHold               = "hold"
	outerStepQuarantine         = "quarantine"
	DiagnosticModuleQuarantined = "module-quarantined"
	DiagnosticQuarantineCleared = "quarantine-cleared"
)

// An operator's failure drill (0066): step drill of production-verify,
// progressed with DiagnosticDrillSmokeFailed after the real smoke checks
// passed; the production-verify verdict fails with it, and the rollback that
// follows carries it as attribute reason.
const (
	OuterStepDrill             = "drill"
	DiagnosticDrillSmokeFailed = store.DrillSmokeFailed
)

// The approval hold before the production patch (0065).
const (
	OuterStepApproval          = "approval"
	DiagnosticAwaitingApproval = "awaiting-approval"
	DiagnosticApproved         = "approved"
)

// outerEvents lists one module's outer events in order: runEvents, then the
// hold of a queued run a quarantine holds, or the clear of a quarantined run.
func outerEvents(r store.FlowDelivery, effects map[string]store.FlowDeliveryEffect, cleared map[string]time.Time) []journalOuterEvent {
	out := runEvents(r, effects)
	switch {
	case r.State == store.DeliveryQueued && r.HeldSince != nil:
		at := r.CreatedAt
		if r.HeldSince.After(at) {
			at = *r.HeldSince
		}
		out = append(out, journalOuterEvent{stage: stageBuild, step: outerStepHold, kind: flowevent.KindBlocked, diagnostic: DiagnosticModuleQuarantined, at: at})
	case r.State == store.DeliveryQuarantined && r.FinishedAt != nil:
		at, ok := cleared[r.ID]
		if !ok {
			break
		}
		// The stage of the quarantine event: the last event's (the deploy
		// verdict after a rollback, or the stage verdict).
		stage := stageBuild
		if len(out) > 0 {
			stage = out[len(out)-1].stage
		}
		out = append(out, journalOuterEvent{stage: stage, step: outerStepQuarantine, kind: flowevent.KindProgressed, diagnostic: DiagnosticQuarantineCleared, at: at})
	}
	return out
}

// runEvents lists one module's outer events in order.
func runEvents(r store.FlowDelivery, effects map[string]store.FlowDeliveryEffect) []journalOuterEvent {
	var out []journalOuterEvent
	image := ""
	if e, ok := effects[store.EffectPipelineRun]; ok && e.Outcome == store.OutcomeSucceeded {
		image = short(e.Image)
	}
	if e, ok := effects[store.EffectRelease]; ok && e.Outcome == store.OutcomeSucceeded {
		image = short(e.Image)
	}
	add := func(stage, step, kind, diagnostic string, at time.Time, duration int64, pairs ...string) {
		out = append(out, journalOuterEvent{stage, step, kind, diagnostic, at, duration, pairs})
	}
	completed := func(e store.FlowDeliveryEffect) (time.Time, int64, bool) {
		if e.CompletedAt == nil {
			return time.Time{}, 0, false
		}
		return *e.CompletedAt, ms(e.CompletedAt.Sub(e.CreatedAt)), true
	}
	stopped := map[string]bool{}
	verdict := func(stage, kind, diagnostic string, at time.Time, duration int64, pairs ...string) {
		add(stage, "verdict", kind, diagnostic, at, duration, pairs...)
		if kind != flowevent.KindCompleted {
			stopped[stage] = true
		}
	}
	if e, ok := effects[store.EffectPipelineRun]; ok {
		add(stageBuild, "pipeline", flowevent.KindStarted, "", e.CreatedAt, 0)
		if at, duration, done := completed(e); done {
			switch e.Outcome {
			case store.OutcomeSucceeded:
				add(stageBuild, "push", flowevent.KindProgressed, "", at, 0, "image", short(e.Image))
				verdict(stageBuild, flowevent.KindCompleted, "", at, duration, "image", short(e.Image))
			case store.OutcomeFailed:
				verdict(stageBuild, flowevent.KindFailed, e.Diagnostic, at, duration)
			}
		}
	}
	if e, ok := effects[store.EffectRelease]; ok {
		if at, duration, done := completed(e); done {
			switch e.Outcome {
			case store.OutcomeSucceeded:
				verdict(stageRelease, flowevent.KindCompleted, "", at, duration, "image", image)
			case store.OutcomeFailed:
				verdict(stageRelease, flowevent.KindFailed, e.Diagnostic, at, duration, "image", image)
			}
		}
	}
	if e, ok := effects[store.EffectApproval]; ok {
		add(stageDeploy, OuterStepApproval, flowevent.KindBlocked, DiagnosticAwaitingApproval, e.CreatedAt, 0, "image", image)
		if at, duration, done := completed(e); done {
			switch e.Outcome {
			case store.OutcomeSucceeded:
				add(stageDeploy, OuterStepApproval, flowevent.KindProgressed, DiagnosticApproved, at, duration, "image", image)
			case store.OutcomeFailed:
				add(stageDeploy, OuterStepApproval, flowevent.KindProgressed, e.Diagnostic, at, duration, "image", image)
			}
		}
	}
	if e, ok := effects[store.EffectPatch]; ok {
		add(stageDeploy, "patch", flowevent.KindStarted, "", e.CreatedAt, 0, "image", image)
		if at, duration, done := completed(e); done {
			switch e.Outcome {
			case store.OutcomeSucceeded:
				add(stageDeploy, "patch", flowevent.KindProgressed, "", at, duration, "image", image)
			case store.OutcomeFailed:
				verdict(stageDeploy, flowevent.KindFailed, e.Diagnostic, at, duration, "image", image)
			}
		}
	}
	if e, ok := effects[store.EffectRollout]; ok {
		add(stageDeploy, "rollout", flowevent.KindStarted, "", e.CreatedAt, 0, "image", image)
		if at, duration, done := completed(e); done {
			switch e.Outcome {
			case store.OutcomeSucceeded:
				add(stageDeploy, "rollout", flowevent.KindProgressed, "", at, duration, "image", image, "rollout", "ready")
				verdict(stageDeploy, flowevent.KindCompleted, "", at, duration, "image", image)
			case store.OutcomeFailed:
				add(stageDeploy, "rollout", flowevent.KindProgressed, e.Diagnostic, at, duration, "image", image, "rollout", strings.TrimPrefix(e.Diagnostic, "rollout-"))
			}
		}
	}
	// With a soak window (a soak effect), the first passing smoke round is
	// progress only: the soak's end decides production-verify.
	// An operator's failure drill (0066) follows a passing smoke check: that
	// smoke round is progress only, and the drill decides production-verify.
	soak, soaked := effects[store.EffectSoak]
	drill, drilled := effects[store.EffectDrill]
	if e, ok := effects[store.EffectSmoke]; ok {
		add(stageProductionVerify, "smoke", flowevent.KindStarted, "", e.CreatedAt, 0, "image", image)
		if at, duration, done := completed(e); done {
			switch e.Outcome {
			case store.OutcomeSucceeded:
				add(stageProductionVerify, "smoke", flowevent.KindProgressed, "", at, duration, "image", image)
				// Only a succeeded run is verified: between the passing
				// smoke round and the run's end the controller may still
				// record a soak or an operator's drill, and a consumer that
				// kept an early completed verdict would keep it.
				if !soaked && !drilled && r.State == store.DeliverySucceeded {
					verdict(stageProductionVerify, flowevent.KindCompleted, "", at, duration, "image", image)
				}
			case store.OutcomeFailed:
				add(stageProductionVerify, "smoke", flowevent.KindProgressed, e.Diagnostic, at, duration, "image", image)
				verdict(stageProductionVerify, flowevent.KindFailed, e.Diagnostic, at, duration, "image", image)
			}
		}
	}
	if drilled {
		if at, _, done := completed(drill); done && drill.Outcome == store.OutcomeFailed {
			add(stageProductionVerify, OuterStepDrill, flowevent.KindProgressed, drill.Diagnostic, at, 0, "image", image)
			verdict(stageProductionVerify, flowevent.KindFailed, drill.Diagnostic, at, 0, "image", image)
		}
	}
	if soaked {
		add(stageProductionVerify, "soak", flowevent.KindStarted, "", soak.CreatedAt, 0, "image", image)
		if at, duration, done := completed(soak); done {
			switch soak.Outcome {
			case store.OutcomeSucceeded:
				add(stageProductionVerify, "soak", flowevent.KindProgressed, "", at, duration, "image", image)
				verdict(stageProductionVerify, flowevent.KindCompleted, "", at, duration, "image", image)
			case store.OutcomeFailed:
				add(stageProductionVerify, "soak", flowevent.KindProgressed, soak.Diagnostic, at, duration, "image", image)
				verdict(stageProductionVerify, flowevent.KindFailed, soak.Diagnostic, at, duration, "image", image)
			}
		}
	}
	if e, ok := effects[store.EffectRollback]; ok {
		add(stageDeploy, "rollback", flowevent.KindStarted, "", e.CreatedAt, 0, "image", image, "rollback", "started", "reason", r.Cause)
	}
	if r.FinishedAt == nil || r.State == store.DeliverySucceeded {
		return out
	}
	finished := *r.FinishedAt
	total := ms(finished.Sub(r.CreatedAt))
	// A run that started a rollback always ends it on the rollback step and
	// the deploy verdict, whatever ended the run (a lapsed claim during the
	// rollback too), so the bar never stays blocked by a rollback.
	_, rolledBack := effects[store.EffectRollback]
	if rollbackReasons[r.Reason] || rolledBack {
		rollout := ""
		if strings.HasPrefix(r.Cause, "rollout-") {
			rollout = strings.TrimPrefix(r.Cause, "rollout-")
		}
		// A run that ended during its rollback without a rollback reason
		// (a lapsed claim recovered as uncertain) reads rollback-uncertain,
		// with the run's own reason as attribute reason.
		diagnostic, reason := r.Reason, r.Cause
		if !rollbackReasons[r.Reason] {
			diagnostic, reason = "rollback-uncertain", r.Reason
		}
		if diagnostic == "rolled-back" {
			add(stageDeploy, "rollback", flowevent.KindCompleted, "rolled-back", finished, 0, "image", image, "rollback", "succeeded", "reason", reason)
		} else {
			add(stageDeploy, "rollback", flowevent.KindQuarantined, diagnostic, finished, 0, "image", image, "rollback", "uncertain", "reason", reason)
		}
		outcome := map[bool]string{true: "succeeded", false: "uncertain"}[diagnostic == "rolled-back"]
		add(stageDeploy, "verdict", flowevent.KindFailed, diagnostic, finished, total, "image", image, "reason", reason, "rollout", rollout, "rollback", outcome)
		return out
	}
	stage := r.Stage
	if flowevent.ComponentOf(stage) != "delivery-controller" {
		stage = stageBuild
	}
	// A quarantined run always ends with its quarantine verdict, even after
	// a stage verdict (a run recovered as uncertain after a failed smoke
	// check or a drill, before its rollback started), so the module is held
	// on the andon.
	if stopped[stage] && r.State != store.DeliveryQuarantined {
		return out
	}
	kind := map[string]string{store.DeliveryFailed: flowevent.KindFailed, store.DeliveryStopped: flowevent.KindStoppedSafely,
		store.DeliveryQuarantined: flowevent.KindQuarantined}[r.State]
	if kind != "" {
		verdict(stage, kind, r.Reason, finished, total, "image", image)
	}
	return out
}

// refusedBeforeClaim are the reasons a run is recorded stopped without ever
// entering the queue; such a run carries no change.
var refusedBeforeClaim = map[string]bool{"environment-mismatch": true, "registry-mismatch": true, "no-changed-paths": true, "module-plan-too-long": true}

// carries reports a run that entered the queue (and so carries the changes
// of the older merges it superseded).
func carries(r store.FlowDelivery, effects map[string]store.FlowDeliveryEffect) bool {
	if r.State != store.DeliveryStopped {
		return true
	}
	// A claimed run stopped before any effect (module-unknown,
	// source-unverified at claim time) did enter the queue.
	return !refusedBeforeClaim[r.Reason]
}
