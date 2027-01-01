package flowconsole

import (
	"cmp"
	"math"
	"slices"
	"sort"
)

// The engine efficiency panel (issue #1672, epic #1658) derives a few rates
// from the per-attempt engine self-reports of /api/factory (engine.go,
// issue #1670) over the same window as the rest of the factory view, in
// total and per engine revision. Like the blocks it reads, every figure is
// an unauthenticated self-report of the coding engine, except the launcher's
// own budget inference: it is shown, never used to classify, stop, retry,
// admit or rank a flow, and no other figure reads it. It reads only the
// blocks FactoryFor already exposes, so it carries nothing per run or per
// step. See docs/operations/flow-console.md (Engine efficiency panel).

// EngineEfficiencyVersion versions the panel's own shape inside
// ai-sdlc.flow-factory/v1: a consumer reads the panel only when it knows
// this version.
const EngineEfficiencyVersion = "ai-sdlc.flow-factory.engine-efficiency/v1"

// MaxEngineRevisions bounds the named revision groups of the breakdown; the
// rest are merged into EngineRevisionOther.
const MaxEngineRevisions = 16

// Revision groups besides a 12-hex engine revision: a flow whose blocks
// report several revisions, none, a flow without any block, and the named
// revisions past MaxEngineRevisions.
const (
	EngineRevisionMixed   = "mixed"
	EngineRevisionUnknown = "unknown"
	EngineRevisionNone    = "none"
	EngineRevisionOther   = "other"
)

// FactoryEngineRate is one derived rate: Numerator over Denominator, Value
// null when the denominator is 0, and Unavailable the units of Unit
// (attempts, or flows for the usage rate) that could not be counted.
type FactoryEngineRate struct {
	Unit        string   `json:"unit"`
	Numerator   int64    `json:"numerator"`
	Denominator int64    `json:"denominator"`
	Value       *float64 `json:"value"`
	Unavailable int      `json:"unavailable"`
}

// FactoryEngineBudget is the budget-exhaustion rate (steps or seconds) with
// its split by budget kind over the same denominator.
type FactoryEngineBudget struct {
	FactoryEngineRate
	ByKind FactoryEngineBudgetKinds `json:"byKind"`
}

// FactoryEngineBudgetKinds are the launcher's budget kinds that end an
// attempt (enginetelemetry.LauncherBudgetKinds without none).
type FactoryEngineBudgetKinds struct {
	Steps   FactoryEngineRate `json:"steps"`
	Seconds FactoryEngineRate `json:"seconds"`
}

// FactoryEngineShare is the median share of an attempt's run spent waiting
// for the model provider: the nearest-rank median (the lower middle value
// for an even count) of modelWaitMs / runMs over Samples attempts, null
// without one.
type FactoryEngineShare struct {
	Unit        string   `json:"unit"`
	Median      *float64 `json:"median"`
	Samples     int      `json:"samples"`
	Unavailable int      `json:"unavailable"`
}

// FactoryEngineMetrics are the panel's rates over a set of flows: Flows of
// which Delivered were delivered, the Attempts their engine blocks carry,
// and of those the WithoutTelemetry ones (no valid run, or stopped before
// the worker exited: issue #1702), which no rate counts as zeros.
type FactoryEngineMetrics struct {
	Flows                   int                 `json:"flows"`
	Delivered               int                 `json:"delivered"`
	Attempts                int                 `json:"attempts"`
	WithoutTelemetry        int                 `json:"withoutTelemetry"`
	ToolCallEfficiency      FactoryEngineRate   `json:"toolCallEfficiency"`
	BudgetExhaustionRate    FactoryEngineBudget `json:"budgetExhaustionRate"`
	NoChangeRate            FactoryEngineRate   `json:"noChangeRate"`
	UsagePerDeliveredChange FactoryEngineRate   `json:"usagePerDeliveredChange"`
	ModelWaitShare          FactoryEngineShare  `json:"modelWaitShare"`
}

// FactoryEngineRevision is one revision group's rates.
type FactoryEngineRevision struct {
	Revision string               `json:"revision"`
	Metrics  FactoryEngineMetrics `json:"metrics"`
}

// FactoryEngineEfficiency is the panel: the rates over every flow of the
// window (counted before the flow list is bounded) and per revision group.
type FactoryEngineEfficiency struct {
	Version      string                  `json:"version"`
	SelfReported bool                    `json:"selfReported"`
	Metrics      FactoryEngineMetrics    `json:"metrics"`
	ByRevision   []FactoryEngineRevision `json:"byRevision"`
}

// Rate units.
const (
	engineUnitToolCall = "tool call"
	engineUnitAttempt  = "attempt"
	engineUnitUsage    = "input+output units per delivered flow"
)

// engineTally accumulates the panel's figures over flows.
type engineTally struct {
	flows, delivered, attempts                 int
	withoutTelemetry                           int
	toolOK, toolCalls                          int64
	toolUnavailable                            int
	budgets, steps, seconds, budgetUnavailable int
	exits, noChange, exitUnavailable           int
	usage                                      int64
	usageSeen                                  bool
	usageUnavailable                           int
	shares                                     []float64
	shareUnavailable                           int
}

// consistentCounts are an attempt's counts when they are consistent as the
// engine writes them (sc-agent-cli src/utils/telemetry.ts, summed over the
// valid runs with the same saturation): tool calls are ok + errors +
// refused, valid runs at most the runs and failed model calls at most the
// model calls. Otherwise, or without counts, nil: a self-report that
// contradicts itself is not counted, so one forged block cannot dominate a
// rate.
func consistentCounts(c *FactoryEngineCounts) *FactoryEngineCounts {
	if !c.known() || saturating(saturating(*c.ToolOK, *c.ToolErrors), *c.ToolRefused) != *c.ToolCalls || c.ValidRuns > c.Runs || *c.FailedModelCalls > *c.ModelCalls {
		return nil
	}
	return c
}

func (t *engineTally) addFlow(f FactoryFlow) {
	t.flows++
	if f.Outcome == OutcomeDelivered {
		t.delivered++
	}
	// A flow that started an execution (a station at or past generation on
	// its path) but carries no block, a flow whose path is empty (whether
	// it ran is unknown), or a flow with an attempt whose usage is absent or
	// covers only some of its runs, leaves its usage unknown: the usage
	// rate is then a lower bound. Only a flow whose path shows it never ran
	// the engine (refused at admission, already satisfied, still in intake)
	// has no usage to miss (issues #1698, #1702). A lane the hub truncated
	// may have lost its generation events but keeps the later stations.
	usageKnown := len(f.Engine) > 0 || (len(f.Path) > 0 && !slices.ContainsFunc(f.Path, ranEngineStation))
	for _, e := range f.Engine {
		t.attempts++
		if !e.telemetryKnown() {
			t.withoutTelemetry++
		}
		counts, usage, timing := consistentCounts(e.Counts), e.Usage, e.Time
		if e.Counts != nil && e.Counts.ValidRuns == 0 {
			// Without a valid run the totals are zeros of nothing.
			counts, usage, timing = nil, nil, nil
		}
		if counts != nil {
			t.toolOK, t.toolCalls = saturating(t.toolOK, *counts.ToolOK), saturating(t.toolCalls, *counts.ToolCalls)
		} else {
			t.toolUnavailable++
		}
		switch e.LauncherBudget {
		case "steps":
			t.budgets++
			t.steps++
		case "seconds":
			t.budgets++
			t.seconds++
		case "none":
			t.budgets++
		default:
			t.budgetUnavailable++
		}
		if e.ExitKind != "" {
			t.exits++
			if e.ExitKind == "no_changes" {
				t.noChange++
			}
		} else {
			t.exitUnavailable++
		}
		if usage != nil {
			t.usage = saturating(t.usage, saturating(usage.Input, usage.Output))
			t.usageSeen = true
			if counts != nil && counts.ValidRuns < counts.Runs {
				usageKnown = false
			}
		} else {
			usageKnown = false
		}
		if timing != nil && timing.RunMs > 0 && timing.ModelWaitMs <= timing.RunMs {
			t.shares = append(t.shares, float64(timing.ModelWaitMs)/float64(timing.RunMs))
		} else {
			t.shareUnavailable++
		}
	}
	if !usageKnown {
		t.usageUnavailable++
	}
}

// ranEngineStation reports a station at or past generation: a flow whose
// path holds one started an execution, even when the hub evicted its
// earlier events (issue #1702).
func ranEngineStation(station string) bool {
	return station != "" && station != "intake" && station != "admission"
}

func (t *engineTally) merge(o engineTally) {
	t.flows += o.flows
	t.delivered += o.delivered
	t.attempts += o.attempts
	t.withoutTelemetry += o.withoutTelemetry
	t.toolOK, t.toolCalls = saturating(t.toolOK, o.toolOK), saturating(t.toolCalls, o.toolCalls)
	t.toolUnavailable += o.toolUnavailable
	t.budgets += o.budgets
	t.steps += o.steps
	t.seconds += o.seconds
	t.budgetUnavailable += o.budgetUnavailable
	t.exits += o.exits
	t.noChange += o.noChange
	t.exitUnavailable += o.exitUnavailable
	t.usage = saturating(t.usage, o.usage)
	t.usageSeen = t.usageSeen || o.usageSeen
	t.usageUnavailable += o.usageUnavailable
	t.shares = append(t.shares, o.shares...)
	t.shareUnavailable += o.shareUnavailable
}

func engineRate(unit string, n, d int64, unavailable int) FactoryEngineRate {
	r := FactoryEngineRate{Unit: unit, Numerator: n, Denominator: d, Unavailable: unavailable}
	if d > 0 {
		v := float64(n) / float64(d)
		r.Value = &v
	}
	return r
}

func (t engineTally) metrics() FactoryEngineMetrics {
	usage := engineRate(engineUnitUsage, t.usage, int64(t.delivered), t.usageUnavailable)
	if !t.usageSeen {
		// No attempt reported usage: the rate is unknown, not zero.
		usage.Value = nil
	}
	share := FactoryEngineShare{Unit: engineUnitAttempt, Samples: len(t.shares), Unavailable: t.shareUnavailable}
	if len(t.shares) > 0 {
		s := slices.Clone(t.shares)
		slices.Sort(s)
		m := s[int(math.Ceil(0.5*float64(len(s))))-1]
		share.Median = &m
	}
	return FactoryEngineMetrics{
		Flows: t.flows, Delivered: t.delivered, Attempts: t.attempts, WithoutTelemetry: t.withoutTelemetry,
		ToolCallEfficiency: engineRate(engineUnitToolCall, t.toolOK, t.toolCalls, t.toolUnavailable),
		BudgetExhaustionRate: FactoryEngineBudget{
			FactoryEngineRate: engineRate(engineUnitAttempt, int64(t.steps+t.seconds), int64(t.budgets), t.budgetUnavailable),
			ByKind: FactoryEngineBudgetKinds{
				Steps:   engineRate(engineUnitAttempt, int64(t.steps), int64(t.budgets), t.budgetUnavailable),
				Seconds: engineRate(engineUnitAttempt, int64(t.seconds), int64(t.budgets), t.budgetUnavailable),
			},
		},
		NoChangeRate:            engineRate(engineUnitAttempt, int64(t.noChange), int64(t.exits), t.exitUnavailable),
		UsagePerDeliveredChange: usage,
		ModelWaitShare:          share,
	}
}

// flowRevision is a flow's revision group: its blocks' one revision, mixed
// when they report several, unknown when none reports one, none without a
// block.
func flowRevision(f FactoryFlow) string {
	if len(f.Engine) == 0 {
		return EngineRevisionNone
	}
	revision := ""
	for _, e := range f.Engine {
		switch {
		case e.Revision == "":
		case revision == "":
			revision = e.Revision
		case revision != e.Revision:
			return EngineRevisionMixed
		}
	}
	if revision == "" {
		return EngineRevisionUnknown
	}
	return revision
}

// engineEfficiency is the panel over flows: every flow of the window, before
// the list is bounded. Named revisions are listed by flow count, then name;
// past MaxEngineRevisions the rest are merged into other, followed by
// mixed, unknown and none, each only when it holds a flow.
func engineEfficiency(flows []FactoryFlow) FactoryEngineEfficiency {
	var total engineTally
	groups := map[string]*engineTally{}
	for _, f := range flows {
		total.addFlow(f)
		k := flowRevision(f)
		if groups[k] == nil {
			groups[k] = &engineTally{}
		}
		groups[k].addFlow(f)
	}
	var named []string
	for k := range groups {
		if hex12(k) {
			named = append(named, k)
		}
	}
	sort.Slice(named, func(i, j int) bool {
		a, b := groups[named[i]], groups[named[j]]
		return cmp.Or(cmp.Compare(b.flows, a.flows), cmp.Compare(named[i], named[j])) < 0
	})
	out := FactoryEngineEfficiency{Version: EngineEfficiencyVersion, SelfReported: true, Metrics: total.metrics(), ByRevision: []FactoryEngineRevision{}}
	var other *engineTally
	for i, k := range named {
		if i < MaxEngineRevisions {
			out.ByRevision = append(out.ByRevision, FactoryEngineRevision{Revision: k, Metrics: groups[k].metrics()})
			continue
		}
		if other == nil {
			other = &engineTally{}
		}
		other.merge(*groups[k])
	}
	if other != nil {
		out.ByRevision = append(out.ByRevision, FactoryEngineRevision{Revision: EngineRevisionOther, Metrics: other.metrics()})
	}
	for _, k := range []string{EngineRevisionMixed, EngineRevisionUnknown, EngineRevisionNone} {
		if g := groups[k]; g != nil {
			out.ByRevision = append(out.ByRevision, FactoryEngineRevision{Revision: k, Metrics: g.metrics()})
		}
	}
	return out
}
