// Package enginetelemetry reads and records SCC's run summary v2 (issue
// #1670, epic #1658): the content-free JSON line sc-agent-cli writes, when it
// exits, to a descriptor its launcher owns (--telemetry-fd, sc-agent-cli
// #643, schemas/run-telemetry.v2.schema.json).
//
// Trust model. The line is an unauthenticated self-report. SCC, its tools and
// every process they start run as the same uid as the launcher's child, and
// any of them can open /proc/<scc>/fd/<n> to read, replace, append to or hold
// the pipe open. Everything in this package is therefore evaluation data
// only: verification, review, publication, merge, budget classification and
// every other decision ignore it. The launcher's own measurements (its exit
// code, its clocks, its budget inference in executor.budgetExitCode) stay
// authoritative; the self-report is only compared with them and recorded as
// agreeing or not.
//
// The consumer contract of sc-agent-cli docs/non-interactive-mode.md is
// implemented by Collect, Finish and Evaluate: the pipe is read while SCC
// runs and for a bounded time after it exits; exactly one newline-terminated
// line of at most MaxLineBytes bytes that validates against the schema is
// accepted; its exitCode must equal the wait status the launcher observed and
// its timing must fit the launcher's own clock. Anything else is recorded as
// tampered or unavailable, never as a failure of the attempt.
package enginetelemetry

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// SchemaVersion is the run summary version this package accepts.
const SchemaVersion = 2

// MaxLineBytes bounds the line, its trailing newline included (sc-agent-cli
// TELEMETRY_MAX_BYTES).
const MaxLineBytes = 32768

// MaxSteps, MaxTools and maxCount are the schema's bounds: steps maxItems,
// tools.byTool maxProperties and the count maximum (2^53-1).
const (
	MaxSteps = 128
	MaxTools = 51
	maxCount = 9007199254740991
)

// ErrInvalid is any line outside the schema. It never names or echoes the
// offending value.
var ErrInvalid = errors.New("engine telemetry: invalid run summary")

// The schema's closed sets.
var (
	ExitKinds      = []string{"success", "no_changes", "not_actionable", "budget_exceeded", "livelock", "provider_error", "provider_exhausted", "auth_error", "error", "interrupted"}
	BudgetKinds    = []string{"steps", "seconds", "tokens", "none"}
	NoChangeCauses = []string{"not_actionable", "blocked", "review_completed", "explicit_verdict", "writes_refused", "writes_failed", "no_write_attempted"}
	ErrorClasses   = []string{"timeout", "transport", "rate_limit", "server_error", "auth", "client", "engine_protocol", "aborted", "unknown", "empty_response"}
	Signals        = []string{"SIGINT", "SIGTERM"}
	RewriteBuckets = []string{"0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "10+"}
)

// Every object's exact member set (the schema has additionalProperties:
// false and lists every property as required).
var (
	summaryKeys = []string{"schemaVersion", "engine", "exitCode", "exitKind", "budgetKind", "noChangeCause", "errorClass", "signal",
		"runStarted", "iterations", "stepCount", "failedSteps", "stepsDropped", "steps", "tokens", "requestBytes",
		"timing", "tools", "refusedWrites", "files", "truncated"}
	engineKeys       = []string{"name", "version", "revision"}
	stepKeys         = []string{"promptTokens", "completionTokens", "cachedTokens", "usageReported", "requestBytes", "modelWaitMs", "toolCalls", "failed"}
	tokenKeys        = []string{"prompt", "completion", "cached"}
	requestBytesKeys = []string{"max", "p50", "total"}
	timingKeys       = []string{"modelWaitMs", "runMs", "totalMs"}
	toolsKeys        = []string{"calls", "ok", "error", "refused", "byTool"}
	toolCountKeys    = []string{"ok", "error", "refused"}
	filesKeys        = []string{"filesWritten", "rewritesPerFile"}
)

var (
	versionPattern  = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]{1,32})?$`)
	revisionPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	toolNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,63}$`)
	countPattern    = regexp.MustCompile(`^(0|[1-9][0-9]{0,15})$`)
)

// Engine identifies the engine build that wrote the summary.
type Engine struct {
	Name     string  `json:"name"`
	Version  *string `json:"version"`
	Revision *string `json:"revision"`
}

// Step is one model call.
type Step struct {
	PromptTokens     int64 `json:"promptTokens"`
	CompletionTokens int64 `json:"completionTokens"`
	CachedTokens     int64 `json:"cachedTokens"`
	UsageReported    bool  `json:"usageReported"`
	RequestBytes     int64 `json:"requestBytes"`
	ModelWaitMs      int64 `json:"modelWaitMs"`
	ToolCalls        int64 `json:"toolCalls"`
	Failed           bool  `json:"failed"`
}

// Tokens are the run's token totals.
type Tokens struct {
	Prompt     int64 `json:"prompt"`
	Completion int64 `json:"completion"`
	Cached     int64 `json:"cached"`
}

// RequestBytes are the request body sizes over the run.
type RequestBytes struct {
	Max   int64 `json:"max"`
	P50   int64 `json:"p50"`
	Total int64 `json:"total"`
}

// Timing is the engine's own clock: provider wait, agent loop and process.
type Timing struct {
	ModelWaitMs int64 `json:"modelWaitMs"`
	RunMs       int64 `json:"runMs"`
	TotalMs     int64 `json:"totalMs"`
}

// ToolCounts are one tool's outcomes.
type ToolCounts struct {
	OK      int64 `json:"ok"`
	Error   int64 `json:"error"`
	Refused int64 `json:"refused"`
}

// Tools are the run's tool outcomes, in total and per registered tool. Every
// MCP tool counts under "_mcp", unregistered names under "_unknown".
type Tools struct {
	Calls   int64                 `json:"calls"`
	OK      int64                 `json:"ok"`
	Error   int64                 `json:"error"`
	Refused int64                 `json:"refused"`
	ByTool  map[string]ToolCounts `json:"byTool"`
}

// Files are the distinct files written and a rewrite histogram, no paths.
type Files struct {
	FilesWritten    int64            `json:"filesWritten"`
	RewritesPerFile map[string]int64 `json:"rewritesPerFile"`
}

// Summary is a run summary v2 that passed Parse.
type Summary struct {
	SchemaVersion int          `json:"schemaVersion"`
	Engine        Engine       `json:"engine"`
	ExitCode      int          `json:"exitCode"`
	ExitKind      string       `json:"exitKind"`
	BudgetKind    string       `json:"budgetKind"`
	NoChangeCause *string      `json:"noChangeCause"`
	ErrorClass    *string      `json:"errorClass"`
	Signal        *string      `json:"signal"`
	RunStarted    bool         `json:"runStarted"`
	Iterations    int64        `json:"iterations"`
	StepCount     int64        `json:"stepCount"`
	FailedSteps   int64        `json:"failedSteps"`
	StepsDropped  int64        `json:"stepsDropped"`
	Steps         []Step       `json:"steps"`
	Tokens        Tokens       `json:"tokens"`
	RequestBytes  RequestBytes `json:"requestBytes"`
	Timing        Timing       `json:"timing"`
	Tools         Tools        `json:"tools"`
	RefusedWrites int64        `json:"refusedWrites"`
	Files         Files        `json:"files"`
	Truncated     bool         `json:"truncated"`
}

// Parse validates one run summary (the line without its newline) against
// schemas/run-telemetry.v2.schema.json and returns it. It is stricter than
// the schema in two ways that only refuse: a duplicate object member and a
// number written other than as a plain decimal integer (1.0, 1e3, -0) are
// invalid, so a value can never be read two ways.
func Parse(line []byte) (Summary, error) {
	if len(line) == 0 || len(line) >= MaxLineBytes || !utf8.Valid(line) || bytes.IndexByte(line, '\n') >= 0 {
		return Summary{}, ErrInvalid
	}
	value, err := decodeStrict(line)
	if err != nil {
		return Summary{}, ErrInvalid
	}
	var s Summary
	if !s.fill(value) {
		return Summary{}, ErrInvalid
	}
	return s, nil
}

// MarshalCanonical is the summary as compact JSON in the schema's member
// order, which Parse accepts.
func (s Summary) MarshalCanonical() ([]byte, error) {
	if s.Steps == nil {
		s.Steps = []Step{}
	}
	if s.Tools.ByTool == nil {
		s.Tools.ByTool = map[string]ToolCounts{}
	}
	if s.Files.RewritesPerFile == nil {
		s.Files.RewritesPerFile = map[string]int64{}
	}
	return json.Marshal(s)
}

// object is a decoded JSON object; null is a nil any.
type object map[string]any

// decodeStrict decodes exactly one JSON value, refusing duplicate members and
// trailing data.
func decodeStrict(raw []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	v, err := decodeValue(d, 0)
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, ErrInvalid
	}
	return v, nil
}

func decodeValue(d *json.Decoder, depth int) (any, error) {
	if depth > 8 {
		return nil, ErrInvalid
	}
	t, err := d.Token()
	if err != nil {
		return nil, ErrInvalid
	}
	switch v := t.(type) {
	case json.Delim:
		switch v {
		case '{':
			out := object{}
			for d.More() {
				k, err := d.Token()
				key, ok := k.(string)
				if err != nil || !ok {
					return nil, ErrInvalid
				}
				if _, dup := out[key]; dup {
					return nil, ErrInvalid
				}
				if out[key], err = decodeValue(d, depth+1); err != nil {
					return nil, err
				}
			}
			if end, err := d.Token(); err != nil || end != json.Delim('}') {
				return nil, ErrInvalid
			}
			return out, nil
		case '[':
			out := []any{}
			for d.More() {
				item, err := decodeValue(d, depth+1)
				if err != nil {
					return nil, err
				}
				out = append(out, item)
			}
			if end, err := d.Token(); err != nil || end != json.Delim(']') {
				return nil, ErrInvalid
			}
			return out, nil
		}
		return nil, ErrInvalid
	default:
		return v, nil
	}
}

// exact returns value as an object holding exactly keys.
func exact(value any, keys []string) (object, bool) {
	o, ok := value.(object)
	if !ok || len(o) != len(keys) {
		return nil, false
	}
	for _, k := range keys {
		if _, ok := o[k]; !ok {
			return nil, false
		}
	}
	return o, true
}

func count(value any, limit int64) (int64, bool) {
	n, ok := value.(json.Number)
	if !ok || !countPattern.MatchString(string(n)) {
		return 0, false
	}
	parsed, err := strconv.ParseInt(string(n), 10, 64)
	if err != nil || parsed > limit {
		return 0, false
	}
	return parsed, true
}

func boolean(value any) (bool, bool) {
	b, ok := value.(bool)
	return b, ok
}

func enum(value any, set []string) (string, bool) {
	s, ok := value.(string)
	if !ok {
		return "", false
	}
	for _, member := range set {
		if s == member {
			return s, true
		}
	}
	return "", false
}

// nullableEnum is a member of set or null.
func nullableEnum(value any, set []string) (*string, bool) {
	if value == nil {
		return nil, true
	}
	s, ok := enum(value, set)
	return &s, ok
}

func nullablePattern(value any, pattern *regexp.Regexp) (*string, bool) {
	if value == nil {
		return nil, true
	}
	s, ok := value.(string)
	if !ok || !pattern.MatchString(s) {
		return nil, false
	}
	return &s, true
}

// ToolNameAllowed reports a tools.byTool member name the schema admits: a
// registered name that is not an MCP name, or one of the folded buckets.
func ToolNameAllowed(name string) bool {
	switch name {
	case "_unknown", "_other", "_mcp":
		return true
	}
	return toolNamePattern.MatchString(name) && !strings.HasPrefix(name, "mcp__")
}

func (s *Summary) fill(value any) bool {
	o, ok := exact(value, summaryKeys)
	if !ok {
		return false
	}
	version, ok := count(o["schemaVersion"], SchemaVersion)
	if !ok || version != SchemaVersion {
		return false
	}
	s.SchemaVersion = SchemaVersion
	engine, ok := exact(o["engine"], engineKeys)
	if !ok {
		return false
	}
	if name, ok := engine["name"].(string); !ok || name != "scc" {
		return false
	}
	s.Engine.Name = "scc"
	if s.Engine.Version, ok = nullablePattern(engine["version"], versionPattern); !ok {
		return false
	}
	if s.Engine.Revision, ok = nullablePattern(engine["revision"], revisionPattern); !ok {
		return false
	}
	code, ok := count(o["exitCode"], 255)
	if !ok || code > 255 {
		return false
	}
	s.ExitCode = int(code)
	if s.ExitKind, ok = enum(o["exitKind"], ExitKinds); !ok {
		return false
	}
	if s.BudgetKind, ok = enum(o["budgetKind"], BudgetKinds); !ok {
		return false
	}
	if s.NoChangeCause, ok = nullableEnum(o["noChangeCause"], NoChangeCauses); !ok {
		return false
	}
	if s.ErrorClass, ok = nullableEnum(o["errorClass"], ErrorClasses); !ok {
		return false
	}
	if s.Signal, ok = nullableEnum(o["signal"], Signals); !ok {
		return false
	}
	if s.RunStarted, ok = boolean(o["runStarted"]); !ok {
		return false
	}
	for key, target := range map[string]*int64{"iterations": &s.Iterations, "stepCount": &s.StepCount, "failedSteps": &s.FailedSteps, "stepsDropped": &s.StepsDropped, "refusedWrites": &s.RefusedWrites} {
		if *target, ok = count(o[key], maxCount); !ok {
			return false
		}
	}
	steps, ok := o["steps"].([]any)
	if !ok || len(steps) > MaxSteps {
		return false
	}
	s.Steps = make([]Step, 0, len(steps))
	for _, raw := range steps {
		step, ok := exact(raw, stepKeys)
		if !ok {
			return false
		}
		var st Step
		for key, target := range map[string]*int64{"promptTokens": &st.PromptTokens, "completionTokens": &st.CompletionTokens, "cachedTokens": &st.CachedTokens, "requestBytes": &st.RequestBytes, "modelWaitMs": &st.ModelWaitMs, "toolCalls": &st.ToolCalls} {
			if *target, ok = count(step[key], maxCount); !ok {
				return false
			}
		}
		if st.UsageReported, ok = boolean(step["usageReported"]); !ok {
			return false
		}
		if st.Failed, ok = boolean(step["failed"]); !ok {
			return false
		}
		s.Steps = append(s.Steps, st)
	}
	tokens, ok := exact(o["tokens"], tokenKeys)
	if !ok {
		return false
	}
	for key, target := range map[string]*int64{"prompt": &s.Tokens.Prompt, "completion": &s.Tokens.Completion, "cached": &s.Tokens.Cached} {
		if *target, ok = count(tokens[key], maxCount); !ok {
			return false
		}
	}
	request, ok := exact(o["requestBytes"], requestBytesKeys)
	if !ok {
		return false
	}
	for key, target := range map[string]*int64{"max": &s.RequestBytes.Max, "p50": &s.RequestBytes.P50, "total": &s.RequestBytes.Total} {
		if *target, ok = count(request[key], maxCount); !ok {
			return false
		}
	}
	timing, ok := exact(o["timing"], timingKeys)
	if !ok {
		return false
	}
	for key, target := range map[string]*int64{"modelWaitMs": &s.Timing.ModelWaitMs, "runMs": &s.Timing.RunMs, "totalMs": &s.Timing.TotalMs} {
		if *target, ok = count(timing[key], maxCount); !ok {
			return false
		}
	}
	tools, ok := exact(o["tools"], toolsKeys)
	if !ok {
		return false
	}
	for key, target := range map[string]*int64{"calls": &s.Tools.Calls, "ok": &s.Tools.OK, "error": &s.Tools.Error, "refused": &s.Tools.Refused} {
		if *target, ok = count(tools[key], maxCount); !ok {
			return false
		}
	}
	byTool, ok := tools["byTool"].(object)
	if !ok || len(byTool) > MaxTools {
		return false
	}
	s.Tools.ByTool = make(map[string]ToolCounts, len(byTool))
	for name, raw := range byTool {
		counts, ok := exact(raw, toolCountKeys)
		if !ok || !ToolNameAllowed(name) {
			return false
		}
		var c ToolCounts
		for key, target := range map[string]*int64{"ok": &c.OK, "error": &c.Error, "refused": &c.Refused} {
			if *target, ok = count(counts[key], maxCount); !ok {
				return false
			}
		}
		s.Tools.ByTool[name] = c
	}
	files, ok := exact(o["files"], filesKeys)
	if !ok {
		return false
	}
	if s.Files.FilesWritten, ok = count(files["filesWritten"], maxCount); !ok {
		return false
	}
	rewrites, ok := files["rewritesPerFile"].(object)
	if !ok {
		return false
	}
	s.Files.RewritesPerFile = make(map[string]int64, len(rewrites))
	for bucket, raw := range rewrites {
		if _, ok := enum(bucket, RewriteBuckets); !ok {
			return false
		}
		if s.Files.RewritesPerFile[bucket], ok = count(raw, maxCount); !ok {
			return false
		}
	}
	s.Truncated, ok = boolean(o["truncated"])
	return ok
}
