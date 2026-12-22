package flowconsole

import (
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/nochange"
)

// The delivery funnel (issue #1341): where dispatched issues stop, how much
// each stop cost, and whether it stopped before generation started (early)
// or after (late). Every value is derived from the same retained events as
// the factory view, through the flow's own classification (classify): a
// fixed, closed set of stop classes, never model text. See
// docs/operations/flow-console.md (Delivery funnel).
//
// tools/evaluation/funnel_classes.json carries the same tables for the
// evaluation battery's reports; TestFunnelClassTableParity keeps them equal.

// FunnelVersion identifies the /api/funnel document.
const FunnelVersion = "ai-sdlc.flow-funnel/v1"

// Funnel stages, in flow order. A flow reached a stage once an event of its
// current cycle completed it: admitted (an admission decision or planning
// completed), probed (a criteria probe completed; optional, never inferred),
// generated (an execution candidate completed), verified, reviewed and
// merged (that stage's verdict completed) and delivered (the factory outcome
// delivered). Every stage but probed is also reached once a later one is.
const (
	FunnelAdmitted  = "admitted"
	FunnelProbed    = "probed"
	FunnelGenerated = "generated"
	FunnelVerified  = "verified"
	FunnelReviewed  = "reviewed"
	FunnelMerged    = "merged"
	FunnelDelivered = "delivered"
)

// FunnelStages lists the stages in order.
var FunnelStages = []string{FunnelAdmitted, FunnelProbed, FunnelGenerated, FunnelVerified, FunnelReviewed, FunnelMerged, FunnelDelivered}

// Stop phases. A stop is early when its station comes before generation
// (intake, admission, probe) or when it stopped the generation station
// before any generation of the flow's cycle started (not-started): no
// execution was claimed in a cycle that opened in the window (intake,
// admission or planning first), and the stop's own event shows no model
// call, exit code, worker exit, capture refusal or candidate. Otherwise
// late. A class whose phase is "either" takes the
// phase of each stop.
const (
	PhaseEarly  = "early"
	PhaseLate   = "late"
	PhaseEither = "either"
)

// Stop classes: a closed set. A failed flow (the factory outcome failed)
// falls in exactly one, an unmapped stop in other.
const (
	// StopAlreadySatisfied is resolved, not failed: the platform recorded an
	// explicit signal that the work was already done (see alreadySatisfied).
	StopAlreadySatisfied   = "already-satisfied"
	StopAdmissionRefused   = "admission-refused"
	StopProbeRefused       = "probe-refused"
	StopNotStarted         = "not-started"
	StopGenerationNoChange = "generation-no-change"
	// StopBaselineUnconfirmed is a generation-no-change stop whose baseline
	// tests pass at the source revision: unresolved (see
	// FunnelUnconfirmedNoChange).
	StopBaselineUnconfirmed = "baseline-passes-unconfirmed"
	StopGenerationStopped   = "generation-stopped"
	StopVerificationRefused = "verification-refused"
	StopRepairStopped       = "repair-stopped"
	StopReviewRejected      = "review-rejected"
	// StopReviewProviderStopped is a review that stopped without a verdict
	// because its model provider failed (issue #1650): a cause in
	// FunnelProviderStopCauses, never a rejection of the work.
	StopReviewProviderStopped = "review-provider-stopped"
	StopCriterionConflict     = "criterion-conflict"
	StopPublicationRefused    = "publication-refused"
	StopMergeRefused          = "merge-refused"
	StopQuarantined           = "quarantined"
	// StopRepositoryNotReady is an issue the intake holds because the
	// repository is not ready at its base revision (issue #1339): early,
	// before admission. A flow still held is counted as held, not stopped
	// (FactoryFunnel.Held); the class also names an intake stop whose cause
	// is repository-not-ready (a battery row that ended held).
	StopRepositoryNotReady = "repository-not-ready"
	StopOther              = "other"
)

// FunnelClass is one stop class: its phase (early, late or either) and
// whether a flow stopped there counts as resolved.
type FunnelClass struct {
	Class    string `json:"class"`
	Phase    string `json:"phase"`
	Resolved bool   `json:"resolved"`
}

// FunnelClasses is the class table, in report order.
var FunnelClasses = []FunnelClass{
	{StopAlreadySatisfied, PhaseEither, true},
	{StopAdmissionRefused, PhaseEarly, false},
	{StopProbeRefused, PhaseEarly, false},
	{StopNotStarted, PhaseEarly, false},
	{StopGenerationNoChange, PhaseLate, false},
	{StopBaselineUnconfirmed, PhaseLate, false},
	{StopGenerationStopped, PhaseLate, false},
	{StopVerificationRefused, PhaseLate, false},
	{StopRepairStopped, PhaseLate, false},
	{StopReviewRejected, PhaseLate, false},
	{StopReviewProviderStopped, PhaseLate, false},
	{StopCriterionConflict, PhaseLate, false},
	{StopPublicationRefused, PhaseLate, false},
	{StopMergeRefused, PhaseLate, false},
	{StopQuarantined, PhaseEither, false},
	{StopRepositoryNotReady, PhaseEarly, false},
	{StopOther, PhaseEither, false},
}

// FunnelEarlyStations are the stations before generation: a stop there is
// always early.
var FunnelEarlyStations = []string{"intake", "admission", "probe"}

// funnelAfterGeneration are the stations that act on a generated candidate.
var funnelAfterGeneration = []string{"verification", "repair", "review", "publication", "external-review", "merge"}

// Explicit already-satisfied signals. A stop is resolved only when the
// platform recorded that the requirement is met: FunnelSatisfiedCauses at
// FunnelSatisfiedStations, a stop whose cause names it at a station that
// decides it. Today that is only the verification decision
// already-satisfied (issue #1100; the candidate only added tests that
// already pass on the base code), which the verifier records only on the
// independent reviewer's explicit confirmation (issue #1337): an
// unconfirmed one is recorded as the "no-failing-test" refusal, an
// unresolved verification-refused stop. The same string at any other station
// (review, admission, publication, repair, generation) is no signal. A
// criteria probe (issue #1337) joins by adding its station to the table,
// without a schema change.
var (
	FunnelSatisfiedCauses   = []string{"already-satisfied"}
	FunnelSatisfiedStations = []string{"verification"}
)

// FunnelProviderStopCauses are the review stop causes a model provider caused
// (issue #1650): the review reasons of migration 0092 that name a provider
// failure (store.ReviewModelStopReasons, as the generation's model-<stop>
// diagnostic). Such a stop is review-provider-stopped, not review-rejected,
// so a provider outage does not read as reviewer rejections in the factory
// yield or the evaluation battery's classes.
var FunnelProviderStopCauses = []string{"model-provider", "model-provider-rate-limited", "model-provider-request-too-large"}

// FunnelAuthorDecisions are the admission decisions that stop a flow until
// its author edits the issue (issue #1356): needs-clarification (missing or
// unobservable criteria, a readiness refusal, or a scope-fit refusal
// scope-out-of-bounds) and requires-decomposition (too many criteria, or the
// scope-fit refusal needs-split). The admission controller posts the
// feedback comment and does nothing more until a new revision arrives, so
// such a decision ends the flow as an early, unresolved admission-refused
// stop (classify): it counts in earlyStops and in the rates' denominators.
// The author can resume it: a new revision that admission accepts starts a
// new cycle. needs-human is not one of them: it waits for a person the
// installation names (an authorized actor or a security review), so the flow
// stays in progress, blocked. The console reads only the decision, never the
// reason codes (admission_feedback is not in its grants).
var FunnelAuthorDecisions = []string{"needs-clarification", "requires-decomposition"}

// FunnelUnconfirmedNoChange are the no-change diagnostics (event attribute
// noChange, issue #1331) of a generation-no-change stop that fall in the
// unresolved class baseline-passes-unconfirmed. nochange.BaselineTestsPass
// says the existing baseline tests pass at the source revision; it does not
// show that the requirement is met, and a new feature the existing tests do
// not exercise looks the same. So it is never resolved: it stays a late stop
// of its own, visible for an operator to review. A future explicit operator
// confirmation could promote it; nothing does today.
var FunnelUnconfirmedNoChange = []string{nochange.BaselineTestsPass}

// AttributeNoChange is the no-change diagnostic's cause on a
// generation-no-change stop (issue #1331).
const AttributeNoChange = "noChange"

// funnelClassOf maps a failed flow's deciding stop to its class and phase:
// its factory category, station and cause, the no-change cause its event
// carries ("" when none) and whether generation started in its cycle before
// it. A station after generation (verification to merge, and repair) acts
// on a generated candidate, so generation started there even when the
// window no longer retains its execution. Pure, so the whole table is
// testable.
func funnelClassOf(category, station, cause, noChange string, generationStarted bool) (class, phase string) {
	if contains(funnelAfterGeneration, station) {
		generationStarted = true
	}
	phase = PhaseLate
	if contains(FunnelEarlyStations, station) || !generationStarted {
		phase = PhaseEarly
	}
	switch {
	case category == CategoryQuarantined:
		return StopQuarantined, phase
	case category == CategoryUnclassified:
		return StopOther, phase
	case contains(FunnelSatisfiedCauses, cause) && contains(FunnelSatisfiedStations, station):
		return StopAlreadySatisfied, phase
	}
	switch {
	case station == "intake" && cause == StopRepositoryNotReady:
		return StopRepositoryNotReady, phase
	}
	switch station {
	case "intake", "admission":
		return StopAdmissionRefused, phase
	case "probe":
		return StopProbeRefused, phase
	case "generation":
		if !generationStarted {
			return StopNotStarted, phase
		}
	}
	switch station {
	case "generation":
		if cause == candidate.GenerationNoChangeStage && contains(FunnelUnconfirmedNoChange, noChange) {
			return StopBaselineUnconfirmed, phase
		}
		if cause == candidate.GenerationNoChangeStage {
			return StopGenerationNoChange, phase
		}
		return StopGenerationStopped, phase
	case "verification":
		return StopVerificationRefused, phase
	case "repair":
		return StopRepairStopped, phase
	case "review":
		if cause == "criterion-conflict" {
			return StopCriterionConflict, phase
		}
		if contains(FunnelProviderStopCauses, cause) {
			return StopReviewProviderStopped, phase
		}
		return StopReviewRejected, phase
	case "publication":
		return StopPublicationRefused, phase
	case "external-review", "merge":
		return StopMergeRefused, phase
	}
	return StopOther, phase
}

func contains(list []string, value string) bool {
	for _, v := range list {
		if v == value {
			return true
		}
	}
	return false
}

// FactoryFlowFunnel is one flow seen by the funnel: when it was dispatched
// (the first event of its current cycle), the furthest stage it Reached
// ("" before admission), whether a criteria probe completed (Probed), and, once decided, its stop Class and Phase (failed
// flows only), whether it counts as Resolved (delivered or
// already-satisfied), its Detail (the no-change cause of a
// generation-no-change stop, when recorded) and its CostMs: the wall time
// from dispatch to the event that decided it.
type FactoryFlowFunnel struct {
	Dispatched time.Time `json:"dispatched"`
	// Held is set on a flow in progress that the intake holds because the
	// repository is not ready (Class repository-not-ready, Phase early,
	// Detail the hold's cause): a hold, not a stop.
	Held     bool   `json:"held,omitempty"`
	Reached  string `json:"reached,omitempty"`
	Probed   bool   `json:"probed,omitempty"`
	Class    string `json:"class,omitempty"`
	Phase    string `json:"phase,omitempty"`
	Resolved bool   `json:"resolved,omitempty"`
	Detail   string `json:"detail,omitempty"`
	CostMs   *int64 `json:"costMs,omitempty"`

	// WaitingForLane is set on a flow in progress that admission accepted
	// while the intake holds it for another issue's repository lane (issue
	// #1355): admitted, waiting for the lane. It is no stop and no class.
	WaitingForLane bool `json:"waitingForLane,omitempty"`
}

// funnelCycle is the flow's current dispatch up to the event that decided
// it, without admission labels or outer-loop events. It starts after the
// newest merge completed before that event (a reopened issue), or at the
// newest admission decision (a revision dispatched again, for example after
// an earlier attempt stopped), together with the intake events right
// before it; whichever is newer. An earlier attempt's start, stages and
// cost never count for the new dispatch.
func funnelCycle(f FactoryFlow, lane []flowevent.Event) []flowevent.Event {
	from := 0
	for i, e := range lane {
		if e.Time.After(f.Decided.Time) {
			break
		}
		switch {
		case e.ID != f.Decided.ID && verdictCompleted(e, "merge"):
			from = i + 1
		case e.Stage == "admission" && e.Step == "decision" && !heldDispatch(lane, from, i):
			start := i
			for start > from && lane[start-1].Stage == "intake" {
				start--
			}
			if start > from {
				from = start
			}
		}
	}
	var out []flowevent.Event
	for _, e := range lane[from:] {
		if f.Outcome != OutcomeInProgress && e.Time.After(f.Decided.Time) {
			break
		}
		if label(e) || outerStage(e.Stage) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// heldDispatch reports an admission decision (lane[i]) of the revision the
// intake recorded for dispatch once a hold ended (issue #1355): only intake
// events, among them a hold, lie between it and an earlier accepted
// decision of the same cycle (the held issue's admission-only revision). It
// continues that cycle, so the issue is dispatched once, when it was first
// recorded, and its wait for the lane counts in its cost.
func heldDispatch(lane []flowevent.Event, from, i int) bool {
	held := false
	for j := i - 1; j >= from; j-- {
		e := lane[j]
		switch {
		case label(e):
		case intakeHold(e):
			held = true
		case e.Stage == "intake":
		case e.Stage == "admission" && e.Step == "decision":
			return held && e.Kind == flowevent.KindCompleted
		default:
			return false
		}
	}
	return false
}

// startedBy reports a deciding stop whose own event shows that generation
// ran, even when its claim fell out of the retained window: model calls,
// an exit code, a worker exit diagnostic, a capture refusal or a candidate.
func startedBy(e *flowevent.Event) bool {
	if e == nil || e.Stage != "execution" {
		return false
	}
	if n, err := strconv.Atoi(e.Attributes["modelCalls"]); err == nil && n > 0 {
		return true
	}
	if _, ok := candidate.CaptureRefusalOf(e.Attributes["reason"]); ok {
		return true
	}
	return e.Attributes["exitCode"] != "" || strings.HasPrefix(e.Diagnostic, "worker-exit-") || e.Step == "candidate" ||
		e.Diagnostic == candidate.GenerationNoChangeStage || e.Diagnostic == "repair-no-change"
}

// claimedSinceMerge reports that the deciding stop's own work item started
// generation at or before the stop, anywhere since the newest merge before
// it: a newer admission decision that opened a new cycle between its claim
// and its stop does not make the stop early.
func claimedSinceMerge(f FactoryFlow, lane []flowevent.Event, decided *flowevent.Event) bool {
	if decided == nil || decided.WorkItem == "" {
		return false
	}
	started := false
	for _, e := range lane {
		if e.Time.After(f.Decided.Time) {
			break
		}
		switch {
		case e.ID == f.Decided.ID:
			return started
		case verdictCompleted(e, "merge"):
			started = false
		case e.WorkItem == decided.WorkItem && generationStart(e):
			started = true
		}
	}
	return started
}

// dispatchStart reports an event that can open a dispatch: intake,
// admission or planning. A cycle whose first retained event is anything
// else began before the window, so it is never inferred early.
func dispatchStart(e flowevent.Event) bool {
	return e.Stage == "intake" || e.Stage == "admission" || e.Stage == "planning"
}

// generationStart reports an event that shows generation started: an
// execution claimed, progressing or completed.
func generationStart(e flowevent.Event) bool {
	return e.Stage == "execution" && (e.Kind == flowevent.KindStarted || e.Kind == flowevent.KindProgressed || e.Kind == flowevent.KindCompleted)
}

// flowFunnel derives one classified flow's funnel view from its lane's
// events, sorted by Sort.
func flowFunnel(f FactoryFlow, lane []flowevent.Event) FactoryFlowFunnel {
	cycle := funnelCycle(f, lane)
	out := FactoryFlowFunnel{Dispatched: f.First}
	if len(cycle) > 0 {
		out.Dispatched = cycle[0].Time
	}
	reached := map[string]bool{}
	// A cycle whose first retained event is not intake, admission or
	// planning started before the window: generation may have run.
	started, past := len(cycle) > 0 && !dispatchStart(cycle[0]), false
	var decided *flowevent.Event
	for i := range cycle {
		e := &cycle[i]
		if !past && generationStart(*e) {
			// Generation started before the deciding event (or is it).
			started = true
		}
		if e.ID == f.Decided.ID {
			decided, past = e, true
		}
		switch {
		case (e.Stage == "admission" && e.Step == "decision" || e.Stage == "planning") && e.Kind == flowevent.KindCompleted:
			reached[FunnelAdmitted] = true
		case e.Stage == "probe" && e.Kind == flowevent.KindCompleted:
			reached[FunnelProbed] = true
		case e.Stage == "execution" && e.Step == "candidate" && e.Kind == flowevent.KindCompleted:
			reached[FunnelGenerated] = true
		case verdictCompleted(*e, "verification"):
			reached[FunnelVerified] = true
		case verdictCompleted(*e, "review"):
			reached[FunnelReviewed] = true
		case verdictCompleted(*e, "merge"):
			reached[FunnelMerged] = true
		}
	}
	if f.Outcome == OutcomeDelivered {
		reached[FunnelDelivered], reached[FunnelMerged] = true, true
	}
	// Every stage but probed is reached once a later one is (a probe that
	// completed also shows the flow was admitted).
	out.Probed = reached[FunnelProbed]
	later := false
	for i := len(FunnelStages) - 1; i >= 0; i-- {
		s := FunnelStages[i]
		if later && s != FunnelProbed {
			reached[s] = true
		}
		later = later || reached[s]
	}
	for _, s := range FunnelStages {
		if reached[s] {
			out.Reached = s
		}
	}
	if f.Outcome == OutcomeInProgress {
		if cause, ok := readinessHeld(cycle); ok {
			out.Held, out.Class, out.Phase, out.Detail = true, StopRepositoryNotReady, PhaseEarly, cause
		} else if waitingForLane(cycle) {
			out.WaitingForLane, out.Reached = true, maxReached(out.Reached, FunnelAdmitted)
		}
		return out
	}
	cost := ms(f.Decided.Time.Sub(out.Dispatched))
	if cost < 0 {
		cost = 0
	}
	out.CostMs = &cost
	if f.Outcome == OutcomeDelivered {
		out.Resolved = true
		return out
	}
	noChange := ""
	if decided != nil && f.Cause == candidate.GenerationNoChangeStage {
		if v := decided.Attributes[AttributeNoChange]; nochange.KnownCause(v) {
			noChange = v
		}
	}
	out.Class, out.Phase = funnelClassOf(f.Category, f.Station, f.Cause, noChange, started || startedBy(decided) || claimedSinceMerge(f, lane, decided))
	out.Resolved = out.Class == StopAlreadySatisfied
	out.Detail = noChange
	return out
}

// readinessHeld reports a cycle whose newest event is an active readiness
// hold at intake (step held, waiting, diagnostic repository-not-ready) and
// the hold's cause (its reason attribute, "" when unknown).
func readinessHeld(cycle []flowevent.Event) (string, bool) {
	if len(cycle) == 0 {
		return "", false
	}
	e := cycle[len(cycle)-1]
	if !intakeHold(e) || e.Kind != flowevent.KindWaiting || e.Diagnostic != StopRepositoryNotReady {
		return "", false
	}
	return e.Attributes["reason"], true
}

// waitingForLane reports a cycle whose newest event is an active lane hold
// at intake of an issue admission accepted (DiagnosticAdmittedWaitingForLane,
// issue #1355).
func waitingForLane(cycle []flowevent.Event) bool {
	if len(cycle) == 0 {
		return false
	}
	e := cycle[len(cycle)-1]
	return intakeHold(e) && e.Kind == flowevent.KindWaiting && e.Diagnostic == DiagnosticAdmittedWaitingForLane
}

// maxReached is the further of two funnel stages ("" is before every one).
func maxReached(a, b string) string {
	for i := len(FunnelStages) - 1; i >= 0; i-- {
		if FunnelStages[i] == a || FunnelStages[i] == b {
			return FunnelStages[i]
		}
	}
	return ""
}

// FactoryFunnel is the funnel over a set of flows: the flows dispatched in
// the window and how they ended. Rate = (Delivered + AlreadySatisfied) /
// Dispatched and DecidedRate the same over Decided (Dispatched minus
// InProgress); EarlyShare = EarlyStops / (EarlyStops + LateStops), over the
// stops that are not resolved. Rates are null when their denominator is
// zero. Stages count the flows that reached each stage; Stops lists every
// class of FunnelClasses, in order, also when its count is zero.
type FactoryFunnel struct {
	Repository       string `json:"repository,omitempty"`
	Dispatched       int    `json:"dispatched"`
	Delivered        int    `json:"delivered"`
	AlreadySatisfied int    `json:"alreadySatisfied"`
	Stopped          int    `json:"stopped"`
	InProgress       int    `json:"inProgress"`
	// Held counts the flows in progress that the intake holds because the
	// repository is not ready (issue #1339); they are part of InProgress
	// and of the repository-not-ready class's Held, never of a class's
	// Count or of the stops.
	Held        int                 `json:"held"`
	Decided     int                 `json:"decided"`
	Rate        *float64            `json:"rate"`
	DecidedRate *float64            `json:"decidedRate"`
	EarlyStops  int                 `json:"earlyStops"`
	LateStops   int                 `json:"lateStops"`
	EarlyShare  *float64            `json:"earlyShare"`
	EarlyCostMs int64               `json:"earlyCostMs"`
	LateCostMs  int64               `json:"lateCostMs"`
	Stages      []FunnelStageCount  `json:"stages"`
	Stops       []FunnelStopSummary `json:"stops"`

	// WaitingForLane counts the flows in progress admission accepted while
	// the intake holds them for another issue's lane (issue #1355):
	// admitted, waiting for the lane. They are part of InProgress. It is
	// omitted when zero, so documents without such flows are unchanged.
	WaitingForLane int `json:"waitingForLane,omitempty"`
}

// FunnelStageCount is how many flows reached one stage.
type FunnelStageCount struct {
	Stage   string `json:"stage"`
	Reached int    `json:"reached"`
}

// FunnelStopSummary is one stop class over the window: its count, split
// early and late, the total and nearest-rank p50 and p90 of its time cost
// (null without stops), and its causes (the factory cause, and the no-change
// cause as detail), most frequent first.
type FunnelStopSummary struct {
	Class    string `json:"class"`
	Phase    string `json:"phase"`
	Resolved bool   `json:"resolved"`
	// Count, Early and Late count stopped (or resolved) flows only, so the
	// unresolved classes' counts sum to FactoryFunnel.Stopped. Held counts
	// the flows in progress the intake holds in this class (today only
	// repository-not-ready, issue #1339); their causes are listed in Causes
	// too, so Causes sum to Count plus Held.
	Held        int           `json:"held"`
	Count       int           `json:"count"`
	Early       int           `json:"early"`
	Late        int           `json:"late"`
	CostTotalMs int64         `json:"costTotalMs"`
	CostP50Ms   *int64        `json:"costP50Ms"`
	CostP90Ms   *int64        `json:"costP90Ms"`
	Causes      []FunnelCause `json:"causes"`
}

// FunnelCause is one cause of a stop class.
type FunnelCause struct {
	Cause  string `json:"cause"`
	Detail string `json:"detail,omitempty"`
	Count  int    `json:"count"`
}

// FactoryFunnels is /api/factory's funnel: every retained flow, in total and
// per repository (sorted; flows without a repository count only in Total).
type FactoryFunnels struct {
	Total        FactoryFunnel   `json:"total"`
	Repositories []FactoryFunnel `json:"repositories"`
}

// FunnelFilter selects the flows of a funnel: of one repository (all when
// empty), dispatched at or after From and before To (unbounded when nil).
type FunnelFilter struct {
	Repository string     `json:"repository,omitempty"`
	From       *time.Time `json:"from,omitempty"`
	To         *time.Time `json:"to,omitempty"`
}

func (w FunnelFilter) admits(f FactoryFlow) bool {
	if f.Funnel == nil || (w.Repository != "" && f.Repository != w.Repository) {
		return false
	}
	at := f.Funnel.Dispatched
	return (w.From == nil || !at.Before(*w.From)) && (w.To == nil || at.Before(*w.To))
}

// FunnelDocument is the /api/funnel body: the funnel of the retained flows
// the filter admits, with the window of every retained event.
type FunnelDocument struct {
	Version string        `json:"version"`
	Window  FactoryWindow `json:"window"`
	Filter  FunnelFilter  `json:"filter"`
	Funnel  FactoryFunnel `json:"funnel"`
}

// funnelOf aggregates flows whose funnel view is set.
func funnelOf(repository string, flows []FactoryFlow) FactoryFunnel {
	out := FactoryFunnel{Repository: repository, Stages: make([]FunnelStageCount, len(FunnelStages)), Stops: make([]FunnelStopSummary, len(FunnelClasses))}
	stageIndex := map[string]int{}
	for i, s := range FunnelStages {
		out.Stages[i].Stage = s
		stageIndex[s] = i
	}
	classIndex := map[string]int{}
	for i, c := range FunnelClasses {
		out.Stops[i] = FunnelStopSummary{Class: c.Class, Phase: c.Phase, Resolved: c.Resolved, Causes: []FunnelCause{}}
		classIndex[c.Class] = i
	}
	costs := make([][]int64, len(FunnelClasses))
	causes := make([]map[FunnelCause]int, len(FunnelClasses))
	for _, f := range flows {
		v := f.Funnel
		if v == nil {
			continue
		}
		out.Dispatched++
		if n, ok := stageIndex[v.Reached]; ok {
			// Reached is the furthest stage: every earlier one was reached
			// too, except the optional probe, which counts only when it ran.
			for i := 0; i <= n; i++ {
				if FunnelStages[i] != FunnelProbed {
					out.Stages[i].Reached++
				}
			}
		}
		if v.Probed {
			out.Stages[stageIndex[FunnelProbed]].Reached++
		}
		switch f.Outcome {
		case OutcomeInProgress:
			out.InProgress++
			if v.WaitingForLane {
				out.WaitingForLane++
			}
			if i, ok := classIndex[v.Class]; ok && v.Held {
				out.Held++
				out.Stops[i].Held++
				if causes[i] == nil {
					causes[i] = map[FunnelCause]int{}
				}
				causes[i][FunnelCause{Cause: StopRepositoryNotReady, Detail: v.Detail}]++
			}
			continue
		case OutcomeDelivered:
			out.Delivered++
			continue
		}
		i, ok := classIndex[v.Class]
		if !ok {
			i = classIndex[StopOther]
		}
		s := &out.Stops[i]
		s.Count++
		cost := int64(0)
		if v.CostMs != nil {
			cost = *v.CostMs
		}
		s.CostTotalMs += cost
		costs[i] = append(costs[i], cost)
		if causes[i] == nil {
			causes[i] = map[FunnelCause]int{}
		}
		causes[i][FunnelCause{Cause: f.Cause, Detail: v.Detail}]++
		early := v.Phase == PhaseEarly
		if early {
			s.Early++
		} else {
			s.Late++
		}
		if v.Resolved {
			out.AlreadySatisfied++
			continue
		}
		out.Stopped++
		if early {
			out.EarlyStops++
			out.EarlyCostMs += cost
		} else {
			out.LateStops++
			out.LateCostMs += cost
		}
	}
	for i := range out.Stops {
		out.Stops[i].CostP50Ms, out.Stops[i].CostP90Ms = percentile(costs[i], 0.5), percentile(costs[i], 0.9)
		for c, n := range causes[i] {
			c.Count = n
			out.Stops[i].Causes = append(out.Stops[i].Causes, c)
		}
		list := out.Stops[i].Causes
		sort.Slice(list, func(a, b int) bool {
			if list[a].Count != list[b].Count {
				return list[a].Count > list[b].Count
			}
			if list[a].Cause != list[b].Cause {
				return list[a].Cause < list[b].Cause
			}
			return list[a].Detail < list[b].Detail
		})
	}
	out.Decided = out.Dispatched - out.InProgress
	out.Rate = rate(out.Delivered+out.AlreadySatisfied, out.Dispatched)
	out.DecidedRate = rate(out.Delivered+out.AlreadySatisfied, out.Decided)
	out.EarlyShare = rate(out.EarlyStops, out.EarlyStops+out.LateStops)
	return out
}

// funnels is /api/factory's funnel over flows, in total and per repository.
func funnels(flows []FactoryFlow) FactoryFunnels {
	byRepository := map[string][]FactoryFlow{}
	for _, f := range flows {
		if f.Repository != "" {
			byRepository[f.Repository] = append(byRepository[f.Repository], f)
		}
	}
	names := make([]string, 0, len(byRepository))
	for name := range byRepository {
		names = append(names, name)
	}
	sort.Strings(names)
	out := FactoryFunnels{Total: funnelOf("", flows), Repositories: make([]FactoryFunnel, 0, len(names))}
	for _, name := range names {
		out.Repositories = append(out.Repositories, funnelOf(name, byRepository[name]))
	}
	return out
}

// withFunnel sets each flow's funnel view from its lane's events.
func withFunnel(flows []FactoryFlow, byLane map[string][]flowevent.Event) {
	for i := range flows {
		v := flowFunnel(flows[i], byLane[flows[i].Lane])
		flows[i].Funnel = &v
	}
}

// Funnel computes the /api/funnel document over events (any order), read at
// now: the flows the filter admits, classified as in the factory view.
func Funnel(events []flowevent.Event, status Status, now time.Time, filter FunnelFilter) FunnelDocument {
	now = now.UTC()
	list := append([]flowevent.Event(nil), events...)
	flowevent.Sort(list)
	doc := FunnelDocument{Version: FunnelVersion, Filter: filter,
		Window: FactoryWindow{Now: now, Events: len(list), Source: status.Source, Span: status.Window, Truncated: status.Truncated}}
	if len(list) > 0 {
		from, to := list[0].Time, list[len(list)-1].Time
		doc.Window.From, doc.Window.To = &from, &to
		if to.After(now) {
			doc.Window.Now = to
		}
	}
	byLane := map[string][]flowevent.Event{}
	var lanes []string
	for _, e := range list {
		k := e.Lane()
		if byLane[k] == nil {
			lanes = append(lanes, k)
		}
		byLane[k] = append(byLane[k], e)
	}
	sort.Strings(lanes)
	flows := make([]FactoryFlow, 0, len(lanes))
	for _, k := range lanes {
		flows = append(flows, classify(k, byLane[k]))
	}
	withFunnel(flows, byLane)
	admitted := flows[:0]
	for _, f := range flows {
		if filter.admits(f) {
			admitted = append(admitted, f)
		}
	}
	doc.Funnel = funnelOf(filter.Repository, admitted)
	return doc
}
