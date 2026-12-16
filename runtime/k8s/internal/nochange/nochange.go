// Package nochange classifies why an initial generation ended without
// proposing a change (SCC exit 10, the generation-no-change stop, issue
// #1331), for the operator only.
//
// A Diagnostic is a cause from a fixed set (Causes) and bounded counts:
// the model turns the controller handed off, the generator tool runs the
// platform ran on the unchanged baseline and passed or that did not pass, the
// generation's tool steps by enumerated tool class, its write attempts and the
// writes that failed or that SCC refused. It never holds a path, an argument, a result, an error text or
// model text, so it can be logged, stored and shown without review of its
// contents.
//
// Its sources differ in trust:
//   - Turns and the call limit are the platform's own: the model call ledger
//     (calls whose response was handed off to the generator) and the signed
//     allocation and assignment. The step limit is the signed profile's. So
//     are the tool runs: the generator tool call journal (tool_calls), where
//     the controller records each catalog run, its catalog pipeline and its
//     outcome; a run with no candidate tree ran the base revision unchanged.
//   - The tool steps, write outcomes and refusals come from SCC's audit log
//     through the content-free step trace (steptrace), which the generator's
//     sandbox writes. They are untrusted: a forged log can only produce
//     wrong counts, and so a wrong cause, within the closed vocabulary.
//
// A diagnostic is operator evaluation data. It never changes a stop, its
// stage, a metric label, a retry, a durable decision or an issue comment;
// no model, reviewer or issue author ever receives it. A later bounded
// generation retry (issue #1327) may read the cause to choose its feedback,
// but must stay bounded on its own: the cause is advisory.
package nochange

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/steptrace"
)

// Causes, in the order Classify tests them.
//
// RetryAdvised says which causes a bounded generation retry with feedback
// (issue #1327, not implemented here) may address; the others must not be
// retried blindly.
const (
	// BudgetExhausted: the generation used its whole model call allocation
	// (turns at the call limit) or its whole tool step budget (steps at the
	// step limit). A retry with the same budgets would end the same way.
	BudgetExhausted = "step-or-call-budget-exhausted"
	// BaselineTestsPass: existing baseline tests pass at the source
	// revision; the requirement was not shown to be met. It holds only on
	// strong evidence: the platform journaled a passed maven-build-test run
	// (the test pipeline) with no candidate tree at the generation's source
	// revision, every journaled tool run passed (none failed, errored, timed
	// out, is still started or was abandoned), and a complete step trace
	// (every step traced) shows no write attempt. A passing run covers only
	// the module it built. The cause says the repository's own tests could
	// not tell the generator what to change, which is what an
	// already-delivered requirement looks like (quarkus-super-heroes#87),
	// and also what a new feature the tests do not exercise looks like: an
	// operator checks whether an earlier change delivered it. It is never
	// retried blindly. With weaker evidence the stop falls through to the
	// causes below (usually ModelGaveUp).
	BaselineTestsPass = "baseline-tests-pass"
	// WritesRefused: the generation tried to write, SCC refused at least one
	// write by its access policy or phase (a path outside the workspace or
	// matching a deny pattern, or a read-only phase), and no write
	// succeeded. Feedback that names the allowed scope may help.
	WritesRefused = "writes-refused-by-policy-or-scope"
	// NoRepositoryReads: the generation neither inspected the repository
	// (no read, list, search, code query or shell step) nor tried to write.
	// It answered without looking. Feedback asking it to inspect may help.
	NoRepositoryReads = "no-repository-reads"
	// ModelGaveUp: the generation inspected the repository and ended
	// without trying to write. Feedback restating that the acceptance
	// criteria require a change may help.
	ModelGaveUp = "model-gave-up"
	// Other: none of the above, for example writes that failed on their own
	// (an edit whose old text did not match) or writes that succeeded and
	// were undone, or a step trace that could not be read.
	Other = "other"
)

// Causes is the closed cause set.
var Causes = []string{BudgetExhausted, BaselineTestsPass, WritesRefused, NoRepositoryReads, ModelGaveUp, Other}

// RetryAdvised reports whether a bounded generation retry with feedback may
// address a cause: the generator answered without looking
// (NoRepositoryReads), ended without trying (ModelGaveUp) or aimed its writes
// outside what it may write (WritesRefused). It is false for
// BaselineTestsPass, which is not proof that the requirement is met but
// leaves a retry nothing new to tell the generator (the same tests pass the
// same way) and needs an operator to check for an earlier delivery; for an
// exhausted budget (the same budgets end the same way); and for Other or any
// unknown cause. It is advisory: a retry stays bounded on its own.
func RetryAdvised(cause string) bool {
	switch cause {
	case NoRepositoryReads, ModelGaveUp, WritesRefused:
		return true
	}
	return false
}

// KnownCause reports whether cause is one of Causes.
func KnownCause(cause string) bool {
	for _, c := range Causes {
		if c == cause {
			return true
		}
	}
	return false
}

// Unknown marks a count that could not be observed (Counts.Turns, and
// Counts.Steps when the step trace could not be read).
const Unknown = -1

// MaxTurns bounds Counts.Turns: one generation allocation makes at most
// modelmailbox.MaxRequests model calls.
const MaxTurns = modelmailbox.MaxRequests

// MaxToolRuns bounds Counts.BaselinePasses and ToolFailures: one allocation
// journals at most modelmailbox.MaxToolCalls generator tool runs.
const MaxToolRuns = modelmailbox.MaxToolCalls

// Observation is what Classify reads.
type Observation struct {
	// Turns is the number of model calls whose response the controller
	// handed off to the generator (the model call ledger), or Unknown.
	Turns int
	// CallLimit is the generation's model call limit: the smaller of its
	// allocation's and its signed assignment's, 0 when unknown.
	CallLimit int
	// StepLimit is the signed profile's tool step budget, 0 when unknown.
	StepLimit int
	// BaselinePasses is the number of journaled maven-build-test runs that
	// passed with no candidate tree at the generation's source revision, and
	// ToolFailures the number of journaled tool runs of any pipeline that did
	// not pass (failed, error, timeout, still started or abandoned), both
	// from the tool call journal, or Unknown.
	BaselinePasses, ToolFailures int
	// Trace is the generation's untrusted step trace with its refused write
	// count (steptrace.DecodeNoChange), nil when it could not be read.
	Trace *steptrace.Trace
}

// Counts are a diagnostic's bounded counts. Steps is the generation's tool
// step count (steptrace.Trace.Total); Class, Writes, Failed and Refused cover
// its traced steps (the first steptrace.MaxSteps). With an unread trace,
// Steps is Unknown and the rest are zero.
type Counts struct {
	Turns int
	// BaselinePasses and ToolFailures are the observation's generator tool
	// runs, or Unknown.
	BaselinePasses, ToolFailures int
	Steps                        int
	// Class counts the traced steps per tool class (steptrace.Classes).
	Class map[byte]int
	// Writes is the traced write steps (edit_file, write_file), Failed
	// those that did not succeed and Refused those SCC refused by its
	// access policy or phase (Refused <= Failed <= Writes).
	Writes, Failed, Refused int
}

// Diagnostic is a no-change stop's cause and counts.
type Diagnostic struct {
	Cause  string
	Counts Counts
}

// reads is the number of traced steps that inspect the repository.
func (c Counts) reads() int {
	return c.Class[steptrace.ClassRead] + c.Class[steptrace.ClassList] + c.Class[steptrace.ClassSearch] + c.Class[steptrace.ClassQuery] + c.Class[steptrace.ClassShell]
}

// Classify names the cause of an initial generation's no-change stop. The
// causes are tested in a fixed order and exactly one applies:
//  1. BudgetExhausted when the turns reached a known call limit or the
//     steps reached a known step limit;
//  2. BaselineTestsPass when a test pipeline run passed on the unchanged
//     source revision, every tool run passed and a complete trace (no step
//     beyond steptrace.MaxSteps) shows no write attempt;
//  3. Other when the step trace could not be read;
//  4. WritesRefused when a write was refused and none succeeded;
//  5. NoRepositoryReads when nothing inspected the repository and nothing
//     tried to write;
//  6. ModelGaveUp when nothing tried to write;
//  7. Other otherwise.
func Classify(o Observation) Diagnostic {
	c := Counts{Turns: Unknown, BaselinePasses: Unknown, ToolFailures: Unknown, Steps: Unknown, Class: map[byte]int{}}
	if o.Turns >= 0 && o.Turns <= MaxTurns {
		c.Turns = o.Turns
	}
	if o.BaselinePasses >= 0 && o.BaselinePasses <= MaxToolRuns && o.ToolFailures >= 0 && o.ToolFailures <= MaxToolRuns {
		c.BaselinePasses, c.ToolFailures = o.BaselinePasses, o.ToolFailures
	}
	// A trace whose steps are not exactly its first min(Total, MaxSteps)
	// (for example one cut by an older helper) is not read at all.
	if o.Trace != nil && len(o.Trace.Steps) == min(max(o.Trace.Total, 0), steptrace.MaxSteps) {
		c.Steps = min(max(o.Trace.Total, 0), steptrace.MaxTotal)
		for i, s := range o.Trace.Steps {
			if i >= steptrace.MaxSteps {
				break
			}
			c.Class[s.Class]++
			if s.Class == steptrace.ClassEdit {
				c.Writes++
				if !s.OK {
					c.Failed++
				}
			}
		}
		c.Refused = min(max(o.Trace.Refused, 0), c.Failed)
	}
	d := Diagnostic{Counts: c}
	switch {
	case (o.CallLimit > 0 && c.Turns >= o.CallLimit) || (o.StepLimit > 0 && c.Steps >= o.StepLimit):
		d.Cause = BudgetExhausted
	case c.BaselinePasses > 0 && c.ToolFailures == 0 && c.Steps != Unknown && c.Steps <= steptrace.MaxSteps && c.Writes == 0:
		d.Cause = BaselineTestsPass
	case c.Steps == Unknown:
		d.Cause = Other
	case c.Refused > 0 && c.Failed == c.Writes:
		d.Cause = WritesRefused
	case c.Writes == 0 && c.reads() == 0:
		d.Cause = NoRepositoryReads
	case c.Writes == 0:
		d.Cause = ModelGaveUp
	default:
		d.Cause = Other
	}
	return d
}

// countPattern is one bounded count of at most two digits: every traced
// count is at most steptrace.MaxSteps and Turns at most MaxTurns.
const countPattern = `(0|[1-9][0-9]?)`

// AttributePattern is the grammar of Counts.Attribute, shared with the
// database check of execution_failures.no_change_counts (migration 0076).
const AttributePattern = `^t(-|` + countPattern + `)\.p(-|` + countPattern + `)\.f(-|` + countPattern + `)\.n(-|(0|[1-9][0-9]{0,3})\.r` + countPattern + `\.l` + countPattern + `\.s` + countPattern + `\.q` + countPattern +
	`\.e` + countPattern + `\.b` + countPattern + `\.h` + countPattern + `\.o` + countPattern + `\.x` + countPattern + `\.d` + countPattern + `)$`

var attributePattern = regexp.MustCompile(AttributePattern)

// MaxAttributeBytes bounds an attribute: within the flow event value
// grammar (64 characters).
const MaxAttributeBytes = 57

// Attribute is the counts' compact form, stored with the stop and carried by
// its flow event: t<turns>.p<baseline passes>.f<tool failures>.n<steps>
// .r<read>.l<list>.s<search>.q<query>.e<writes>.b<ci>.h<shell>.o<other>
// .x<failed writes>.d<refused writes>, or t<turns>.p<n>.f<n>.n- when the step
// trace could not be read, with - for unknown turns or tool runs (p and f
// are unknown together). It is "" when the counts are out of bounds.
func (c Counts) Attribute() string {
	if !c.valid() {
		return ""
	}
	var b strings.Builder
	b.WriteString("t" + count(c.Turns) + ".p" + count(c.BaselinePasses) + ".f" + count(c.ToolFailures) + ".n")
	if c.Steps == Unknown {
		b.WriteString("-")
		return b.String()
	}
	b.WriteString(strconv.Itoa(c.Steps))
	for i := 0; i < len(steptrace.Classes); i++ {
		class := steptrace.Classes[i]
		b.WriteString("." + string(class) + strconv.Itoa(c.Class[class]))
	}
	b.WriteString(".x" + strconv.Itoa(c.Failed) + ".d" + strconv.Itoa(c.Refused))
	return b.String()
}

func count(n int) string {
	if n == Unknown {
		return "-"
	}
	return strconv.Itoa(n)
}

// traced is the number of steps the class counts cover.
func (c Counts) traced() int {
	n := 0
	for _, v := range c.Class {
		n += v
	}
	return n
}

func (c Counts) valid() bool {
	if c.Turns < Unknown || c.Turns > MaxTurns || c.BaselinePasses < Unknown || c.BaselinePasses > MaxToolRuns ||
		c.ToolFailures < Unknown || c.ToolFailures > MaxToolRuns || (c.BaselinePasses == Unknown) != (c.ToolFailures == Unknown) {
		return false
	}
	if c.Steps == Unknown {
		return c.traced() == 0 && c.Writes == 0 && c.Failed == 0 && c.Refused == 0
	}
	for class, v := range c.Class {
		if strings.IndexByte(steptrace.Classes, class) < 0 || v < 0 {
			return false
		}
	}
	return c.Steps >= 0 && c.Steps <= steptrace.MaxTotal && c.traced() == min(c.Steps, steptrace.MaxSteps) &&
		c.Writes == c.Class[steptrace.ClassEdit] && c.Refused >= 0 && c.Refused <= c.Failed && c.Failed <= c.Writes
}

// ParseAttribute accepts exactly the form Counts.Attribute writes.
func ParseAttribute(raw string) (Counts, bool) {
	m := attributePattern.FindStringSubmatch(raw)
	if m == nil {
		return Counts{}, false
	}
	n := func(s string) int {
		if s == "-" {
			return Unknown
		}
		v, _ := strconv.Atoi(s)
		return v
	}
	// m[1] turns, m[3] baseline passes, m[5] tool failures (each with an
	// inner group); m[7] the step tail, m[8] the step count, m[9:17] the
	// classes in steptrace.Classes order, m[17] failed and m[18] refused
	// writes.
	c := Counts{Turns: n(m[1]), BaselinePasses: n(m[3]), ToolFailures: n(m[5]), Steps: Unknown, Class: map[byte]int{}}
	if m[7] != "-" {
		c.Steps = n(m[8])
		for i := 0; i < len(steptrace.Classes); i++ {
			c.Class[steptrace.Classes[i]] = n(m[9+i])
		}
		c.Writes, c.Failed, c.Refused = c.Class[steptrace.ClassEdit], n(m[17]), n(m[18])
	}
	if !c.valid() {
		return Counts{}, false
	}
	return c, true
}

// toolNames are the tool names each class stands for in Summary.
var toolNames = map[byte]string{
	steptrace.ClassRead: "read_file", steptrace.ClassList: "list_dir", steptrace.ClassSearch: "search_text",
	steptrace.ClassQuery: "code_query", steptrace.ClassEdit: "edit_file/write_file", steptrace.ClassCI: "build tools",
	steptrace.ClassShell: "run_shell", steptrace.ClassOther: "other tools",
}

// Summary is the one-line reading of a diagnostic, for example
// "model-gave-up: 7 turns, 12 tool calls (8 read_file, 2 list_dir, 2
// search_text), 0 writes". Classes without steps are left out; a trace cut
// at steptrace.MaxSteps says how many steps it covers.
func (d Diagnostic) Summary() string {
	c := d.Counts
	turns := "turns unknown"
	switch {
	case c.Turns == 1:
		turns = "1 turn"
	case c.Turns >= 0:
		turns = strconv.Itoa(c.Turns) + " turns"
	}
	line := d.Cause + ": " + turns
	switch {
	case c.BaselinePasses == Unknown:
		line += ", tool runs unknown"
	case c.BaselinePasses > 0 || c.ToolFailures > 0:
		line += ", " + strconv.Itoa(c.BaselinePasses) + " passed on baseline, " + strconv.Itoa(c.ToolFailures) + " not passed"
	}
	if c.Steps == Unknown {
		return line + ", tool calls unknown"
	}
	calls := strconv.Itoa(c.Steps) + " tool calls"
	if c.Steps == 1 {
		calls = "1 tool call"
	}
	parts := []string{}
	for i := 0; i < len(steptrace.Classes); i++ {
		class := steptrace.Classes[i]
		if v := c.Class[class]; v > 0 && class != steptrace.ClassEdit {
			parts = append(parts, strconv.Itoa(v)+" "+toolNames[class])
		}
	}
	if len(parts) > 0 {
		calls += " (" + strings.Join(parts, ", ") + ")"
	}
	writes := strconv.Itoa(c.Writes) + " writes"
	if c.Writes == 1 {
		writes = "1 write"
	}
	if c.Writes > 0 {
		writes += " (" + strconv.Itoa(c.Failed) + " failed, " + strconv.Itoa(c.Refused) + " refused)"
	}
	line += ", " + calls + ", " + writes
	if traced := c.traced(); traced < c.Steps {
		line += " (first " + strconv.Itoa(traced) + " traced)"
	}
	return line
}
