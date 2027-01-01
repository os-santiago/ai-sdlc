// Package steptrace records a bounded, content-free trace of a generation's
// tool steps (issue #974): for each step only its enumerated tool class, its
// outcome class and its input and output sizes in coarse buckets. It never
// keeps a path, an argument, a result, file content or model text, so the
// trace can be logged, stored and shown without review of its contents.
//
// The source is the coding agent's (SCC's) JSONL audit log. Parse reads only
// a tool_call event's tool name and argument byte count and a tool_result
// event's tool name, success and result byte count. The log itself is not
// content-free (a failed result's error text can name a path or quote
// arguments); every other field is dropped, and only the trace leaves the
// executor Pod. The log is written inside the sandbox the generator controls, so a trace is untrusted
// evaluation data: a forged log can only produce wrong counts in the closed
// vocabulary below. Verification, review, publication and merge never read it,
// and it grants nothing.
package steptrace

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
)

// MaxSteps bounds the steps a trace keeps: the largest generation step
// budget (64, the 64-call model cap, modelmailbox.MaxRequests). A generation can overshoot its step budget by one
// batch of tool calls; Total still counts every step.
const MaxSteps = 64

// LegacyMaxSteps is the step bound before #1003 (the 48-call cap). A trace,
// record or attribute written then, or by a transfer helper of that release
// during a rolling upgrade, lists only its first 48 steps. Readers still
// accept that cut (readable); writers always keep MaxSteps.
const LegacyMaxSteps = 48

// readable: n traced steps of total are what Encode writes (min(total,
// MaxSteps)) or the historical cut at LegacyMaxSteps.
func readable(total, n int) bool {
	return n == min(total, MaxSteps) || (total > LegacyMaxSteps && n == LegacyMaxSteps)
}

// MaxTotal bounds the step count a trace reports.
const MaxTotal = 9999

// MaxAuditBytes bounds the audit log read; a larger log is traced from its
// first MaxAuditBytes. MaxLineBytes bounds one audit event; a longer line is
// skipped.
const (
	MaxAuditBytes = 4 << 20
	MaxLineBytes  = 64 << 10
)

// Tool classes, one letter each.
const (
	ClassRead   = 'r' // read_file
	ClassList   = 'l' // list_dir
	ClassSearch = 's' // search_text
	ClassQuery  = 'q' // code_query
	ClassEdit   = 'e' // edit_file, write_file
	ClassCI     = 'b' // a generator CI tool (mcp__ai-sdlc__*, for example build_test)
	ClassShell  = 'h' // run_shell
	ClassOther  = 'o' // any other tool (git, memory, web, other MCP tools)
)

// Classes lists every tool class in summary order.
const Classes = "rlsqebho"

// Outcome classes.
const (
	OutcomeOK    = 'k'
	OutcomeError = 'f'
)

// GeneratorToolPrefix is how SCC names the generator's CI tools
// (executor.ToolServerName "ai-sdlc").
const GeneratorToolPrefix = "mcp__ai-sdlc__"

var ErrInvalid = errors.New("invalid generation step trace")

// Step is one tool step. In and Out are size buckets (Bucket) of the tool's
// arguments and result.
type Step struct {
	Class byte
	OK    bool
	In    uint8
	Out   uint8
}

// Changed reports whether the step changed the workspace: a successful edit
// or write. SCC's audit log names no path, so a step's test-file change is
// not observable; the candidate's test file count is recorded instead
// (Record.TestFiles).
func (s Step) Changed() bool { return s.Class == ClassEdit && s.OK }

// Trace is a generation's steps, the first MaxSteps of Total.
//
// Refused counts the traced write steps (ClassEdit, not OK) that SCC refused
// by its own access policy or phase (issue #1331): a result whose phase is
// read_only_phase, or whose error starts with SCC's fixed "Access denied"
// prefix (a path outside the workspace or matching a deny pattern). Only
// that prefix test is made; the error text itself is dropped. Refused is
// set by Parse and carried only by the no-change form (EncodeNoChange); the
// trace wire form (Encode) and every stored record leave it out, so it is
// zero after Decode.
//
// RepeatReads counts the traced successful read_file steps whose call had
// the same arguments as an earlier traced successful read_file call (issue
// #1845): the same path and range read again. SCC's audit log names no path;
// its tool_call carries a 12-hex SHA-256 prefix of the call's arguments
// (args_digest.sha256), and only that digest is compared, never kept. A read
// whose call has no valid digest is never a repeat. Like Refused, it is set
// by Parse and carried only by its own form (EncodeExploration); every other
// form leaves it out, so it is zero after Decode.
//
// GuardStop reports that the log holds SCC's content-free exploration guard
// stop event ({"type":"guard","guard":"exploration","action":"stop"}, issue
// #1845): SCC ended the run on its exploration budget, not on a tool
// livelock, which share exit 23. Like RepeatReads it is carried only by the
// exploration form.
type Trace struct {
	Total       int
	Steps       []Step
	Refused     int
	RepeatReads int
	GuardStop   bool
}

// Bucket maps a byte count to its size bucket: 0 for none, 1 below 1 KiB,
// 2 below 16 KiB, 3 below 256 KiB and 4 for anything larger.
func Bucket(n int) uint8 {
	switch {
	case n <= 0:
		return 0
	case n < 1<<10:
		return 1
	case n < 16<<10:
		return 2
	case n < 256<<10:
		return 3
	}
	return 4
}

// Classify maps an SCC tool name to its class.
func Classify(name string) byte {
	switch name {
	case "read_file":
		return ClassRead
	case "list_dir":
		return ClassList
	case "search_text":
		return ClassSearch
	case "code_query":
		return ClassQuery
	case "edit_file", "write_file":
		return ClassEdit
	case "run_shell":
		return ClassShell
	}
	if strings.HasPrefix(name, GeneratorToolPrefix) && len(name) > len(GeneratorToolPrefix) {
		return ClassCI
	}
	return ClassOther
}

// auditEvent is the part of an SCC audit event a trace reads. Every other
// field (the error text, the argument digest, timings) is ignored.
type auditEvent struct {
	Type       string          `json:"type"`
	Iteration  json.RawMessage `json:"iteration"`
	Name       string          `json:"name"`
	Success    *bool           `json:"success"`
	ResultSize *int            `json:"result_bytes"`
	Args       *struct {
		Bytes *int `json:"bytes"`
		// SHA256 is decoded on its own (optionalString): a mistyped value
		// only drops the digest, never the step.
		SHA256 json.RawMessage `json:"sha256"`
	} `json:"args_digest"`
	// Phase and Error only decide whether a failed write was refused
	// (refusedResult); neither is kept.
	Phase string `json:"phase"`
	Error string `json:"error"`
	// Guard and Action are read only from a "guard" event (GuardStop), and
	// decoded on their own so a mistyped value never drops another step.
	Guard  json.RawMessage `json:"guard"`
	Action json.RawMessage `json:"action"`
}

// optionalString decodes an optional metadata field; anything other than
// a JSON string reads as empty.
func optionalString(raw json.RawMessage) string {
	var s string
	if len(raw) == 0 || json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

// accessDenied is the fixed prefix of SCC's path policy refusals
// (src/utils/path-security.ts): a path outside the workspace, a workspace
// root it cannot resolve, or a path matching a deny pattern.
const accessDenied = "Access denied"

// refusedResult reports a failed tool result that SCC refused by its policy
// rather than one that failed on its own (for example an edit whose old text
// did not match): a mutating call in a read-only phase, or a path refusal.
func (e auditEvent) refusedResult() bool {
	return e.Phase == "read_only_phase" || strings.HasPrefix(e.Error, accessDenied)
}

// Parse reads an SCC audit log, at most MaxAuditBytes, and returns its tool
// steps in the order their results were recorded. Each tool_result is one
// step (its tool, success and result size); its input size is that of the
// matching earlier tool_call of the same iteration and tool, first in first
// out. A refused call (malformed arguments, a read-only phase) has a result
// and no call, so its input bucket is 0. Malformed and oversized lines are
// skipped. Parse fails only when the log cannot be read.
func Parse(r io.Reader) (Trace, error) {
	var t Trace
	pending := map[string][]call{}
	seen := map[string]bool{}
	reader := bufio.NewReaderSize(io.LimitReader(r, MaxAuditBytes), 32<<10)
	var line []byte
	skipping := false
	for {
		chunk, err := reader.ReadSlice('\n')
		if !skipping {
			line = append(line, chunk...)
			if len(line) > MaxLineBytes {
				line, skipping = line[:0], true
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if !skipping && len(line) > 0 {
			t.add(bytes.TrimSpace(line), pending, seen)
		}
		line, skipping = line[:0], false
		if err == io.EOF {
			return t, nil
		}
		if err != nil {
			return Trace{}, ErrInvalid
		}
	}
}

// call is a tool_call waiting for its result: its argument byte count and
// its argument digest ("" when absent or not 12 lowercase hex characters).
type call struct {
	size   int
	digest string
}

var digestPattern = regexp.MustCompile(`^[0-9a-f]{12}$`)

// add records one audit event. seen holds the argument digests of the traced
// successful read_file steps so far (at most MaxSteps).
func (t *Trace) add(line []byte, pending map[string][]call, seen map[string]bool) {
	var e auditEvent
	if len(line) == 0 || json.Unmarshal(line, &e) != nil {
		return
	}
	// SCC's guard event names no tool (src/core/agent/audit.ts guard()).
	if e.Type == "guard" {
		if optionalString(e.Guard) == "exploration" && optionalString(e.Action) == "stop" {
			t.GuardStop = true
		}
		return
	}
	if e.Name == "" || len(e.Name) > 128 {
		return
	}
	key := string(e.Iteration) + "\x00" + e.Name
	switch e.Type {
	case "tool_call":
		var c call
		if e.Args != nil && e.Args.Bytes != nil {
			c.size = *e.Args.Bytes
		}
		if e.Args != nil {
			if digest := optionalString(e.Args.SHA256); digestPattern.MatchString(digest) {
				c.digest = digest
			}
		}
		// Bounded: a forged log cannot grow the queue without results.
		if queue, ok := pending[key]; (ok || len(pending) < MaxSteps*4) && len(queue) < MaxSteps*4 {
			pending[key] = append(queue, c)
		}
	case "tool_result":
		if e.Success == nil {
			return
		}
		step := Step{Class: Classify(e.Name), OK: *e.Success}
		digest := ""
		if queue := pending[key]; len(queue) > 0 {
			step.In, digest = Bucket(queue[0].size), queue[0].digest
			if len(queue) == 1 {
				delete(pending, key)
			} else {
				pending[key] = queue[1:]
			}
		}
		if e.ResultSize != nil && step.OK {
			step.Out = Bucket(*e.ResultSize)
		}
		if t.Total < MaxTotal {
			t.Total++
		}
		if len(t.Steps) < MaxSteps {
			t.Steps = append(t.Steps, step)
			if step.Class == ClassEdit && !step.OK && e.refusedResult() {
				t.Refused++
			}
			if e.Name == "read_file" && step.OK && digest != "" {
				if seen[digest] {
					t.RepeatReads++
				}
				seen[digest] = true
			}
		}
	}
}

func (s Step) encode() string {
	outcome := byte(OutcomeOK)
	if !s.OK {
		outcome = OutcomeError
	}
	return string([]byte{s.Class, outcome, '0' + s.In, '0' + s.Out})
}

func encodeSteps(steps []Step) string {
	var b strings.Builder
	for _, s := range steps {
		b.WriteString(s.encode())
	}
	return b.String()
}

func decodeSteps(raw string) ([]Step, bool) {
	if len(raw)%4 != 0 || len(raw)/4 > MaxSteps {
		return nil, false
	}
	steps := make([]Step, 0, len(raw)/4)
	for i := 0; i < len(raw); i += 4 {
		c, o, in, out := raw[i], raw[i+1], raw[i+2], raw[i+3]
		if strings.IndexByte(Classes, c) < 0 || (o != OutcomeOK && o != OutcomeError) || in < '0' || in > '4' || out < '0' || out > '4' {
			return nil, false
		}
		steps = append(steps, Step{Class: c, OK: o == OutcomeOK, In: in - '0', Out: out - '0'})
	}
	return steps, true
}

var (
	tracePattern  = regexp.MustCompile(`^(0|[1-9][0-9]{0,3}):(([rlsqebho][kf][0-4][0-4]){0,64})$`)
	recordPattern = regexp.MustCompile(`^(0|[1-9][0-9]{0,3}):(-|0|[1-9][0-9]?):(([rlsqebho][kf][0-4][0-4]){0,64})$`)
)

// valid: a trace keeps every step up to MaxSteps, so it lists exactly
// min(Total, MaxSteps) steps.
func (t Trace) valid() bool {
	return t.Total >= 0 && t.Total <= MaxTotal && len(t.Steps) == min(t.Total, MaxSteps)
}

// Encode is the trace's wire form, "<total>:<steps>", each step four
// characters: its class, its outcome (k or f) and its input and output
// buckets. At most 5+4*MaxSteps bytes.
func (t Trace) Encode() (string, error) {
	if !t.valid() {
		return "", ErrInvalid
	}
	return strconv.Itoa(t.Total) + ":" + encodeSteps(t.Steps), nil
}

// Decode accepts exactly the form Encode writes, and a trace cut at
// LegacyMaxSteps by an earlier helper.
func Decode(raw string) (Trace, error) {
	m := tracePattern.FindStringSubmatch(raw)
	if m == nil {
		return Trace{}, ErrInvalid
	}
	total, _ := strconv.Atoi(m[1])
	steps, ok := decodeSteps(m[2])
	t := Trace{Total: total, Steps: steps}
	if !ok || t.Total > MaxTotal || !readable(t.Total, len(t.Steps)) {
		return Trace{}, ErrInvalid
	}
	return t, nil
}

// failedWrites is the number of traced write steps that did not succeed:
// the bound of Refused.
func (t Trace) failedWrites() int {
	n := 0
	for _, s := range t.Steps {
		if s.Class == ClassEdit && !s.OK {
			n++
		}
	}
	return n
}

// EncodeNoChange is the trace's no-change form (issue #1331), "<trace>;<refused>":
// the wire form Encode writes and the refused write count. At most
// 5+4*MaxSteps+3 bytes.
func (t Trace) EncodeNoChange() (string, error) {
	encoded, err := t.Encode()
	if err != nil || t.Refused < 0 || t.Refused > t.failedWrites() {
		return "", ErrInvalid
	}
	return encoded + ";" + strconv.Itoa(t.Refused), nil
}

var refusedPattern = regexp.MustCompile(`^(0|[1-9][0-9]?)$`)

// DecodeNoChange accepts exactly the form EncodeNoChange writes: a trace
// Decode accepts and a refused count no larger than its failed writes.
func DecodeNoChange(raw string) (Trace, error) {
	encoded, refused, ok := strings.Cut(raw, ";")
	if !ok || !refusedPattern.MatchString(refused) {
		return Trace{}, ErrInvalid
	}
	t, err := Decode(encoded)
	if err != nil {
		return Trace{}, ErrInvalid
	}
	t.Refused, _ = strconv.Atoi(refused)
	if t.Refused > t.failedWrites() {
		return Trace{}, ErrInvalid
	}
	return t, nil
}

// tracedReads is the number of traced successful read steps.
func (t Trace) tracedReads() int {
	n := 0
	for _, s := range t.Steps {
		if s.Class == ClassRead && s.OK {
			n++
		}
	}
	return n
}

// maxRepeatReads is the largest RepeatReads Parse can produce: the first read
// of each digest is never a repeat, so one less than the traced successful
// reads, and 0 when there is none.
func (t Trace) maxRepeatReads() int {
	return max(0, t.tracedReads()-1)
}

// EncodeExploration is the trace's exploration form (issue #1845),
// "<trace>~<repeatReads>~<guardStop>": the wire form Encode writes, the
// repeat read count and 1 when the guard stop event was logged, else 0. At
// most 5+4*MaxSteps+5 bytes.
func (t Trace) EncodeExploration() (string, error) {
	encoded, err := t.Encode()
	if err != nil || t.RepeatReads < 0 || t.RepeatReads > t.maxRepeatReads() {
		return "", ErrInvalid
	}
	stop := "0"
	if t.GuardStop {
		stop = "1"
	}
	return encoded + "~" + strconv.Itoa(t.RepeatReads) + "~" + stop, nil
}

// DecodeExploration accepts exactly the form EncodeExploration writes: a
// trace Decode accepts, a repeat read count no larger than one less than its
// traced successful reads (0 when there is none), and a guard stop flag 0 or 1.
func DecodeExploration(raw string) (Trace, error) {
	encoded, rest, ok := strings.Cut(raw, "~")
	if !ok {
		return Trace{}, ErrInvalid
	}
	repeats, stop, ok := strings.Cut(rest, "~")
	if !ok || !refusedPattern.MatchString(repeats) || (stop != "0" && stop != "1") {
		return Trace{}, ErrInvalid
	}
	t, err := Decode(encoded)
	if err != nil {
		return Trace{}, ErrInvalid
	}
	t.RepeatReads, _ = strconv.Atoi(repeats)
	t.GuardStop = stop == "1"
	if t.RepeatReads > t.maxRepeatReads() {
		return Trace{}, ErrInvalid
	}
	return t, nil
}

// MinExplorationReads is the least number of read-class steps (read, list,
// search, query) of an exploration-only trace (Counts.Exploration).
const MinExplorationReads = 12

// Exploration reports an exploration-only trace (issue #1845): every step
// traced (a step past MaxSteps could be an edit no count shows), no edit or
// write step at all, at least MinExplorationReads read-class steps, and
// read-class steps at least half of the steps. It is a deterministic reading
// of the counts, for the operator's diagnostic only.
func (c Counts) Exploration() bool {
	reads := c.Class[ClassRead] + c.Class[ClassList] + c.Class[ClassSearch] + c.Class[ClassQuery]
	return c.Traced() == c.Steps && c.Class[ClassEdit] == 0 && reads >= MinExplorationReads && 2*reads >= c.Traced()
}

// UnknownTestFiles marks a record whose candidate's test files could not be
// counted (no bound manifest with test globs).
const UnknownTestFiles = -1

// MaxTestFiles bounds a record's test file count (candidate.MaxChanges).
const MaxTestFiles = 64

// Record is the trace kept with a captured candidate: the steps and the
// number of test files the candidate changes.
type Record struct {
	Trace
	TestFiles int
}

// MaxRecordBytes bounds an encoded record.
const MaxRecordBytes = 4 + 1 + 2 + 1 + 4*MaxSteps

// Encode is the record's stored form, "<total>:<testFiles>:<steps>", with
// "-" for UnknownTestFiles. The database checks the same grammar.
func (r Record) Encode() (string, error) {
	return r.encode(r.valid())
}

// EncodeStored is Encode for a record a reader holds — one Decode or
// DecodeRecord produced — including the legacy cut at LegacyMaxSteps an
// earlier transfer helper returns during a rolling upgrade (#1005). It keeps
// the decoded record verbatim in the same wire grammar, which the store and
// the database re-check (DecodeRecord). Writers of a new record use Encode:
// a new trace always keeps MaxSteps.
func (r Record) EncodeStored() (string, error) {
	return r.encode(r.Total >= 0 && r.Total <= MaxTotal && readable(r.Total, len(r.Steps)))
}

func (r Record) encode(ok bool) (string, error) {
	if !ok || r.TestFiles < UnknownTestFiles || r.TestFiles > MaxTestFiles {
		return "", ErrInvalid
	}
	tests := "-"
	if r.TestFiles != UnknownTestFiles {
		tests = strconv.Itoa(r.TestFiles)
	}
	return strconv.Itoa(r.Total) + ":" + tests + ":" + encodeSteps(r.Steps), nil
}

// DecodeRecord accepts exactly the form Record.Encode writes, and a record
// stored with the LegacyMaxSteps cut before #1003.
func DecodeRecord(raw string) (Record, error) {
	m := recordPattern.FindStringSubmatch(raw)
	if m == nil {
		return Record{}, ErrInvalid
	}
	total, _ := strconv.Atoi(m[1])
	tests := UnknownTestFiles
	if m[2] != "-" {
		tests, _ = strconv.Atoi(m[2])
	}
	steps, ok := decodeSteps(m[3])
	r := Record{Trace: Trace{Total: total, Steps: steps}, TestFiles: tests}
	if !ok || r.Total > MaxTotal || !readable(r.Total, len(r.Steps)) || tests > MaxTestFiles {
		return Record{}, ErrInvalid
	}
	return r, nil
}

// Counts are a trace's totals: Steps is the generation's step count, the
// class counts and Errors cover the traced steps (the first MaxSteps), and
// TestFiles is the record's (UnknownTestFiles when unknown).
type Counts struct {
	Steps     int
	Class     map[byte]int
	Errors    int
	TestFiles int
}

// Traced is the number of steps the class counts cover.
func (c Counts) Traced() int {
	n := 0
	for _, v := range c.Class {
		n += v
	}
	return n
}

// Counts totals a record.
func (r Record) Counts() Counts {
	c := Counts{Steps: r.Total, Class: map[byte]int{}, TestFiles: r.TestFiles}
	for _, s := range r.Steps {
		c.Class[s.Class]++
		if !s.OK {
			c.Errors++
		}
	}
	return c
}

// Attribute is the compact summary a flow event carries (attribute trace):
// n<steps>.r<read>.l<list>.s<search>.q<query>.e<edit>t<testFiles>.b<ci>
// .h<shell>.o<other>.x<errors>, with t- for unknown test files. At most 52
// characters, within the flow event value grammar.
func (c Counts) Attribute() string {
	var b strings.Builder
	b.WriteString("n" + strconv.Itoa(c.Steps))
	for i := 0; i < len(Classes); i++ {
		class := Classes[i]
		b.WriteString("." + string(class) + strconv.Itoa(c.Class[class]))
		if class == ClassEdit {
			if c.TestFiles == UnknownTestFiles {
				b.WriteString("t-")
			} else {
				b.WriteString("t" + strconv.Itoa(c.TestFiles))
			}
		}
	}
	b.WriteString(".x" + strconv.Itoa(c.Errors))
	return b.String()
}

var attributePattern = regexp.MustCompile(`^n(0|[1-9][0-9]{0,3})\.r(0|[1-9][0-9]?)\.l(0|[1-9][0-9]?)\.s(0|[1-9][0-9]?)\.q(0|[1-9][0-9]?)\.e(0|[1-9][0-9]?)t(-|0|[1-9][0-9]?)\.b(0|[1-9][0-9]?)\.h(0|[1-9][0-9]?)\.o(0|[1-9][0-9]?)\.x(0|[1-9][0-9]?)$`)

// ParseAttribute accepts exactly the form Counts.Attribute writes for a
// valid record, including one cut at LegacyMaxSteps.
func ParseAttribute(raw string) (Counts, bool) {
	m := attributePattern.FindStringSubmatch(raw)
	if m == nil {
		return Counts{}, false
	}
	n := func(s string) int { v, _ := strconv.Atoi(s); return v }
	c := Counts{Steps: n(m[1]), Class: map[byte]int{}, Errors: n(m[11]), TestFiles: UnknownTestFiles}
	for i := 0; i < len(Classes); i++ {
		group := 2 + i
		if i > 4 {
			group++ // the test file group follows the edit count
		}
		c.Class[Classes[i]] = n(m[group])
	}
	if m[7] != "-" {
		c.TestFiles = n(m[7])
	}
	if traced := c.Traced(); !readable(c.Steps, traced) || c.Errors > traced || c.TestFiles > MaxTestFiles {
		return Counts{}, false
	}
	return c, true
}

// Summary is the one-line reading of the counts, for example
// "35 steps: 22 read, 6 search, 5 edit (0 test files), 0 build_test, 2 errors".
// Read, search, edit and build_test always show; list, query, shell and other
// only when nonzero. A trace cut at MaxSteps says how many steps it covers.
func (c Counts) Summary() string {
	parts := []string{}
	label := map[byte]string{ClassRead: "read", ClassList: "list", ClassSearch: "search", ClassQuery: "query", ClassEdit: "edit", ClassCI: "build_test", ClassShell: "shell", ClassOther: "other"}
	for i := 0; i < len(Classes); i++ {
		class := Classes[i]
		v := c.Class[class]
		switch class {
		case ClassList, ClassQuery, ClassShell, ClassOther:
			if v == 0 {
				continue
			}
		}
		part := strconv.Itoa(v) + " " + label[class]
		if class == ClassEdit {
			switch c.TestFiles {
			case UnknownTestFiles:
				part += " (test files unknown)"
			case 1:
				part += " (1 test file)"
			default:
				part += " (" + strconv.Itoa(c.TestFiles) + " test files)"
			}
		}
		parts = append(parts, part)
	}
	errors := strconv.Itoa(c.Errors) + " errors"
	if c.Errors == 1 {
		errors = "1 error"
	}
	parts = append(parts, errors)
	steps := strconv.Itoa(c.Steps) + " steps"
	if c.Steps == 1 {
		steps = "1 step"
	}
	line := steps + ": " + strings.Join(parts, ", ")
	if traced := c.Traced(); traced < c.Steps {
		line += " (first " + strconv.Itoa(traced) + " traced)"
	}
	return line
}
