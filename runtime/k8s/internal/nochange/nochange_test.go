package nochange

import (
	"os"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/steptrace"
)

func steps(spec string) []steptrace.Step {
	out := []steptrace.Step{}
	for i := 0; i+1 < len(spec); i += 2 {
		out = append(out, steptrace.Step{Class: spec[i], OK: spec[i+1] == 'k'})
	}
	return out
}

func trace(spec string, refused int) *steptrace.Trace {
	s := steps(spec)
	return &steptrace.Trace{Total: len(s), Steps: s, Refused: refused}
}

// Each cause applies exactly when its rule is the first that holds, and its
// counts are the observation's, bounded.
func TestClassifyNamesEachCause(t *testing.T) {
	for name, c := range map[string]struct {
		o      Observation
		cause  string
		counts string
	}{
		"inspected, never wrote":           {Observation{Turns: 7, CallLimit: 32, StepLimit: 40, Trace: trace("rkrkskskrklklk", 0)}, ModelGaveUp, "t7.p0.f0.n7.r3.l2.s2.q0.e0.b0.h0.o0.x0.d0"},
		"shell inspection counts as reads": {Observation{Turns: 2, Trace: trace("hk", 0)}, ModelGaveUp, "t2.p0.f0.n1.r0.l0.s0.q0.e0.b0.h1.o0.x0.d0"},
		"no tool step at all":              {Observation{Turns: 1, CallLimit: 32, StepLimit: 40, Trace: trace("", 0)}, NoRepositoryReads, "t1.p0.f0.n0.r0.l0.s0.q0.e0.b0.h0.o0.x0.d0"},
		"only build tools and other":       {Observation{Turns: 3, Trace: trace("bkok", 0)}, NoRepositoryReads, "t3.p0.f0.n2.r0.l0.s0.q0.e0.b1.h0.o1.x0.d0"},
		"every write refused":              {Observation{Turns: 5, Trace: trace("rkefef", 2)}, WritesRefused, "t5.p0.f0.n3.r1.l0.s0.q0.e2.b0.h0.o0.x2.d2"},
		"refused and otherwise failed":     {Observation{Turns: 5, Trace: trace("rkefef", 1)}, WritesRefused, "t5.p0.f0.n3.r1.l0.s0.q0.e2.b0.h0.o0.x2.d1"},
		"refused writes without reads":     {Observation{Turns: 2, Trace: trace("ef", 1)}, WritesRefused, "t2.p0.f0.n1.r0.l0.s0.q0.e1.b0.h0.o0.x1.d1"},
		"a refused and a successful write": {Observation{Turns: 5, Trace: trace("rkefek", 1)}, Other, "t5.p0.f0.n3.r1.l0.s0.q0.e2.b0.h0.o0.x1.d1"},
		"writes failed on their own":       {Observation{Turns: 5, Trace: trace("rkefef", 0)}, Other, "t5.p0.f0.n3.r1.l0.s0.q0.e2.b0.h0.o0.x2.d0"},
		"a write undone":                   {Observation{Turns: 4, Trace: trace("rkekek", 0)}, Other, "t4.p0.f0.n3.r1.l0.s0.q0.e2.b0.h0.o0.x0.d0"},
		"call limit reached":               {Observation{Turns: 32, CallLimit: 32, StepLimit: 40, Trace: trace("rkef", 1)}, BudgetExhausted, "t32.p0.f0.n2.r1.l0.s0.q0.e1.b0.h0.o0.x1.d1"},
		"step limit reached":               {Observation{Turns: 9, CallLimit: 32, StepLimit: 3, Trace: trace("rkrkrk", 0)}, BudgetExhausted, "t9.p0.f0.n3.r3.l0.s0.q0.e0.b0.h0.o0.x0.d0"},
		"call limit without a trace":       {Observation{Turns: 32, CallLimit: 32}, BudgetExhausted, "t32.p0.f0.n-"},
		"trace unreadable":                 {Observation{Turns: 6, CallLimit: 32, StepLimit: 40}, Other, "t6.p0.f0.n-"},
		"nothing readable":                 {Observation{Turns: Unknown}, Other, "t-.p0.f0.n-"},
		"turns out of bounds are unknown":  {Observation{Turns: MaxTurns + 1, CallLimit: 32, Trace: trace("rk", 0)}, ModelGaveUp, "t-.p0.f0.n1.r1.l0.s0.q0.e0.b0.h0.o0.x0.d0"},
		"unknown limits never exhaust":     {Observation{Turns: 64, Trace: trace("rk", 0)}, ModelGaveUp, "t64.p0.f0.n1.r1.l0.s0.q0.e0.b0.h0.o0.x0.d0"},
		"forged refusal count is capped":   {Observation{Turns: 1, Trace: trace("rkek", 5)}, Other, "t1.p0.f0.n2.r1.l0.s0.q0.e1.b0.h0.o0.x0.d0"},
		// A requirement already met (quarkus-super-heroes#87): build_test
		// passed on the unchanged baseline and nothing tried to write.
		"baseline passes, no write":           {Observation{Turns: 9, BaselinePasses: 1, Trace: trace("rkrkskbk", 0)}, BaselineTestsPass, "t9.p1.f0.n4.r2.l0.s1.q0.e0.b1.h0.o0.x0.d0"},
		"baseline passes twice, no reads":     {Observation{Turns: 3, BaselinePasses: 2, Trace: trace("bkbk", 0)}, BaselineTestsPass, "t3.p2.f0.n2.r0.l0.s0.q0.e0.b2.h0.o0.x0.d0"},
		"baseline passes but a write tried":   {Observation{Turns: 9, BaselinePasses: 1, Trace: trace("rkbkef", 0)}, Other, "t9.p1.f0.n3.r1.l0.s0.q0.e1.b1.h0.o0.x1.d0"},
		"baseline passes but a refused write": {Observation{Turns: 9, BaselinePasses: 1, Trace: trace("rkbkef", 1)}, WritesRefused, "t9.p1.f0.n3.r1.l0.s0.q0.e1.b1.h0.o0.x1.d1"},
		"baseline passes but a run failed":    {Observation{Turns: 9, BaselinePasses: 1, ToolFailures: 1, Trace: trace("rkbkbk", 0)}, ModelGaveUp, "t9.p1.f1.n3.r1.l0.s0.q0.e0.b2.h0.o0.x0.d0"},
		"baseline passes, trace unreadable":   {Observation{Turns: 9, BaselinePasses: 1}, Other, "t9.p1.f0.n-"},
		"baseline passes, budget spent":       {Observation{Turns: 32, CallLimit: 32, BaselinePasses: 1, Trace: trace("bk", 0)}, BudgetExhausted, "t32.p1.f0.n1.r0.l0.s0.q0.e0.b1.h0.o0.x0.d0"},
		"tool runs unknown":                   {Observation{Turns: 9, BaselinePasses: Unknown, ToolFailures: Unknown, Trace: trace("rkbk", 0)}, ModelGaveUp, "t9.p-.f-.n2.r1.l0.s0.q0.e0.b1.h0.o0.x0.d0"},
		"tool runs out of bounds are unknown": {Observation{Turns: 9, BaselinePasses: MaxToolRuns + 1, Trace: trace("rkbk", 0)}, ModelGaveUp, "t9.p-.f-.n2.r1.l0.s0.q0.e0.b1.h0.o0.x0.d0"},
		// The audit probe (#1346): a generator that read twelve times, saw the
		// test pipeline pass on the unchanged source and wrote nothing. With
		// this strong evidence the cause stays baseline-tests-pass (never
		// retried); any weaker evidence falls through to model-gave-up.
		"probe: strong evidence":                 {Observation{Turns: 7, BaselinePasses: 1, Trace: trace(strings.Repeat("rk", 12), 0)}, BaselineTestsPass, "t7.p1.f0.n12.r12.l0.s0.q0.e0.b0.h0.o0.x0.d0"},
		"probe: an unfinished run is not strong": {Observation{Turns: 7, BaselinePasses: 1, ToolFailures: 1, Trace: trace(strings.Repeat("rk", 12), 0)}, ModelGaveUp, "t7.p1.f1.n12.r12.l0.s0.q0.e0.b0.h0.o0.x0.d0"},
		"probe: no test pipeline pass":           {Observation{Turns: 7, Trace: trace(strings.Repeat("rk", 12), 0)}, ModelGaveUp, "t7.p0.f0.n12.r12.l0.s0.q0.e0.b0.h0.o0.x0.d0"},
		"probe: steps beyond the traced ones":    {Observation{Turns: 7, BaselinePasses: 1, Trace: &steptrace.Trace{Total: steptrace.MaxSteps + 1, Steps: steps(strings.Repeat("rk", steptrace.MaxSteps))}}, ModelGaveUp, "t7.p1.f0.n65.r64.l0.s0.q0.e0.b0.h0.o0.x0.d0"},
		"probe: exactly the traced steps":        {Observation{Turns: 7, BaselinePasses: 1, Trace: &steptrace.Trace{Total: steptrace.MaxSteps, Steps: steps(strings.Repeat("rk", steptrace.MaxSteps))}}, BaselineTestsPass, "t7.p1.f0.n64.r64.l0.s0.q0.e0.b0.h0.o0.x0.d0"},
		"a legacy cut trace is unread":           {Observation{Turns: 7, BaselinePasses: 1, Trace: &steptrace.Trace{Total: 50, Steps: steps(strings.Repeat("rk", 48))}}, Other, "t7.p1.f0.n-"},
		"a trace with more steps than its total": {Observation{Turns: 7, Trace: &steptrace.Trace{Total: 1, Steps: steps("rkrk")}}, Other, "t7.p0.f0.n-"},
		"a claimed trace run is not a passing":   {Observation{Turns: 9, Trace: trace("rkbkbk", 0)}, ModelGaveUp, "t9.p0.f0.n3.r1.l0.s0.q0.e0.b2.h0.o0.x0.d0"},
	} {
		d := Classify(c.o)
		if d.Cause != c.cause || d.Counts.Attribute() != c.counts {
			t.Errorf("%s: %s %s, want %s %s", name, d.Cause, d.Counts.Attribute(), c.cause, c.counts)
		}
		if !KnownCause(d.Cause) {
			t.Errorf("%s: unknown cause %q", name, d.Cause)
		}
	}
}

// A trace longer than steptrace.MaxSteps keeps its total and counts only
// its traced steps; the summary says so.
func TestClassifyCountsOnlyTracedSteps(t *testing.T) {
	s := steps(strings.Repeat("rk", steptrace.MaxSteps))
	d := Classify(Observation{Turns: 40, CallLimit: 64, StepLimit: 200, Trace: &steptrace.Trace{Total: 150, Steps: s}})
	if d.Cause != ModelGaveUp || d.Counts.Attribute() != "t40.p0.f0.n150.r64.l0.s0.q0.e0.b0.h0.o0.x0.d0" {
		t.Fatal(d.Cause, d.Counts.Attribute())
	}
	if got := d.Summary(); got != "model-gave-up: 40 turns, 150 tool calls (64 read_file), 0 writes (first 64 traced)" {
		t.Fatal(got)
	}
}

// The attribute form round-trips exactly and refuses anything outside its
// grammar or bounds; it always fits the flow event value grammar.
func TestAttributeIsBoundedAndExact(t *testing.T) {
	for _, raw := range []string{"t7.p0.f0.n12.r8.l2.s2.q0.e0.b0.h0.o0.x0.d0", "t-.p0.f0.n-", "t0.p0.f0.n-", "t64.p0.f0.n9999.r64.l0.s0.q0.e0.b0.h0.o0.x0.d0", "t3.p0.f0.n2.r0.l0.s0.q0.e2.b0.h0.o0.x2.d1", "t9.p-.f-.n-", "t9.p16.f16.n-"} {
		c, ok := ParseAttribute(raw)
		if !ok || c.Attribute() != raw {
			t.Fatal("attribute round trip", raw, c.Attribute(), ok)
		}
		if !flowevent.IsValue(raw) || len(raw) > MaxAttributeBytes {
			t.Fatal("attribute outside the event value grammar", raw)
		}
	}
	for _, raw := range []string{
		"", "t7", "t7.p0.f0.n-.r0", "t65.p0.f0.n-", "t07.p0.f0.n-", "t7.p0.f0.n3.r1.l0.s0.q0.e0.b0.h0.o0.x0.d0", // traced count != steps
		"t7.p0.f0.n2.r0.l0.s0.q0.e2.b0.h0.o0.x1.d2",   // refused > failed
		"t7.p0.f0.n2.r0.l0.s0.q0.e1.b0.h0.o1.x2.d0",   // failed > writes
		"t7.p0.f0.n70.r70.l0.s0.q0.e0.b0.h0.o0.x0.d0", // a class count past MaxSteps
		"t7.p0.f0.n10000.r64.l0.s0.q0.e0.b0.h0.o0.x0.d0",
		"t7.p0.f0.n1.r1.l0.s0.q0.e0.b0.h0.o0.x0.d0 ",
		"t7.p0.f0.n1.r1.l0.s0.q0.e0.b0.h0.o0.x0.d0.p1",
		"t7.p0.f0.n1.r1.l0.s0.q0.e0.b0.h0.o0.x0",
		"t7.p0.f0.n1.read_file.l0.s0.q0.e0.b0.h0.o0.x0.d0",
		"t7.n-",        // no tool runs
		"t7.p-.f0.n-",  // tool runs unknown apart
		"t7.p17.f0.n-", // past MaxToolRuns
		"t7.f0.p0.n-",  // out of order
	} {
		if _, ok := ParseAttribute(raw); ok {
			t.Fatal("attribute accepted", raw)
		}
	}
	// The largest attribute is within the bound.
	largest := Counts{Turns: MaxTurns, BaselinePasses: MaxToolRuns, ToolFailures: MaxToolRuns, Steps: steptrace.MaxTotal, Class: map[byte]int{steptrace.ClassRead: 8, steptrace.ClassList: 8, steptrace.ClassSearch: 8, steptrace.ClassQuery: 8, steptrace.ClassEdit: 8, steptrace.ClassCI: 8, steptrace.ClassShell: 8, steptrace.ClassOther: 8}, Writes: 8, Failed: 8, Refused: 8}
	if raw := largest.Attribute(); raw == "" || len(raw) > MaxAttributeBytes || !flowevent.IsValue(raw) {
		t.Fatal("largest attribute", raw, len(raw))
	}
	// Counts out of bounds have no attribute.
	for _, c := range []Counts{
		{Turns: MaxTurns + 1, Steps: Unknown},
		{Turns: 1, BaselinePasses: Unknown, Steps: Unknown},
		{Turns: 1, BaselinePasses: MaxToolRuns + 1, Steps: Unknown},
		{Turns: 1, Steps: Unknown, Class: map[byte]int{steptrace.ClassRead: 1}},
		{Turns: 1, Steps: 1, Class: map[byte]int{'z': 1}},
		{Turns: 1, Steps: 1, Class: map[byte]int{steptrace.ClassEdit: 1}, Writes: 0},
	} {
		if raw := c.Attribute(); raw != "" {
			t.Fatal("out-of-bounds counts encoded", raw)
		}
	}
}

// The database check of execution_failures.no_change_counts and its cause
// set are this package's grammar and causes.
func TestMigrationChecksTheSameGrammarAndCauses(t *testing.T) {
	raw, err := os.ReadFile("../store/migrations/0076_no_change_diagnostic.sql")
	if err != nil {
		t.Fatal(err)
	}
	sql := string(raw)
	if !strings.Contains(sql, "no_change_counts ~ '"+AttributePattern+"'") || !strings.Contains(sql, "length(no_change_counts) <= 57") {
		t.Fatal("migration grammar differs from AttributePattern")
	}
	quoted := make([]string, len(Causes))
	for i, c := range Causes {
		quoted[i] = "'" + c + "'"
	}
	if !strings.Contains(sql, "no_change_cause IN ("+strings.Join(quoted, ", ")+")") {
		t.Fatal("migration cause set differs from Causes")
	}
}

// The summary names the cause and tool classes by tool name, only nonzero
// classes, and never more than the enumerated counts.
func TestSummaryReadsTheCounts(t *testing.T) {
	for _, c := range []struct {
		d    Diagnostic
		want string
	}{
		{Classify(Observation{Turns: 7, Trace: trace("rkrkskskrklklk", 0)}), "model-gave-up: 7 turns, 7 tool calls (3 read_file, 2 list_dir, 2 search_text), 0 writes"},
		{Classify(Observation{Turns: 1, Trace: trace("ef", 1)}), "writes-refused-by-policy-or-scope: 1 turn, 1 tool call, 1 write (1 failed, 1 refused)"},
		{Classify(Observation{Turns: 3, Trace: trace("qkbkhkokef", 0)}), "other: 3 turns, 5 tool calls (1 code_query, 1 build tools, 1 run_shell, 1 other tools), 1 write (1 failed, 0 refused)"},
		{Classify(Observation{Turns: Unknown}), "other: turns unknown, tool calls unknown"},
		{Classify(Observation{Turns: 0, Trace: trace("", 0)}), "no-repository-reads: 0 turns, 0 tool calls, 0 writes"},
	} {
		if got := c.d.Summary(); got != c.want {
			t.Errorf("summary %q, want %q", got, c.want)
		}
	}
	if !KnownCause(Other) || KnownCause("model gave up") || KnownCause("") {
		t.Fatal("cause set")
	}
	d := Classify(Observation{Turns: 9, BaselinePasses: 1, Trace: trace("rkbk", 0)})
	if got := d.Summary(); got != "baseline-tests-pass: 9 turns, 1 passed on baseline, 0 not passed, 2 tool calls (1 read_file, 1 build tools), 0 writes" {
		t.Error(got)
	}
	if got := Classify(Observation{Turns: 1, BaselinePasses: Unknown, ToolFailures: Unknown}).Summary(); got != "other: 1 turn, tool runs unknown, tool calls unknown" {
		t.Error(got)
	}
}

// A bounded retry (issue #1327) may address only a generator that did not
// look, did not try or wrote outside its scope; never a requirement the
// baseline's tests already pass, an exhausted budget or an unknown cause.
func TestRetryIsAdvisedOnlyForAddressableCauses(t *testing.T) {
	want := map[string]bool{BudgetExhausted: false, BaselineTestsPass: false, WritesRefused: true, NoRepositoryReads: true, ModelGaveUp: true, Other: false}
	if len(want) != len(Causes) {
		t.Fatal("a cause without a retry decision")
	}
	for _, cause := range Causes {
		if RetryAdvised(cause) != want[cause] {
			t.Errorf("%s: retry %v", cause, RetryAdvised(cause))
		}
	}
	// The audit probe's classification is never retried.
	if d := Classify(Observation{Turns: 7, BaselinePasses: 1, Trace: trace(strings.Repeat("rk", 12), 0)}); d.Cause != BaselineTestsPass || RetryAdvised(d.Cause) {
		t.Error("probe", d.Cause)
	}
	for _, cause := range []string{"", "requirement-already-satisfied", "MODEL-GAVE-UP"} {
		if RetryAdvised(cause) {
			t.Errorf("unknown cause %q retried", cause)
		}
	}
}
