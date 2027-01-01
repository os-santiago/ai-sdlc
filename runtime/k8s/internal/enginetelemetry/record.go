package enginetelemetry

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"sort"

	"golang.org/x/sys/unix"
)

// RecordVersion names the launcher's record of a generation's self-reports.
const RecordVersion = "ai-sdlc.engine-telemetry/v1"

// MaxRuns bounds the SCC runs a record keeps: the first run, a scope check
// continuation and the build check's continuations fit well below it.
// RunsDropped counts any run beyond it.
const MaxRuns = 8

// MaxRecordBytes bounds an encoded record.
const MaxRecordBytes = MaxRuns*(MaxLineBytes+256) + 256

// RecordFile is the record's name below a generation's state directory's
// run directory, beside SCC's audit log (steptrace.AuditFile).
const RecordFile = "engine-telemetry.json"

// ErrRecord is any record outside RecordVersion's shape or invariants.
var ErrRecord = errors.New("engine telemetry: invalid record")

// Record is every SCC run of one generation, in order, as the launcher judged
// it. Like the line it carries it is an unauthenticated self-report: it is
// written to a directory the generation can write after the launcher wrote
// it, so every reader validates it again (DecodeRecord) and nothing decides
// on it.
type Record struct {
	Version     string `json:"version"`
	Runs        []Run  `json:"runs"`
	RunsDropped int    `json:"runsDropped"`
}

// Add appends a run, counting it as dropped beyond MaxRuns.
func (r *Record) Add(run Run) {
	r.Version = RecordVersion
	if len(r.Runs) >= MaxRuns {
		r.RunsDropped++
		return
	}
	r.Runs = append(r.Runs, run)
}

// Encode is the record as compact JSON, validated as DecodeRecord would.
func (r Record) Encode() ([]byte, error) {
	r.Version = RecordVersion
	if r.Runs == nil {
		r.Runs = []Run{}
	}
	if len(r.Runs) > MaxRuns || r.RunsDropped < 0 || r.RunsDropped > MaxRecordRunsDropped {
		return nil, ErrRecord
	}
	runs := make([]json.RawMessage, 0, len(r.Runs))
	for _, run := range r.Runs {
		if !run.consistent() {
			return nil, ErrRecord
		}
		summary := []byte("null")
		if run.Summary != nil {
			raw, err := run.Summary.MarshalCanonical()
			if err != nil {
				return nil, ErrRecord
			}
			summary = raw
		}
		encoded, err := json.Marshal(struct {
			Status       Status          `json:"status"`
			Reason       string          `json:"reason"`
			ObservedExit *int            `json:"observedExit"`
			ElapsedMs    int64           `json:"elapsedMs"`
			Summary      json.RawMessage `json:"summary"`
		}{run.Status, run.Reason, run.ObservedExit, run.ElapsedMs, summary})
		if err != nil {
			return nil, ErrRecord
		}
		runs = append(runs, encoded)
	}
	raw, err := json.Marshal(struct {
		Version     string            `json:"version"`
		Runs        []json.RawMessage `json:"runs"`
		RunsDropped int               `json:"runsDropped"`
	}{RecordVersion, runs, r.RunsDropped})
	if err != nil || len(raw) > MaxRecordBytes {
		return nil, ErrRecord
	}
	if _, err := DecodeRecord(raw); err != nil {
		return nil, ErrRecord
	}
	return raw, nil
}

// MaxRecordRunsDropped bounds the dropped run count.
const MaxRecordRunsDropped = 1 << 16

// DecodeRecord validates an encoded record: its exact shape, each run's
// status, reason and observation, each kept summary against the schema
// (Parse) and the launcher's cross-check again. A record that fails any of
// it is refused whole.
func DecodeRecord(raw []byte) (Record, error) {
	if len(raw) == 0 || len(raw) > MaxRecordBytes {
		return Record{}, ErrRecord
	}
	value, err := decodeStrict(raw)
	if err != nil {
		return Record{}, ErrRecord
	}
	o, ok := exact(value, []string{"version", "runs", "runsDropped"})
	if !ok {
		return Record{}, ErrRecord
	}
	if version, ok := o["version"].(string); !ok || version != RecordVersion {
		return Record{}, ErrRecord
	}
	dropped, ok := count(o["runsDropped"], MaxRecordRunsDropped)
	if !ok || dropped > MaxRecordRunsDropped {
		return Record{}, ErrRecord
	}
	runs, ok := o["runs"].([]any)
	if !ok || len(runs) > MaxRuns {
		return Record{}, ErrRecord
	}
	record := Record{Version: RecordVersion, Runs: make([]Run, 0, len(runs)), RunsDropped: int(dropped)}
	for _, item := range runs {
		fields, ok := exact(item, []string{"status", "reason", "observedExit", "elapsedMs", "summary"})
		if !ok {
			return Record{}, ErrRecord
		}
		var run Run
		status, ok := enum(fields["status"], []string{string(StatusValid), string(StatusTampered), string(StatusUnavailable)})
		if !ok {
			return Record{}, ErrRecord
		}
		run.Status = Status(status)
		if run.Reason, ok = fields["reason"].(string); !ok {
			return Record{}, ErrRecord
		}
		if fields["observedExit"] != nil {
			code, ok := count(fields["observedExit"], 255)
			if !ok || code > 255 {
				return Record{}, ErrRecord
			}
			exit := int(code)
			run.ObservedExit = &exit
		}
		if run.ElapsedMs, ok = count(fields["elapsedMs"], maxCount); !ok {
			return Record{}, ErrRecord
		}
		if fields["summary"] != nil {
			// Re-encode the decoded member and parse it as a line: the
			// summary is checked by exactly the launcher's rules.
			line, err := json.Marshal(fields["summary"])
			if err != nil {
				return Record{}, ErrRecord
			}
			summary, err := Parse(line)
			if err != nil {
				return Record{}, ErrRecord
			}
			run.Summary = &summary
		}
		if !run.consistent() {
			return Record{}, ErrRecord
		}
		record.Runs = append(record.Runs, run)
	}
	return record, nil
}

// consistent: a valid run carries a summary that passes the cross-check and
// no reason; any other run carries a reason of its status and no summary.
func (run Run) consistent() bool {
	if run.ElapsedMs < 0 {
		return false
	}
	switch run.Status {
	case StatusValid:
		return run.Reason == ReasonNone && run.Summary != nil && crossCheck(*run.Summary, run.ObservedExit, run.ElapsedMs) == ReasonNone
	case StatusTampered:
		return run.Summary == nil && contains(TamperedReasons, run.Reason)
	case StatusUnavailable:
		return run.Summary == nil && contains(UnavailableReasons, run.Reason)
	}
	return false
}

func contains(set []string, s string) bool {
	for _, member := range set {
		if s == member {
			return true
		}
	}
	return false
}

// WriteRecord writes the encoded record as run/RecordFile below
// stateDirectory, replacing whatever the generation may have planted there:
// neither the directory nor the file is followed through a symlink, and the
// file is created afresh (O_EXCL) after any existing entry is removed. It is
// best effort evaluation data; the caller ignores its error.
func WriteRecord(stateDirectory string, r Record) error {
	raw, err := r.Encode()
	if err != nil {
		return err
	}
	root, err := unix.Open(stateDirectory, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer unix.Close(root)
	run, err := unix.Openat(root, "run", unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer unix.Close(run)
	if err := unix.Unlinkat(run, RecordFile, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	fd, err := unix.Openat(run, RecordFile, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), RecordFile)
	_, werr := f.Write(raw)
	cerr := f.Close()
	return errors.Join(werr, cerr)
}

// ReadRecord reads and validates run/RecordFile below stateDirectory, which
// must be a trusted mount observed after the writer terminated. Neither the
// directory nor the file can be a symlink, FIFO or device.
func ReadRecord(stateDirectory string) (Record, error) {
	root, err := unix.Open(stateDirectory, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return Record{}, ErrRecord
	}
	defer unix.Close(root)
	run, err := unix.Openat(root, "run", unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return Record{}, ErrRecord
	}
	defer unix.Close(run)
	fd, err := unix.Openat(run, RecordFile, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return Record{}, ErrRecord
	}
	f := os.NewFile(uintptr(fd), RecordFile)
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > MaxRecordBytes {
		return Record{}, ErrRecord
	}
	raw, err := io.ReadAll(io.LimitReader(f, MaxRecordBytes+1))
	if err != nil || len(raw) > MaxRecordBytes {
		return Record{}, ErrRecord
	}
	return DecodeRecord(raw)
}

// Attempt statuses (Metrics.Status): every run valid; some valid and the
// rest unavailable or dropped; any run tampered (whatever the others were:
// the totals still count the valid ones); none valid and none tampered (no
// run at all included).
const (
	AttemptValid       = "valid"
	AttemptPartial     = "partial"
	AttemptTampered    = "tampered"
	AttemptUnavailable = "unavailable"
)

// ReasonRunsDropped is the attempt reason of a record that kept MaxRuns runs
// and dropped the rest, when every kept run was valid.
const ReasonRunsDropped = "runs-dropped"

// Budget agreement of the self-report's budgetKind with the launcher's own
// budget inference (executor.budgetExitCode), which stays authoritative.
const (
	BudgetAgree    = "agree"
	BudgetDisagree = "disagree"
	BudgetUnknown  = "unknown"
)

// LauncherBudgetKinds are the budget kinds the launcher's exit can name.
var LauncherBudgetKinds = []string{"steps", "seconds", "none"}

// Metrics are one attempt's self-reported engine metrics: totals over its
// valid runs only, and the last run's terminal facts when it is valid. They
// are evaluation data, labelled self-reported wherever they are shown.
type Metrics struct {
	Status string
	// Reason is the first run's reason that is not valid, "" when none.
	Reason string
	// Runs counts the SCC runs (RunsDropped included), ValidRuns the valid.
	Runs, ValidRuns int
	// EngineVersion and EngineRevision are the last valid run's, "" when
	// not reported.
	EngineVersion, EngineRevision string
	// ExitKind, BudgetKind, NoChangeCause and ErrorClass are the last
	// run's when it is valid, else "".
	ExitKind, BudgetKind, NoChangeCause, ErrorClass string
	// LauncherBudget is the launcher's own budget inference ("steps",
	// "seconds" or "none"), Agreement how BudgetKind compares with it.
	LauncherBudget, Agreement string

	Iterations, ModelCalls, FailedModelCalls                   int64
	ToolCalls, ToolOK, ToolErrors, ToolRefused, MCPCalls       int64
	RefusedWrites                                              int64
	PromptTokens, CompletionTokens, CachedTokens               int64
	ModelWaitMs, RunMs, TotalMs, MaxRequestBytes, FilesWritten int64
	// ByTool merges every valid run's per-tool outcomes; Rewrites their
	// rewrite histograms.
	ByTool   map[string]ToolCounts
	Rewrites map[string]int64
}

// Summarize derives an attempt's Metrics from its validated record and the
// launcher's budget kind (one of LauncherBudgetKinds; anything else is
// "none").
func Summarize(r Record, launcherBudget string) Metrics {
	if !contains(LauncherBudgetKinds, launcherBudget) {
		launcherBudget = "none"
	}
	m := Metrics{Runs: len(r.Runs) + r.RunsDropped, LauncherBudget: launcherBudget, Agreement: BudgetUnknown, ByTool: map[string]ToolCounts{}, Rewrites: map[string]int64{}}
	// The reason is that of the first run with the status the attempt takes:
	// its first tampered run, else its first unavailable one.
	tamperedReason, unavailableReason := "", ""
	tampered, unavailable := false, r.RunsDropped > 0
	for i, run := range r.Runs {
		switch run.Status {
		case StatusTampered:
			if !tampered {
				tamperedReason = run.Reason
			}
			tampered = true
		case StatusUnavailable:
			if unavailableReason == "" {
				unavailableReason = run.Reason
			}
			unavailable = true
		}
		if run.Status != StatusValid {
			continue
		}
		s := run.Summary
		m.ValidRuns++
		// The engine identity of the latest valid run, both fields from the
		// same run, empty where it reported none.
		m.EngineVersion, m.EngineRevision = deref(s.Engine.Version), deref(s.Engine.Revision)
		m.Iterations = sat(m.Iterations, s.Iterations)
		m.ModelCalls = sat(m.ModelCalls, s.StepCount)
		m.FailedModelCalls = sat(m.FailedModelCalls, s.FailedSteps)
		m.ToolCalls = sat(m.ToolCalls, s.Tools.Calls)
		m.ToolOK = sat(m.ToolOK, s.Tools.OK)
		m.ToolErrors = sat(m.ToolErrors, s.Tools.Error)
		m.ToolRefused = sat(m.ToolRefused, s.Tools.Refused)
		m.RefusedWrites = sat(m.RefusedWrites, s.RefusedWrites)
		m.PromptTokens = sat(m.PromptTokens, s.Tokens.Prompt)
		m.CompletionTokens = sat(m.CompletionTokens, s.Tokens.Completion)
		m.CachedTokens = sat(m.CachedTokens, s.Tokens.Cached)
		m.ModelWaitMs = sat(m.ModelWaitMs, s.Timing.ModelWaitMs)
		m.RunMs = sat(m.RunMs, s.Timing.RunMs)
		m.TotalMs = sat(m.TotalMs, s.Timing.TotalMs)
		m.MaxRequestBytes = max(m.MaxRequestBytes, s.RequestBytes.Max)
		m.FilesWritten = sat(m.FilesWritten, s.Files.FilesWritten)
		for name, c := range s.Tools.ByTool {
			merged := m.ByTool[name]
			merged.OK, merged.Error, merged.Refused = sat(merged.OK, c.OK), sat(merged.Error, c.Error), sat(merged.Refused, c.Refused)
			m.ByTool[name] = merged
		}
		for bucket, n := range s.Files.RewritesPerFile {
			m.Rewrites[bucket] = sat(m.Rewrites[bucket], n)
		}
		if i == len(r.Runs)-1 && r.RunsDropped == 0 {
			m.ExitKind, m.BudgetKind = s.ExitKind, s.BudgetKind
			m.NoChangeCause, m.ErrorClass = deref(s.NoChangeCause), deref(s.ErrorClass)
			m.Agreement = agreement(*s, launcherBudget)
		}
	}
	switch {
	case tampered:
		m.Reason = tamperedReason
	case unavailableReason != "":
		m.Reason = unavailableReason
	case r.RunsDropped > 0:
		m.Reason = ReasonRunsDropped
	}
	m.ByTool = foldTools(m.ByTool)
	if c, ok := m.ByTool["_mcp"]; ok {
		m.MCPCalls = sat(sat(c.OK, c.Error), c.Refused)
	}
	switch {
	case tampered:
		m.Status = AttemptTampered
	case m.ValidRuns == 0:
		m.Status = AttemptUnavailable
		if m.Reason == "" {
			m.Reason = ReasonNotStarted
		}
	case unavailable:
		m.Status = AttemptPartial
	default:
		m.Status = AttemptValid
	}
	return m
}

// foldTools bounds an attempt's merged per-tool counts to MaxTools names,
// as one run's are: the folded names _mcp, _unknown and _other are kept, the
// other names in sorted order while room is left (one entry kept for
// _other), and the rest are added to _other. Without it, runs with distinct
// names could merge into more names than the store and the console admit.
func foldTools(by map[string]ToolCounts) map[string]ToolCounts {
	if len(by) <= MaxTools {
		return by
	}
	names := make([]string, 0, len(by))
	for name := range by {
		names = append(names, name)
	}
	sort.Strings(names)
	out := map[string]ToolCounts{}
	for _, name := range []string{"_mcp", "_unknown", "_other"} {
		if c, ok := by[name]; ok {
			out[name] = c
		}
	}
	other := out["_other"]
	for _, name := range names {
		if name == "_mcp" || name == "_unknown" || name == "_other" {
			continue
		}
		_, hasOther := out["_other"]
		room := MaxTools - len(out)
		if !hasOther {
			room--
		}
		c := by[name]
		if room > 0 {
			out[name] = c
			continue
		}
		other.OK, other.Error, other.Refused = sat(other.OK, c.OK), sat(other.Error, c.Error), sat(other.Refused, c.Refused)
		out["_other"] = other
	}
	return out
}

// agreement compares the last run's budgetKind with the launcher's
// inference. A budget exit whose budget SCC did not record ("none" on exit
// 22) is unknown, never guessed.
func agreement(s Summary, launcherBudget string) string {
	if s.ExitCode == 22 && s.BudgetKind == "none" {
		return BudgetUnknown
	}
	if s.BudgetKind == launcherBudget {
		return BudgetAgree
	}
	return BudgetDisagree
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// sat adds two counts, saturating at the schema's count maximum.
func sat(a, b int64) int64 {
	if b > maxCount-a {
		return maxCount
	}
	return a + b
}

// SortedTools returns ByTool's names in order.
func (m Metrics) SortedTools() []string {
	names := make([]string, 0, len(m.ByTool))
	for name := range m.ByTool {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
