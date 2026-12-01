package flowconsole

import (
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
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
}

// FactoryFailure is one group of failed flows: same category and cause.
type FactoryFailure struct {
	Category string `json:"category"`
	Station  string `json:"station"`
	Cause    string `json:"cause"`
	Count    int    `json:"count"`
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
type FactoryIncidents struct {
	Total int               `json:"total"`
	Open  int               `json:"open"`
	Items []FactoryIncident `json:"items"`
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
	case "verification":
		if e.Step == "repair" {
			return "repair"
		}
		return "verification"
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
var terminalSteps = map[string]bool{"verdict": true, "stop": true, "round": true, "repair": true, "decision": true}

// label reports admission steps that only label a rejection after the work
// ended (see admissions in derive.go): never a stop or a start.
func label(e flowevent.Event) bool {
	return e.Stage == "admission" && (e.Step == "issue-closed" || e.Step == "after-issue-closed" || e.Step == "after-work-stopped")
}

func stopKind(kind string) bool {
	return kind == flowevent.KindFailed || kind == flowevent.KindStoppedSafely
}

// start reports an event that starts or resumes work of a flow: a queued,
// claimed or retried stage, an accepted admission, a planned work item, a
// forwarded repair, or an external review round or child.
func start(e flowevent.Event) bool {
	switch {
	case label(e) || e.Stage == "intake":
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
	if e.Stage == "verification" && e.Step == "verdict" && e.Kind == flowevent.KindFailed {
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

// andon reports the abnormal situations listed as incidents: quarantines,
// blocks (a lapsed lease, a passed deadline, a person needed), uncertain
// stops, failed or abandoned tool runs, uncertain forge replies and
// resolutions, stale queue waits, model server errors and uncertain model
// calls.
func andon(e flowevent.Event) bool {
	d := e.Diagnostic
	switch e.Kind {
	case flowevent.KindQuarantined, flowevent.KindBlocked:
		return true
	case flowevent.KindStoppedSafely:
		return strings.Contains(d, "uncertain")
	case flowevent.KindWaiting:
		return d == "stale-wait"
	case flowevent.KindDegraded:
		switch d {
		case "tool-error", "tool-abandoned", "reply-uncertain", "resolve-uncertain", "model-call-uncertain", "model-call-ambiguous":
			return true
		}
		return strings.HasPrefix(d, "model-status-5")
	}
	return false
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
		if e.Attempt > f.Attempts {
			f.Attempts = e.Attempt
		}
		if label(*e) {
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
		case stopKind(e.Kind):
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
			if e.Stage == "verification" && e.Step == "repair" && stop != nil && stop.Stage == "verification" && stop.Step == "verdict" {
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
			laneBlock = e
		}
		// Where the work item is now.
		p := positions[e.WorkItem]
		switch {
		case e.Kind == flowevent.KindWaiting && e.Diagnostic != "stale-wait":
			p = position{station, "queued", e.Time}
		case e.Kind == flowevent.KindStarted || e.Kind == flowevent.KindRetried:
			p = position{station, "working", e.Time}
		case e.Kind == flowevent.KindProgressed && station == "repair":
			p = position{"repair", "queued", e.Time}
		case e.Kind == flowevent.KindProgressed:
			p = position{station, "working", e.Time}
		case e.Stage == "planning" && e.Kind == flowevent.KindCompleted && e.Attributes["status"] == "blocked":
			// A work item planned as blocked (waiting for a person, or for a
			// dependency that failed) is blocked before generation until its
			// work starts.
			p = position{nextStation[station], "blocked", e.Time}
		case e.Kind == flowevent.KindCompleted:
			p = position{nextStation[station], "queued", e.Time}
		case e.Kind == flowevent.KindBlocked || e.Kind == flowevent.KindQuarantined:
			p = position{station, "blocked", e.Time}
		case stopKind(e.Kind):
			p = position{station, "stopped", e.Time}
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
		case stop.Kind == flowevent.KindFailed:
			f.Category = f.Station + "-refused"
		default:
			f.Category = f.Station + "-stopped"
		}
		if trigger != nil {
			f.Trigger = &FactoryCause{Station: ctx.station(*trigger), Cause: cause(*trigger)}
		}
	default:
		f.Outcome, f.Category, f.Decided = OutcomeInProgress, CategoryInProgress, ref(events[len(events)-1])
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
			p = position{"admission", "queued", f.Last}
		}
		if p.state == "stopped" {
			p.state = "queued"
		}
		f.Station, f.State = p.station, p.state
		if laneBlock != nil {
			f.State = "blocked"
		}
	}
	return f
}

// Factory computes the factory document over events (any order), read at
// now, with the source's status and DefaultStaleWait.
func Factory(events []flowevent.Event, status Status, now time.Time) FactoryDocument {
	return FactoryWith(events, status, now, DefaultStaleWait)
}

// FactoryWith is Factory with the console's stale-wait threshold, which
// flags open waits (the collector's own stale-wait marker wins when present).
func FactoryWith(events []flowevent.Event, status Status, now time.Time, staleWait time.Duration) FactoryDocument {
	if staleWait <= 0 {
		staleWait = DefaultStaleWait
	}
	now = now.UTC()
	list := append([]flowevent.Event(nil), events...)
	flowevent.Sort(list)
	doc := FactoryDocument{Version: FactoryVersion, Failures: []FactoryFailure{}, Flows: []FactoryFlow{},
		Window: FactoryWindow{Now: now, Events: len(list), Source: status.Source, Span: status.Window, Truncated: status.Truncated},
		Lots:   FactoryLots{Buckets: []FactoryBucket{}, Deliveries: []FactoryDelivery{}}, Incidents: FactoryIncidents{Items: []FactoryIncident{}}}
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
		y := &doc.Yield
		y.Flows++
		switch f.Outcome {
		case OutcomeDelivered:
			y.Delivered++
			if !f.Repaired {
				y.FirstPass++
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
				doc.Lots.Deliveries = append(doc.Lots.Deliveries, FactoryDelivery{Lane: k, Issue: e.Issue, Time: e.Time, LeadTimeMs: lead, Attempt: e.Attempt})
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
		return a.Cause < b.Cause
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
	if len(flows) > MaxFactoryFlows {
		flows = flows[:MaxFactoryFlows]
	}
	doc.Flows = flows
	return doc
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
			if stopKind(e.Kind) {
				if e.Kind == flowevent.KindFailed {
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

func incidents(byLane map[string][]flowevent.Event, lanes []string) FactoryIncidents {
	out := FactoryIncidents{Items: []FactoryIncident{}}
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
			if !andon(e) {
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
			for _, m := range merges {
				if !m.Before(e.Time) {
					if at.IsZero() || m.Before(at) {
						at = m
					}
					break
				}
			}
			if !at.IsZero() {
				item.Resolved, item.ResolvedAt = true, &at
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
	return out
}
