package flowconsole

import (
	"slices"
	"strconv"
	"strings"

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
//     seconds.steps.disagree);
//   - engineCounts: u<runs>.v<valid runs>.i<iterations>.m<model calls>.
//     f<failed model calls>.t<tool calls>.o<ok>.e<errors>.r<refused>.
//     c<MCP tool calls>.w<refused writes>.n<files written>;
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
)

var (
	engineCountKeys = []string{"u", "v", "i", "m", "f", "t", "o", "e", "r", "c", "w", "n"}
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
	// Without a valid run there is no usage or time to show, only zeros:
	// they are omitted, and the counts keep the runs seen.
	usage, timing := "", ""
	if e.ValidRuns > 0 {
		usage = packCounts(engineUsageKeys, e.PromptTokens, e.CompletionTokens, e.Cached, e.MaxRequestBytes)
		timing = packCounts(engineTimeKeys, e.ModelWaitMs, e.RunMs, e.TotalMs)
	}
	return attrs("status", e.Status, "reason", e.Reason, "revision", revision, AttributeEngineExit, strings.ReplaceAll(e.ExitKind, "_", "-"),
		AttributeEngineBudget, reported+"."+e.LauncherBudget+"."+e.BudgetAgreement,
		AttributeEngineCounts, packCounts(engineCountKeys, int64(e.Runs), int64(e.ValidRuns), e.Iterations, e.ModelCalls, e.FailedModelCalls,
			e.ToolCalls, e.ToolOK, e.ToolErrors, e.ToolRefused, e.MCPCalls, e.RefusedWrites, e.Files),
		AttributeEngineUsage, usage, AttributeEngineTime, timing)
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
// launcher's own budget inference, which stays authoritative. Counts,
// usage and time are absent when the attempt has no valid run or the event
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
	Counts          *FactoryEngineCounts `json:"counts,omitempty"`
	Usage           *FactoryEngineUsage  `json:"usage,omitempty"`
	Time            *FactoryEngineTime   `json:"time,omitempty"`
}

// FactoryEngineCounts are an attempt's self-reported counts over its valid
// runs; MCPCalls counts every MCP tool call (folded by the engine as _mcp).
type FactoryEngineCounts struct {
	Runs             int64 `json:"runs"`
	ValidRuns        int64 `json:"validRuns"`
	Iterations       int64 `json:"iterations"`
	ModelCalls       int64 `json:"modelCalls"`
	FailedModelCalls int64 `json:"failedModelCalls"`
	ToolCalls        int64 `json:"toolCalls"`
	ToolOK           int64 `json:"toolOk"`
	ToolErrors       int64 `json:"toolErrors"`
	ToolRefused      int64 `json:"toolRefused"`
	MCPCalls         int64 `json:"mcpCalls"`
	RefusedWrites    int64 `json:"refusedWrites"`
	FilesWritten     int64 `json:"filesWritten"`
}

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
// included). SelfReported is always true. Efficiency is the engine
// efficiency panel over the same flows (issue #1672, engine_efficiency.go).
type FactoryEngineTotals struct {
	SelfReported bool                    `json:"selfReported"`
	Attempts     int                     `json:"attempts"`
	ByStatus     map[string]int          `json:"byStatus"`
	Agreement    map[string]int          `json:"agreement"`
	ModelCalls   int64                   `json:"modelCalls"`
	ToolCalls    int64                   `json:"toolCalls"`
	MCPCalls     int64                   `json:"mcpCalls"`
	UsageInput   int64                   `json:"usageInput"`
	UsageOutput  int64                   `json:"usageOutput"`
	ModelWaitMs  int64                   `json:"modelWaitMs"`
	TotalMs      int64                   `json:"totalMs"`
	Efficiency   FactoryEngineEfficiency `json:"efficiency"`
}

func newEngineTotals() FactoryEngineTotals {
	return FactoryEngineTotals{SelfReported: true, ByStatus: map[string]int{}, Agreement: map[string]int{}, Efficiency: engineEfficiency(nil)}
}

func saturating(a, b int64) int64 {
	if a > 1<<53-1-b {
		return 1<<53 - 1
	}
	return a + b
}

func (t *FactoryEngineTotals) add(e FactoryEngine) {
	t.Attempts++
	t.ByStatus[e.Status]++
	if e.BudgetAgreement != "" {
		t.Agreement[e.BudgetAgreement]++
	}
	if e.Counts != nil {
		t.ModelCalls = saturating(t.ModelCalls, e.Counts.ModelCalls)
		t.ToolCalls = saturating(t.ToolCalls, e.Counts.ToolCalls)
		t.MCPCalls = saturating(t.MCPCalls, e.Counts.MCPCalls)
	}
	if e.Usage != nil {
		t.UsageInput = saturating(t.UsageInput, e.Usage.Input)
		t.UsageOutput = saturating(t.UsageOutput, e.Usage.Output)
	}
	if e.Time != nil {
		t.ModelWaitMs = saturating(t.ModelWaitMs, e.Time.ModelWaitMs)
		t.TotalMs = saturating(t.TotalMs, e.Time.TotalMs)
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
	if r := e.Attributes["reason"]; r != "" && (slices.Contains(enginetelemetry.TamperedReasons, r) || slices.Contains(enginetelemetry.UnavailableReasons, r) || r == store.EngineMetricsNoRecord || r == enginetelemetry.ReasonRunsDropped) {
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
	if v, ok := parseCounts(engineCountKeys, e.Attributes[AttributeEngineCounts]); ok {
		out.Counts = &FactoryEngineCounts{v[0], v[1], v[2], v[3], v[4], v[5], v[6], v[7], v[8], v[9], v[10], v[11]}
	}
	if v, ok := parseCounts(engineUsageKeys, e.Attributes[AttributeEngineUsage]); ok {
		out.Usage = &FactoryEngineUsage{v[0], v[1], v[2], v[3]}
	}
	if v, ok := parseCounts(engineTimeKeys, e.Attributes[AttributeEngineTime]); ok {
		out.Time = &FactoryEngineTime{v[0], v[1], v[2]}
	}
	return out, true
}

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
