package flowconsole

import (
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

// deliveries maps the delivery journal (0052) to the v3 outer-loop events,
// on the merged issue's lane. The contract, which the console's progress bar
// relies on (docs/operations/delivery-controller.md#flow-events):
//   - component delivery-controller; stages build, release, deploy,
//     production-verify; every event carries module and revision (the
//     merged commit's first 12 hex characters, which identify the run), and
//     image (the released digest's first 12) once there is one;
//   - progress steps pipeline, push, patch, rollout and smoke, kind started
//     or progressed (a failed rollout or smoke check is progressed with its
//     diagnostic);
//   - each stage a run reaches ends with step verdict: completed, or failed
//     with its closed diagnostic (build-failed, build-timeout,
//     image-push-failed, registry-unavailable, digest-mismatch,
//     revision-mismatch, patch-precondition, patch-failed, rollout-timeout,
//     rollout-failed, smoke-failed);
//   - a rollback is step rollback of stage deploy: completed with diagnostic
//     rolled-back, or quarantined with rollback-uncertain or
//     recovery-failed; the run's deploy verdict is then failed, with the
//     failure the rollback answered;
//   - a run stopped before or without a verdict (superseded, scope refusals,
//     a lapsed claim) is a verdict stopped-safely, or quarantined when
//     production may have changed, with its reason.
func (d *deriver) deliveries(runs []store.FlowDelivery, effects []store.FlowDeliveryEffect) {
	byRun := map[string]map[string]store.FlowDeliveryEffect{}
	for _, e := range effects {
		if byRun[e.Run] == nil {
			byRun[e.Run] = map[string]store.FlowDeliveryEffect{}
		}
		byRun[e.Run][e.Kind] = e
	}
	for _, r := range runs {
		if r.Issue < 1 {
			continue
		}
		d.delivery(r, byRun[r.ID])
	}
}

func (d *deriver) delivery(r store.FlowDelivery, effects map[string]store.FlowDeliveryEffect) {
	l := link{repository: r.Repository, issue: r.Issue, workItem: r.WorkItem, attempt: r.Attempt}
	revision := short(r.Revision)
	image := ""
	if e, ok := effects[store.EffectPipelineRun]; ok && e.Outcome == store.OutcomeSucceeded {
		image = short(e.Image)
	}
	if e, ok := effects[store.EffectRelease]; ok && e.Outcome == store.OutcomeSucceeded {
		image = short(e.Image)
	}
	attributes := func(pairs ...string) map[string]string {
		return attrs(append([]string{"module", r.Module, "revision", revision}, pairs...)...)
	}
	emit := func(stage, step, kind, diagnostic string, at time.Time, duration int64, pairs ...string) {
		d.emit(l, stage, step, kind, diagnostic, at, duration, 0, attributes(pairs...), r.ID)
	}
	completed := func(e store.FlowDeliveryEffect) (time.Time, int64, bool) {
		if e.CompletedAt == nil {
			return time.Time{}, 0, false
		}
		return *e.CompletedAt, ms(e.CompletedAt.Sub(e.CreatedAt)), true
	}
	// A progress step that finished with its stage's verdict is placed just
	// before the verdict, so the verdict is the stage's newest event.
	before := func(at time.Time) time.Time { return at.Add(-time.Millisecond) }
	// stopped records the stages that already ended with a failed verdict.
	stopped := map[string]bool{}
	verdict := func(stage, kind, diagnostic string, at time.Time, duration int64, pairs ...string) {
		emit(stage, "verdict", kind, diagnostic, at, duration, pairs...)
		if kind != flowevent.KindCompleted {
			stopped[stage] = true
		}
	}
	if e, ok := effects[store.EffectPipelineRun]; ok {
		emit(stageBuild, "pipeline", flowevent.KindStarted, "", e.CreatedAt, 0)
		if at, duration, done := completed(e); done {
			switch e.Outcome {
			case store.OutcomeSucceeded:
				emit(stageBuild, "push", flowevent.KindProgressed, "", before(at), 0, "image", short(e.Image))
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
	if e, ok := effects[store.EffectPatch]; ok {
		emit(stageDeploy, "patch", flowevent.KindStarted, "", e.CreatedAt, 0, "image", image)
		if at, duration, done := completed(e); done {
			switch e.Outcome {
			case store.OutcomeSucceeded:
				emit(stageDeploy, "patch", flowevent.KindProgressed, "", at, duration, "image", image)
			case store.OutcomeFailed:
				verdict(stageDeploy, flowevent.KindFailed, e.Diagnostic, at, duration, "image", image)
			}
		}
	}
	if e, ok := effects[store.EffectRollout]; ok {
		emit(stageDeploy, "rollout", flowevent.KindStarted, "", e.CreatedAt, 0, "image", image)
		if at, duration, done := completed(e); done {
			switch e.Outcome {
			case store.OutcomeSucceeded:
				emit(stageDeploy, "rollout", flowevent.KindProgressed, "", before(at), duration, "image", image, "rollout", "ready")
				verdict(stageDeploy, flowevent.KindCompleted, "", at, duration, "image", image)
			case store.OutcomeFailed:
				emit(stageDeploy, "rollout", flowevent.KindProgressed, e.Diagnostic, at, duration, "image", image, "rollout", strings.TrimPrefix(e.Diagnostic, "rollout-"))
			}
		}
	}
	if e, ok := effects[store.EffectSmoke]; ok {
		emit(stageProductionVerify, "smoke", flowevent.KindStarted, "", e.CreatedAt, 0, "image", image)
		if at, duration, done := completed(e); done {
			switch e.Outcome {
			case store.OutcomeSucceeded:
				emit(stageProductionVerify, "smoke", flowevent.KindProgressed, "", before(at), duration, "image", image)
				verdict(stageProductionVerify, flowevent.KindCompleted, "", at, duration, "image", image)
			case store.OutcomeFailed:
				emit(stageProductionVerify, "smoke", flowevent.KindProgressed, e.Diagnostic, before(at), duration, "image", image)
				verdict(stageProductionVerify, flowevent.KindFailed, e.Diagnostic, at, duration, "image", image)
			}
		}
	}
	if r.FinishedAt == nil || r.State == store.DeliverySucceeded {
		return
	}
	finished := *r.FinishedAt
	total := ms(finished.Sub(r.CreatedAt))
	if rollbackReasons[r.Reason] {
		// The rollback, then the deploy verdict strictly after it, so the
		// verdict is the run's newest event.
		at := finished
		for _, kind := range []string{store.EffectRollback, store.EffectRecovery} {
			if e, ok := effects[kind]; ok {
				if done, _, ok := completed(e); ok && done.Before(finished) {
					at = done
				}
			}
		}
		if !at.Before(finished) {
			at = finished.Add(-time.Millisecond)
		}
		rollout := ""
		if strings.HasPrefix(r.Cause, "rollout-") {
			rollout = strings.TrimPrefix(r.Cause, "rollout-")
		}
		outcome := "uncertain"
		if r.Reason == "rolled-back" {
			outcome = "succeeded"
			emit(stageDeploy, "rollback", flowevent.KindCompleted, "rolled-back", at, 0, "image", image, "rollback", outcome, "reason", r.Cause)
		} else {
			emit(stageDeploy, "rollback", flowevent.KindQuarantined, r.Reason, at, 0, "image", image, "rollback", outcome, "reason", r.Cause)
		}
		emit(stageDeploy, "verdict", flowevent.KindFailed, r.Cause, finished, total, "image", image, "rollout", rollout, "rollback", outcome)
		return
	}
	stage := r.Stage
	if flowevent.ComponentOf(stage) != "delivery-controller" {
		stage = stageBuild
	}
	if stopped[stage] {
		return
	}
	kind := map[string]string{store.DeliveryFailed: flowevent.KindFailed, store.DeliveryStopped: flowevent.KindStoppedSafely,
		store.DeliveryQuarantined: flowevent.KindQuarantined}[r.State]
	if kind != "" {
		verdict(stage, kind, r.Reason, finished, total, "image", image)
	}
}
