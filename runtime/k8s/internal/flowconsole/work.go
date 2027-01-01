package flowconsole

import (
	"sort"
	"strconv"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
)

// WorkVersion identifies the /api/work document.
const WorkVersion = "ai-sdlc.flow-work/v1"

// WorkSplit totals the generative and automated work of a set of events.
//
// Counts: ModelCalls are progressed model calls (generative), ToolRuns are
// finished generator Tekton tool runs, AutomatedSteps are finished automated
// events (progressed, completed, failed or stopped-safely).
//
// Times are measured on intervals, never by summing event durations, so no
// moment is counted twice:
//   - A stage is working from its first working event (a claim, or the start
//     of a progressed or terminal event's duration) to its last working
//     event. Queue waits, blocks, quarantines, degradations and the time
//     after the last working event (for example a lapsed lease or a stage
//     still waiting for a person) are not working time. An external review
//     round's span is not working time either, nor is an admission's age
//     (its row spans every revision of the issue; intake, admission and
//     planning count as steps without time): its child attempt's stages
//     are counted as themselves, and only the round's own steps (child
//     derivation, replies, resolutions) count. A failed or stopped
//     publication or merge ends at its verdict: an effect that
//     reconciliation resolved later is a step whose span is cut at the
//     verdict, and a retry of the stage in the same attempt is a span of
//     its own, without the wait before it.
//   - Generative time is the union of model call intervals [time - latency,
//     time]. A generator call's latency runs from the previous hand-off (the
//     first from the model allocation, recorded once the source is ready), so
//     it also holds the executor's local work and proxy queueing between
//     calls, and any Tekton tool run of the same attempt; the overlap with
//     those tool runs is removed. Reviewer call latency is exact.
//   - ActiveMs is the union of the stage spans and steps; a stage span
//     already contains its model call intervals, so adding them changes
//     nothing. AutomatedMs is ActiveMs minus GenerativeMs.
//
// The duration of the generative candidate event (claim to capture) spans
// automated work too; it only bounds the stage and is never counted as
// generative time.
type WorkSplit struct {
	ModelCalls     int   `json:"modelCalls"`
	GenerativeMs   int64 `json:"generativeMs"`
	AutomatedSteps int   `json:"automatedSteps"`
	AutomatedMs    int64 `json:"automatedMs"`
	ToolRuns       int   `json:"toolRuns"`
	ActiveMs       int64 `json:"activeMs"`
}

// WorkDocument is the /api/work body: the split over the console's retained
// history, overall and per lane (flowevent.Event.Lane keys). Overall sums
// the lanes: work of different issues running at once is counted for each.
type WorkDocument struct {
	Version string               `json:"version"`
	Overall WorkSplit            `json:"overall"`
	Lanes   map[string]WorkSplit `json:"lanes"`
}

type span struct{ a, b time.Time }

func (s span) ok() bool { return s.b.After(s.a) }

// union merges spans and returns them sorted and disjoint.
func union(spans []span) []span {
	list := make([]span, 0, len(spans))
	for _, s := range spans {
		if s.ok() {
			list = append(list, s)
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].a.Before(list[j].a) })
	var out []span
	for _, s := range list {
		if n := len(out); n > 0 && !s.a.After(out[n-1].b) {
			if s.b.After(out[n-1].b) {
				out[n-1].b = s.b
			}
			continue
		}
		out = append(out, s)
	}
	return out
}

func length(spans []span) int64 {
	var total time.Duration
	for _, s := range union(spans) {
		total += s.b.Sub(s.a)
	}
	return total.Milliseconds()
}

// subtract removes the disjoint, sorted spans cut from s.
func subtract(s span, cut []span) []span {
	out := []span{}
	cur := s
	for _, c := range cut {
		if !c.b.After(cur.a) || !c.a.Before(cur.b) {
			continue
		}
		if c.a.After(cur.a) {
			out = append(out, span{cur.a, c.a})
		}
		if c.b.Before(cur.b) {
			cur.a = c.b
		} else {
			return out
		}
	}
	if cur.ok() {
		out = append(out, cur)
	}
	return out
}

func before(e flowevent.Event, ms int64) span {
	return span{e.Time.Add(-time.Duration(ms) * time.Millisecond), e.Time}
}

// Work computes the split of each lane and their sum.
func Work(events []flowevent.Event) WorkDocument {
	byLane := map[string][]flowevent.Event{}
	for _, e := range withoutEngine(events) {
		byLane[e.Lane()] = append(byLane[e.Lane()], e)
	}
	doc := WorkDocument{Version: WorkVersion, Lanes: make(map[string]WorkSplit, len(byLane))}
	for lane, list := range byLane {
		w := LaneWork(list)
		doc.Lanes[lane] = w
		doc.Overall.ModelCalls += w.ModelCalls
		doc.Overall.GenerativeMs += w.GenerativeMs
		doc.Overall.AutomatedSteps += w.AutomatedSteps
		doc.Overall.AutomatedMs += w.AutomatedMs
		doc.Overall.ToolRuns += w.ToolRuns
		doc.Overall.ActiveMs += w.ActiveMs
	}
	return doc
}

// LaneWork computes the split of one lane's events (see WorkSplit).
func LaneWork(events []flowevent.Event) WorkSplit {
	events = withoutEngine(events)
	var w WorkSplit
	type segment struct {
		first, last time.Time
	}
	segments := map[string]*segment{}
	attempt := func(e flowevent.Event) string { return e.WorkItem + "/" + strconv.Itoa(e.Attempt) }
	// A failed or stopped publication or merge ends at its verdict: an effect
	// that reconciliation resolved later (often hours after, once the claim
	// had settled; see reconciled in derive.go) is not working time, so a
	// span after such a verdict is cut at the verdict unless a new run of the
	// stage (a claimed retry of the same attempt, for example a merge retried
	// after its effect was sealed not sent) started in between.
	// Each run after a refusal is its own span: the wait between a refusal and
	// its retry (often the quarantine that reconciliation had to settle
	// first) is not working time either.
	verdicts, runs := map[string][]time.Time{}, map[string][]time.Time{}
	for _, e := range events {
		if e.Stage != "publication" && e.Stage != "merge" {
			continue
		}
		key := attempt(e) + "/" + e.Stage
		switch {
		case e.Step == "verdict" && (e.Kind == flowevent.KindFailed || e.Kind == flowevent.KindStoppedSafely):
			verdicts[key] = append(verdicts[key], e.Time)
		case e.Kind == flowevent.KindStarted:
			runs[key] = append(runs[key], e.Time)
		}
	}
	// settled returns the latest refusal before end when no run started
	// between them; run numbers a span by the refusals before its end.
	settled := func(key string, end time.Time) (time.Time, bool) {
		var last time.Time
		for _, v := range verdicts[key] {
			if v.Before(end) && v.After(last) {
				last = v
			}
		}
		if last.IsZero() {
			return last, false
		}
		for _, r := range runs[key] {
			if r.After(last) && !r.After(end) {
				return last, false
			}
		}
		return last, true
	}
	run := func(key string, end time.Time) string {
		n := 0
		for _, v := range verdicts[key] {
			if v.Before(end) {
				n++
			}
		}
		return strconv.Itoa(n)
	}
	tools := map[string][]span{}
	var calls []flowevent.Event
	var steps []span
	for _, e := range events {
		if e.Kind == flowevent.KindProgressed && e.Step == "model-call" && e.Work == flowevent.WorkGenerative {
			w.ModelCalls++
			calls = append(calls, e)
		}
		if e.Work == flowevent.WorkAutomated {
			switch e.Kind {
			case flowevent.KindProgressed, flowevent.KindCompleted, flowevent.KindFailed, flowevent.KindStoppedSafely:
				w.AutomatedSteps++
			}
			if e.Kind == flowevent.KindProgressed && e.Stage == "execution" && e.Step == "tool-call" {
				w.ToolRuns++
				tools[attempt(e)] = append(tools[attempt(e)], before(e, e.DurationMs))
			}
		}
		var s span
		switch e.Kind {
		case flowevent.KindStarted:
			s = span{e.Time, e.Time}
		case flowevent.KindProgressed:
			d := e.DurationMs
			if d == 0 {
				d = e.LatencyMs
			}
			s = before(e, d)
		case flowevent.KindCompleted, flowevent.KindFailed, flowevent.KindStoppedSafely:
			s = before(e, e.DurationMs)
		default:
			continue // waiting, blocked, quarantined, degraded, retried: not working
		}
		if e.Stage == "external-review" {
			// A round's life (planned to pushed or expired) is mostly the
			// child attempt's own stages and then waiting; only its own steps
			// (derivation, each reply's forge call, each resolution) are work.
			if e.Step == "round" {
				s = span{e.Time, e.Time}
			}
			steps = append(steps, s)
			continue
		}
		key := attempt(e) + "/" + e.Stage
		if len(verdicts[key]) > 0 {
			if t, ok := settled(key, s.b); ok {
				if !s.a.Before(t) {
					continue // wholly after the verdict: a step without time
				}
				s.b = t
			}
			key += "/" + run(key, s.b)
		}
		if e.Stage == "intake" || e.Stage == "admission" || e.Stage == "planning" {
			// Decisions, not runs: the admission row's age spans every
			// revision of the issue, so only the decision's moment counts.
			steps = append(steps, span{e.Time, e.Time})
			continue
		}
		g := segments[key]
		if g == nil {
			g = &segment{first: s.a, last: s.b}
			segments[key] = g
		}
		if s.a.Before(g.first) {
			g.first = s.a
		}
		if s.b.After(g.last) {
			g.last = s.b
		}
	}
	var generative, active []span
	for _, c := range calls {
		s := before(c, c.LatencyMs)
		if c.Stage == "execution" {
			generative = append(generative, subtract(s, union(tools[attempt(c)]))...)
		} else {
			generative = append(generative, s)
		}
	}
	for _, g := range segments {
		active = append(active, span{g.first, g.last})
	}
	active = append(active, steps...)
	// Model calls are progressed events whose span is their latency, so the
	// generative intervals already lie inside the stage spans.
	w.GenerativeMs = length(generative)
	w.ActiveMs = length(active)
	w.AutomatedMs = w.ActiveMs - w.GenerativeMs
	if w.AutomatedMs < 0 {
		w.AutomatedMs = 0
	}
	return w
}
