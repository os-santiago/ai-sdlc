package flowconsole

import (
	"slices"
	"sort"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
)

// FactoryDORA are the delivery (DORA) figures of the window, derived only
// from the outer-loop events of the delivery controller (flow-event v3,
// stages deploy and production-verify); nothing is estimated. See
// docs/operations/flow-console.md (Factory view, Delivery metrics).
//
// A production change is one module of one revision (repository, attribute
// module, attribute revision of 12 hex characters) whose production patch
// was sent (patchSent); a patch refused before sending (patch-precondition)
// is not one. Events without a valid revision are ignored. A superseded
// run's lane repeats its carrier's events; a change is counted once.
//
//   - Deployments: production changes whose production-verify verdict
//     completed; DeploymentFrequency = Deployments / WindowDays, where
//     WindowDays is the window from its first event to the read time, in
//     days, at least one. Both are null and zero when the window holds no
//     outer-loop event at all.
//   - ChangeFailures: production changes that failed after the patch was
//     sent: a failed or quarantined event (a failed patch, rollout, smoke or
//     soak verdict, a quarantined run) or a rollback step (rolled back,
//     rollback-uncertain, recovery-failed). ProductionChanges counts the
//     changes that ended (verified or failed); PendingChanges the others.
//     A run stopped safely never sent its patch (the store quarantines a
//     run whose patch may have been sent), so it is no production change.
//     ChangeFailureRate = ChangeFailures / ProductionChanges, null when no
//     change ended.
//   - Time to restore: for each change failure, from its first failure
//     event to the next production-verify verdict completed of the same
//     repository and module (any revision). Restored counts those samples,
//     with nearest-rank MTTRP50Seconds and MTTRP90Seconds (null without
//     samples); OpenFailures counts failures without a later verification
//     in the window, excluded from the percentiles.
//   - Failure drills: a production change with an event of an operator's
//     failure drill (drillEvent: the drill step, its failed verdict, or a
//     rollback answering it) is excluded from Deployments, ProductionChanges,
//     PendingChanges, ChangeFailures and the time to restore, unless it was
//     quarantined: the injected failure is no failure of the change.
//     Drills counts those changes and DrillsRolledBack the ones whose
//     rollback ended rolled-back; both are absent when zero. A drilled
//     change that was quarantined (rollback-uncertain, recovery-failed, or
//     a run recovered as uncertain) is a real production incident: it counts
//     as a change failure from that quarantine event, restored or open like
//     any other. So is a failure of another run of the same change (the
//     revision delivered again, told apart by the run attribute): the
//     change counts as a change failure from the earlier of the two.
//   - Lead time for changes: per merged issue (lane) and revision, from the
//     lane's newest merge verdict completed at or before the revision's
//     first event on the lane to the moment every module of the revision
//     (its plan, else the modules seen) passed production-verify, none
//     failing. LeadChanges counts the samples (nearest-rank p50 and p90, in
//     seconds); LeadUnmeasured counts verified revisions whose merge is not
//     in the window.
type FactoryDORA struct {
	WindowDays                   float64  `json:"windowDays"`
	Deployments                  int      `json:"deployments"`
	DeploymentFrequency          *float64 `json:"deploymentFrequency"`
	ProductionChanges            int      `json:"productionChanges"`
	ChangeFailures               int      `json:"changeFailures"`
	PendingChanges               int      `json:"pendingChanges"`
	ChangeFailureRate            *float64 `json:"changeFailureRate"`
	Restored                     int      `json:"restored"`
	OpenFailures                 int      `json:"openFailures"`
	MTTRP50Seconds               *int64   `json:"mttrP50Seconds"`
	MTTRP90Seconds               *int64   `json:"mttrP90Seconds"`
	LeadChanges                  int      `json:"leadChanges"`
	LeadUnmeasured               int      `json:"leadUnmeasured"`
	LeadTimeForChangesP50Seconds *int64   `json:"leadTimeForChangesP50Seconds"`
	LeadTimeForChangesP90Seconds *int64   `json:"leadTimeForChangesP90Seconds"`
	Drills                       int      `json:"drills,omitempty"`
	DrillsRolledBack             int      `json:"drillsRolledBack,omitempty"`
}

// productionChange is one module of one revision after its patch was sent.
type productionChange struct {
	module   string // repository/module
	sent     bool   // the production patch was sent
	failed   *time.Time
	verified *time.Time
	// drill and rolledBack: an operator's failure drill, and whether its
	// rollback ended rolled-back; rollbackFailed is when the change was
	// first quarantined (a failed or uncertain rollback, or a run recovered
	// as uncertain): for a drill, a real incident. drillRuns are the drilled
	// runs (their run attribute); otherFailed is the first failure of
	// another run of the change (the same revision delivered again): a real
	// failure, never part of the drill.
	drill, rolledBack bool
	rollbackFailed    *time.Time
	drillRuns         map[string]bool
	otherFailed       *time.Time
}

func (c *productionChange) ended() bool { return c.failed != nil || c.verified != nil }

// changeFailure reports an event that makes a production change a failure.
func changeFailure(e flowevent.Event) bool {
	return e.Step == OuterStepRollback || e.Kind == flowevent.KindFailed || e.Kind == flowevent.KindQuarantined
}

// productionVerified reports a production-verify verdict completed.
func productionVerified(e flowevent.Event) bool {
	return e.Stage == StageProductionVerify && e.Step == OuterStepVerdict && e.Kind == flowevent.KindCompleted
}

// DiagnosticPatchPrecondition is the patch the delivery controller refused
// before sending it (for example a Deployment already on the image).
const DiagnosticPatchPrecondition = "patch-precondition"

// patchSent reports an event that shows a module's production patch was
// sent: the patch progressed (acknowledged), a rollout, smoke, soak or
// rollback step, any production-verify event, or a failed or quarantined
// deploy verdict other than a patch refused before sending (a patch the
// API server rejected was sent). A patch intent alone (patch started), a
// patch not sent, an approval hold before the patch (step approval: blocked,
// approved or approval-expired) and a deploy verdict stopped safely
// (deployment-unavailable, expired, approval-expired: runs whose patch was
// not sent) are not.
func patchSent(e flowevent.Event) bool {
	switch {
	case e.Stage == StageProductionVerify:
		return true
	case e.Step == OuterStepApproval:
		return false
	case e.Step == "patch":
		return e.Kind == flowevent.KindProgressed || (e.Kind == flowevent.KindFailed && e.Diagnostic != DiagnosticPatchPrecondition)
	case e.Step == OuterStepVerdict:
		return (e.Kind == flowevent.KindFailed || e.Kind == flowevent.KindQuarantined) && e.Diagnostic != DiagnosticPatchPrecondition
	}
	return true
}

func changeKey(e flowevent.Event) string {
	return e.Repository + "/" + e.Attributes[AttributeModule] + "@" + e.Attributes[AttributeRevision]
}

// deliveryRunKey identifies one delivery run of a change: its module,
// revision and run. Events without a run attribute (recordings from before
// it) share their change's key.
func deliveryRunKey(e flowevent.Event) string {
	return changeKey(e) + "#" + e.Attributes[AttributeRun]
}

// dora computes the delivery figures over the sorted events, grouped by lane,
// for the window w.
func dora(list []flowevent.Event, byLane map[string][]flowevent.Event, lanes []string, w FactoryWindow) FactoryDORA {
	var out FactoryDORA
	changes := map[string]*productionChange{}
	var order []string
	verifications := map[string][]time.Time{} // repository/module -> verification times, ascending
	outer := false
	for _, e := range list {
		if !outerStage(e.Stage) {
			continue
		}
		outer = true
		if e.Stage != StageDeploy && e.Stage != StageProductionVerify {
			continue
		}
		module := e.Attributes[AttributeModule]
		if module == "" || !revisionPattern.MatchString(e.Attributes[AttributeRevision]) {
			continue
		}
		k := changeKey(e)
		c := changes[k]
		if c == nil {
			c = &productionChange{module: e.Repository + "/" + module}
			changes[k] = c
			order = append(order, k)
		}
		if !c.sent && !patchSent(e) {
			continue
		}
		c.sent = true
		run := e.Attributes[AttributeRun]
		if drillEvent(e) {
			c.drill = true
			if c.drillRuns == nil {
				c.drillRuns = map[string]bool{}
			}
			c.drillRuns[run] = true
		}
		if e.Step == OuterStepRollback && e.Diagnostic == DiagnosticRolledBack {
			c.rolledBack = true
		}
		if e.Kind == flowevent.KindQuarantined && c.rollbackFailed == nil {
			failedAt := e.Time
			c.rollbackFailed = &failedAt
		}
		at := e.Time
		switch {
		case changeFailure(e):
			if c.failed == nil {
				c.failed = &at
			}
			if !c.drillRuns[run] && c.otherFailed == nil {
				c.otherFailed = &at
			}
		case productionVerified(e):
			if c.verified == nil {
				c.verified = &at
			}
			verifications[c.module] = append(verifications[c.module], at)
		}
	}

	var restores []int64
	for _, k := range order {
		c := changes[k]
		if !c.sent {
			continue
		}
		if c.drill && c.rollbackFailed == nil && c.otherFailed == nil {
			out.Drills++
			if c.rolledBack {
				out.DrillsRolledBack++
			}
			continue
		}
		if c.drill {
			// The drill's failure was injected; a failed rollback, or a
			// failure of another run of the change, is real.
			c.failed = c.rollbackFailed
			if c.otherFailed != nil && (c.failed == nil || c.otherFailed.Before(*c.failed)) {
				c.failed = c.otherFailed
			}
		}
		if c.verified != nil {
			out.Deployments++
		}
		if !c.ended() {
			out.PendingChanges++
			continue
		}
		out.ProductionChanges++
		if c.failed == nil {
			continue
		}
		out.ChangeFailures++
		times := verifications[c.module]
		i := sort.Search(len(times), func(i int) bool { return times[i].After(*c.failed) })
		if i == len(times) {
			out.OpenFailures++
			continue
		}
		restores = append(restores, seconds(times[i].Sub(*c.failed)))
	}
	if outer && w.From != nil {
		out.WindowDays = max(w.Now.Sub(*w.From).Hours()/24, 1)
		f := float64(out.Deployments) / out.WindowDays
		out.DeploymentFrequency = &f
	}
	out.ChangeFailureRate = rate(out.ChangeFailures, out.ProductionChanges)
	out.Restored = len(restores)
	out.MTTRP50Seconds, out.MTTRP90Seconds = percentile(restores, 0.5), percentile(restores, 0.9)

	var leads []int64
	for _, lane := range lanes {
		events := byLane[lane]
		type revision struct {
			first   time.Time
			planned []string
			seen    []string
		}
		revisions := map[string]*revision{}
		var revs []string
		for i := range events {
			e := &events[i]
			r := e.Attributes[AttributeRevision]
			if !outerStage(e.Stage) || !revisionPattern.MatchString(r) {
				continue
			}
			v := revisions[r]
			if v == nil {
				v = &revision{first: e.Time}
				revisions[r] = v
				revs = append(revs, r)
			}
			if planEvent(e) {
				if p := plannedModules(e); p != nil {
					v.planned = p
				}
			}
			if m := e.Attributes[AttributeModule]; m != "" && !slices.Contains(v.seen, m) {
				v.seen = append(v.seen, m)
			}
		}
		for _, r := range revs {
			v := revisions[r]
			modules := v.planned
			if modules == nil {
				modules = v.seen
			}
			var done time.Time
			verified := len(modules) > 0
			for _, m := range modules {
				c := changes[events[0].Repository+"/"+m+"@"+r]
				if c == nil || c.verified == nil || c.failed != nil {
					verified = false
					break
				}
				if c.verified.After(done) {
					done = *c.verified
				}
			}
			if !verified {
				continue
			}
			var merged *time.Time
			for i := range events {
				e := events[i]
				if e.Stage == "merge" && e.Step == OuterStepVerdict && e.Kind == flowevent.KindCompleted && !e.Time.After(v.first) {
					at := e.Time
					merged = &at
				}
			}
			if merged == nil {
				out.LeadUnmeasured++
				continue
			}
			leads = append(leads, seconds(done.Sub(*merged)))
		}
	}
	out.LeadChanges = len(leads)
	out.LeadTimeForChangesP50Seconds, out.LeadTimeForChangesP90Seconds = percentile(leads, 0.5), percentile(leads, 0.9)
	return out
}

// seconds is a duration in whole seconds, rounded down.
func seconds(d time.Duration) int64 { return int64(d / time.Second) }
