package flowconsole

import (
	"slices"
	"strconv"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/enginetelemetry"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// The engine self-report of an execution attempt (issue #1670,
// docs/operations/engine-telemetry.md) reaches the flow contract as one
// execution/engine event per attempt whose row the console may read. Every
// value is an unauthenticated self-report of the coding engine: it is shown
// and counted, never used to classify, stop or rank a flow. Its attributes:
//   - status and reason: the attempt's validation status (valid, partial,
//     tampered, unavailable) and why it is not valid;
//   - revision: the engine commit's first 12 hex characters;
//   - engineExit: the last run's self-reported exit kind;
//   - engineBudget: <reported>.<launcher>.<agreement>, the budget the
//     engine reported (or unreported), the launcher's own authoritative
//     budget inference and whether they agree (for example
//     seconds.steps.disagree); omitted for an attempt stopped before its
//     worker exited, which has no launcher inference;
//   - engineCounts: u<runs>.v<valid runs>.i<iterations>.m<model calls>.
//     f<failed model calls>.t<tool calls>.o<ok>.e<errors>.r<refused>.
//     c<MCP tool calls>.w<refused writes>.n<files written>; without a valid
//     run only u<runs>.v0, the other counts being unknown (issue #1702), and
//     omitted for an attempt stopped before its worker exited, whose runs
//     are unknown too;
//   - generationEnded: for an attempt without a valid run, how the launcher
//     itself ended the generation when it was not a clean exit
//     (candidate.GenerationEnded: step-budget, time-budget, livelock,
//     model-failure or unbuilt-final-edit), from the worker's exit code; an
//     attempt with a valid run has all eight other attributes and its
//     launcher budget in engineBudget;
//   - engineUsage: p<input>.c<output>.x<cached input>.b<largest request
//     bytes>, the provider's usage counts;
//   - engineTime: w<model wait ms>.r<run ms>.t<total ms>.
//
// A value longer than an attribute admits (64 characters) is omitted, as
// every attribute that does not fit the contract.
const (
	AttributeEngineExit   = "engineExit"
	AttributeEngineBudget = "engineBudget"
	AttributeEngineCounts = "engineCounts"
	AttributeEngineUsage  = "engineUsage"
	AttributeEngineTime   = "engineTime"
	engineUnreported      = "unreported"
	// attributeGenerationEnded is the launcher's end of a generation, the
	// same attribute as on the execution/candidate event.
	attributeGenerationEnded = "generationEnded"
)

var (
	engineCountKeys = []string{"u", "v", "i", "m", "f", "t", "o", "e", "r", "c", "w", "n"}
	// engineRunKeys are the counts of an attempt without a valid run.
	engineRunKeys   = []string{"u", "v"}
	engineUsageKeys = []string{"p", "c", "x", "b"}
	engineTimeKeys  = []string{"w", "r", "t"}
)

// engineAttributes are the execution/engine event attributes of a row.
func engineAttributes(e *store.FlowEngine) map[string]string {
	revision := ""
	if len(e.EngineRevision) >= 12 {
		revision = e.EngineRevision[:12]
	}
	reported := e.BudgetKind
	if reported == "" {
		reported = engineUnreported
	}
	budget := reported + "." + e.LauncherBudget + "." + e.BudgetAgreement
	// Without a valid run nothing was counted: the stored zeros are not
	// data (issue #1702). Usage and time are omitted, the counts keep only
	// the runs seen, and the launcher's own end of the generation is named
	// instead. An attempt stopped before its worker exited has no runs or
	// launcher inference to show either.
	if e.ValidRuns == 0 {
		counts, ended := packCounts(engineRunKeys, int64(e.Runs), 0), generationEnded(&e.WorkerExitCode)
		if e.Reason == store.EngineMetricsStoppedBeforeExit {
			budget, counts, ended = "", "", ""
		}
		return attrs("status", e.Status, "reason", e.Reason, "revision", revision, AttributeEngineExit, strings.ReplaceAll(e.ExitKind, "_", "-"),
			AttributeEngineBudget, budget, AttributeEngineCounts, counts, attributeGenerationEnded, ended)
	}
	return attrs("status", e.Status, "reason", e.Reason, "revision", revision, AttributeEngineExit, strings.ReplaceAll(e.ExitKind, "_", "-"),
		AttributeEngineBudget, budget,
		AttributeEngineCounts, packCounts(engineCountKeys, int64(e.Runs), int64(e.ValidRuns), e.Iterations, e.ModelCalls, e.FailedModelCalls,
			e.ToolCalls, e.ToolOK, e.ToolErrors, e.ToolRefused, e.MCPCalls, e.RefusedWrites, e.Files),
		AttributeEngineUsage, packCounts(engineUsageKeys, e.PromptTokens, e.CompletionTokens, e.Cached, e.MaxRequestBytes),
		AttributeEngineTime, packCounts(engineTimeKeys, e.ModelWaitMs, e.RunMs, e.TotalMs))
}

func packCounts(keys []string, values ...int64) string {
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + strconv.FormatInt(values[i], 10)
	}
	return strings.Join(parts, ".")
}

// parseCounts reads a packCounts value with exactly keys, in order, each a
// plain non-negative decimal within the self-report's bound.
func parseCounts(keys []string, raw string) ([]int64, bool) {
	parts := strings.Split(raw, ".")
	if raw == "" || len(parts) != len(keys) {
		return nil, false
	}
	out := make([]int64, len(keys))
	for i, part := range parts {
		digits, ok := strings.CutPrefix(part, keys[i])
		n, err := strconv.ParseInt(digits, 10, 64)
		if !ok || err != nil || n < 0 || n > 1<<53-1 || strconv.FormatInt(n, 10) != digits {
			return nil, false
		}
		out[i] = n
	}
	return out, true
}

// FactoryEngine is one attempt's engine self-report as /api/factory shows
// it. SelfReported is always true: the coding engine wrote every figure and
// same-uid code in its sandbox could have replaced it; LauncherBudget is the
// launcher's own budget inference, which stays authoritative. Without a
// valid run the counts other than runs and validRuns are null (unknown,
// never zero), usage and time are absent, and LauncherEnd names how the
// launcher itself ended the generation when it was not a clean exit; an
// attempt stopped before its worker exited (reason stopped-before-exit) has
// no counts at all. Counts, usage and time are also absent when the event
// omitted them. WorkItem is the event's work item: a lane spans every work
// item of its issue and each numbers its attempts from 1, so the attempt
// alone does not identify a block (issue #1671).
type FactoryEngine struct {
	SelfReported    bool                 `json:"selfReported"`
	WorkItem        string               `json:"workItem,omitempty"`
	Attempt         int                  `json:"attempt"`
	Status          string               `json:"status"`
	Reason          string               `json:"reason,omitempty"`
	Revision        string               `json:"revision,omitempty"`
	ExitKind        string               `json:"exitKind,omitempty"`
	BudgetKind      string               `json:"budgetKind,omitempty"`
	LauncherBudget  string               `json:"launcherBudget,omitempty"`
	BudgetAgreement string               `json:"budgetAgreement,omitempty"`
	LauncherEnd     string               `json:"launcherEnd,omitempty"`
	Counts          *FactoryEngineCounts `json:"counts,omitempty"`
	Usage           *FactoryEngineUsage  `json:"usage,omitempty"`
	Time            *FactoryEngineTime   `json:"time,omitempty"`
}

// FactoryEngineCounts are an attempt's self-reported counts over its valid
// runs; MCPCalls counts every MCP tool call (folded by the engine as _mcp).
// Without a valid run every count but Runs and ValidRuns is nil (null):
// nothing was counted, so the counts are unknown, never zero (issue #1702).
type FactoryEngineCounts struct {
	Runs             int64  `json:"runs"`
	ValidRuns        int64  `json:"validRuns"`
	Iterations       *int64 `json:"iterations"`
	ModelCalls       *int64 `json:"modelCalls"`
	FailedModelCalls *int64 `json:"failedModelCalls"`
	ToolCalls        *int64 `json:"toolCalls"`
	ToolOK           *int64 `json:"toolOk"`
	ToolErrors       *int64 `json:"toolErrors"`
	ToolRefused      *int64 `json:"toolRefused"`
	MCPCalls         *int64 `json:"mcpCalls"`
	RefusedWrites    *int64 `json:"refusedWrites"`
	FilesWritten     *int64 `json:"filesWritten"`
}

// known reports counts that carry data: a valid run, and every count set.
func (c *FactoryEngineCounts) known() bool {
	return c != nil && c.ValidRuns > 0 && c.Iterations != nil && c.ModelCalls != nil && c.FailedModelCalls != nil && c.ToolCalls != nil &&
		c.ToolOK != nil && c.ToolErrors != nil && c.ToolRefused != nil && c.MCPCalls != nil && c.RefusedWrites != nil && c.FilesWritten != nil
}

// telemetryKnown reports an attempt whose engine telemetry carries data: its
// counts are known (a valid run). Every other attempt is one without
// telemetry, counted as such and never summed as zeros.
func (e FactoryEngine) telemetryKnown() bool { return e.Counts.known() }

// FactoryEngineUsage is an attempt's self-reported model usage: input
// (prompt), output (completion) and cached input units as the provider
// counted them, and its largest model request in bytes.
type FactoryEngineUsage struct {
	Input           int64 `json:"input"`
	Output          int64 `json:"output"`
	Cached          int64 `json:"cached"`
	MaxRequestBytes int64 `json:"maxRequestBytes"`
}

// FactoryEngineTime is an attempt's self-reported time split: waiting for
// the model provider, the engine's run and its whole process.
type FactoryEngineTime struct {
	ModelWaitMs int64 `json:"modelWaitMs"`
	RunMs       int64 `json:"runMs"`
	TotalMs     int64 `json:"totalMs"`
}

// FactoryEngineTotals are the window's engine self-reports over every
// flow's attempts: how many attempts carry one per status, how often the
// reported budget agreed with the launcher's, and the totals of the counts
// every attempt's valid runs reported (a tampered attempt's valid runs
// included). An attempt without telemetry (no valid run, including one
// stopped before its worker exited) is counted in WithoutTelemetry and
// never added as zeros; ByLauncherEnd counts those attempts by how the
// launcher ended them (stopped-before-exit for the stopped ones). A total no
// attempt reported is null, not zero. SelfReported is always true.
// Efficiency is the engine efficiency panel over the same flows (issue
// #1672, engine_efficiency.go).
type FactoryEngineTotals struct {
	SelfReported     bool                    `json:"selfReported"`
	Attempts         int                     `json:"attempts"`
	WithoutTelemetry int                     `json:"withoutTelemetry"`
	ByStatus         map[string]int          `json:"byStatus"`
	ByLauncherEnd    map[string]int          `json:"byLauncherEnd"`
	Agreement        map[string]int          `json:"agreement"`
	ModelCalls       *int64                  `json:"modelCalls"`
	ToolCalls        *int64                  `json:"toolCalls"`
	MCPCalls         *int64                  `json:"mcpCalls"`
	UsageInput       *int64                  `json:"usageInput"`
	UsageOutput      *int64                  `json:"usageOutput"`
	ModelWaitMs      *int64                  `json:"modelWaitMs"`
	TotalMs          *int64                  `json:"totalMs"`
	Efficiency       FactoryEngineEfficiency `json:"efficiency"`
}

func newEngineTotals() FactoryEngineTotals {
	return FactoryEngineTotals{SelfReported: true, ByStatus: map[string]int{}, ByLauncherEnd: map[string]int{}, Agreement: map[string]int{}, Efficiency: engineEfficiency(nil)}
}

func saturating(a, b int64) int64 {
	if a > 1<<53-1-b {
		return 1<<53 - 1
	}
	return a + b
}

// addTotal adds v to a total, which becomes known with its first value.
func addTotal(total **int64, v int64) {
	if *total == nil {
		*total = new(int64)
	}
	**total = saturating(**total, v)
}

func (t *FactoryEngineTotals) add(e FactoryEngine) {
	t.Attempts++
	t.ByStatus[e.Status]++
	if e.BudgetAgreement != "" {
		t.Agreement[e.BudgetAgreement]++
	}
	if !e.telemetryKnown() {
		// Nothing was counted for it: it is one attempt without telemetry,
		// never zeros in the totals (issue #1702).
		t.WithoutTelemetry++
		switch {
		case e.Reason == store.EngineMetricsStoppedBeforeExit:
			t.ByLauncherEnd[store.EngineMetricsStoppedBeforeExit]++
		case e.LauncherEnd != "":
			t.ByLauncherEnd[e.LauncherEnd]++
		}
		return
	}
	addTotal(&t.ModelCalls, *e.Counts.ModelCalls)
	addTotal(&t.ToolCalls, *e.Counts.ToolCalls)
	addTotal(&t.MCPCalls, *e.Counts.MCPCalls)
	if e.Usage != nil {
		addTotal(&t.UsageInput, e.Usage.Input)
		addTotal(&t.UsageOutput, e.Usage.Output)
	}
	if e.Time != nil {
		addTotal(&t.ModelWaitMs, e.Time.ModelWaitMs)
		addTotal(&t.TotalMs, e.Time.TotalMs)
	}
}

// engineOf reads an execution/engine event, or false when it is not one or
// its status is outside the closed set. Each other attribute outside its
// form is left out on its own.
func engineOf(e flowevent.Event) (FactoryEngine, bool) {
	status := e.Attributes["status"]
	if !engineEvent(e) || !slices.Contains(attemptStatuses, status) {
		return FactoryEngine{}, false
	}
	out := FactoryEngine{SelfReported: true, WorkItem: e.WorkItem, Attempt: e.Attempt, Status: status}
	if r := e.Attributes["reason"]; r != "" && (slices.Contains(enginetelemetry.TamperedReasons, r) || slices.Contains(enginetelemetry.UnavailableReasons, r) || r == store.EngineMetricsNoRecord || r == store.EngineMetricsStoppedBeforeExit || r == enginetelemetry.ReasonRunsDropped) {
		out.Reason = r
	}
	if r := e.Attributes["revision"]; hex12(r) {
		out.Revision = r
	}
	if k := strings.ReplaceAll(e.Attributes[AttributeEngineExit], "-", "_"); slices.Contains(enginetelemetry.ExitKinds, k) {
		out.ExitKind = k
	}
	if parts := strings.Split(e.Attributes[AttributeEngineBudget], "."); len(parts) == 3 &&
		(parts[0] == engineUnreported || slices.Contains(enginetelemetry.BudgetKinds, parts[0])) &&
		slices.Contains(enginetelemetry.LauncherBudgetKinds, parts[1]) && slices.Contains(budgetAgreements, parts[2]) {
		if parts[0] != engineUnreported {
			out.BudgetKind = parts[0]
		}
		out.LauncherBudget, out.BudgetAgreement = parts[1], parts[2]
	}
	if k := e.Attributes[attributeGenerationEnded]; slices.Contains(launcherEnds, k) {
		out.LauncherEnd = k
	}
	raw := e.Attributes[AttributeEngineCounts]
	if v, ok := parseCounts(engineCountKeys, raw); ok && v[1] > 0 {
		out.Counts = &FactoryEngineCounts{v[0], v[1], &v[2], &v[3], &v[4], &v[5], &v[6], &v[7], &v[8], &v[9], &v[10], &v[11]}
	} else if ok {
		// A recording's full form without a valid run: its zeros are not
		// data, only the runs are known (issue #1702).
		out.Counts = &FactoryEngineCounts{Runs: v[0]}
	} else if v, ok := parseCounts(engineRunKeys, raw); ok && v[1] == 0 {
		out.Counts = &FactoryEngineCounts{Runs: v[0]}
	}
	// Without a valid run, or stopped before its worker exited, nothing was
	// counted: usage and time stay absent whatever the event carries.
	if (out.Counts != nil && out.Counts.ValidRuns == 0) || out.Reason == store.EngineMetricsStoppedBeforeExit {
		return out, true
	}
	if v, ok := parseCounts(engineUsageKeys, e.Attributes[AttributeEngineUsage]); ok {
		out.Usage = &FactoryEngineUsage{v[0], v[1], v[2], v[3]}
	}
	if v, ok := parseCounts(engineTimeKeys, e.Attributes[AttributeEngineTime]); ok {
		out.Time = &FactoryEngineTime{v[0], v[1], v[2]}
	}
	return out, true
}

// launcherEnds are the launcher's ends of a generation an engine event may
// name (candidate.GenerationEnded).
var launcherEnds = []string{candidate.GenerationEndedStepBudget, candidate.GenerationEndedTimeBudget, candidate.GenerationEndedLivelock,
	candidate.GenerationEndedModelFailure, candidate.GenerationEndedUnbuiltFinalEdit}

var (
	attemptStatuses  = []string{enginetelemetry.AttemptValid, enginetelemetry.AttemptPartial, enginetelemetry.AttemptTampered, enginetelemetry.AttemptUnavailable}
	budgetAgreements = []string{enginetelemetry.BudgetAgree, enginetelemetry.BudgetDisagree, enginetelemetry.BudgetUnknown}
)

func hex12(s string) bool {
	if len(s) != 12 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// enginesOf is a flow's engine self-reports, one per execution attempt that
// carries one, in event order, or nil when none does.
func enginesOf(lane []flowevent.Event) []FactoryEngine {
	var out []FactoryEngine
	for _, e := range lane {
		if engine, ok := engineOf(e); ok {
			out = append(out, engine)
		}
	}
	return out
}

// engineEvent reports an execution/engine event: an engine self-report,
// read only through enginesOf and never by a derivation of the flow.
func engineEvent(e flowevent.Event) bool { return e.Stage == "execution" && e.Step == "engine" }

// withoutEngine is events without the engine self-report events, so that no
// figure, outcome, incident, window or timing derived from a flow depends
// on them; the self-reports stay readable through enginesOf.
func withoutEngine(events []flowevent.Event) []flowevent.Event {
	out := make([]flowevent.Event, 0, len(events))
	for _, e := range events {
		if !engineEvent(e) {
			out = append(out, e)
		}
	}
	return out
}
