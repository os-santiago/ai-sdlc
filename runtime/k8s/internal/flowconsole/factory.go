package flowconsole

import (
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/nochange"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewresult"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/steptrace"
)

// FactoryVersion identifies the /api/factory document.
const FactoryVersion = "ai-sdlc.flow-factory/v1"

// Bounds of one factory document. Counts and rates always cover every
// retained event; only the listed items are bounded (newest first).
const (
	MaxFactoryFlows      = 1000
	MaxFactoryIncidents  = 500
	MaxFactoryDeliveries = 1000
	maxFactoryBuckets    = 400
)

// Stations of the factory, in flow order. Each groups contract stages:
// planning belongs to admission (the work item admission creates), the
// verification repair decisions and the start of every repair child belong
// to repair, and execution is generation.
var Stations = []string{"intake", "admission", "generation", "verification", "review", "publication", "external-review", "repair", "merge"}

// Flow outcomes.
const (
	OutcomeDelivered  = "delivered"
	OutcomeInProgress = "in-progress"
	OutcomeFailed     = "failed"
)

// Production states of a delivered flow (FactoryFlow.Production, issue
// #1580): where its merge stands in the outer loop. A delivered flow is
// merged; only ProductionDelivered says the change reached production.
const (
	// ProductionDelivered: every planned module of the newest delivery run
	// reached production-verified.
	ProductionDelivered = "delivered-to-production"
	// ProductionInProgress: the delivery has not reached production and has
	// not stopped: no run shown yet, a run under way or blocked (a hold, an
	// approval, a quarantine), a superseded run waiting for its carrier, or
	// an unknown module plan.
	ProductionInProgress = "delivery-in-progress"
	// ProductionStopped: a module of the newest run stopped after the merge
	// (a failed or stopped-safely verdict, or an ended rollback): the change
	// is not in production, and the stop raises an andon incident.
	ProductionStopped = "delivery-stopped"
)

// Categories besides <station>-refused and <station>-stopped.
const (
	CategoryDelivered    = "delivered"
	CategoryInProgress   = "in-progress"
	CategoryQuarantined  = "quarantined"
	CategoryUnclassified = "unclassified"
)

// CauseNotRecorded is the cause of a verification refusal whose event does
// not carry the decide reason (attribute decision): the journal recorded only
// reason=comparison-failed.
const CauseNotRecorded = "reason-not-recorded"

// CauseUnknown is the cause of a stop whose event names no reason.
const CauseUnknown = "unknown"

// FactoryDocument is the /api/factory body: the flow console's events seen
// as a factory. Every figure is derived from the retained events (the
// window); nothing is estimated. See docs/operations/flow-console.md
// (Factory view) for the definitions.
type FactoryDocument struct {
	Version    string             `json:"version"`
	Window     FactoryWindow      `json:"window"`
	Yield      FactoryYield       `json:"yield"`
	Failures   []FactoryFailure   `json:"failures"`
	Flows      []FactoryFlow      `json:"flows"`
	Stations   []FactoryStation   `json:"stations"`
	Bottleneck *FactoryBottleneck `json:"bottleneck,omitempty"`
	Lots       FactoryLots        `json:"lots"`
	Incidents  FactoryIncidents   `json:"incidents"`
	// DORA are the delivery figures after the merge (outer loop).
	DORA FactoryDORA `json:"dora"`
	// OuterLoop says whether the flows' progress bars count the delivery
	// milestones after merged (DeriveOptions.OuterLoop).
	OuterLoop bool `json:"outerLoop"`
	// ProductionURL is the console's configured production address, shown
	// as a link once a flow reaches production. Empty when not configured.
	ProductionURL string `json:"productionUrl,omitempty"`
	// Funnel is the delivery funnel of every retained flow, in total and per
	// repository (issue #1341; see funnel.go).
	Funnel FactoryFunnels `json:"funnel"`
	// Engine totals every flow's attempt engine self-reports (issue
	// #1670): unauthenticated, marked selfReported, never a decision input.
	Engine FactoryEngineTotals `json:"engine"`
}

// FactoryFlowDocument is the /api/factory?lane=<lane> body: one flow, with
// the window of its lane's retained events.
type FactoryFlowDocument struct {
	Version       string        `json:"version"`
	Window        FactoryWindow `json:"window"`
	OuterLoop     bool          `json:"outerLoop"`
	ProductionURL string        `json:"productionUrl,omitempty"`
	Flow          FactoryFlow   `json:"flow"`
}

// FactoryWindow is what the figures cover: the retained events from From
// to To, read at Now. Source is the event source and Span the journal
// window it reads (work started within it), when known.
type FactoryWindow struct {
	From      *time.Time `json:"from,omitempty"`
	To        *time.Time `json:"to,omitempty"`
	Now       time.Time  `json:"now"`
	Events    int        `json:"events"`
	Source    string     `json:"source,omitempty"`
	Span      string     `json:"span,omitempty"`
	Truncated bool       `json:"truncated,omitempty"`
}

// FactoryYield counts flows by outcome. Rates are fractions in [0, 1] and
// null when their denominator is zero:
//   - SuccessRate = Delivered / Terminal (Terminal = Delivered + Failed;
//     flows in progress are in neither);
//   - FirstPassYield = FirstPass / Terminal, FirstPass being delivered flows
//     without any repair child;
//   - RepairRecovery = RepairedDelivered / RepairedTerminal, over terminal
//     flows that had at least one repair child (verification, review or
//     external review repair).
//
// Delivered counts merges. With the outer loop, InProduction,
// DeliveryInProgress and DeliveryStopped split the delivered flows by
// their production state (FactoryFlow.Production; they add up to
// Delivered); without it they are zero.
type FactoryYield struct {
	Flows             int      `json:"flows"`
	Delivered         int      `json:"delivered"`
	Failed            int      `json:"failed"`
	InProgress        int      `json:"inProgress"`
	Blocked           int      `json:"blocked"`
	Terminal          int      `json:"terminal"`
	FirstPass         int      `json:"firstPass"`
	RepairedTerminal  int      `json:"repairedTerminal"`
	RepairedDelivered int      `json:"repairedDelivered"`
	SuccessRate       *float64 `json:"successRate"`
	FirstPassYield    *float64 `json:"firstPassYield"`
	RepairRecovery    *float64 `json:"repairRecovery"`
	// The delivered flows by production state (outer loop only).
	InProduction       int `json:"inProduction"`
	DeliveryInProgress int `json:"deliveryInProgress"`
	DeliveryStopped    int `json:"deliveryStopped"`
}

// FactoryFailure is one group of failed flows: same category and cause.
type FactoryFailure struct {
	Category string `json:"category"`
	Station  string `json:"station"`
	Cause    string `json:"cause"`
	Count    int    `json:"count"`
}

// FactoryNoChange is why an initial generation ended without proposing a
// change: a cause from a fixed set (nochange.Causes), its bounded counts in
// attribute form (nochange.Counts.Attribute) and their one-line reading. It
// holds enumerated values and integers only, never model text.
type FactoryNoChange struct {
	Cause   string `json:"cause"`
	Counts  string `json:"counts"`
	Summary string `json:"summary"`
}

// FactoryReviewFindings is what a review's request for changes found, in
// enumerated form only (issue #1504): the failed acceptance criterion
// indexes (1 for the first criterion) and each distinct category and
// severity, from the closed sets of reviewresult. The reviewer's text stays
// in the verifier's private feedback; nothing here comes from it except
// these values. More says the review recorded further pairs than the event
// attribute could hold.
type FactoryReviewFindings struct {
	Criteria []int            `json:"criteria"`
	Findings []FactoryFinding `json:"findings"`
	More     bool             `json:"more,omitempty"`
}

// FactoryFinding is one category and severity of a review's findings.
type FactoryFinding struct {
	Category string `json:"category"`
	Severity string `json:"severity"`
}

// FactoryCause is a station and the cause it recorded.
type FactoryCause struct {
	Station string `json:"station"`
	Cause   string `json:"cause"`
}

// FactoryEvent identifies the event that decided a flow's outcome (or, for a
// flow in progress, its newest event), with only its contract fields.
type FactoryEvent struct {
	ID         string    `json:"id"`
	Time       time.Time `json:"time"`
	Stage      string    `json:"stage"`
	Step       string    `json:"step,omitempty"`
	Kind       string    `json:"kind"`
	Diagnostic string    `json:"diagnostic,omitempty"`
	Attempt    int       `json:"attempt,omitempty"`
}

// FactoryFlow is one work item seen end to end: a repository#issue lane
// (flowevent.Event.Lane) across its work items, attempts and repair
// children. Station is the origin of a failure, the current station of a
// flow in progress, or merge. Trigger is the refusal a failed repair was
// repairing. State says where a flow in progress is: queued, working or
// blocked (a lapsed lease, a passed deadline or a person needed). A
// quarantine that nothing resolved ends a flow as failed, category
// quarantined, unless another work item of the flow is still running.
type FactoryFlow struct {
	Lane          string        `json:"lane"`
	Repository    string        `json:"repository,omitempty"`
	Issue         int           `json:"issue,omitempty"`
	Outcome       string        `json:"outcome"`
	Category      string        `json:"category"`
	Station       string        `json:"station"`
	Cause         string        `json:"cause,omitempty"`
	Trigger       *FactoryCause `json:"trigger,omitempty"`
	State         string        `json:"state,omitempty"`
	Attempts      int           `json:"attempts"`
	Repaired      bool          `json:"repaired,omitempty"`
	RepairOrigins []string      `json:"repairOrigins,omitempty"`
	Interruptions int           `json:"interruptions,omitempty"`
	Path          []string      `json:"path"`
	Decided       FactoryEvent  `json:"decided"`
	First         time.Time     `json:"first"`
	Last          time.Time     `json:"last"`
	LeadTimeMs    *int64        `json:"leadTimeMs,omitempty"`
	// Milestones and Progress are the flow's progress bar from issue to
	// production (see Milestones).
	Milestones []FactoryMilestone `json:"milestones"`
	Progress   FactoryProgress    `json:"progress"`
	// Production is a delivered flow's production state with the outer
	// loop: ProductionDelivered, ProductionInProgress or ProductionStopped.
	// Absent for a flow not delivered (not merged) or without the outer
	// loop. Outcome delivered keeps meaning merged.
	Production string `json:"production,omitempty"`
	// Modules is each module's state in the newest delivery run (outer
	// loop only).
	Modules []FactoryModule `json:"modules,omitempty"`
	// Funnel is the flow seen by the delivery funnel: dispatch time,
	// furthest stage reached, stop class, phase and time cost.
	Funnel *FactoryFlowFunnel `json:"funnel,omitempty"`
	// NoChange is the operator-only no-change diagnostic of a flow that
	// failed as generation-no-change, when the stop recorded one (issue
	// #1331).
	NoChange *FactoryNoChange `json:"noChange,omitempty"`
	// ReviewFindings is the enumerated findings of the request for changes
	// that refused a flow at review, when the review recorded any (issue
	// #1504).
	ReviewFindings *FactoryReviewFindings `json:"reviewFindings,omitempty"`
	// Engine is each attempt's engine self-report, in attempt order, when
	// any carries one (issue #1670; engine.go). Every entry is marked
	// selfReported: shown for evaluation, never a classification input.
	Engine []FactoryEngine `json:"engine,omitempty"`

	// block is the event that blocks a flow in progress (State blocked).
	block *flowevent.Event
	// mergedItem is the work item of the merge that delivered the flow.
	mergedItem string
}

// FactoryStation is one station's figures over the window. Durations are
// milliseconds; percentiles are nearest-rank and null without samples.
//   - Completed: units the station finished (see the definitions);
//   - Refused and Stopped: failed and stopped-safely terminal events;
//   - WIP: flows in progress whose current station this is;
//   - Queue: finished waits from queued to claim (attribute waitedMs, else
//     the queued and claim events of the same work item, attempt and stage;
//     a wait that ended in a stop without a claim lasts until the stop);
//     Waiting counts waits still open in flows in progress, and
//     QueueTotalMs includes their whole age; StaleWaiting flags those older
//     than the stale-wait threshold. An open wait of a work item that a
//     newer one replaced ends when it was replaced;
//   - Processing: claim to terminal event of the same run, cut at a lapsed
//     lease or other block inside it. Not measured where the station makes
//     decisions without a run (intake, admission, repair) or where its span
//     is mostly waiting (an external review round): Measured is false.
//   - Work: generative when the station holds a generative step of the event
//     contract (flowevent.GenerativeSteps), otherwise automated.
type FactoryStation struct {
	Station           string `json:"station"`
	Work              string `json:"work"`
	Measured          bool   `json:"measured"`
	Completed         int    `json:"completed"`
	Refused           int    `json:"refused"`
	Stopped           int    `json:"stopped"`
	WIP               int    `json:"wip"`
	Waits             int    `json:"waits"`
	Waiting           int    `json:"waiting"`
	StaleWaiting      int    `json:"staleWaiting"`
	QueueP50Ms        *int64 `json:"queueP50Ms"`
	QueueP90Ms        *int64 `json:"queueP90Ms"`
	QueueTotalMs      int64  `json:"queueTotalMs"`
	Runs              int    `json:"runs"`
	ProcessingP50Ms   *int64 `json:"processingP50Ms"`
	ProcessingP90Ms   *int64 `json:"processingP90Ms"`
	ProcessingTotalMs int64  `json:"processingTotalMs"`
}

// FactoryBottleneck names the station with the largest share of the
// window's queue plus processing time (Metric load-share), or, when no
// station has any, the largest WIP (Metric wip).
type FactoryBottleneck struct {
	Station string  `json:"station"`
	Metric  string  `json:"metric"`
	Share   float64 `json:"share,omitempty"`
	LoadMs  int64   `json:"loadMs,omitempty"`
	WIP     int     `json:"wip"`
	// StaleWaiting flags the station's open waits past the stale-wait
	// threshold.
	StaleWaiting int `json:"staleWaiting,omitempty"`
}

// FactoryLots are the deliveries (merge verdicts completed) per bucket of
// one hour (window up to 48 h) or one day, and each delivery's lead time:
// from the first event of its flow (after the flow's previous delivery, for
// an issue delivered again) to the merge.
type FactoryLots struct {
	Bucket     string            `json:"bucket"`
	Buckets    []FactoryBucket   `json:"buckets"`
	Deliveries []FactoryDelivery `json:"deliveries"`
	Count      int               `json:"count"`
	LeadP50Ms  *int64            `json:"leadP50Ms"`
	LeadP90Ms  *int64            `json:"leadP90Ms"`
}

// FactoryBucket is one lot.
type FactoryBucket struct {
	Start time.Time `json:"start"`
	Count int       `json:"count"`
}

// FactoryDelivery is one merge.
type FactoryDelivery struct {
	ID         string    `json:"id"`
	Lane       string    `json:"lane"`
	Issue      int       `json:"issue,omitempty"`
	Time       time.Time `json:"time"`
	LeadTimeMs int64     `json:"leadTimeMs"`
	Attempt    int       `json:"attempt,omitempty"`
}

// FactoryIncidents are the andon signals: events of an abnormal situation.
// An incident is resolved once a later event of the same flow shows work
// moving again (started, progressed or completed outside intake and
// admission labels) or a retained merge of the flow came at or after it;
// Open counts the others. Items list open incidents first, newest first
// within each group, then the bound applies; Total and Open are not bounded.
// Blocked lists the delivery modules a quarantine holds (no new claim until
// an operator clears it), by repository and module, and is absent when none
// is held; it is not bounded by the item list.
type FactoryIncidents struct {
	Total   int                    `json:"total"`
	Open    int                    `json:"open"`
	Items   []FactoryIncident      `json:"items"`
	Blocked []FactoryBlockedModule `json:"blocked,omitempty"`
	// AwaitingApproval lists the delivery runs held before their production
	// patch for an operator's approval (the optional approval gate), by
	// repository and module, from their open awaiting-approval incidents;
	// absent when none waits. Lead time keeps counting while a run waits.
	AwaitingApproval []FactoryBlockedModule `json:"awaitingApproval,omitempty"`
}

// FactoryBlockedModule is one delivery module a quarantine holds: since the
// newest quarantine of the module that no clear, later claim or later
// production verification followed, which Incident names.
type FactoryBlockedModule struct {
	Repository string    `json:"repository"`
	Module     string    `json:"module"`
	Since      time.Time `json:"since"`
	Incident   string    `json:"incident"`
	Lane       string    `json:"lane"`
	Issue      int       `json:"issue,omitempty"`
}

// FactoryIncident is one andon signal.
type FactoryIncident struct {
	ID         string     `json:"id"`
	Time       time.Time  `json:"time"`
	Lane       string     `json:"lane"`
	Issue      int        `json:"issue,omitempty"`
	Attempt    int        `json:"attempt,omitempty"`
	Station    string     `json:"station"`
	Kind       string     `json:"kind"`
	Diagnostic string     `json:"diagnostic"`
	Resolved   bool       `json:"resolved"`
	ResolvedAt *time.Time `json:"resolvedAt,omitempty"`
	// Module is the delivery module of an outer-loop incident.
	Module string `json:"module,omitempty"`
	// Blocking marks a delivery quarantine that holds its module: the
	// delivery controller claims no run of the module until an operator
	// clears it (docs/operations/delivery-controller.md#quarantine-hold).
	Blocking bool `json:"blocking,omitempty"`
	// Drill marks an incident of the run of an operator's failure drill
	// (same module, revision and run) whose rollback did not fail: the
	// injected drill failure itself
	// (docs/operations/delivery-controller.md#failure-drill).
	Drill bool `json:"drill,omitempty"`
	// DrillRollbackFailed marks an incident of a failure drill whose run
	// ended quarantined (rollback-uncertain, recovery-failed, or recovered
	// as uncertain): a real production incident found by the drill, never
	// labelled as injected.
	DrillRollbackFailed bool `json:"drillRollbackFailed,omitempty"`
	// DeliveryStop marks a delivery stopped after the merge (issue #1580):
	// a module's failed or stopped-safely outer verdict other than
	// superseded, one per attempt, so the merged change is not in
	// production. It is resolved only by the contract retry that restarts it
	// (retryAfter), a strictly later merge of the flow, or a passed
	// production verification of the same module (on any flow) whose
	// attempt started after the stop, which carries the change.
	DeliveryStop bool `json:"deliveryStop,omitempty"`
}

// stationOf maps an event to its station. A child attempt's start
// (execution/attempt/retried) is repair when the attempt is a repair child.
func stationOf(e flowevent.Event, repairChild bool) string {
	switch e.Stage {
	case "intake":
		return "intake"
	case "admission", "planning":
		return "admission"
	case "execution":
		if e.Step == "attempt" && e.Kind == flowevent.KindRetried && repairChild {
			return "repair"
		}
		return "generation"
	case "verification", "review":
		// A repair decision on a refusal (a review one names a spent repair
		// budget, issue #1876) is the repair station's.
		if e.Step == "repair" {
			return "repair"
		}
		return e.Stage
	}
	return e.Stage
}

// nextStation is where a flow goes after a station completes a unit.
var nextStation = map[string]string{"intake": "admission", "admission": "generation", "generation": "verification", "verification": "review",
	"review": "publication", "publication": "merge", "external-review": "merge", "merge": "merge"}

// runStations measure processing time: their runs have a claim and a
// terminal event (stages execution, verification, review, publication, merge).
var runStations = map[string]bool{"generation": true, "verification": true, "review": true, "publication": true, "merge": true}

// terminalSteps are the steps whose failed or stopped-safely event ends a
// station's unit of work. A failed or stopped-safely event of any other step
// cannot be attributed to a known cause and classifies a flow unclassified.
var terminalSteps = map[string]bool{"verdict": true, "stop": true, "round": true, "repair": true, "decision": true, "superseded": true}

// label reports admission steps that only label a rejection after the work
// ended (see admissions in derive.go): never a stop or a start.
func label(e flowevent.Event) bool {
	return e.Stage == "admission" && (e.Step == "issue-closed" || e.Step == "after-issue-closed" || e.Step == "after-work-stopped")
}

func stopKind(kind string) bool {
	return kind == flowevent.KindFailed || kind == flowevent.KindStoppedSafely
}

// awaitingAuthor reports an admission decision that waits for the issue's
// author to edit it (FunnelAuthorDecisions, issue #1356): recorded blocked,
// it ends a flow as a refusal (see classify), not as a block.
func awaitingAuthor(e flowevent.Event) bool {
	return e.Stage == "admission" && e.Step == "decision" && e.Kind == flowevent.KindBlocked && contains(FunnelAuthorDecisions, e.Diagnostic)
}

// workStop reports a stop of the flow's work (generation and later), not of
// intake, admission or planning.
func workStop(e *flowevent.Event) bool {
	return e != nil && e.Stage != "intake" && e.Stage != "admission" && e.Stage != "planning"
}

// start reports an event that starts or resumes work of a flow: a queued,
// claimed or retried stage, an accepted admission, a planned work item, a
// forwarded repair, or an external review round or child.
func start(e flowevent.Event) bool {
	switch {
	case label(e) || e.Stage == "intake" || outerStage(e.Stage):
		return false
	case e.Kind == flowevent.KindWaiting:
		return e.Diagnostic != "stale-wait"
	case e.Kind == flowevent.KindStarted || e.Kind == flowevent.KindRetried:
		return true
	case e.Stage == "admission" && e.Kind == flowevent.KindCompleted:
		return true
	case e.Stage == "planning" && e.Kind == flowevent.KindCompleted:
		return true
	case e.Stage == "verification" && e.Step == "repair" && e.Kind == flowevent.KindProgressed:
		return true
	case e.Stage == "external-review" && (e.Step == "child" || e.Step == "round") && (e.Kind == flowevent.KindStarted || e.Kind == flowevent.KindProgressed):
		return true
	}
	return false
}

// moving reports an event that shows a flow's work moving: it resolves an
// earlier incident of the flow.
func moving(e flowevent.Event) bool {
	if label(e) || e.Stage == "intake" {
		return false
	}
	switch e.Kind {
	case flowevent.KindStarted, flowevent.KindProgressed, flowevent.KindCompleted:
		return true
	}
	return false
}

// cause names what an event recorded as the reason of a stop, never more.
func cause(e flowevent.Event) string {
	// A verification refusal names its decision; so does the one stopped
	// safely because the work was already satisfied (issue #1100).
	if e.Stage == "verification" && e.Step == "verdict" && (e.Kind == flowevent.KindFailed || e.Kind == flowevent.KindStoppedSafely) {
		if d := e.Attributes["decision"]; d != "" && flowevent.IsName(d) {
			return d
		}
		if e.Diagnostic == "comparison-failed" {
			return CauseNotRecorded
		}
	}
	for _, c := range []string{e.Diagnostic, e.Attributes["reason"], e.Attributes["status"]} {
		if c != "" && flowevent.IsName(c) {
			return c
		}
	}
	return CauseUnknown
}

// drillEvent reports an outer-loop event of an operator's failure drill: the
// drill step, the production-verify verdict it failed, or a rollback event
// answering it (attribute reason drill-smoke-failed).
func drillEvent(e flowevent.Event) bool {
	return outerStage(e.Stage) && (e.Step == OuterStepDrill || e.Diagnostic == DiagnosticDrillSmokeFailed || e.Attributes["reason"] == DiagnosticDrillSmokeFailed)
}

// andon reports the abnormal situations listed as incidents: quarantines,
// blocks (a lapsed lease, a passed deadline, a person needed), uncertain
// stops, failed, abandoned or timed-out tool runs, uncertain forge replies and
// resolutions, stale queue waits, model server errors and uncertain model
// calls. A named capture stop (#984) that used to read as uncertain stays an
// incident when it is not an expected outcome (andonCaptureStops).
func andon(e flowevent.Event) bool {
	d := e.Diagnostic
	// An operator's failure drill is an andon signal by design: the
	// injected failure is visible (and labelled) until its rollback starts.
	if outerStage(e.Stage) && e.Step == OuterStepDrill {
		return true
	}
	switch e.Kind {
	case flowevent.KindQuarantined, flowevent.KindBlocked:
		// A decision awaiting the author stays an incident too (issue
		// #1356): the console cannot see whether admission feedback reached
		// the author (it may be off, or its send uncertain), so the operator
		// keeps the alert until work moves again.
		return true
	case flowevent.KindStoppedSafely:
		return strings.Contains(d, "uncertain") || (e.Stage == "execution" && andonCaptureStops[d])
	case flowevent.KindWaiting:
		return d == "stale-wait"
	case flowevent.KindDegraded:
		switch d {
		case "tool-error", "tool-abandoned", "tool-timeout", "reply-uncertain", "resolve-uncertain", "model-call-uncertain", "model-call-ambiguous":
			return true
		}
		return strings.HasPrefix(d, "model-status-5")
	}
	return false
}

// andonCaptureStops are the capture refusals that point at a fault rather
// than an expected outcome or a verdict on the work: a panic, a failed or
// refused capture transaction, an undecodable prepared input or export, and
// refused current authority. No change, an unchanged repair, the work's own
// refusals, a lapsed claim, a timeout, a cancellation and a lifecycle
// refusal are not incidents.
var andonCaptureStops = map[string]bool{
	candidate.CaptureStopReason(candidate.RefusalInternal):      true,
	candidate.CaptureStopReason(candidate.RefusalStore):         true,
	candidate.CaptureStopReason(candidate.RefusalPreparedInput): true,
	candidate.CaptureStopReason(candidate.RefusalProofPhase):    true,
	candidate.CaptureStopReason(candidate.RefusalBundle):        true,
}

func runKey(e flowevent.Event) string {
	return e.WorkItem + "/" + strconv.Itoa(e.Attempt) + "/" + e.Stage
}

func ref(e flowevent.Event) FactoryEvent {
	return FactoryEvent{ID: e.ID, Time: e.Time, Stage: e.Stage, Step: e.Step, Kind: e.Kind, Diagnostic: e.Diagnostic, Attempt: e.Attempt}
}

// percentile is nearest-rank: the ceil(q*n)-th smallest value.
func percentile(values []int64, q float64) *int64 {
	if len(values) == 0 {
		return nil
	}
	v := append([]int64(nil), values...)
	sort.Slice(v, func(i, j int) bool { return v[i] < v[j] })
	i := int(math.Ceil(q*float64(len(v)))) - 1
	if i < 0 {
		i = 0
	}
	if i > len(v)-1 {
		i = len(v) - 1
	}
	out := v[i]
	return &out
}

func rate(n, d int) *float64 {
	if d == 0 {
		return nil
	}
	r := float64(n) / float64(d)
	return &r
}

// laneContext holds what classification needs across a lane: the attempts
// that are repair children and their origin.
type laneContext struct {
	children map[string]string // workItem/attempt -> repair origin
}

func newLaneContext(events []flowevent.Event) laneContext {
	c := laneContext{children: map[string]string{}}
	for _, e := range events {
		if e.Stage == "external-review" && e.Step == "child" {
			if n, err := strconv.Atoi(e.Attributes["childAttempt"]); err == nil && n > 0 {
				c.children[e.WorkItem+"/"+strconv.Itoa(n)] = "external-review"
			}
		}
	}
	for _, e := range events {
		if e.Stage == "execution" && e.Step == "attempt" && e.Kind == flowevent.KindRetried {
			if r := e.Attributes["repair"]; r != "" {
				c.children[e.WorkItem+"/"+strconv.Itoa(e.Attempt)] = r
			}
		}
	}
	return c
}

func (c laneContext) child(e flowevent.Event) (string, bool) {
	origin, ok := c.children[e.WorkItem+"/"+strconv.Itoa(e.Attempt)]
	return origin, ok
}

func (c laneContext) station(e flowevent.Event) string {
	_, ok := c.child(e)
	return stationOf(e, ok)
}

type position struct {
	station, state string
	at             time.Time
	event          *flowevent.Event // the event that put the work item there
}

// birth reports the event at which a work item is known to exist and to be
// the flow's newest: a start (its planning event, or a queued, claimed or
// retried stage of its work). A stop,
// quarantine or any other event is never a birth, so a work item whose only
// retained event is its late stop (history truncated by the hub) never looks
// newer than the work item that replaced it.
func birth(e flowevent.Event) bool {
	return e.WorkItem != "" && start(e)
}

// classify decides one flow from its lane's events, sorted by Sort.
func classify(lane string, events []flowevent.Event) FactoryFlow {
	ctx := newLaneContext(events)
	f := FactoryFlow{Lane: lane, First: events[0].Time, Last: events[len(events)-1].Time}
	var delivered, stop, trigger, quarantine *flowevent.Event
	// laneBlock is the newest block no later work or stop resolved; it
	// matters for a block of the lane itself (a person needed at
	// admission), as a work item's own block is also its position's state.
	// Late events of a replaced work item never reach it.
	var laneBlock *flowevent.Event
	open := map[string]bool{}       // work items with work running
	superseded := map[string]bool{} // work items a newer work item replaced
	born := map[string]bool{}       // work items seen at their birth
	// interrupts reports a stop or quarantine that cannot end the flow: of a
	// work item never seen born while another one was, or a decision without
	// a work item (admission) while work runs. A replaced work item's stop or
	// quarantine never gets here: its late events are skipped below.
	interrupts := func(item string) bool {
		if item == "" {
			return len(open) > 0
		}
		return !born[item] && len(born) > 0
	}
	positions := map[string]position{} // work item ("" for intake and admission) -> where it is
	origins := map[string]bool{}
	var pathAt time.Time
	for i := range events {
		e := &events[i]
		if e.Repository != "" {
			f.Repository = e.Repository
		}
		if e.Issue > 0 {
			f.Issue = e.Issue
		}
		if e.Attempt > f.Attempts && !outerStage(e.Stage) {
			f.Attempts = e.Attempt
		}
		if label(*e) || outerStage(e.Stage) {
			// The outer loop follows a delivery and never decides one
			// (delivered keeps meaning merged): only the progress bar
			// reads its events.
			continue
		}
		station := ctx.station(*e)
		switch n := len(f.Path); {
		case n > 0 && station == "repair" && f.Path[n-1] == "generation" && pathAt.Equal(e.Time):
			// A repair child's start and its first queue share one instant:
			// the repair comes first.
			f.Path[n-1] = "repair"
			f.Path = append(f.Path, "generation")
		case n == 0 || f.Path[n-1] != station:
			f.Path, pathAt = append(f.Path, station), e.Time
		}
		if origin, ok := ctx.child(*e); ok && e.Stage == "execution" {
			f.Repaired, origins[origin] = true, true
		}
		if birth(*e) && !born[e.WorkItem] {
			// A newer work item of the flow replaces the older ones (a new
			// revision admitted again): an older one whose stop never
			// arrives no longer counts as running.
			born[e.WorkItem] = true
			for item := range born {
				if item != e.WorkItem {
					delete(open, item)
					superseded[item] = true
				}
			}
		}
		if superseded[e.WorkItem] && !(e.Stage == "merge" && e.Step == "verdict" && e.Kind == flowevent.KindCompleted) {
			// A late event of a replaced work item neither resumes, blocks
			// nor ends the flow; its stop is an interruption.
			if stopKind(e.Kind) {
				f.Interruptions++
			}
			continue
		}
		if quarantine != nil && moving(*e) && !e.Time.Before(quarantine.Time) {
			quarantine = nil
		}
		if laneBlock != nil && (moving(*e) || stopKind(e.Kind)) && e.Time.After(laneBlock.Time) {
			laneBlock = nil
		}
		switch {
		case start(*e):
			if delivered != nil && e.Stage != "merge" {
				// Work started again after a delivery (a reopened issue).
				delivered = nil
			}
			if stop != nil {
				f.Interruptions++
				stop, trigger = nil, nil
			}
			if e.Stage != "admission" && e.Stage != "planning" && e.WorkItem != "" {
				open[e.WorkItem] = true
			}
		case e.Stage == "merge" && e.Step == "verdict" && e.Kind == flowevent.KindCompleted:
			delivered, stop, trigger = e, nil, nil
			delete(open, e.WorkItem)
		case stopKind(e.Kind) || (awaitingAuthor(*e) && delivered == nil && !interrupts(e.WorkItem) && !workStop(stop)):
			// A decision awaiting the author ends the flow like a refusal
			// (issue #1356), unless work still runs (it then blocks the
			// flow, below), the flow was delivered (a merged issue's later
			// revision, as before) or a work stop already ended the cycle:
			// that late stop keeps the flow, its class and its cost, as a
			// rejection after stopped work does (after-work-stopped in
			// derive.go), so a later edit never turns it into an early stop.
			if delivered != nil && e.Stage == "admission" {
				// A refused revision after a delivery (labels excepted
				// above): the issue was reopened and its new work refused.
				delivered = nil
			}
			delete(open, e.WorkItem)
			if interrupts(e.WorkItem) {
				// A newer or running work item carries the flow on: this stop
				// interrupted the flow but did not end it.
				f.Interruptions++
				break
			}
			if (e.Stage == "verification" || e.Stage == "review") && e.Step == "repair" && stop != nil && stop.Stage == e.Stage && stop.Step == "verdict" {
				trigger = stop
			} else if stop != nil {
				f.Interruptions++
				trigger = nil
			}
			stop = e
		case e.Kind == flowevent.KindQuarantined:
			// Like a stop, a quarantine of a replaced work item, or while
			// another work item runs, does not end the flow.
			if !interrupts(e.WorkItem) {
				quarantine = e
			}
		case e.Kind == flowevent.KindBlocked:
			if stop != nil && awaitingAuthor(*stop) && e.Stage == "admission" && e.Step == "decision" {
				// A newer revision's decision replaces the author stop it
				// answers (for example needs-human after an edit): the flow
				// now waits on that decision (issue #1356). Only an author
				// stop: a work stop is never replaced by a block.
				stop, trigger = nil, nil
			}
			laneBlock = e
		}
		// Where the work item is now.
		p := positions[e.WorkItem]
		switch {
		case e.Kind == flowevent.KindWaiting && e.Diagnostic != "stale-wait":
			p = position{station, "queued", e.Time, e}
		case e.Kind == flowevent.KindStarted || e.Kind == flowevent.KindRetried:
			p = position{station, "working", e.Time, e}
		case e.Kind == flowevent.KindProgressed && station == "repair":
			p = position{"repair", "queued", e.Time, e}
		case e.Kind == flowevent.KindProgressed:
			p = position{station, "working", e.Time, e}
		case e.Stage == "planning" && e.Kind == flowevent.KindCompleted && e.Attributes["status"] == "blocked":
			// A work item planned as blocked (waiting for a person, or for a
			// dependency that failed) is blocked before generation until its
			// work starts.
			p = position{nextStation[station], "blocked", e.Time, e}
		case e.Kind == flowevent.KindCompleted:
			p = position{nextStation[station], "queued", e.Time, e}
		case e.Kind == flowevent.KindBlocked || e.Kind == flowevent.KindQuarantined:
			p = position{station, "blocked", e.Time, e}
		case stopKind(e.Kind):
			p = position{station, "stopped", e.Time, e}
		default:
			continue
		}
		positions[e.WorkItem] = p
	}
	for o := range origins {
		f.RepairOrigins = append(f.RepairOrigins, o)
	}
	sort.Strings(f.RepairOrigins)
	switch {
	case delivered != nil:
		f.Outcome, f.Category, f.Station, f.Decided = OutcomeDelivered, CategoryDelivered, "merge", ref(*delivered)
		f.mergedItem = delivered.WorkItem
	case quarantine != nil:
		f.Outcome, f.Category, f.Station, f.Cause, f.Decided = OutcomeFailed, CategoryQuarantined, ctx.station(*quarantine), cause(*quarantine), ref(*quarantine)
		if stop != nil {
			f.Trigger = &FactoryCause{Station: ctx.station(*stop), Cause: cause(*stop)}
		}
	case stop != nil:
		f.Outcome, f.Decided = OutcomeFailed, ref(*stop)
		f.Station, f.Cause = ctx.station(*stop), cause(*stop)
		switch {
		case !terminalSteps[stop.Step]:
			f.Category, f.Cause = CategoryUnclassified, CauseUnknown
		case stop.Kind == flowevent.KindFailed || awaitingAuthor(*stop):
			// A decision awaiting the author is an admission refusal
			// (admission-refused, cause the decision; issue #1356).
			f.Category = f.Station + "-refused"
		default:
			f.Category = f.Station + "-stopped"
		}
		if trigger != nil {
			f.Trigger = &FactoryCause{Station: ctx.station(*trigger), Cause: cause(*trigger)}
		}
	default:
		// The newest event of the flow's own (v2) stages: an outer-loop
		// event never stands for a flow in progress.
		last := events[len(events)-1]
		for i := len(events) - 1; i >= 0; i-- {
			if !outerStage(events[i].Stage) {
				last = events[i]
				break
			}
		}
		f.Outcome, f.Category, f.Decided = OutcomeInProgress, CategoryInProgress, ref(last)
		// The newest running work item, else intake and admission, else the
		// newest other work item; ties keep the first work item in key
		// order, so the same history always gives the same station.
		items := make([]string, 0, len(positions))
		for item := range positions {
			items = append(items, item)
		}
		sort.Strings(items)
		var p position
		found := false
		for _, item := range items {
			if q := positions[item]; open[item] && (!found || q.at.After(p.at)) {
				p, found = q, true
			}
		}
		if !found {
			p = positions[""]
			for _, item := range items {
				if q := positions[item]; item != "" && q.at.After(p.at) && q.state != "stopped" {
					p = q
				}
			}
		}
		if p.station == "" {
			p = position{"admission", "queued", f.Last, nil}
		}
		if p.state == "stopped" {
			p.state = "queued"
		}
		f.Station, f.State = p.station, p.state
		if p.state == "blocked" {
			f.block = p.event
		}
		if laneBlock != nil {
			f.State, f.block = "blocked", laneBlock
		}
	}
	return f
}

// Milestones of a flow from issue to production, in order: the progress
// bar. Each is reached only by a retained flow event:
//   - issue-received: the first intake event of the flow's current cycle;
//   - admitted: the admission decision completed that admitted the lineage
//     head (the newest one before it was planned);
//   - generating: an execution started (claim) of the lineage head;
//   - verified, reviewed, pr-published, merged: the verdict completed of
//     verification, review, publication and merge (merged is also the
//     flow's own delivery, the merge that decided it);
//   - built, released, deployed, production-verified: an event completed of
//     the outer-loop stages build, release, deploy and production-verify
//     (flow-event v3, owned by delivery-controller), counted only with
//     DeriveOptions.OuterLoop; without it they are not-configured.
//
// The lineage head is the flow's newest work item and its newest attempt:
// after a repair or another attempt, the milestones from verified on count
// only that attempt's events (and the external review, merge and outer-loop
// events that came after it started), so they return to pending.
const (
	MilestoneIssueReceived      = "issue-received"
	MilestoneAdmitted           = "admitted"
	MilestoneGenerating         = "generating"
	MilestoneVerified           = "verified"
	MilestoneReviewed           = "reviewed"
	MilestonePRPublished        = "pr-published"
	MilestoneMerged             = "merged"
	MilestoneBuilt              = "built"
	MilestoneReleased           = "released"
	MilestoneDeployed           = "deployed"
	MilestoneProductionVerified = "production-verified"
)

// Milestones lists every milestone in order.
var Milestones = []string{MilestoneIssueReceived, MilestoneAdmitted, MilestoneGenerating, MilestoneVerified, MilestoneReviewed,
	MilestonePRPublished, MilestoneMerged, MilestoneBuilt, MilestoneReleased, MilestoneDeployed, MilestoneProductionVerified}

// InnerMilestones counts the milestones up to merged: the bar's length
// without the outer loop.
const InnerMilestones = 7

// Milestone states. Failed and stopped (a refusal and a stop without a
// verdict) mark where a terminal flow ended, with its cause; a flow in
// progress is never failed or stopped. Current is the milestone the flow
// works towards; blocked is a current milestone that needs a person or whose
// lease lapsed.
const (
	MilestoneReached       = "reached"
	MilestoneCurrent       = "current"
	MilestoneBlocked       = "blocked"
	MilestoneFailed        = "failed"
	MilestoneStopped       = "stopped"
	MilestonePending       = "pending"
	MilestoneNotConfigured = "not-configured"
)

// Stages of the outer loop (flow-event v3, owned by delivery-controller).
// The v2 contract does not carry them yet; once their events arrive, kind
// completed reaches the milestone and failed or stopped-safely stops there.
const (
	StageBuild            = "build"
	StageRelease          = "release"
	StageDeploy           = "deploy"
	StageProductionVerify = "production-verify"
)

// ComponentDeliveryController owns the outer-loop stages: an outer-stage
// event from any other component is ignored.
const ComponentDeliveryController = "delivery-controller"

// Outer-loop vocabulary (flow-event v3, delivery-controller; see
// docs/operations/flow-console.md, Progress bar). Every outer event carries
// the attributes module and revision (the merge commit, which names the
// delivery run). Only step verdict (completed or failed) reaches or stops a
// milestone; step rollback is a rollback of the deploy (diagnostic
// rolled-back or rollback-uncertain once it ended); stopped-safely with
// diagnostic superseded ends a run a newer revision replaced.
const (
	OuterStepVerdict            = "verdict"
	OuterStepPlan               = "plan"
	OuterStepPipeline           = "pipeline"
	OuterStepRollback           = "rollback"
	DiagnosticRolledBack        = "rolled-back"
	DiagnosticRollbackUncertain = "rollback-uncertain"
	DiagnosticSuperseded        = "superseded"
	AttributeModule             = "module"
	AttributeRevision           = "revision"
	AttributeRun                = "run"
	AttributeModules            = "modules"
	AttributeModuleCount        = "moduleCount"
	// AttributeTrace is a captured candidate's step trace counts.
	AttributeTrace = "trace"
	// DiagnosticPlanUnknown marks the outer loop of a run whose run-start
	// event (its module plan) is missing or invalid.
	DiagnosticPlanUnknown = "module-plan-unknown"
)

// FactoryModule is one module's state in the flow's newest delivery run:
// where it is (Milestone) and how (State: reached once it reached
// production-verified, else current, blocked, failed or stopped), with the
// diagnostic of a block or stop and the time of its newest deciding event.
type FactoryModule struct {
	Module     string     `json:"module"`
	State      string     `json:"state"`
	Milestone  string     `json:"milestone"`
	Diagnostic string     `json:"diagnostic,omitempty"`
	At         *time.Time `json:"at,omitempty"`
}

// moduleRun is one module's progress through the outer stages of a run.
type moduleRun struct {
	name       string
	reached    map[int]*flowevent.Event
	state      string // "", or blocked, failed or stopped at pos
	pos        int
	diag       string
	at         time.Time
	attempt    int
	newest     int  // the highest attempt of the module's events so far
	superseded bool // a newer revision replaced the run
}

// position is where the module is: its block or stop, else its first
// unreached outer milestone (len(Milestones) once it reached every one).
func (r *moduleRun) position() int {
	if r.state != "" {
		return r.pos
	}
	n := InnerMilestones
	for r.reached[n] != nil {
		n++
	}
	return n
}

// runModule follows one module's events of a run, in order.
func runModule(name string, events []*flowevent.Event) *moduleRun {
	r := newModuleRun(name)
	for _, e := range events {
		r.step(e)
	}
	return r
}

// newModuleRun is a module's run before any of its events.
func newModuleRun(name string) *moduleRun {
	return &moduleRun{name: name, reached: map[int]*flowevent.Event{}}
}

// step applies the module's next event of the run. The progress bar
// (runModule) and the andon's delivery-stop resolution (retryAfter) both
// read a module's stop through it, so the incident clears exactly when the
// bar stops showing the stop.
func (r *moduleRun) step(e *flowevent.Event) {
	deploy := stageMilestone[StageDeploy]
	clear := func(from int) {
		for n := range r.reached {
			if n >= from {
				delete(r.reached, n)
			}
		}
	}
	end := func(state string, n int, diag string, e *flowevent.Event) {
		clear(n)
		r.state, r.pos, r.diag, r.at, r.attempt = state, n, diag, e.Time, e.Attempt
	}
	n := stageMilestone[e.Stage]
	switch {
	case e.Step == OuterStepRollback:
		// A rollback undoes the deploy: deployed (and anything after it)
		// is not reached. A running rollback blocks it; an ended one
		// stops there: rolled-back, or its own diagnostic (for example
		// rollback-uncertain or recovery-failed) when it failed or was
		// quarantined.
		switch {
		case e.Kind == flowevent.KindFailed || e.Kind == flowevent.KindQuarantined || e.Diagnostic == DiagnosticRollbackUncertain:
			diag := DiagnosticRollbackUncertain
			if e.Diagnostic != "" && flowevent.IsName(e.Diagnostic) {
				diag = e.Diagnostic
			}
			end(MilestoneStopped, deploy, diag, e)
		case e.Diagnostic == DiagnosticRolledBack || e.Kind == flowevent.KindCompleted || e.Kind == flowevent.KindStoppedSafely:
			end(MilestoneStopped, deploy, DiagnosticRolledBack, e)
		default:
			end(MilestoneBlocked, deploy, OuterStepRollback, e)
		}
	case e.Kind == flowevent.KindStoppedSafely && e.Diagnostic == DiagnosticSuperseded:
		// Neither a stop nor progress: the carrying run decides.
		r.superseded = true
	case e.Step == OuterStepVerdict && e.Kind == flowevent.KindCompleted:
		// A stop or block holds until a named retry restarts its stage
		// or an earlier one: a completed verdict alone (a later stage's,
		// or a late one of an earlier stage) never clears it.
		if r.state != "" {
			break
		}
		clear(n)
		r.reached[n] = e
	case e.Step == OuterStepVerdict && stopKind(e.Kind):
		state := MilestoneStopped
		if e.Kind == flowevent.KindFailed {
			state = MilestoneFailed
		}
		end(state, n, cause(*e), e)
	case r.state == MilestoneBlocked && r.diag == DiagnosticModuleQuarantined && e.Stage == StageBuild && e.Step == OuterStepPipeline &&
		e.Kind == flowevent.KindStarted && e.Time.After(r.at):
		// The claim of a held run ends its hold (a consumer that kept
		// the hold event after the console stopped deriving it, such as
		// the hub, still sees the module move). No other block is
		// cleared this way.
		clear(n)
		r.state = ""
	case r.state == MilestoneBlocked && r.diag == DiagnosticAwaitingApproval && e.Step == OuterStepApproval && e.Kind == flowevent.KindProgressed &&
		e.Diagnostic == DiagnosticApproved:
		// An operator's approval ends the hold before the patch; an
		// expired hold stays blocked until its stopped-safely verdict.
		r.state = ""
	case e.Kind == flowevent.KindBlocked || e.Kind == flowevent.KindQuarantined:
		end(MilestoneBlocked, n, e.Diagnostic, e)
	case retry(e, r.newest):
		// A retry the contract names (kind retried, or a new attempt's
		// pipeline at build) restarts its stage and the stages after
		// it, and clears a stop or block at or after that stage. A retry
		// at the same instant as the stage's verdict or stop belongs to
		// that run and undoes nothing. No other start or wait (a smoke
		// wait, a cleanup, a rollout during a rollback) clears anything.
		if v := r.reached[n]; v != nil && !v.Time.Before(e.Time) {
			break
		}
		if r.state != "" && (n > r.pos || !r.at.Before(e.Time)) {
			break
		}
		clear(n)
		r.state = ""
	}
	r.newest = max(r.newest, e.Attempt)
}

// retry reports a retry the contract names: kind retried at any stage, or
// a pipeline started at build for an attempt newer than every earlier
// event of the module.
func retry(e *flowevent.Event, newest int) bool {
	return e.Kind == flowevent.KindRetried ||
		(e.Stage == StageBuild && e.Step == OuterStepPipeline && e.Kind == flowevent.KindStarted && e.Attempt > newest)
}

// revisionPattern is the outer events' revision: the 12-hex merge commit.
var revisionPattern = regexp.MustCompile(`^[0-9a-f]{12}$`)

// planEvent reports the run-start event of a revision: stage build, step
// plan, kind started, with the expected modules.
func planEvent(e *flowevent.Event) bool {
	return e.Stage == StageBuild && e.Step == OuterStepPlan && e.Kind == flowevent.KindStarted
}

// plannedModules reads a run-start event's module plan: attribute modules,
// the module names sorted, unique and joined by ':' (the attribute value
// pattern admits no comma), and attribute moduleCount, their number. An
// empty, invalid or unsorted list, or a count that does not match, is no
// plan (nil).
func plannedModules(e *flowevent.Event) []string {
	raw := e.Attributes[AttributeModules]
	if raw == "" {
		return nil
	}
	list := strings.Split(raw, ":")
	for i, m := range list {
		if !flowevent.IsName(m) || (i > 0 && list[i-1] >= m) {
			return nil
		}
	}
	if e.Attributes[AttributeModuleCount] != strconv.Itoa(len(list)) {
		return nil
	}
	return list
}

// stageMilestone is the milestone index a stage's work reaches or stops at.
var stageMilestone = map[string]int{
	"intake": 0, "admission": 1, "planning": 1, "execution": 2, "verification": 3, "review": 4, "publication": 5,
	"external-review": 6, "merge": 6, StageBuild: 7, StageRelease: 8, StageDeploy: 9, StageProductionVerify: 10,
}

// outerStage reports a stage of the outer loop.
func outerStage(stage string) bool { return stageMilestone[stage] >= InnerMilestones }

// verdictMilestone is the milestone index a stage's verdict completed reaches.
var verdictMilestone = map[string]int{"verification": 3, "review": 4, "publication": 5, "merge": 6}

// stationMilestone is the milestone index a flow in progress at a station
// works on; repair has none (it returns to the head's next milestone).
var stationMilestone = map[string]int{"intake": 0, "admission": 1, "generation": 2, "verification": 3, "review": 4, "publication": 5, "external-review": 6, "merge": 6}

// attemptStages are the stages whose events belong to one attempt: after a
// newer attempt starts, only its own events count for the milestones.
var attemptStages = map[string]bool{"execution": true, "verification": true, "review": true, "publication": true}

// FactoryMilestone is one milestone of a flow's progress bar. At and Attempt
// are those of the event that reached, blocked or stopped it. Inferred marks
// a milestone reached without a retained event of its own because a later
// milestone was reached (its event fell outside the window). Sub names a
// sub-state of the current milestone: external-review while merged waits
// for an external review round.
type FactoryMilestone struct {
	Name       string     `json:"name"`
	State      string     `json:"state"`
	At         *time.Time `json:"at,omitempty"`
	Attempt    int        `json:"attempt,omitempty"`
	Diagnostic string     `json:"diagnostic,omitempty"`
	Inferred   bool       `json:"inferred,omitempty"`
	Sub        string     `json:"sub,omitempty"`
	// Module names the module that stopped or blocks an outer milestone.
	Module string `json:"module,omitempty"`
	// Trace is the generating milestone's step trace summary line, from
	// the lineage head's newest captured candidate (attribute trace), for
	// example "35 steps: 22 read, 6 search, 5 edit (0 test files),
	// 0 build_test, 2 errors". It holds only enumerated counts.
	Trace string `json:"trace,omitempty"`
}

// FactoryProgress summarizes the bar: Reached of Total milestones (Total is
// InnerMilestones, or every milestone with the outer loop), the Current one,
// or where a terminal flow stopped and its Cause. Attempt is the lineage
// head's attempt when it is not the first, and Repair the repair that
// started it (verification, review or external-review), when one did.
// There is no time-based percentage.
type FactoryProgress struct {
	Reached   int    `json:"reached"`
	Total     int    `json:"total"`
	Current   string `json:"current,omitempty"`
	StoppedAt string `json:"stoppedAt,omitempty"`
	Cause     string `json:"cause,omitempty"`
	Attempt   int    `json:"attempt,omitempty"`
	Repair    string `json:"repair,omitempty"`
	// Revision is the newest delivery run's revision and Module the module
	// that stopped or blocks the outer loop (outer loop only).
	Revision string `json:"revision,omitempty"`
	Module   string `json:"module,omitempty"`
	// Superseded says the newest delivery run was superseded and the
	// carrying run has not shown on this flow yet: the outer milestones
	// are pending.
	Superseded bool `json:"superseded,omitempty"`
	// PlanUnknown says the newest delivery run has no valid module plan
	// (run-start event): no outer milestone is reached.
	PlanUnknown bool `json:"planUnknown,omitempty"`
}

func verdictCompleted(e flowevent.Event, stage string) bool {
	return e.Stage == stage && e.Step == "verdict" && e.Kind == flowevent.KindCompleted
}

// progress derives a classified flow's milestones from its lane's events,
// sorted by Sort.
func progress(f FactoryFlow, events []flowevent.Event, outer bool) ([]FactoryMilestone, FactoryProgress, []FactoryModule) {
	total := InnerMilestones
	if outer {
		total = len(Milestones)
	}
	ms := make([]FactoryMilestone, len(Milestones))
	for i, name := range Milestones {
		ms[i] = FactoryMilestone{Name: name, State: MilestonePending}
		if i >= total {
			ms[i].State = MilestoneNotConfigured
		}
	}
	reach := func(i int, at time.Time, attempt int) {
		if i < total && ms[i].State != MilestoneReached {
			ms[i].State, ms[i].At, ms[i].Attempt = MilestoneReached, &at, attempt
		}
	}

	// The current cycle: a delivery after which work started again (a
	// reopened issue) begins a new one, as in classify.
	// Its issue was received at its first intake event, or for a later
	// cycle at the newest intake event up to the event that restarted work
	// (the earlier ones observed the delivered issue being closed).
	from, merged, restart := 0, -1, -1
	for i, e := range events {
		switch {
		case verdictCompleted(e, "merge"):
			merged = i
		case merged >= 0 && !label(e) && e.Stage != "merge" && (start(e) || (e.Stage == "admission" && stopKind(e.Kind))):
			from, merged, restart = merged+1, -1, i
		}
	}
	cycle := events[from:]
	if restart >= 0 {
		for i := restart; i >= from; i-- {
			if events[i].Stage == "intake" {
				reach(0, events[i].Time, 0)
				break
			}
		}
	}

	// The lineage head: the newest work item born, its newest attempt, and
	// the first event of that attempt.
	head, headAttempt := "", 0
	var born time.Time
	seen := map[string]bool{}
	for _, e := range cycle {
		if birth(e) && !seen[e.WorkItem] {
			seen[e.WorkItem], head, born = true, e.WorkItem, e.Time
		}
	}
	if head == "" && f.Outcome == OutcomeDelivered && f.mergedItem != "" {
		// No start of the delivered work item is retained: its merge names
		// the lineage head.
		head = f.mergedItem
	}
	var since time.Time
	if head != "" {
		// The outer loop's attempt is the delivery run's, not the work
		// item's: it never moves the head.
		for _, e := range cycle {
			if e.WorkItem == head && e.Attempt > headAttempt && !outerStage(e.Stage) {
				headAttempt = e.Attempt
			}
		}
		for _, e := range cycle {
			if e.WorkItem == head && e.Attempt == headAttempt {
				since = e.Time
				break
			}
		}
	}
	inHead := func(e flowevent.Event) bool {
		if e.WorkItem != head || head == "" || e.Time.Before(since) {
			return false
		}
		return e.Attempt >= headAttempt || !attemptStages[e.Stage]
	}

	var admitted, claim, firstClaim *flowevent.Event
	sub := ""
	var outerEvents []*flowevent.Event // the outer loop from the delivery on, in order
	for i := range cycle {
		e := &cycle[i]
		switch {
		case e.Stage == "intake":
			reach(0, e.Time, 0)
		case e.Stage == "admission" && e.Step == "decision" && e.Kind == flowevent.KindCompleted:
			if head == "" || !e.Time.After(born) {
				admitted = e
			}
		case e.Stage == "execution" && e.Kind == flowevent.KindStarted && head != "" && e.WorkItem == head:
			if firstClaim == nil {
				firstClaim = e
			}
			if claim == nil && e.Attempt == headAttempt {
				claim = e
			}
		}
		if n, ok := verdictMilestone[e.Stage]; ok && e.Step == "verdict" && e.Kind == flowevent.KindCompleted && inHead(*e) {
			reach(n, e.Time, e.Attempt)
		}
		if e.Stage == "external-review" && e.Step == "round" && inHead(*e) {
			sub = ""
			if e.Kind == flowevent.KindStarted || e.Kind == flowevent.KindBlocked {
				sub = "external-review"
			}
		}
		if outerStage(e.Stage) && e.Component == ComponentDeliveryController && (e.WorkItem == "" || e.WorkItem == head) &&
			f.Outcome == OutcomeDelivered && !e.Time.Before(f.Decided.Time) {
			outerEvents = append(outerEvents, e)
		}
	}
	if admitted != nil {
		reach(1, admitted.Time, 0)
	}
	if claim == nil {
		claim = firstClaim
	}
	if claim != nil {
		reach(2, claim.Time, claim.Attempt)
	}
	if f.Outcome == OutcomeDelivered {
		reach(6, f.Decided.Time, f.Decided.Attempt)
	}

	// The outer loop: delivery runs from the merge on, each named by its
	// revision and made of one run per module. Only the newest run counts
	// (revisions ordered by their first event), so a superseded older run
	// is neither progress nor a stop. The flow shows the worst module: a
	// milestone is reached once every module reached it, a failed or stopped
	// module stops the bar, a blocked one blocks it.
	stop, stopKindOf, stopCause, stopModule := -1, "", "", ""
	var stopAt time.Time
	stopAttempt := 0
	outerBlocked, outerTop := false, -1
	blockDiagnostic, blockModule, revision := "", "", ""
	var blockAt time.Time
	blockAttempt := 0
	var modules []FactoryModule
	var run []*flowevent.Event
	supersededRun, planUnknown := false, false
	if outer && len(outerEvents) > 0 {
		// Valid events only: a revision always, and a module except on the
		// run-start event. Revisions are ordered by their first event
		// (time, then event id: the lane's order), the newest decides.
		var valid []*flowevent.Event
		for _, e := range outerEvents {
			if revisionPattern.MatchString(e.Attributes[AttributeRevision]) && (planEvent(e) || flowevent.IsName(e.Attributes[AttributeModule])) {
				valid = append(valid, e)
			}
		}
		var newest *flowevent.Event
		seenRevision := map[string]bool{}
		for _, e := range valid {
			if r := e.Attributes[AttributeRevision]; !seenRevision[r] {
				seenRevision[r] = true
				if newest == nil || e.Time.After(newest.Time) || (e.Time.Equal(newest.Time) && e.ID > newest.ID) {
					newest = e
				}
			}
		}
		if newest != nil {
			revision = newest.Attributes[AttributeRevision]
		}
		byModule := map[string][]*flowevent.Event{}
		var names []string
		var planned []string
		planSeen := false
		for _, e := range valid {
			if e.Attributes[AttributeRevision] != revision {
				continue
			}
			run = append(run, e)
			if planEvent(e) {
				planned, planSeen = plannedModules(e), true
				continue
			}
			m := e.Attributes[AttributeModule]
			if byModule[m] == nil {
				names = append(names, m)
			}
			byModule[m] = append(byModule[m], e)
		}
		// The run-start event names the modules the run expects: one that
		// has not emitted yet keeps every milestone from being reached.
		for _, m := range planned {
			if byModule[m] == nil {
				byModule[m] = []*flowevent.Event{}
				names = append(names, m)
			}
		}
		// Without a valid module plan the console cannot tell when every
		// module is done: no outer milestone is reached (never a fallback
		// to the modules seen so far).
		planUnknown = newest != nil && (!planSeen || planned == nil)
		sort.Strings(names)
		runs := make([]*moduleRun, 0, len(names))
		failed := false
		for _, m := range names {
			r := runModule(m, byModule[m])
			runs = append(runs, r)
			supersededRun = supersededRun || r.superseded
			failed = failed || r.state == MilestoneFailed || r.state == MilestoneStopped
		}
		// A real failure in the run wins over a sibling's superseded.
		supersededRun = supersededRun && !failed
		// A milestone is reached once every module reached it, at the
		// latest module's verdict; a superseded run, or one without a
		// module plan, reaches none.
		for n := InnerMilestones; n < len(Milestones) && !supersededRun && !planUnknown; n++ {
			var at *flowevent.Event
			for _, r := range runs {
				e := r.reached[n]
				if e == nil {
					at = nil
					break
				}
				if at == nil || e.Time.After(at.Time) {
					at = e
				}
			}
			if at != nil {
				reach(n, at.Time, at.Attempt)
			}
		}
		var worst, block *moduleRun
		low := len(Milestones)
		for _, r := range runs {
			switch pos := r.position(); {
			case r.state == MilestoneFailed || r.state == MilestoneStopped:
				if worst == nil || pos < worst.pos {
					worst = r
				}
			case r.state == MilestoneBlocked:
				if block == nil || pos < block.pos {
					block = r
				}
			default:
				low = min(low, pos)
			}
			m := FactoryModule{Module: name(r.name), State: r.state}
			if r.state != "" {
				m.Diagnostic = r.diag
			}
			pos := r.position()
			switch {
			case supersededRun || (r.superseded && r.state == ""):
				m.State, m.Diagnostic, m.At, pos = MilestonePending, DiagnosticSuperseded, nil, InnerMilestones
			case r.state != "":
				at := r.at
				m.At = &at
			case pos >= len(Milestones):
				m.State, pos = MilestoneReached, len(Milestones)-1
			default:
				m.State = MilestoneCurrent
			}
			m.Milestone = Milestones[pos]
			modules = append(modules, m)
		}
		switch {
		case supersededRun:
			// Pending until the carrying run (a newer revision) shows.
		case worst != nil:
			stopKindOf = flowevent.KindStoppedSafely
			if worst.state == MilestoneFailed {
				stopKindOf = flowevent.KindFailed
			}
			stop, stopCause, stopAt, stopAttempt, stopModule = worst.pos, worst.diag, worst.at, worst.attempt, worst.name
		case planUnknown:
			outerTop, outerBlocked, blockDiagnostic = InnerMilestones, true, DiagnosticPlanUnknown
		case block != nil:
			outerTop, outerBlocked, blockDiagnostic, blockModule = block.pos, true, block.diag, block.name
			blockAt, blockAttempt = block.at, block.attempt
		case low < len(Milestones):
			outerTop = low
		}
	}
	// Where the bar is: the stop, else the milestone after the highest
	// reached one (or the reached milestone a block holds back).
	top := -1
	for i := 0; i < total; i++ {
		if ms[i].State == MilestoneReached {
			top = i
		}
	}
	if f.Outcome == OutcomeFailed {
		// A terminal flow stops at its deciding event's stage; an event of
		// no known stage stops at the milestone after the highest reached.
		n, ok := stageMilestone[f.Decided.Stage]
		if !ok || n >= InnerMilestones {
			n = min(top+1, InnerMilestones-1)
		}
		stop, stopKindOf, stopCause, stopAt, stopAttempt = n, f.Decided.Kind, f.Cause, f.Decided.Time, f.Decided.Attempt
	}
	current, blocked := -1, false
	switch {
	case stop >= 0:
		top = stop - 1
	case f.Outcome == OutcomeInProgress && f.State == "blocked":
		blocked = true
		current = top + 1
		if n, ok := stationMilestone[f.Station]; ok && n <= top {
			current = n
		}
		top = current - 1
		if f.block != nil {
			blockDiagnostic, blockAt, blockAttempt = f.block.Diagnostic, f.block.Time, f.block.Attempt
		}
	case supersededRun:
		current = -1
	case outerTop >= 0:
		current, blocked = outerTop, outerBlocked
		top = current - 1
	default:
		current = top + 1
	}
	// A milestone before the bar's position that was not reached is
	// inferred only when the window holds no event of its stages at all
	// (they fell out of it): with an event of the lineage head it shows that
	// it was started (current), with events only of a replaced work item it
	// stays pending.
	seenOf := func(i int) (own, other bool) {
		if i >= InnerMilestones {
			// The delivery run lies after the merge, inside the window: an
			// outer milestone it did not reach is never inferred.
			return false, true
		}
		for _, e := range cycle {
			if n, ok := stageMilestone[e.Stage]; !ok || n != i || label(e) {
				continue
			}
			if e.WorkItem == "" || (i <= 2 && e.WorkItem == head) || (i > 2 && inHead(e)) {
				own = true
			} else {
				other = true
			}
		}
		return own, other
	}
	// Inference stops at the first milestone the head started but did not
	// reach: it is the bar's current one (pending when the bar stopped or is
	// blocked), and the unreached milestones after it are pending.
	started := -1
	for i := 0; i < total; i++ {
		switch {
		case i <= top && ms[i].State != MilestoneReached:
			switch own, other := seenOf(i); {
			case started >= 0:
				ms[i] = FactoryMilestone{Name: ms[i].Name, State: MilestonePending}
			case own:
				started = i
				ms[i] = FactoryMilestone{Name: ms[i].Name, State: MilestonePending}
			case other:
				ms[i] = FactoryMilestone{Name: ms[i].Name, State: MilestonePending}
			default:
				// Reached without a retained event of its own: a later
				// milestone was.
				ms[i].State, ms[i].Inferred = MilestoneReached, true
			}
		case i > top && i != stop && ms[i].State == MilestoneReached:
			ms[i] = FactoryMilestone{Name: ms[i].Name, State: MilestonePending}
		}
	}
	if started >= 0 && stop < 0 && !blocked {
		if current >= 0 && current < total {
			ms[current] = FactoryMilestone{Name: ms[current].Name, State: MilestonePending}
		}
		current = started
	}
	p := FactoryProgress{Total: total}
	p.Revision, p.Superseded, p.PlanUnknown = revision, supersededRun, planUnknown && !supersededRun
	if stop >= 0 {
		m := &ms[stop]
		m.State, m.At, m.Attempt, m.Diagnostic, m.Inferred = MilestoneStopped, &stopAt, stopAttempt, stopCause, false
		if stopKindOf == flowevent.KindFailed {
			m.State = MilestoneFailed
		}
		p.StoppedAt, p.Cause = m.Name, stopCause
		m.Module, p.Module = name(stopModule), name(stopModule)
	} else if current >= 0 && current < total {
		m := &ms[current]
		*m = FactoryMilestone{Name: m.Name, State: MilestoneCurrent}
		if blocked {
			m.State, m.Diagnostic = MilestoneBlocked, blockDiagnostic
			m.Module, p.Module = name(blockModule), name(blockModule)
			if !blockAt.IsZero() {
				at := blockAt
				m.At, m.Attempt = &at, blockAttempt
			}
		}
		if current == 6 {
			m.Sub = sub
		}
		p.Current = m.Name
	}
	for i := 0; i < total; i++ {
		if ms[i].State == MilestoneReached {
			p.Reached++
		}
	}
	if headAttempt > 1 {
		p.Attempt = headAttempt
		for _, e := range cycle {
			if e.WorkItem == head && e.Attempt == headAttempt && e.Stage == "execution" && e.Step == "attempt" && e.Kind == flowevent.KindRetried {
				p.Repair = e.Attributes["repair"]
			}
		}
		if p.Repair == "" {
			p.Repair = newLaneContext(cycle).children[head+"/"+strconv.Itoa(headAttempt)]
		}
		if !flowevent.IsName(p.Repair) {
			p.Repair = ""
		}
	}
	ms[stationMilestone["generation"]].Trace = generationTrace(cycle, inHead)
	return ms, p, modules
}

// productionOf is a classified flow's production state from its progress
// bar (issue #1580): "" unless the flow is delivered (merged) and the outer
// loop is configured; delivered to production once production-verified is
// reached, stopped once the outer loop stopped (only the outer loop can stop
// a delivered flow's bar), otherwise in progress.
func productionOf(f FactoryFlow, outer bool) string {
	if !outer || f.Outcome != OutcomeDelivered {
		return ""
	}
	for _, m := range f.Milestones {
		if m.Name == MilestoneProductionVerified && m.State == MilestoneReached {
			return ProductionDelivered
		}
	}
	if f.Progress.StoppedAt != "" {
		return ProductionStopped
	}
	return ProductionInProgress
}

// generationTrace is the step trace summary line of the lineage head's newest
// captured candidate (its trace attribute), or "" when it has none.
func generationTrace(cycle []flowevent.Event, inHead func(flowevent.Event) bool) string {
	line := ""
	for _, e := range cycle {
		if e.Stage == "execution" && e.Step == "candidate" && e.Kind == flowevent.KindCompleted && inHead(e) {
			line = ""
			if counts, ok := steptrace.ParseAttribute(e.Attributes[AttributeTrace]); ok {
				line = counts.Summary()
			}
		}
	}
	return line
}

// noChangeOf is the no-change diagnostic of a flow that failed as
// generation-no-change: the noChange and noChangeCounts attributes of the
// stop event that decided it, or nil when it carries none or they do not
// parse.
func noChangeOf(f FactoryFlow, lane []flowevent.Event) *FactoryNoChange {
	if f.Outcome != OutcomeFailed || f.Cause != candidate.GenerationNoChangeStage {
		return nil
	}
	for _, e := range lane {
		if e.ID != f.Decided.ID || e.Stage != "execution" || e.Step != "stop" || e.Diagnostic != candidate.GenerationNoChangeStage {
			continue
		}
		cause, raw := e.Attributes["noChange"], e.Attributes["noChangeCounts"]
		counts, ok := nochange.ParseAttribute(raw)
		if !ok || !nochange.KnownCause(cause) {
			return nil
		}
		return &FactoryNoChange{Cause: cause, Counts: raw, Summary: nochange.Diagnostic{Cause: cause, Counts: counts}.Summary()}
	}
	return nil
}

// reviewFindingsOf is the enumerated findings of a flow refused at review:
// the criteria and findings attributes of the review verdict that decided
// it, or nil when it carries none or they do not parse.
func reviewFindingsOf(f FactoryFlow, lane []flowevent.Event) *FactoryReviewFindings {
	if f.Outcome != OutcomeFailed {
		return nil
	}
	decided := f.Decided.ID
	if f.Station == "repair" && f.Decided.Stage == "review" && f.Decided.Step == "repair" {
		// A review refusal whose repair budget was spent (issue #1876)
		// ends at its repair decision; the findings are the failed review
		// verdict of the same work item and attempt it follows (another
		// work item of the issue may share the attempt number).
		decided = ""
		item := ""
		for _, e := range lane {
			if e.ID == f.Decided.ID {
				item = e.WorkItem
			}
		}
		for _, e := range lane {
			if item != "" && e.WorkItem == item && e.Stage == "review" && e.Step == "verdict" && e.Kind == flowevent.KindFailed &&
				e.Attempt == f.Decided.Attempt && !e.Time.After(f.Decided.Time) {
				decided = e.ID
			}
		}
	} else if f.Station != "review" {
		return nil
	}
	for _, e := range lane {
		if decided == "" || e.ID != decided || e.Stage != "review" || e.Step != "verdict" || e.Kind != flowevent.KindFailed {
			continue
		}
		return parseReviewFindings(e.Attributes["criteria"], e.Attributes["findings"])
	}
	return nil
}

// parseReviewFindings reads the criteria and findings attributes
// (reviewFindingAttributes); any value outside their form or the closed
// sets makes the whole reading nil.
func parseReviewFindings(criteria, findings string) *FactoryReviewFindings {
	if criteria == "" && findings == "" {
		return nil
	}
	out := FactoryReviewFindings{Criteria: []int{}, Findings: []FactoryFinding{}}
	if criteria != "" {
		for _, part := range strings.Split(criteria, ":") {
			n, err := strconv.Atoi(part)
			if err != nil || n < 1 || n > reviewresult.MaxFindingCriterion || strconv.Itoa(n) != part {
				return nil
			}
			out.Criteria = append(out.Criteria, n)
		}
	}
	if findings != "" {
		parts := strings.Split(findings, ":")
		for i, part := range parts {
			if part == "more" && i == len(parts)-1 && i > 0 {
				out.More = true
				continue
			}
			category, severity, ok := strings.Cut(part, ".")
			if !ok || !slices.Contains(reviewresult.FindingCategories, category) || !slices.Contains(reviewresult.FindingSeverities, severity) {
				return nil
			}
			out.Findings = append(out.Findings, FactoryFinding{Category: category, Severity: severity})
		}
	}
	return &out
}

// Factory computes the factory document over events (any order), read at
// now, with the source's status and DefaultStaleWait.
func Factory(events []flowevent.Event, status Status, now time.Time) FactoryDocument {
	return FactoryWith(events, status, now, DefaultStaleWait)
}

// FactoryWith is Factory with the console's stale-wait threshold, which
// flags open waits (the collector's own stale-wait marker wins when present).
func FactoryWith(events []flowevent.Event, status Status, now time.Time, staleWait time.Duration) FactoryDocument {
	return FactoryFor(events, status, now, DeriveOptions{StaleWait: staleWait})
}

// FactoryFor is Factory with the console's options: its stale-wait
// threshold and whether the progress bars count the outer loop.
func FactoryFor(events []flowevent.Event, status Status, now time.Time, options DeriveOptions) FactoryDocument {
	staleWait := options.StaleWait
	if staleWait <= 0 {
		staleWait = DefaultStaleWait
	}
	now = now.UTC()
	// The engine self-reports (issue #1670) are read per lane on their own:
	// the flow is derived from every other event, exactly as without them.
	engines := map[string][]flowevent.Event{}
	for _, e := range events {
		if engineEvent(e) {
			engines[e.Lane()] = append(engines[e.Lane()], e)
		}
	}
	list := withoutEngine(events)
	flowevent.Sort(list)
	doc := FactoryDocument{Version: FactoryVersion, Failures: []FactoryFailure{}, Flows: []FactoryFlow{}, OuterLoop: options.OuterLoop,
		Window: FactoryWindow{Now: now, Events: len(list), Source: status.Source, Span: status.Window, Truncated: status.Truncated},
		Lots:   FactoryLots{Buckets: []FactoryBucket{}, Deliveries: []FactoryDelivery{}}, Incidents: FactoryIncidents{Items: []FactoryIncident{}}, Engine: newEngineTotals()}
	if len(list) > 0 {
		from, to := list[0].Time, list[len(list)-1].Time
		doc.Window.From, doc.Window.To = &from, &to
		if to.After(now) {
			doc.Window.Now, now = to, to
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
	failures := map[FactoryFailure]int{}
	wip := map[string]int{}
	var leads []int64
	for _, k := range lanes {
		lane := byLane[k]
		f := classify(k, lane)
		f.Milestones, f.Progress, f.Modules = progress(f, lane, options.OuterLoop)
		f.Production = productionOf(f, options.OuterLoop)
		f.ReviewFindings = reviewFindingsOf(f, lane)
		flowevent.Sort(engines[k])
		f.Engine = enginesOf(engines[k])
		for _, e := range f.Engine {
			doc.Engine.add(e)
		}
		if f.NoChange = noChangeOf(f, lane); f.NoChange != nil {
			// The generating milestone, where the flow stopped, reads why.
			for i := range f.Milestones {
				if f.Milestones[i].Name == MilestoneGenerating && f.Milestones[i].Trace == "" {
					f.Milestones[i].Trace = "no change, " + f.NoChange.Summary
				}
			}
		}
		y := &doc.Yield
		y.Flows++
		switch f.Outcome {
		case OutcomeDelivered:
			y.Delivered++
			if !f.Repaired {
				y.FirstPass++
			}
			switch f.Production {
			case ProductionDelivered:
				y.InProduction++
			case ProductionInProgress:
				y.DeliveryInProgress++
			case ProductionStopped:
				y.DeliveryStopped++
			}
		case OutcomeFailed:
			y.Failed++
			failures[FactoryFailure{Category: f.Category, Station: f.Station, Cause: f.Cause}]++
		default:
			y.InProgress++
			wip[f.Station]++
			if f.State == "blocked" {
				y.Blocked++
			}
		}
		if f.Repaired && f.Outcome != OutcomeInProgress {
			y.RepairedTerminal++
			if f.Outcome == OutcomeDelivered {
				y.RepairedDelivered++
			}
		}
		// Deliveries and lead times.
		// A delivery's lead time starts at the flow's first event (after its
		// previous delivery), or at its own work item's first event when that
		// is earlier (work items overlapping a delivery) or when no work
		// started between two deliveries.
		first := lane[0].Time
		firstOf := map[string]time.Time{}
		for _, e := range lane {
			if _, ok := firstOf[e.WorkItem]; !ok && e.WorkItem != "" {
				firstOf[e.WorkItem] = e.Time
			}
			if e.Stage == "merge" && e.Step == "verdict" && e.Kind == flowevent.KindCompleted {
				from := first
				if own, ok := firstOf[e.WorkItem]; ok && (from.IsZero() || own.Before(from)) {
					from = own
				}
				if from.IsZero() {
					from = lane[0].Time
				}
				lead := ms(e.Time.Sub(from))
				// The same work item delivered again starts anew.
				delete(firstOf, e.WorkItem)
				leads = append(leads, lead)
				doc.Lots.Deliveries = append(doc.Lots.Deliveries, FactoryDelivery{ID: e.ID, Lane: k, Issue: e.Issue, Time: e.Time, LeadTimeMs: lead, Attempt: e.Attempt})
				l := lead
				f.LeadTimeMs = &l
				first = time.Time{}
			} else if first.IsZero() && start(e) {
				first = e.Time
			}
		}
		flows = append(flows, f)
	}
	y := &doc.Yield
	y.Terminal = y.Delivered + y.Failed
	y.SuccessRate, y.FirstPassYield, y.RepairRecovery = rate(y.Delivered, y.Terminal), rate(y.FirstPass, y.Terminal), rate(y.RepairedDelivered, y.RepairedTerminal)

	for g, n := range failures {
		g.Count = n
		doc.Failures = append(doc.Failures, g)
	}
	sort.Slice(doc.Failures, func(i, j int) bool {
		a, b := doc.Failures[i], doc.Failures[j]
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		if a.Category != b.Category {
			return a.Category < b.Category
		}
		if a.Cause != b.Cause {
			return a.Cause < b.Cause
		}
		// The same category and cause can come from different stations (an
		// unclassified stop, a quarantine): the station decides, so the
		// document's bytes never depend on map order.
		return a.Station < b.Station
	})

	sort.SliceStable(flows, func(i, j int) bool {
		if !flows[i].Last.Equal(flows[j].Last) {
			return flows[i].Last.After(flows[j].Last)
		}
		return flows[i].Lane < flows[j].Lane
	})
	running := map[string]bool{}
	for _, f := range flows {
		running[f.Lane] = f.Outcome == OutcomeInProgress
	}
	doc.Stations = stations(byLane, lanes, wip, running, now, staleWait)
	doc.Bottleneck = bottleneck(doc.Stations)
	doc.Lots = lots(doc.Lots.Deliveries, leads, doc.Window)
	doc.Incidents = incidents(byLane, lanes)
	doc.DORA = dora(list, byLane, lanes, doc.Window)
	// The engine efficiency panel, like the funnel, reads every flow before
	// the list is bounded; it reads the flows' engine blocks and outcomes and
	// nothing reads it back.
	doc.Engine.Efficiency = engineEfficiency(flows)
	// The funnel counts every flow, before the list is bounded.
	withFunnel(flows, byLane)
	doc.Funnel = funnels(flows)
	if len(flows) > MaxFactoryFlows {
		flows = flows[:MaxFactoryFlows]
	}
	doc.Flows = flows
	return doc
}

// FactoryLane is the factory flow of one lane (flowevent.Event.Lane) over
// events, with the window of that lane's events, or false when no retained
// event other than an engine self-report belongs to it: a lane whose only
// retained events are engine self-reports (the hub evicted the rest) has no
// flow, as FactoryFor derives none from them.
func FactoryLane(events []flowevent.Event, lane string, status Status, now time.Time, options DeriveOptions) (FactoryFlowDocument, bool) {
	var own []flowevent.Event
	flow := false
	for _, e := range events {
		if e.Lane() == lane {
			own = append(own, e)
			flow = flow || !engineEvent(e)
		}
	}
	if !flow {
		return FactoryFlowDocument{}, false
	}
	doc := FactoryFor(own, status, now, options)
	if len(doc.Flows) == 0 {
		return FactoryFlowDocument{}, false
	}
	return FactoryFlowDocument{Version: FactoryVersion, Window: doc.Window, OuterLoop: doc.OuterLoop, Flow: doc.Flows[0]}, true
}

// stationWork is the work class of each station from the contract's
// generative steps.
func stationWork() map[string]string {
	out := map[string]string{}
	for _, pair := range flowevent.GenerativeSteps() {
		stage, step, _ := strings.Cut(pair, "/")
		out[stationOf(flowevent.Event{Stage: stage, Step: step}, false)] = flowevent.WorkGenerative
	}
	return out
}

func completes(e flowevent.Event, station string, repairChild bool) bool {
	switch station {
	case "intake":
		return e.Kind == flowevent.KindCompleted
	case "admission":
		return e.Stage == "admission" && e.Step == "decision" && e.Kind == flowevent.KindCompleted
	case "generation":
		return e.Step == "candidate" && e.Kind == flowevent.KindCompleted
	case "external-review":
		return e.Step == "round" && e.Kind == flowevent.KindCompleted
	case "repair":
		// Each repair child started is one repair delivered to generation.
		return e.Step == "attempt" && e.Kind == flowevent.KindRetried && repairChild
	}
	return e.Step == "verdict" && e.Kind == flowevent.KindCompleted
}

func stations(byLane map[string][]flowevent.Event, lanes []string, wip map[string]int, running map[string]bool, now time.Time, staleWait time.Duration) []FactoryStation {
	work := stationWork()
	index := map[string]*FactoryStation{}
	out := make([]FactoryStation, len(Stations))
	waits := map[string][]int64{}
	runs := map[string][]int64{}
	for i, s := range Stations {
		out[i] = FactoryStation{Station: s, Work: flowevent.WorkAutomated, Measured: runStations[s], WIP: wip[s]}
		if w := work[s]; w != "" {
			out[i].Work = w
		}
		index[s] = &out[i]
	}
	for _, k := range lanes {
		lane := byLane[k]
		ctx := newLaneContext(lane)
		queued := map[string]flowevent.Event{} // run -> open queued event
		stale := map[string]time.Time{}        // run -> its stale-wait marker
		born := map[string]bool{}
		replaced := map[string]bool{}
		claims := map[string]time.Time{} // run -> claim
		cut := map[string]time.Time{}    // run -> first block after its claim
		for _, e := range lane {
			_, child := ctx.child(e)
			s := index[stationOf(e, child)]
			if s == nil || label(e) {
				continue
			}
			r := runKey(e)
			if birth(e) && !born[e.WorkItem] {
				// A newer work item replaces the older ones: an open wait of
				// theirs ends when it was replaced.
				born[e.WorkItem] = true
				for item := range born {
					if item != e.WorkItem {
						replaced[item] = true
					}
				}
				for run, q := range queued {
					if q.WorkItem != e.WorkItem {
						w := ms(e.Time.Sub(q.Time))
						i := index[stationOf(q, false)]
						waits[i.Station] = append(waits[i.Station], w)
						i.QueueTotalMs += w
						delete(queued, run)
					}
				}
			}
			if e.Kind == flowevent.KindWaiting && e.Diagnostic == "stale-wait" {
				stale[r] = e.Time
			}
			if e.Kind == flowevent.KindStarted || (e.Kind == flowevent.KindWaiting && e.Diagnostic != "stale-wait") || stopKind(e.Kind) ||
				e.Kind == flowevent.KindCompleted {
				// A marker belongs to the wait it marked: a claim, a new
				// queue or the run's end retires it.
				delete(stale, r)
			}
			if completes(e, s.Station, child) {
				s.Completed++
			}
			if stopKind(e.Kind) || awaitingAuthor(e) {
				// A decision awaiting the author is an admission refusal
				// (issue #1356).
				if e.Kind == flowevent.KindFailed || awaitingAuthor(e) {
					s.Refused++
				} else {
					s.Stopped++
				}
			}
			switch {
			case e.Kind == flowevent.KindWaiting && e.Step == "queued" && e.Diagnostic != "stale-wait":
				if w, err := strconv.ParseInt(e.Attributes["waitedMs"], 10, 64); err == nil && w >= 0 {
					waits[s.Station] = append(waits[s.Station], w)
					s.QueueTotalMs += w
				} else if !replaced[e.WorkItem] {
					// A replaced work item's late queue is not an open wait.
					queued[r] = e
				}
			case e.Kind == flowevent.KindStarted && e.Step == "claim":
				claims[r] = e.Time
				delete(cut, r)
				if q, ok := queued[r]; ok {
					w := ms(e.Time.Sub(q.Time))
					waits[s.Station] = append(waits[s.Station], w)
					s.QueueTotalMs += w
					delete(queued, r)
				}
			case e.Kind == flowevent.KindBlocked || e.Kind == flowevent.KindQuarantined:
				if _, ok := claims[r]; ok {
					if _, set := cut[r]; !set {
						cut[r] = e.Time
					}
				}
			}
			if runStations[s.Station] && (e.Step == "verdict" || e.Step == "candidate" || e.Step == "stop") &&
				(stopKind(e.Kind) || e.Kind == flowevent.KindCompleted) {
				if q, ok := queued[r]; ok {
					// Ended without a claim: the whole time was a wait.
					w := ms(e.Time.Sub(q.Time))
					waits[s.Station] = append(waits[s.Station], w)
					s.QueueTotalMs += w
					delete(queued, r)
				}
				if c, ok := claims[r]; ok {
					end := e.Time
					if b, blocked := cut[r]; blocked && b.Before(end) {
						end = b
					}
					p := ms(end.Sub(c))
					runs[s.Station] = append(runs[s.Station], p)
					s.ProcessingTotalMs += p
					delete(claims, r)
				}
			}
		}
		for r, q := range queued {
			// A wait still open in a flow in progress: its whole age is queue
			// time so far, so a stuck queue shows in the totals and the
			// bottleneck; past the stale-wait threshold (the collector's,
			// from its stale-wait marker, else the console's) it is also
			// flagged stale. A wait left open in a flow that ended has no
			// recorded end and is not counted.
			if !running[k] {
				continue
			}
			s := index[stationOf(q, false)]
			s.Waiting++
			age, limit := now.Sub(q.Time), staleWait
			if at, ok := stale[r]; ok {
				limit = at.Sub(q.Time)
			}
			if age >= limit {
				s.StaleWaiting++
			}
			s.QueueTotalMs += ms(age)
		}
	}
	for i := range out {
		s := &out[i]
		s.Waits, s.Runs = len(waits[s.Station]), len(runs[s.Station])
		s.QueueP50Ms, s.QueueP90Ms = percentile(waits[s.Station], 0.5), percentile(waits[s.Station], 0.9)
		if s.Measured {
			s.ProcessingP50Ms, s.ProcessingP90Ms = percentile(runs[s.Station], 0.5), percentile(runs[s.Station], 0.9)
		} else {
			s.ProcessingTotalMs = 0
		}
	}
	return out
}

func bottleneck(list []FactoryStation) *FactoryBottleneck {
	var total int64
	for _, s := range list {
		total += s.QueueTotalMs + s.ProcessingTotalMs
	}
	var best *FactoryBottleneck
	for _, s := range list {
		load := s.QueueTotalMs + s.ProcessingTotalMs
		if total > 0 {
			if load > 0 && (best == nil || load > best.LoadMs) {
				best = &FactoryBottleneck{Station: s.Station, Metric: "load-share", LoadMs: load, Share: float64(load) / float64(total), WIP: s.WIP, StaleWaiting: s.StaleWaiting}
			}
		} else if s.WIP > 0 && (best == nil || s.WIP > best.WIP) {
			best = &FactoryBottleneck{Station: s.Station, Metric: "wip", WIP: s.WIP, StaleWaiting: s.StaleWaiting}
		}
	}
	return best
}

func lots(deliveries []FactoryDelivery, leads []int64, w FactoryWindow) FactoryLots {
	out := FactoryLots{Bucket: "hour", Buckets: []FactoryBucket{}, Deliveries: deliveries, Count: len(deliveries)}
	out.LeadP50Ms, out.LeadP90Ms = percentile(leads, 0.5), percentile(leads, 0.9)
	sort.SliceStable(out.Deliveries, func(i, j int) bool { return out.Deliveries[i].Time.After(out.Deliveries[j].Time) })
	if len(out.Deliveries) > MaxFactoryDeliveries {
		out.Deliveries = out.Deliveries[:MaxFactoryDeliveries]
	}
	if w.From == nil {
		return out
	}
	step := time.Hour
	if w.Now.Sub(*w.From) > 48*time.Hour {
		out.Bucket, step = "day", 24*time.Hour
	}
	first, last := w.From.Truncate(step), w.Now.Truncate(step)
	if n := int(last.Sub(first)/step) + 1; n > maxFactoryBuckets {
		first = last.Add(-step * time.Duration(maxFactoryBuckets-1))
	}
	counts := map[time.Time]int{}
	for _, d := range deliveries {
		counts[d.Time.Truncate(step)]++
	}
	for t := first; !t.After(last); t = t.Add(step) {
		out.Buckets = append(out.Buckets, FactoryBucket{Start: t, Count: counts[t]})
	}
	return out
}

// moduleKey names a delivery module of a repository.
func moduleKey(e flowevent.Event) string {
	return e.Repository + "\x00" + e.Attributes[AttributeModule]
}

// unblocks reports an outer event after which a module's earlier quarantine
// no longer holds it, as the journal decides: an operator's clear (which
// always names the module's newest quarantine) or a later passed production
// verification. A later claim alone is not enough: a run started before
// quarantines held anything may have failed, and the journal still holds.
func unblocks(e flowevent.Event) bool {
	switch {
	case e.Step == outerStepQuarantine && e.Diagnostic == DiagnosticQuarantineCleared:
		return true
	case e.Stage == StageProductionVerify && e.Step == OuterStepVerdict && e.Kind == flowevent.KindCompleted:
		return true
	}
	return false
}

// validOuter reports an outer event the progress bar would count: from the
// delivery controller, with a valid revision and module (see progress). Only
// such events raise, partition or resolve a delivery stop, so an event
// without a revision can neither open nor close one.
func validOuter(e flowevent.Event) bool {
	return outerStage(e.Stage) && e.Component == ComponentDeliveryController && revisionPattern.MatchString(e.Attributes[AttributeRevision]) &&
		flowevent.IsName(e.Attributes[AttributeModule])
}

// deliveryStop reports a module's delivery stopped after its merge (issue
// #1580): a valid outer verdict of the delivery controller, failed or
// stopped safely, other than superseded (neither a stop nor progress: the
// carrying run decides). Such a merged change is not in production.
func deliveryStop(e flowevent.Event) bool {
	return validOuter(e) && e.Step == OuterStepVerdict && stopKind(e.Kind) && e.Diagnostic != DiagnosticSuperseded
}

// runStart reports the start of a module's delivery run: its pipeline
// started at build, or a retry the contract names (kind retried).
func runStart(e flowevent.Event) bool {
	return validOuter(e) && (e.Kind == flowevent.KindRetried || (e.Stage == StageBuild && e.Step == OuterStepPipeline && e.Kind == flowevent.KindStarted))
}

// deliverySegments numbers the delivery attempts of each module and
// revision on one lane (changeKey), in the lane's order: the number grows at
// each retry the contract names (retry: kind retried, or a pipeline started
// at build for an attempt above all earlier events of the module and
// revision), as the progress bar's runModule reads them. An event before
// any retry is 0; an event that is not a valid outer event is -1. Events
// without a run attribute (recordings from before it) share their change's
// run key, so the segment keeps each attempt's stop, quarantine, drill and
// start apart. A carried run shows the same events on another lane, so its
// segments number the same there.
func deliverySegments(lane []flowevent.Event) []int {
	out := make([]int, len(lane))
	seg, newest, seen := map[string]int{}, map[string]int{}, map[string]bool{}
	for i := range lane {
		e := &lane[i]
		if !validOuter(*e) {
			out[i] = -1
			continue
		}
		k := changeKey(*e)
		if seen[k] && retry(e, newest[k]) {
			seg[k]++
		}
		seen[k], newest[k] = true, max(newest[k], e.Attempt)
		out[i] = seg[k]
	}
	return out
}

// segmentKey names one delivery attempt of a run: its run key and segment.
func segmentKey(e flowevent.Event, segment int) string {
	return deliveryRunKey(e) + "/" + strconv.Itoa(segment)
}

// moduleVerification is a passed production verification of a module and
// the start of the attempt that passed it.
type moduleVerification struct{ started, verified time.Time }

func incidents(byLane map[string][]flowevent.Event, lanes []string) FactoryIncidents {
	out := FactoryIncidents{Items: []FactoryIncident{}}
	segments := map[string][]int{}
	for _, k := range lanes {
		segments[k] = deliverySegments(byLane[k])
	}
	// key names an outer event's attempt (run key and segment); an event
	// that is not a valid outer event keeps its run key alone.
	key := func(k string, i int) string {
		e := byLane[k][i]
		if segments[k][i] < 0 {
			return deliveryRunKey(e)
		}
		return segmentKey(e, segments[k][i])
	}
	// The newest unblocking event of each module, across lanes.
	unblocked := map[string]time.Time{}
	for _, k := range lanes {
		for _, e := range byLane[k] {
			if outerStage(e.Stage) && e.Attributes[AttributeModule] != "" && unblocks(e) && e.Time.After(unblocked[moduleKey(e)]) {
				unblocked[moduleKey(e)] = e.Time
			}
		}
	}
	// The drilled attempts (module, revision, run and segment), and those of
	// them that ended quarantined (a failed or uncertain rollback, or a run
	// recovered as uncertain), whatever reason the quarantine carries. Keyed
	// by attempt: a later run or retry of the same revision that fails for
	// real is no drill.
	drilled, drillFailed := map[string]bool{}, map[string]bool{}
	for _, k := range lanes {
		for i, e := range byLane[k] {
			if drillEvent(e) {
				drilled[key(k, i)] = true
			}
		}
	}
	// The attempts already on the andon as quarantined (their stop verdict
	// adds no second incident), and the start of each attempt.
	quarantinedRun := map[string]bool{}
	started := map[string]time.Time{}
	for _, k := range lanes {
		for i, e := range byLane[k] {
			if !outerStage(e.Stage) {
				continue
			}
			if e.Kind == flowevent.KindQuarantined {
				quarantinedRun[key(k, i)] = true
				if drilled[key(k, i)] {
					drillFailed[key(k, i)] = true
				}
			}
			if runStart(e) {
				if at, ok := started[key(k, i)]; !ok || e.Time.Before(at) {
					started[key(k, i)] = e.Time
				}
			}
		}
	}
	// One incident per stopped attempt: its first stop verdict (a failed
	// smoke check, not the deploy verdict of the rollback that follows), on
	// the flow whose merge it delivers (an event with its work item) rather
	// than on a superseded flow that shows the carrying run.
	stopOf := map[string]flowevent.Event{}
	for _, k := range lanes {
		for i, e := range byLane[k] {
			if !deliveryStop(e) {
				continue
			}
			r := key(k, i)
			if c, ok := stopOf[r]; !ok || (c.WorkItem == "" && e.WorkItem != "") || ((c.WorkItem == "") == (e.WorkItem == "") && e.Time.Before(c.Time)) {
				stopOf[r] = e
			}
		}
	}
	// The passed production verifications of each module, across lanes,
	// with the start of their attempt: one whose attempt started after a
	// delivery stop carries the stopped change (the controller claims a
	// module's runs oldest first and a newer merge supersedes the older
	// queued ones), so it resolves the stop. An attempt without a retained
	// valid start at or before its verification never resolves one.
	verifications := map[string][]moduleVerification{}
	for _, k := range lanes {
		for i, e := range byLane[k] {
			if validOuter(e) && e.Stage == StageProductionVerify && e.Step == OuterStepVerdict && e.Kind == flowevent.KindCompleted {
				if at, ok := started[key(k, i)]; ok && !at.After(e.Time) {
					verifications[moduleKey(e)] = append(verifications[moduleKey(e)], moduleVerification{started: at, verified: e.Time})
				}
			}
		}
	}
	blocked := map[string]*FactoryBlockedModule{}
	waiting := map[string]*FactoryBlockedModule{}
	for _, k := range lanes {
		lane := byLane[k]
		ctx := newLaneContext(lane)
		// next[i] is the earliest time of a moving event strictly after
		// lane[i]: one reverse pass over groups of equal time.
		next := make([]time.Time, len(lane))
		var best time.Time
		for j := len(lane) - 1; j >= 0; {
			g := j
			for g > 0 && lane[g-1].Time.Equal(lane[j].Time) {
				g--
			}
			groupMoving := false
			for x := g; x <= j; x++ {
				next[x] = best
				groupMoving = groupMoving || moving(lane[x])
			}
			if groupMoving {
				best = lane[j].Time
			}
			j = g - 1
		}
		var merges []time.Time
		for _, e := range lane {
			if e.Stage == "merge" && e.Step == "verdict" && e.Kind == flowevent.KindCompleted {
				merges = append(merges, e.Time)
			}
		}
		for i, e := range lane {
			// A drilled attempt's stop is the drill's own (labelled) signal;
			// a quarantined attempt's is already on the andon. Every other
			// first stop of an attempt is a delivery stop, with the delivery
			// stop's resolution even when the generic rule would also list
			// it (an uncertain stopped-safely verdict).
			r := key(k, i)
			stop := deliveryStop(e) && !drilled[r] && !quarantinedRun[r] && stopOf[r].ID == e.ID
			if !andon(e) && !stop {
				continue
			}
			item := FactoryIncident{ID: e.ID, Time: e.Time, Lane: k, Issue: e.Issue, Attempt: e.Attempt, Station: ctx.station(e), Kind: e.Kind, Diagnostic: e.Diagnostic}
			if item.Diagnostic == "" {
				item.Diagnostic = CauseUnknown
			}
			// Resolved by the earliest of: the next moving event strictly
			// after it, or a retained merge at or after its own instant (for
			// example a cleanup quarantine recorded at the merge verdict),
			// even if the issue was reopened since.
			at := next[i]
			if stop {
				// A delivery stop ends its run: a sibling module's progress
				// is no recovery. Only a new run of the module on the flow,
				// or a passed production verification of the module whose
				// run started after the stop, resolves it (then the merges).
				item.DeliveryStop = true
				at = time.Time{}
				if j := retryAfter(lane, i); j >= 0 {
					at = lane[j].Time
				}
				for _, v := range verifications[moduleKey(e)] {
					if v.started.After(e.Time) && (at.IsZero() || v.verified.Before(at)) {
						at = v.verified
					}
				}
			}
			for _, m := range merges {
				// A delivery stop follows its merge: only a strictly later
				// merge of the flow (a new delivery) resolves it.
				if m.After(e.Time) || (!stop && m.Equal(e.Time)) {
					if at.IsZero() || m.Before(at) {
						at = m
					}
					break
				}
			}
			if !at.IsZero() {
				item.Resolved, item.ResolvedAt = true, &at
			}
			if outerStage(e.Stage) && flowevent.IsName(e.Attributes[AttributeModule]) {
				item.Module = e.Attributes[AttributeModule]
				if drilled[r] {
					item.Drill, item.DrillRollbackFailed = !drillFailed[r], drillFailed[r]
				}
				if e.Kind == flowevent.KindQuarantined && e.Time.After(unblocked[moduleKey(e)]) {
					item.Blocking = true
					if b := blocked[moduleKey(e)]; b == nil || e.Time.After(b.Since) {
						blocked[moduleKey(e)] = &FactoryBlockedModule{Repository: e.Repository, Module: item.Module, Since: e.Time, Incident: e.ID, Lane: k, Issue: e.Issue}
					}
				}
				if e.Step == OuterStepApproval && e.Diagnostic == DiagnosticAwaitingApproval && !item.Resolved {
					if b := waiting[moduleKey(e)]; b == nil || e.Time.After(b.Since) {
						waiting[moduleKey(e)] = &FactoryBlockedModule{Repository: e.Repository, Module: item.Module, Since: e.Time, Incident: e.ID, Lane: k, Issue: e.Issue}
					}
				}
			}
			out.Total++
			if !item.Resolved {
				out.Open++
			}
			out.Items = append(out.Items, item)
		}
	}
	sort.SliceStable(out.Items, func(i, j int) bool {
		a, b := out.Items[i], out.Items[j]
		if a.Resolved != b.Resolved {
			return !a.Resolved
		}
		if !a.Time.Equal(b.Time) {
			return a.Time.After(b.Time)
		}
		return a.ID < b.ID
	})
	if len(out.Items) > MaxFactoryIncidents {
		out.Items = out.Items[:MaxFactoryIncidents]
	}
	out.Blocked = byModule(blocked)
	out.AwaitingApproval = byModule(waiting)
	return out
}

// retryAfter is the index of the event that restarts the delivery stop at
// lane[i], or -1: the first event strictly later of the same module and
// revision after which the progress bar no longer shows the module stopped.
// It replays the module's valid outer events of the revision through the
// bar's own moduleRun, so it compares a retry against where the attempt is
// stopped now (after a rollback, the deploy rather than the stage of the
// first stop verdict) and the two never disagree. Nothing else on the lane
// restarts it: not a sibling module, another revision, or an event without
// a valid revision.
func retryAfter(lane []flowevent.Event, i int) int {
	e := lane[i]
	k := changeKey(e)
	r := newModuleRun(e.Attributes[AttributeModule])
	for j := range lane {
		x := &lane[j]
		if !validOuter(*x) || changeKey(*x) != k {
			continue
		}
		stopped := r.state != ""
		r.step(x)
		if j > i && stopped && r.state == "" && x.Time.After(e.Time) {
			return j
		}
	}
	return -1
}

// byModule lists modules by repository and module (nil when none).
func byModule(m map[string]*FactoryBlockedModule) []FactoryBlockedModule {
	var out []FactoryBlockedModule
	for _, b := range m {
		out = append(out, *b)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Repository != b.Repository {
			return a.Repository < b.Repository
		}
		return a.Module < b.Module
	})
	return out
}
