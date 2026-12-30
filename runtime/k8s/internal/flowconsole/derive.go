// Package flowconsole is the read-only flow console: it derives
// ai-sdlc.flow-event/v3 events from the authoritative journal (or replays a
// recorded fixture), keeps a bounded cursor-addressed history, and serves it
// as Server-Sent Events, a JSON snapshot and an embedded static UI.
//
// It holds no write privilege, sends nothing to any component and grants no
// workflow authority. See docs/operations/flow-console.md.
package flowconsole

import (
	pathpkg "path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/nochange"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewresult"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/steptrace"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// DeriveOptions bounds what counts as a stale wait.
type DeriveOptions struct {
	// StaleWait marks a queued stage as stale once it waited this long
	// without a claim. Zero uses DefaultStaleWait.
	StaleWait time.Duration
	// OuterLoop makes the factory's progress bars count the delivery
	// milestones after merged (built, released, deployed,
	// production-verified); without it they are not-configured. It changes
	// no derived event.
	OuterLoop bool
}

// DefaultStaleWait is the default stale-wait threshold.
const DefaultStaleWait = 10 * time.Minute

// verdictReasons are refusals of the work itself; every other failure reason
// (expired, revoked, uncertain, not-sent) is a safe stop without a verdict.
// A merge stopped because a required check on the pull request's head
// concluded as failed (required-check-failed, issue #964) is a refusal of the
// work: its CI failed. A publication refused at once because the candidate
// is outside the manifest's publication policy (out-of-publication-scope,
// delta-too-large) or its tree plan is refused (tree-plan-refused, issue
// #982) is a refusal of the work too; a publication whose pinned source
// could not be fetched within its bounded attempts (source-unavailable) is a
// safe stop, and so is one stopped because main moved after the candidate's
// source was read (base-moved, issue #1265): not a defect of the work. A
// review stopped because the issue's acceptance criteria contradict each
// other or cannot be satisfied under the project's verification
// (criterion-conflict, issue #1022) is a verdict too: on the issue as
// written, which needs its author, so the factory reads it as review-refused
// with that cause, and no repair follows it.
//
// Under strictChecks, a merge stopped because a check that is not required
// failed for good with a real finding and stayed failed for the bounded wait
// (non-required-check-failed, issue #1502) is a verdict on the work too. One
// stopped because such a check failed on infrastructure that its one re-run
// could not clear (non-required-check-infra-failure: CodeQL default setup
// cannot be re-run, for example) is a safe stop: nothing says the work is
// wrong.
//
// closureWindow bounds how long after a merge's issue-closed step a refusal
// at the same risk still counts as the closed issue's own revision.
const closureWindow = 10 * time.Minute

var verdictReasons = map[string]bool{"rejected": true, "comparison-failed": true, "request-changes": true, "required-check-failed": true, store.MergeNonRequiredCheckFailed: true,
	"out-of-publication-scope": true, "delta-too-large": true, "tree-plan-refused": true, store.ReviewCriterionConflict: true}

type deriver struct {
	now    time.Time
	stale  time.Duration
	issues map[string]store.FlowWorkItem
	out    []flowevent.Event
	// cleared maps a quarantined delivery run to its operator clear (0064).
	cleared map[string]time.Time
	// chains maps a work item to its repair children's kinds by attempt
	// (issue #1876), to name the repairs a refusal's budget was spent on.
	chains map[string]map[int]string
}

// Derive maps one journal read to flow events. It is pure and deterministic:
// the same journal and options always yield the same events and ids.
func Derive(j store.FlowJournal, options DeriveOptions) []flowevent.Event {
	d := &deriver{now: j.ObservedAt.UTC(), stale: options.StaleWait, issues: map[string]store.FlowWorkItem{}}
	if d.stale <= 0 {
		d.stale = DefaultStaleWait
	}
	for _, w := range j.WorkItems {
		d.issues[w.UUID] = w
	}
	d.intake(j.Intake)
	d.intakeHolds(j.IntakeHolds)
	d.workItems(j.WorkItems)
	d.chains = repairChains(j.Executions, repairKinds(j.Repairs))
	d.executions(j.Executions, group(j.ExecutionEffects), groupCalls(j.ModelCalls), groupTools(j.ToolCalls), repairKinds(j.Repairs))
	d.verdicts("verification", j.Verifications, group(j.VerificationEffects), nil, successors(j.Reviews))
	d.repairDecisions(j.RepairDecisions)
	d.verdicts("review", j.Reviews, group(j.ReviewEffects), groupCalls(j.ReviewModelCalls), successors(j.Publications))
	d.reviewRepairDecisions(j.ReviewRepairDecisions)
	d.verdicts("publication", j.Publications, group(j.PublicationEffects), nil, nil)
	d.externalReview(j.ReviewRounds, j.ReviewReplies)
	d.verdicts("merge", j.Merges, group(j.MergeEffects), nil, nil)
	d.strandings(j.Strandings)
	d.deliveries(j.Deliveries, j.DeliveryEffects, j.DeliveryClears)
	// Admissions last: a rejection is labelled from the work events above.
	d.admissions(j.Admissions, d.mergedIssues(j.Merges), d.workTransitions())
	flowevent.Sort(d.out)
	return d.out
}

func group(effects []store.FlowEffect) map[string][]store.FlowEffect {
	out := map[string][]store.FlowEffect{}
	for _, e := range effects {
		out[e.Parent] = append(out[e.Parent], e)
	}
	for _, list := range out {
		sort.Slice(list, func(i, j int) bool {
			if !list[i].CreatedAt.Equal(list[j].CreatedAt) {
				return list[i].CreatedAt.Before(list[j].CreatedAt)
			}
			return list[i].Kind < list[j].Kind
		})
	}
	return out
}

func groupCalls(calls []store.FlowModelCall) map[string][]store.FlowModelCall {
	out := map[string][]store.FlowModelCall{}
	for _, c := range calls {
		out[c.Parent] = append(out[c.Parent], c)
	}
	for _, list := range out {
		sort.Slice(list, func(i, j int) bool { return list[i].Sequence < list[j].Sequence })
	}
	return out
}

func groupTools(calls []store.FlowToolCall) map[string][]store.FlowToolCall {
	out := map[string][]store.FlowToolCall{}
	for _, c := range calls {
		out[c.Parent] = append(out[c.Parent], c)
	}
	for _, list := range out {
		sort.Slice(list, func(i, j int) bool { return list[i].Sequence < list[j].Sequence })
	}
	return out
}

func ms(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return d.Milliseconds()
}

// attrs keeps only contract-valid attributes, so an unexpected journal value
// (for example a new state name) degrades to an absent attribute, never to an
// invalid event.
func attrs(pairs ...string) map[string]string {
	out := map[string]string{}
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] != "" && flowevent.IsAttribute(pairs[i]) && flowevent.IsValue(pairs[i+1]) && len(out) < flowevent.MaxAttributes {
			out[pairs[i]] = pairs[i+1]
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func name(s string) string {
	if flowevent.IsName(s) {
		return s
	}
	if s == "" {
		return ""
	}
	return "unknown"
}

type link struct {
	repository string
	issue      int
	workItem   string
	attempt    int
}

func (d *deriver) link(l store.FlowLink) link {
	out := link{repository: l.Repository, workItem: l.WorkItem, attempt: l.Attempt}
	if w, ok := d.issues[l.WorkItem]; ok {
		if out.repository == "" {
			out.repository = w.Repository
		}
		if len(w.Issues) > 0 {
			out.issue = w.Issues[0]
		}
	}
	return out
}

func (d *deriver) emit(l link, stage, step, kind, diagnostic string, at time.Time, duration, latency int64, attributes map[string]string, key ...string) {
	d.emitAs(step, l, stage, step, kind, diagnostic, at, duration, latency, attributes, key...)
}

// emitAs is emit with the step used in the event id given separately, for a
// step label that can change between reads of the same row.
func (d *deriver) emitAs(idStep string, l link, stage, step, kind, diagnostic string, at time.Time, duration, latency int64, attributes map[string]string, key ...string) {
	d.emitWithID(kind, idStep, l, stage, step, kind, diagnostic, at, duration, latency, attributes, key...)
}

// emitWithID is emitAs with the kind used in the event id given separately
// too, for a kind that can change between reads of the same row (a
// verification refusal whose stop record names already-satisfied).
func (d *deriver) emitWithID(idKind, idStep string, l link, stage, step, kind, diagnostic string, at time.Time, duration, latency int64, attributes map[string]string, key ...string) {
	e := flowevent.Event{Version: flowevent.Version, ID: flowevent.NewID(append([]string{stage, idKind, idStep}, key...)...), Time: at.UTC(),
		Component: flowevent.ComponentOf(stage), Repository: l.repository, Issue: l.issue, WorkItem: l.workItem, Attempt: l.attempt,
		Stage: stage, Step: name(step), Kind: kind, Work: flowevent.Classify(stage, name(step)), Diagnostic: name(diagnostic), DurationMs: duration, LatencyMs: latency, Attributes: attributes}
	if e.Validate() == nil {
		d.out = append(d.out, e)
	}
}

func (d *deriver) intake(rows []store.FlowIntake) {
	for _, r := range rows {
		l := link{repository: r.Repository, issue: r.Issue}
		generation := strconv.FormatInt(r.Generation, 10)
		d.emit(l, "intake", "observed", flowevent.KindCompleted, "", r.ObservedAt, 0, 0, attrs("generation", generation), r.Repository, strconv.Itoa(r.Issue), generation)
	}
}

// intakeHolds emits each intake hold (docs/operations/repository-lanes.md)
// as one event per held issue, keyed by the issue as its row is: a hold that
// ends and begins again before the console reads it revises the same event,
// so no earlier wait is left open. An active hold is the issue
// waiting at intake: step held, the hold's bounded reason (repository-busy,
// or repository-not-ready with its cause as attribute reason) as
// diagnostic. It is dated at the hold's latest renewal, not at its start,
// so a hold longer than the console window (a quarantine can last days) is
// not pruned while it is still active; waitedMs is how long it has waited
// so far (the start is its time minus waitedMs). A released hold is the same
// event closed (completed), dated at its release. The collector revises
// these events in place (intakeHold), so a page sees waitedMs grow and the
// wait close without a second event.
//
// A held issue is recorded admission-only (issue #1355), so admission
// decides it while it waits: a hold whose held revision admission accepted
// carries the attribute decision=accepted, and a lane hold (repository-busy)
// is then shown as DiagnosticAdmittedWaitingForLane. A refused issue's hold
// ends at once. Once the lane is free the intake records the accepted issue
// for dispatch and the hold ends.
//
// The acceptance must decide the held content (issue #1384): an issue edited
// while still held is recorded again, and until admission decides the new
// revision the earlier acceptance is stale — the hold stays a plain hold.
// Admission's head advances independently of the intake's, so it may decide
// the earlier revision after the newer one was recorded: neither the newest
// admission nor its timing names the held revision. The journal therefore
// carries the held revision's own decision (FlowIntakeHold.HeldDecision),
// matched in the database by its exact revision and generation; a console
// that cannot read it shows a plain hold (the journal is then partial).
func (d *deriver) intakeHolds(rows []store.FlowIntakeHold) {
	for _, h := range rows {
		if !flowevent.IsName(h.Reason) || h.ObservedAt.Before(h.HeldSince) {
			continue
		}
		l := link{repository: h.Repository, issue: h.Issue}
		kind, at := flowevent.KindWaiting, h.ObservedAt
		if h.ReleasedAt != nil {
			if h.ReleasedAt.Before(h.HeldSince) {
				continue
			}
			kind, at = flowevent.KindCompleted, *h.ReleasedAt
		}
		decision := ""
		diagnostic := h.Reason
		if h.HeldDecision == "accepted" {
			decision = h.HeldDecision
			if h.Reason == store.LaneHoldReason {
				diagnostic = DiagnosticAdmittedWaitingForLane
			}
		}
		// A readiness hold (repository-not-ready, migration 0078) carries its
		// cause (checking, or a definitive readiness cause) as reason.
		attributes := attrs("waitedMs", strconv.FormatInt(ms(at.Sub(h.HeldSince)), 10), "reason", name(h.Cause), "decision", decision)
		d.emitWithID(flowevent.KindWaiting, "held", l, "intake", "held", kind, diagnostic, at, 0, 0, attributes,
			h.Repository, strconv.Itoa(h.Issue), "held")
	}
}

// Stranded publication diagnostics (issue #1508,
// docs/operations/merge-controller.md#stranded-publications).
const (
	DiagnosticMergeStranded              = "merge-stranded"
	DiagnosticMergeSuperseded            = "merge-superseded"
	DiagnosticMergeSupersessionUncertain = "merge-supersession-uncertain"
	DiagnosticMergeMergedOutside         = "merge-merged-outside"
)

// strandingEvent reports a stranded publication's blocked event: the
// collector refreshes it in place when the recorded reason changes.
func strandingEvent(e flowevent.Event) bool {
	return e.Stage == "merge" && e.Step == "stranded"
}

// strandings emits each stranded publication on its lane: blocked at merge
// (merge-stranded, with the closed reason) from its first observation, then
// stopped safely once the release manager superseded its pull request
// (merge-superseded) or could not tell whether it did
// (merge-supersession-uncertain), or completed when the supersession found
// its pull request merged outside (merge-merged-outside). The blocked event
// keeps its ID when the reason changes; the collector refreshes it. A
// retried publication has no blocked event, only its outcome.
func (d *deriver) strandings(rows []store.FlowStranding) {
	for _, s := range rows {
		if s.ObservedAt.Before(s.FirstObservedAt) {
			continue
		}
		l := link{repository: s.Repository, issue: s.Issue, workItem: s.WorkItem, attempt: s.Attempt}
		reason := attrs("reason", name(s.Reason))
		// A retried publication (issue #1587) blocks nothing: its lane
		// already stopped and a newer generation replaced it, so only its
		// supersession outcome is shown.
		if s.Reason != store.StrandedRetried {
			d.emit(l, "merge", "stranded", flowevent.KindBlocked, DiagnosticMergeStranded, s.FirstObservedAt, 0, 0, reason, s.PublicationID)
		}
		if s.FinishedAt == nil {
			continue
		}
		switch s.State {
		case store.SupersessionSuperseded:
			d.emit(l, "merge", "superseded", flowevent.KindStoppedSafely, DiagnosticMergeSuperseded, *s.FinishedAt, 0, 0, reason, s.PublicationID)
		case store.SupersessionUncertain:
			d.emit(l, "merge", "superseded", flowevent.KindStoppedSafely, DiagnosticMergeSupersessionUncertain, *s.FinishedAt, 0, 0, reason, s.PublicationID)
		case store.SupersessionMerged:
			d.emit(l, "merge", "merged-outside", flowevent.KindCompleted, DiagnosticMergeMergedOutside, *s.FinishedAt, 0, 0, reason, s.PublicationID)
		}
	}
}

// DiagnosticAdmittedWaitingForLane is a lane hold (repository-busy) whose
// issue admission already accepted (issue #1355): admitted, waiting for the
// repository's lane before it is dispatched into generation.
const DiagnosticAdmittedWaitingForLane = "admitted-waiting-for-lane"

// intakeHold reports an intake hold event: the collector revises it in place
// as the hold is renewed or released.
func intakeHold(e flowevent.Event) bool {
	return e.Stage == "intake" && e.Step == "held"
}

// mergedIssues maps repository#issue to the times its work was merged, in
// order (an issue can be reopened and delivered again).
func (d *deriver) mergedIssues(merges []store.FlowVerdict) map[string][]time.Time {
	out := map[string][]time.Time{}
	for _, m := range merges {
		if m.State != "merged" || m.FinishedAt == nil {
			continue
		}
		l := d.link(m.FlowLink)
		if l.issue > 0 {
			key := l.repository + "#" + strconv.Itoa(l.issue)
			out[key] = append(out[key], *m.FinishedAt)
		}
	}
	for _, times := range out {
		sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
	}
	return out
}

// admissions maps admission decisions. Merging closes the issue, and intake
// then observes a new revision that admission rejects ("issue is closed").
// Only the first rejection after each merge is that closure and becomes a
// completed step named issue-closed. Every later rejection (for example of
// an issue reopened after delivery) stays a refusal. The revision generation
// that would tie a rejection to the closing revision is not in the console's
// readable columns, so the first rejection after the merge is used.
//
// The closed issue often gets one or two more revisions within seconds (the
// merge's own comments and labels), each refused again. A rejection is
// labelled step after-issue-closed (still kind failed, diagnostic rejected)
// when it follows that merge's issue-closed within closureWindow, at the
// same risk and with no other decision in between. Anything else, such as a
// reopened issue refused at another risk or later, stays a plain refusal.
//
// A rejection that follows the issue's stopped work is labelled step
// after-work-stopped (still kind failed, diagnostic rejected): its risk is
// not critical, the latest work transition before it is a refusal or safe
// stop (a failed or stopped-safely verdict, or a stopped execution) strictly
// earlier than it, nothing was queued or claimed since, and no admission
// decision other than a rejection came after that stop, so every rejection
// in a row after the stop is labelled. Admission rejects either because the
// issue became ineligible (closed, or its trigger label or authorized actor
// withdrawn; the risk is then the evaluation's, never critical) or because
// the issue asks for destructive or secret-disclosing work (risk critical).
// An ineligible revision after the work ended, typically after an operator or
// the evaluation runner removed the label from a refused attempt, neither
// stopped nor refused that work. Without the label the newest event of the
// issue, the rejection, read as the reason the work ended and hid the
// verification refusal that actually ended it. A critical rejection stays a
// plain refusal: it is a finding about the issue itself.
//
// The label keeps the plain refusal's event id, and the hub publishes an id
// only once, so the first read that sees the rejection decides its label.
// A rejection read while its work was still running stays decision even
// when that work later stops, and work rows leaving the window later do not
// relabel or duplicate it. After a console restart the history is derived
// again from the journal alone; a refusal of review, or of verification
// without a stop record (verification_stops, 0050), then carries its last
// recorded effect time, earlier than the unrecorded verdict, so a rejection
// that came in the final seconds before such a verdict is labelled
// after-work-stopped.
func (d *deriver) admissions(rows []store.FlowAdmission, merged map[string][]time.Time, work map[string][]transition) {
	ordered := append([]store.FlowAdmission(nil), rows...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].UpdatedAt.Before(ordered[j].UpdatedAt) })
	closed := map[string]bool{}                  // repository#issue#merge-index already relabelled
	closure := map[string]*store.FlowAdmission{} // repository#issue -> its open closure run
	decided := map[string]time.Time{}            // repository#issue -> its latest decision other than a rejection
	for i := range ordered {
		r := &ordered[i]
		key := r.Repository + "#" + strconv.Itoa(r.Issue)
		l := link{repository: r.Repository, issue: r.Issue}
		kind, diagnostic, step := flowevent.KindBlocked, r.Decision, "decision"
		switch r.Decision {
		case "accepted":
			kind, diagnostic = flowevent.KindCompleted, ""
			decided[key] = r.UpdatedAt
		case "rejected":
			kind = flowevent.KindFailed
			if c := closure[key]; c != nil && c.Risk == r.Risk && r.UpdatedAt.Sub(c.UpdatedAt) <= closureWindow {
				step = "after-issue-closed"
			}
			last := -1
			for i, at := range merged[key] {
				if !r.UpdatedAt.Before(at) {
					last = i
				}
			}
			if slot := key + "#" + strconv.Itoa(last); last >= 0 && !closed[slot] {
				closed[slot] = true
				kind, diagnostic, step = flowevent.KindCompleted, "", "issue-closed"
			}
			if step == "decision" && r.Risk != "critical" {
				if stop, ok := lastTransition(work[key], r.UpdatedAt); ok && stop.stopped && stop.at.Before(r.UpdatedAt) && stop.at.After(decided[key]) {
					step = "after-work-stopped"
				}
			}
		default:
			decided[key] = r.UpdatedAt
		}
		switch step {
		case "issue-closed":
			closure[key] = r
		case "after-issue-closed":
		default:
			delete(closure, key)
		}
		// The label after-work-stopped depends on other rows, so it keeps the
		// id of the plain refusal: a later read that labels the same row
		// differently is the same event, which the hub has already published
		// and does not publish again (see admissions).
		idStep := step
		if step == "after-work-stopped" {
			idStep = "decision"
		}
		d.emitAs(idStep, l, "admission", step, kind, diagnostic, r.UpdatedAt, ms(r.UpdatedAt.Sub(r.CreatedAt)), 0, attrs("decision", r.Decision, "risk", r.Risk),
			r.Repository, strconv.Itoa(r.Issue), r.CreatedAt.UTC().Format(time.RFC3339Nano), r.Decision)
	}
}

// transition is a moment an issue's work started (queued or claimed in any
// stage) or ended without success (a failed or stopped-safely event).
type transition struct {
	at      time.Time
	stopped bool
}

// workTransitions collects, per repository#issue, the start and stop events
// already derived for the work stages, in time order. At the same instant a
// stop sorts first, so work started then counts as in flight.
func (d *deriver) workTransitions() map[string][]transition {
	out := map[string][]transition{}
	for _, e := range d.out {
		if e.Issue == 0 || e.Stage == "intake" || e.Stage == "admission" || e.Stage == "planning" {
			continue
		}
		var stopped bool
		switch e.Kind {
		case flowevent.KindFailed, flowevent.KindStoppedSafely:
			stopped = true
		case flowevent.KindWaiting, flowevent.KindStarted:
		default:
			continue
		}
		key := e.Repository + "#" + strconv.Itoa(e.Issue)
		out[key] = append(out[key], transition{at: e.Time, stopped: stopped})
	}
	for _, list := range out {
		sort.SliceStable(list, func(i, j int) bool {
			if !list[i].at.Equal(list[j].at) {
				return list[i].at.Before(list[j].at)
			}
			return list[i].stopped && !list[j].stopped
		})
	}
	return out
}

// lastTransition returns the latest transition at or before at.
func lastTransition(list []transition, at time.Time) (transition, bool) {
	i := sort.Search(len(list), func(i int) bool { return list[i].at.After(at) })
	if i == 0 {
		return transition{}, false
	}
	return list[i-1], true
}

func (d *deriver) workItems(rows []store.FlowWorkItem) {
	for _, r := range rows {
		l := d.link(store.FlowLink{WorkItem: r.UUID, Repository: r.Repository})
		d.emit(l, "planning", "work-item", flowevent.KindCompleted, "", r.CreatedAt, 0, 0, attrs("status", r.Status), r.UUID)
	}
}

// wait emits the queued interval and, while still unclaimed past the
// threshold, one stale-wait marker at the moment it became stale.
func (d *deriver) wait(l link, stage string, created time.Time, claimed *time.Time, unclaimed bool, key string) {
	waited := ""
	if claimed != nil {
		waited = strconv.FormatInt(ms(claimed.Sub(created)), 10)
	}
	d.emit(l, stage, "queued", flowevent.KindWaiting, "", created, 0, 0, attrs("waitedMs", waited), key)
	if unclaimed && d.now.Sub(created) >= d.stale {
		d.emit(l, stage, "queued", flowevent.KindWaiting, "stale-wait", created.Add(d.stale), 0, 0,
			attrs("waitedMs", strconv.FormatInt(ms(d.now.Sub(created)), 10)), key, "stale")
	}
}

func (d *deriver) effects(l link, stage string, effects []store.FlowEffect, key string) {
	for _, e := range effects {
		if e.CompletedAt != nil {
			d.emit(l, stage, e.Kind, flowevent.KindProgressed, "", *e.CompletedAt, ms(e.CompletedAt.Sub(e.CreatedAt)), 0, nil, key, e.Kind, e.CreatedAt.UTC().Format(time.RFC3339Nano))
		}
	}
}

// calls emits each model call. Reviewer calls record their own start, so
// their latency is exact; generator calls record only their handoff, so
// their latency is the interval since the previous handoff (or allocation),
// which includes the executor's tool time between calls.
func (d *deriver) calls(l link, stage string, calls []store.FlowModelCall, fallback time.Time, key string) {
	previous := time.Time{}
	for _, c := range calls {
		start := c.WindowStart
		if c.CreatedAt != nil {
			start = *c.CreatedAt
		} else if !previous.IsZero() {
			start = previous
		}
		status, output := "", ""
		if c.Status != nil {
			status = strconv.Itoa(*c.Status)
		}
		if c.OutputBytes != nil {
			output = strconv.Itoa(*c.OutputBytes)
		}
		a := attrs("sequence", strconv.Itoa(c.Sequence), "inputBytes", strconv.Itoa(c.InputBytes), "outputBytes", output, "responseStatus", status)
		seq := strconv.Itoa(c.Sequence)
		if c.Finished != nil {
			d.emit(l, stage, "model-call", flowevent.KindProgressed, "", *c.Finished, 0, ms(c.Finished.Sub(start)), a, key, seq)
			previous = *c.Finished
		}
		at := fallback
		if c.Finished != nil {
			at = *c.Finished
		}
		switch {
		case c.Status != nil && *c.Status != 200:
			d.emit(l, stage, "model-call", flowevent.KindDegraded, "model-status-"+status, at, 0, 0, a, key, seq, "degraded")
		case c.State == "ambiguous" || c.State == "stopped" || c.State == "uncertain":
			d.emit(l, stage, "model-call", flowevent.KindDegraded, "model-call-"+c.State, at, 0, 0, a, key, seq, "degraded")
		}
	}
}

func lastEffect(effects []store.FlowEffect) time.Time {
	var last time.Time
	for _, e := range effects {
		for _, t := range []*time.Time{e.CompletedAt, e.NotSentAt} {
			if t != nil && t.After(last) {
				last = *t
			}
		}
		if e.CreatedAt.After(last) {
			last = e.CreatedAt
		}
	}
	return last
}

// repairKinds maps a repair child generation to its parent kind.
func repairKinds(rows []store.FlowRepair) map[string]string {
	out := map[string]string{}
	for _, r := range rows {
		out[r.Child] = r.Kind
	}
	return out
}

// repairChains maps each work item to the kind of each of its repair child
// generations by attempt (2, and 3 under the per-kind repair budget).
func repairChains(rows []store.FlowExecution, kinds map[string]string) map[string]map[int]string {
	out := map[string]map[int]string{}
	for _, r := range rows {
		kind, ok := kinds[r.ID]
		if !ok || r.Attempt < 2 {
			continue
		}
		if out[r.WorkItem] == nil {
			out[r.WorkItem] = map[int]string{}
		}
		out[r.WorkItem][r.Attempt] = kind
	}
	return out
}

// spentRepairs names the repairs that spent the repair budget of a refused
// attempt: the kinds of its work item's repair children up to that attempt,
// in attempt order and joined by ":" (verification, review, or
// verification:review after two repairs). It is "" when the attempt is no
// repair child.
func (d *deriver) spentRepairs(workItem string, attempt int) string {
	chain := d.chains[workItem]
	if chain[attempt] == "" {
		return ""
	}
	var kinds []string
	for a := 2; a <= attempt; a++ {
		if chain[a] != "" {
			kinds = append(kinds, chain[a])
		}
	}
	return strings.Join(kinds, ":")
}

// repairDecision renders one terminal or forwarded repair decision on the
// refused attempt's stage (verification or review): progressed when
// forwarded (the child generation follows as the next attempt), failed for a
// refusal of a repaired candidate, and stopped-safely for any other terminal
// outcome (not authorized, no test report, expired, exhausted, stale). A
// refusal of a repaired candidate is named repair-budget-spent, with the
// repairs that spent the budget (attribute spent), when the refused attempt
// is a repair child (issue #1876); the status attribute keeps the outcome.
func (d *deriver) repairDecision(l link, stage, outcome string, at time.Time, key string) {
	kind, diagnostic := flowevent.KindStoppedSafely, outcome
	var extra []string
	switch outcome {
	case "forwarded":
		kind, diagnostic = flowevent.KindProgressed, ""
	case "terminal-rejection":
		kind = flowevent.KindFailed
		if spent := d.spentRepairs(l.workItem, l.attempt); spent != "" {
			diagnostic = RepairBudgetSpent
			extra = []string{"spent", spent}
		}
	}
	d.emit(l, stage, "repair", kind, diagnostic, at, 0, 0, attrs(append([]string{"repair", stage, "status", outcome}, extra...)...), key)
}

// RepairBudgetSpent is the diagnostic of a refusal that ended the work
// because the repair budget was already spent on the refused candidate's own
// repairs (issue #1876).
const RepairBudgetSpent = "repair-budget-spent"

func (d *deriver) executions(rows []store.FlowExecution, effects map[string][]store.FlowEffect, calls map[string][]store.FlowModelCall, tools map[string][]store.FlowToolCall, repairs map[string]string) {
	for _, r := range rows {
		l := d.link(r.FlowLink)
		key := r.ID
		d.wait(l, "execution", r.CreatedAt, r.LifecycleAt, r.State == "queued", key)
		if r.Attempt > 1 {
			// A repair child names its parent kind (verification or review).
			d.emit(l, "execution", "attempt", flowevent.KindRetried, "", r.CreatedAt, 0, 0, attrs("previousAttempt", strconv.Itoa(r.Attempt-1), "repair", repairs[r.ID]), key)
		}
		start := r.CreatedAt
		if r.LifecycleAt != nil {
			start = *r.LifecycleAt
			d.emit(l, "execution", "claim", flowevent.KindStarted, "", start, 0, 0, nil, key)
		}
		d.effects(l, "execution", effects[r.ID], key)
		d.calls(l, "execution", calls[r.ID], r.UpdatedAt, key)
		d.tools(l, tools[r.ID], key)
		if r.Engine != nil {
			// The attempt's engine self-report (engine.go): shown and
			// counted, never a classification input.
			d.emit(l, "execution", "engine", flowevent.KindProgressed, "", r.Engine.ObservedAt, 0, 0, engineAttributes(r.Engine), key)
		}
		exitCode, changes, modelCalls := "", "", ""
		if r.ExitCode != nil {
			exitCode = strconv.Itoa(*r.ExitCode)
		}
		if r.Changes != nil {
			changes = strconv.Itoa(*r.Changes)
		}
		if r.ModelCalls != nil {
			modelCalls = strconv.Itoa(*r.ModelCalls)
		}
		switch {
		case r.State == "stopped" && r.StopReason == "candidate-captured":
			at := r.UpdatedAt
			if r.CandidateAt != nil {
				at = *r.CandidateAt
			}
			d.emit(l, "execution", "candidate", flowevent.KindCompleted, "", at, ms(at.Sub(start)), 0,
				attrs("changes", changes, "modelCalls", modelCalls, "exitCode", exitCode, "trace", traceAttribute(r.Trace), "generationEnded", generationEnded(r.ExitCode)), key)
		case r.State == "stopped":
			diagnostic, kind := r.StopReason, flowevent.KindStoppedSafely
			noChange, noChangeCounts, syntaxFile, syntaxLine := "", "", "", ""
			if refusal, ok := candidate.CaptureRefusalOf(r.StopReason); ok {
				// A refused capture names its reason, even after a
				// step-budget exit (whose code is also observed). A repair
				// whose net tree is unchanged addressed nothing: the same
				// repair-no-change as a repair that exits without a change.
				// A refusal of the exported work itself is a failed
				// execution; every other reason is a safe stop.
				switch {
				case refusal == candidate.RefusalRepairUnchangedTree:
					diagnostic = repair.NoChangeStage
				case candidate.RefusesTheWork(refusal):
					kind = flowevent.KindFailed
				}
			} else if r.ExitCode != nil {
				diagnostic = "worker-exit-" + exitCode
				// A verification repair that ended without changing the
				// refused candidate (SCC exit 10) has nothing to verify; an
				// initial generation that ended so proposed no change
				// (#1327). Exit 10 of a review or external review repair
				// keeps the bare exit code.
				if *r.ExitCode == candidate.NoChangeExitCode {
					switch {
					case repairs[r.ID] == "verification":
						diagnostic = repair.NoChangeStage
					case repairs[r.ID] == "" && r.Attempt == 1:
						diagnostic = candidate.GenerationNoChangeStage
						noChange, noChangeCounts = noChangeAttributes(r.NoChangeCause, r.NoChangeCounts)
					}
				}
				// A worker the controller stopped after a failed model call
				// names that call's stop (issue #1634): the model provider
				// (model-provider, model-provider-rate-limited, ...) instead
				// of the bare worker-exit-27. A row without one, or written
				// before migration 0091, keeps the exit code.
				if *r.ExitCode == candidate.ModelFailureExitCode && slices.Contains(store.ModelStops, r.ModelStop) {
					diagnostic = "model-" + r.ModelStop
				}
				// The launcher's syntax gate refused the candidate (issue
				// #1831): it never reached verification. The stop names the
				// first unparseable file and its line when the row has them.
				// A generation a launcher budget ended before its candidate
				// parsed (exit 30 or 31, issue #1865) is named by that
				// budget, a safe stop like the budget itself, with the same
				// file and line: the budget is the cause, the unparseable
				// file its symptom.
				if code := int32(*r.ExitCode); candidate.SyntaxRefusedExitCode(code) {
					diagnostic, kind = candidate.SyntaxRefusedStage(code), flowevent.KindFailed
					if code != candidate.SyntaxInvalidExitCode {
						kind = flowevent.KindStoppedSafely
					}
					syntaxFile, syntaxLine = syntaxAttributes(r.SyntaxPath, r.SyntaxLine)
				}
			}
			d.emit(l, "execution", "stop", kind, diagnostic, r.UpdatedAt, ms(r.UpdatedAt.Sub(start)), 0,
				attrs("reason", r.StopReason, "phase", r.Phase, "exitCode", exitCode, "modelCalls", strconv.Itoa(len(calls[r.ID])),
					"noChange", noChange, "noChangeCounts", noChangeCounts, "syntaxFile", syntaxFile, "syntaxLine", syntaxLine), key)
		case r.State == "claimed" && r.ClaimUntil != nil && r.ClaimUntil.Before(d.now):
			d.emit(l, "execution", "lease", flowevent.KindBlocked, "lease-lapsed", *r.ClaimUntil, 0, 0, attrs("phase", r.Phase), key)
		}
		d.cleanup(l, "execution", r.Cleanup, r.CleanupAttempts, r.LifecycleUpdated, key)
	}
}

// generationEnded is a captured candidate's generation end marker
// (candidate.GenerationEnded: step-budget, time-budget, livelock,
// model-failure or unbuilt-final-edit) derived from its retained worker-exit observation, or ""
// (omitted) for a clean exit. A captured candidate carries an observed exit
// code only when that code is one the controller exports
// (candidate.ExportedExitCode, or the model-failure code of a worker the
// controller stopped after a failed model call).
func generationEnded(code *int) string {
	if code == nil || *code < 1 || *code > 255 {
		return ""
	}
	return candidate.GenerationEnded(int32(*code))
}

// syntaxAttributes are a stored syntax gate location's event attributes
// (issue #1831): the file's base name, only when it is a flow-event value
// (the value pattern admits no "/", so the directory is left to the worker
// log line and the database row), prefixed "file:" when only its first
// character is refused (a name starting with "_" or "."), and the line,
// only when it is positive.
// Both are omitted for a row without a location or with an invalid one.
func syntaxAttributes(path string, line int) (file, lineAttribute string) {
	location := store.SyntaxLocation{Path: path, Line: line}
	if path == "" || !location.Valid() {
		return "", ""
	}
	// A base name the value pattern refuses only for its first character
	// (__init__.py, .eslintrc.json) is shown as "file:<name>".
	switch base := pathpkg.Base(path); {
	case flowevent.IsValue(base):
		file = base
	case flowevent.IsValue("file:" + base):
		file = "file:" + base
	}
	if line > 0 {
		lineAttribute = strconv.Itoa(line)
	}
	return file, lineAttribute
}

// noChangeAttributes are a stored no-change diagnostic's event attributes
// (issue #1331): its cause and its counts, both omitted unless the cause is
// one of nochange.Causes and the counts parse.
func noChangeAttributes(cause, counts string) (string, string) {
	if _, ok := nochange.ParseAttribute(counts); !ok || !nochange.KnownCause(cause) {
		return "", ""
	}
	return cause, counts
}

// traceAttribute is a stored generation step trace as the event's compact
// counts (steptrace attribute form), or "" (omitted) when there is none or
// it does not decode.
func traceAttribute(stored string) string {
	record, err := steptrace.DecodeRecord(stored)
	if err != nil {
		return ""
	}
	return record.Counts().Attribute()
}

// repairDecisions emits each verification repair decision on the refused
// attempt's verification stage: progressed when forwarded (the child
// generation follows as the next attempt), failed for a refusal of a
// repaired candidate (the route ends), and stopped-safely for any other
// terminal outcome (not authorized, no test report, expired, exhausted,
// stale).
func (d *deriver) repairDecisions(rows []store.FlowRepairDecision) {
	for _, r := range rows {
		d.repairDecision(d.link(r.FlowLink), "verification", r.Outcome, r.CreatedAt, r.VerificationID)
	}
}

// reviewRepairDecisions names a review refusal that ended the work because
// the repair budget was spent (0112, issue #1876): a terminal-rejection of a
// repaired candidate, on the refused attempt's review stage, as
// repairDecisions does for verification. Every other review repair decision
// stays unshown, as before: a forwarded one shows as the child attempt that
// follows, and the review verdict already ends the flow for the rest.
func (d *deriver) reviewRepairDecisions(rows []store.FlowReviewRepairDecision) {
	for _, r := range rows {
		l := d.link(r.FlowLink)
		if r.Outcome != "terminal-rejection" || d.spentRepairs(l.workItem, l.attempt) == "" {
			continue
		}
		d.repairDecision(l, "review", r.Outcome, r.CreatedAt, r.ReviewID)
	}
}

func (d *deriver) cleanup(l link, stage, state string, attempts int, at *time.Time, key string) {
	if at == nil {
		return
	}
	if state == "uncertain" {
		d.emit(l, stage, "cleanup", flowevent.KindQuarantined, "cleanup-uncertain", *at, 0, 0, attrs("cleanup", state, "cleanupAttempts", strconv.Itoa(attempts)), key)
	} else if attempts > 1 {
		d.emit(l, stage, "cleanup", flowevent.KindDegraded, "cleanup-retried", *at, 0, 0, attrs("cleanup", state, "cleanupAttempts", strconv.Itoa(attempts)), key)
	}
}

// verdicts covers the four claim-based stages that end in a state and reason.
// successors maps a candidate to the earliest creation of the next stage's
// row for it. Verification and review record no finish time, and their
// effects are Kubernetes object creations acknowledged long before the
// pods finish: in a real journal verification's last effect came about 55 s
// before its verdict. The next stage is created from the passed verdict's
// handoff, so its creation bounds the verdict time.
func successors(rows []store.FlowVerdict) map[string]time.Time {
	out := map[string]time.Time{}
	for _, r := range rows {
		if t, ok := out[r.Candidate]; r.Candidate != "" && (!ok || r.CreatedAt.Before(t)) {
			out[r.Candidate] = r.CreatedAt
		}
	}
	return out
}

// reviewFindingAttributes renders a review's enumerated findings as the
// criteria and findings attributes (issue #1504): the distinct failed
// acceptance criterion indexes (0, a finding naming no criterion, is not
// one), ascending and joined by ":"; and the distinct category.severity
// pairs, most severe first and then in reviewresult.FindingCategories
// order, joined by ":". A findings value that would exceed the attribute
// bound keeps the leading pairs and ends with ":more". Both are "" without
// findings, so the attribute is omitted.
func reviewFindingAttributes(list []reviewresult.Finding) (string, string) {
	var criteria []int
	type pair struct{ severity, category int }
	var pairs []pair
	for _, f := range list {
		severity, category := slices.Index(reviewresult.FindingSeverities, f.Severity), slices.Index(reviewresult.FindingCategories, f.Category)
		if !f.Valid() || severity < 0 || category < 0 {
			continue
		}
		if f.Criterion > 0 && !slices.Contains(criteria, f.Criterion) {
			criteria = append(criteria, f.Criterion)
		}
		if p := (pair{severity, category}); !slices.Contains(pairs, p) {
			pairs = append(pairs, p)
		}
	}
	slices.Sort(criteria)
	slices.SortFunc(pairs, func(a, b pair) int {
		if a.severity != b.severity {
			return a.severity - b.severity
		}
		return a.category - b.category
	})
	indexes := make([]string, len(criteria))
	for i, c := range criteria {
		indexes[i] = strconv.Itoa(c)
	}
	const limit, more = 64, ":more"
	value := ""
	for i, p := range pairs {
		next := reviewresult.FindingCategories[p.category] + "." + reviewresult.FindingSeverities[p.severity]
		if value != "" {
			next = ":" + next
		}
		room := limit
		if i < len(pairs)-1 {
			room -= len(more)
		}
		if len(value)+len(next) > room {
			value += more
			break
		}
		value += next
	}
	return strings.Join(indexes, ":"), value
}

func (d *deriver) verdicts(stage string, rows []store.FlowVerdict, effects map[string][]store.FlowEffect, calls map[string][]store.FlowModelCall, next map[string]time.Time) {
	success := map[string]string{"verification": "passed", "review": "passed", "publication": "published", "merge": "merged"}[stage]
	for _, r := range rows {
		l := d.link(r.FlowLink)
		key := r.ID
		list := effects[r.ID]
		var first *time.Time
		if len(list) > 0 {
			first = &list[0].CreatedAt
		}
		if c := calls[r.ID]; len(c) > 0 && c[0].CreatedAt != nil && (first == nil || c[0].CreatedAt.Before(*first)) {
			first = c[0].CreatedAt
		}
		// A merge request stopped by a failed required check
		// (store.MergeJournal.RefuseMerge, issue #964) is inserted already
		// failed in one transaction: it was never queued, so it has no
		// queued interval. Emitting one would date it at the verdict's own
		// time, and a queued event that sorts after the terminal verdict
		// reopens the flow as in progress (issue #1299).
		// The infrastructure re-run record of a head (issue #1358) is
		// inserted failed the same way, but it ends nothing: the merge
		// resumes with the re-run, so it is a retried step, not a verdict.
		if stage == "merge" && r.State == "failed" && r.Reason == store.MergeRequiredCheckInfraRetry {
			d.emit(l, stage, "infra-retry", flowevent.KindRetried, r.Reason, r.CreatedAt, 0, 0, attrs("reason", r.Reason), key)
			continue
		}
		// The non-required stops of issue #1502 are inserted failed the
		// same way.
		if stage != "merge" || r.State != "failed" || (r.Reason != store.MergeRequiredCheckFailed && r.Reason != store.MergeNonRequiredCheckFailed && r.Reason != store.MergeNonRequiredCheckInfraFailure) {
			d.wait(l, stage, r.CreatedAt, first, r.State == "queued", key)
		}
		start := r.CreatedAt
		if first != nil {
			start = *first
			d.emit(l, stage, "claim", flowevent.KindStarted, "", start, 0, 0, nil, key)
		}
		d.effects(l, stage, list, key)
		end := lastEffect(list)
		for _, c := range calls[r.ID] {
			for _, t := range []*time.Time{c.CreatedAt, c.Finished} {
				if t != nil && t.After(end) {
					end = *t
				}
			}
		}
		if end.IsZero() || end.Before(r.CreatedAt) {
			end = r.CreatedAt
		}
		if t, ok := next[r.Candidate]; ok && r.State == success && t.After(end) {
			// The successor's creation is its queue start, so the bar never
			// reaches past the next stage's start, and the verdict can never
			// be later than this row's expiry. The claim lease is not a bound:
			// on a live journal it ended right after the effect
			// acknowledgements and cut every verification bar to a third of a
			// second, while the tests actually ran for about 50 s.
			limit := r.ExpiresAt
			if t.After(limit) {
				t = limit
			}
			if t.After(end) {
				end = t
			}
		}
		d.calls(l, stage, calls[r.ID], end, key)
		switch {
		case r.State == success:
			at := end
			if r.FinishedAt != nil {
				at = *r.FinishedAt
			} else if r.CommitTime != nil && r.CommitTime.After(at) {
				at = *r.CommitTime
			}
			d.emit(l, stage, "verdict", flowevent.KindCompleted, "", at, ms(at.Sub(start)), 0, attrs("effects", strconv.Itoa(len(list))), key)
		case r.State == "failed":
			kind := flowevent.KindStoppedSafely
			if verdictReasons[r.Reason] {
				kind = flowevent.KindFailed
			}
			// A verification refused as already satisfied (decision 0067,
			// issue #1100) is recorded as a refusal, but it names an
			// outcome rather than a defect of the work: the requested
			// behaviour already exists, so the flow stopped safely. Its id
			// keeps the refusal's kind: a read without the stop record (a
			// partial journal) derives it as failed, and the first complete
			// read revises that same event (Collector.Poll) instead of
			// publishing a second, contradictory verdict.
			idKind := kind
			if stage == "verification" && kind == flowevent.KindFailed && r.Decision == project.AlreadySatisfied {
				kind = flowevent.KindStoppedSafely
			}
			// A verification stop recorded since 0050 carries its own time
			// (the refusal comes after the pods ran and were cleaned up, well
			// after the last effect acknowledgement) and, for a decision
			// refusal, the enumerated decide reason. Rows without one keep
			// the last-effect time.
			if r.StoppedAt != nil && !r.StoppedAt.Before(start) {
				end = *r.StoppedAt
			} else if stage == "publication" || stage == "merge" {
				// An effect that reconciliation resolved after the claim settled
				// (see reconciled) does not move the verdict: the refusal came
				// at the claim's last live effect, not hours later when the
				// quarantine was resolved. This is also the time a read before
				// the reconciliation gives the same verdict id.
				if live := lastEffect(liveEffects(r, list)); live.After(r.CreatedAt) {
					end = live
				} else {
					end = r.CreatedAt
				}
			}
			// A review's request for changes carries its enumerated findings
			// (review_findings, issue #1504): the failed criterion indexes and
			// the category.severity pairs, never the reviewer's text.
			criteria, findings := reviewFindingAttributes(r.Findings)
			d.emitWithID(idKind, "verdict", l, stage, "verdict", kind, r.Reason, end, ms(end.Sub(start)), 0,
				attrs("reason", r.Reason, "decision", r.Decision, "effects", strconv.Itoa(len(list)), "criteria", criteria, "findings", findings), key)
			// An effect that was neither acknowledged nor sealed as not sent
			// blocks the release manager: the same predicate as
			// PublicationBlocked and MergeBlocked.
			for _, e := range list {
				if e.CompletedAt == nil && e.NotSentAt == nil && (stage == "publication" || stage == "merge") {
					d.emit(l, stage, e.Kind, flowevent.KindQuarantined, "unresolved-effect", end, 0, 0, attrs("reason", r.Reason), key, e.Kind)
					break
				}
			}
			if stage == "publication" || stage == "merge" {
				d.reconciled(l, stage, r, list, key)
			}
		case r.State == "claimed" && r.ClaimUntil != nil && r.ClaimUntil.Before(d.now):
			d.emit(l, stage, "lease", flowevent.KindBlocked, "lease-lapsed", *r.ClaimUntil, 0, 0, nil, key)
		}
		if r.Cleanup == "uncertain" {
			d.emit(l, stage, "cleanup", flowevent.KindQuarantined, "cleanup-uncertain", end, 0, 0, attrs("cleanup", r.Cleanup), key)
		}
	}
}

// reconciliationSettle mirrors the store's settle windows (publication and
// merge use the same one): reconciliation resolves an uncertain effect only once the claim ended this long
// ago, while a live acknowledgement or pre-send seal happens within (or right
// at the end of) the claim. A later resolution is therefore a read-only
// reconciliation, readable from the columns the console already reads.
const reconciliationSettle = 120 * time.Second

// liveEffects returns the effects of a failed publication or merge as they
// stood before reconciliation: a completion or not-sent seal recorded after
// the claim settled (the same predicate as reconciled) is left out.
func liveEffects(r store.FlowVerdict, effects []store.FlowEffect) []store.FlowEffect {
	if r.ClaimUntil == nil {
		return effects
	}
	settled := r.ClaimUntil.Add(reconciliationSettle)
	out := make([]store.FlowEffect, len(effects))
	for i, e := range effects {
		if e.CompletedAt != nil && e.CompletedAt.After(settled) {
			e.CompletedAt = nil
		}
		if e.NotSentAt != nil && e.NotSentAt.After(settled) {
			e.NotSentAt = nil
		}
		out[i] = e
	}
	return out
}

// reconciled emits <stage> / reconciled / completed or not-sent for each
// effect of a failed publication or merge that reconciliation resolved. Outcomes that
// keep the quarantine change no row, so they remain the quarantined event.
func (d *deriver) reconciled(l link, stage string, r store.FlowVerdict, effects []store.FlowEffect, key string) {
	if r.ClaimUntil == nil {
		return
	}
	settled := r.ClaimUntil.Add(reconciliationSettle)
	for _, e := range effects {
		var outcome string
		var at time.Time
		switch {
		case e.CompletedAt != nil && e.CompletedAt.After(settled):
			outcome, at = "completed", *e.CompletedAt
		case e.NotSentAt != nil && e.NotSentAt.After(settled):
			outcome, at = "not-sent", *e.NotSentAt
		default:
			continue
		}
		d.emit(l, stage, "reconciled", flowevent.KindProgressed, outcome, at, 0, 0, attrs("effect", e.Kind, "reason", r.Reason), key, "reconciled", e.Kind)
	}
}

// tools emits each finished generator tool run (a catalog Tekton pipeline the
// generator requested through the mailbox) as execution / tool-call /
// progressed with its duration and state. A failed build or test run is a
// result the generator reads, not a stage failure, so it stays progressed
// with status=failed; a run that errored, that was cancelled at its deadline
// (status=timeout, tool-timeout: the window may be too short for the
// platform, #1194) or that recovery abandoned is also degraded. A started run is still in flight and has no event yet. The
// journal records no tool kind, target or test counts (the summary is kept
// by digest only), so none are shown.
func (d *deriver) tools(l link, calls []store.FlowToolCall, key string) {
	for _, c := range calls {
		if c.FinishedAt == nil {
			continue
		}
		seq := strconv.Itoa(c.Sequence)
		a := attrs("sequence", seq, "status", c.State)
		d.emit(l, "execution", "tool-call", flowevent.KindProgressed, "", *c.FinishedAt, ms(c.FinishedAt.Sub(c.CreatedAt)), 0, a, key, "tool", seq)
		if c.State == "error" || c.State == "abandoned" || c.State == "timeout" {
			d.emit(l, "execution", "tool-call", flowevent.KindDegraded, "tool-"+c.State, *c.FinishedAt, 0, 0, a, key, "tool", seq, "degraded")
		}
	}
}

// externalReview emits the external review repair journal on the lane of
// the published candidate it repairs. A round starts when the release
// manager plans it, its child generation is derived by the orchestrator
// (the child's own generation, verification, review and republication are
// the child attempt's execution, verification, review and publication
// events), and it ends pushed (completed), expired or stopped
// (stopped-safely), or blocked once its deadline passed while still planned.
// Each sent reply and each resolution is one step; an outcome left unknown
// is degraded. Only round numbers, states, reply kinds and codes, and times
// are read, plus the opaque thread ID that keys each reply's event id (it is
// never emitted): never review items, thread content, comments or reply
// bodies.
func (d *deriver) externalReview(rounds []store.FlowReviewRound, replies []store.FlowReviewReply) {
	const stage = "external-review"
	for _, r := range rounds {
		l := d.link(r.FlowLink)
		key := r.ID
		round := strconv.Itoa(r.Round)
		d.emit(l, stage, "round", flowevent.KindStarted, "", r.CreatedAt, 0, 0, attrs("round", round), key)
		child := ""
		if r.ChildAttempt > 0 {
			child = strconv.Itoa(r.ChildAttempt)
		}
		if r.ChildCreatedAt != nil {
			d.emit(l, stage, "child", flowevent.KindProgressed, "", *r.ChildCreatedAt, 0, 0, attrs("round", round, "childAttempt", child), key)
		}
		a := attrs("round", round, "status", r.State, "childAttempt", child)
		switch {
		case r.State == "pushed" && r.FinishedAt != nil:
			d.emit(l, stage, "round", flowevent.KindCompleted, "", *r.FinishedAt, ms(r.FinishedAt.Sub(r.CreatedAt)), 0, a, key)
		case (r.State == "expired" || r.State == "stopped") && r.FinishedAt != nil:
			d.emit(l, stage, "round", flowevent.KindStoppedSafely, r.State, *r.FinishedAt, ms(r.FinishedAt.Sub(r.CreatedAt)), 0, a, key)
		case r.State == "planned" && r.DeadlineAt.Before(d.now):
			d.emit(l, stage, "round", flowevent.KindBlocked, "deadline-passed", r.DeadlineAt, 0, 0, a, key)
		}
	}
	for _, r := range replies {
		l := d.link(r.FlowLink)
		key := r.Publication
		thread := r.Thread
		if thread == "" {
			thread = r.CreatedAt.UTC().Format(time.RFC3339Nano)
		}
		round := ""
		if r.Round > 0 {
			round = strconv.Itoa(r.Round)
		}
		a := attrs("round", round, "reply", r.Kind, "reason", r.Code)
		switch {
		case r.State == "sent" && r.FinishedAt != nil:
			d.emit(l, stage, "reply", flowevent.KindProgressed, "", *r.FinishedAt, ms(r.FinishedAt.Sub(r.CreatedAt)), 0, a, key, "reply", thread)
		case r.State == "uncertain" && r.FinishedAt != nil:
			d.emit(l, stage, "reply", flowevent.KindDegraded, "reply-uncertain", *r.FinishedAt, 0, 0, a, key, "reply", thread)
		}
		if r.ResolveStartedAt == nil {
			continue
		}
		switch r.ResolveState {
		case "resolved":
			d.emit(l, stage, "resolve", flowevent.KindProgressed, "", *r.ResolveStartedAt, 0, 0, attrs("round", round), key, "resolve", thread)
		case "uncertain":
			d.emit(l, stage, "resolve", flowevent.KindDegraded, "resolve-uncertain", *r.ResolveStartedAt, 0, 0, attrs("round", round), key, "resolve", thread)
		}
	}
}
