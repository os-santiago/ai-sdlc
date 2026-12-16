package repositorytests

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Issue #1303: the runner marks a run its own timeout killed, and only that
// run: a command that exits 124 by itself is an ordinary failure.
func TestRunnerMarksOnlyItsOwnTimeout(t *testing.T) {
	r, _ := runner(t, []string{"/bin/sh", "-c", "sleep 60"}, "")
	r.Verification.TimeoutSeconds = 1
	got, err := r.Run(context.Background())
	if err != nil || got.ExitCode != 124 || !got.TimedOut || got.InfrastructureKill() != VerificationTimeout {
		t.Fatalf("timed out run: %+v %v", got, err)
	}
	if parsed, err := ParseRun(got.Encode()); err != nil || !parsed.TimedOut {
		t.Fatalf("a timed out result does not parse: %s %v", got.Encode(), err)
	}
	r.Verification.Command = []string{"/bin/sh", "-c", "exit 124"}
	got, err = r.Run(context.Background())
	if err != nil || got.ExitCode != 124 || got.TimedOut || got.InfrastructureKill() != "" || strings.Contains(string(got.Encode()), "timedOut") {
		t.Fatalf("a command exiting 124 by itself: %s %v", got.Encode(), err)
	}
}

// A cancelled parent context (the runner being stopped) is not a timeout of
// the command.
func TestRunnerCancellationIsNotATimeout(t *testing.T) {
	r, _ := runner(t, []string{"/bin/sh", "-c", "sleep 60"}, "")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	got, err := r.Run(ctx)
	if err != nil || got.ExitCode != 124 || got.TimedOut {
		t.Fatalf("cancelled run: %+v %v", got, err)
	}
}

// memoryEvents writes a cgroup v2 memory.events file with the oom_kill
// counter n.
func memoryEvents(t *testing.T, path string, n int) {
	t.Helper()
	body := "low 0\nhigh 0\nmax 3\noom " + strconvItoa(n) + "\noom_kill " + strconvItoa(n) + "\noom_group_kill 0\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The runner marks a failed run out of memory only when the cgroup's
// oom_kill counter grew across it. The command stands in for the kernel by
// rewriting the counter file.
func TestRunnerObservesOutOfMemoryKillsFromTheCgroupCounter(t *testing.T) {
	events := filepath.Join(t.TempDir(), "memory.events")
	grow := `sed -i 's/^oom_kill .*/oom_kill 3/' ` + events
	for name, c := range map[string]struct {
		script string
		want   bool
	}{
		"killed and failed":        {grow + "; exit 137", true},
		"killed child, exit 1":     {grow + "; exit 1", true},
		"killed but passed":        {grow + "; exit 0", false},
		"failed without a kill":    {"exit 137", false},
		"counter unreadable after": {"rm " + events + "; exit 137", false},
	} {
		memoryEvents(t, events, 2)
		r, _ := runner(t, []string{"/bin/sh", "-c", c.script}, "")
		r.MemoryEvents = events
		got, err := r.Run(context.Background())
		if err != nil || got.OutOfMemory != c.want {
			t.Fatalf("%s: %+v %v", name, got, err)
		}
		if parsed, err := ParseRun(got.Encode()); err != nil || parsed.OutOfMemory != c.want {
			t.Fatalf("%s: result %s %v", name, got.Encode(), err)
		}
		if c.want && got.InfrastructureKill() != VerificationOutOfMemory {
			t.Fatalf("%s: kill %q", name, got.InfrastructureKill())
		}
	}
	// No counter before the run (no cgroup v2, or a sandbox without
	// memory.events) observes nothing, even if one appears.
	_ = os.Remove(events)
	r, _ := runner(t, []string{"/bin/sh", "-c", "printf 'oom_kill 9\\n' > " + events + "; exit 137"}, "")
	r.MemoryEvents = events
	if got, err := r.Run(context.Background()); err != nil || got.OutOfMemory {
		t.Fatalf("no counter before: %+v %v", got, err)
	}
	// Without a path nothing is read.
	r.MemoryEvents = ""
	if got, err := r.Run(context.Background()); err != nil || got.OutOfMemory {
		t.Fatalf("no path: %+v %v", got, err)
	}
}

func TestOOMKillsParsesOnlyTheCounter(t *testing.T) {
	dir := t.TempDir()
	for body, want := range map[string]int64{
		"oom 1\noom_kill 7\n":              7,
		"oom_kill 0":                       0,
		"oom_group_kill 4\n":               -1,
		"oom_kill x\n":                     -1,
		"oom_kill -1\n":                    -1,
		strings.Repeat("x", 5000):          -1,
		"oom_kill 1 2\n":                   -1,
		"max 1\noom_kill 18446744073709\n": 18446744073709,
	} {
		path := filepath.Join(dir, "memory.events")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		n, ok := oomKills(path)
		if (want < 0) == ok || (ok && int64(n) != want) {
			t.Fatalf("%q: %d %v", body, n, ok)
		}
	}
	if _, ok := oomKills("relative/memory.events"); ok {
		t.Fatal("a relative path was read")
	}
}

// The read of memory.events is bounded at maxMemoryEventsBytes, and only an
// absolute path is read: each case holds a valid counter, so only the bound
// refuses it.
func TestOOMKillsBoundsTheReadAndTheOtherwiseValidFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "memory.events")
	counter := "oom_kill 7\n"
	for size, want := range map[int]bool{maxMemoryEventsBytes - 1: true, maxMemoryEventsBytes: true, maxMemoryEventsBytes + 1: false, 2 * maxMemoryEventsBytes: false} {
		body := counter + strings.Repeat("x", size-len(counter)-1) + "\n"
		if len(body) != size {
			t.Fatal("fixture size", len(body), size)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if n, ok := oomKills(path); ok != want || (ok && n != 7) {
			t.Fatalf("%d bytes: %d %v", size, n, ok)
		}
	}
	// A relative path that names a valid counter file (from the working
	// directory) is still refused.
	if err := os.WriteFile(path, []byte(counter), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, ok := oomKills(path); !ok || n != 7 {
		t.Fatal("absolute path", n, ok)
	}
	t.Chdir(dir)
	for _, relative := range []string{"memory.events", "./memory.events", "../" + filepath.Base(dir) + "/memory.events"} {
		if _, ok := oomKills(relative); ok {
			t.Fatal("a relative path was read", relative)
		}
	}
}

// InfrastructureKill reads both marks with their exit codes itself, whatever
// ParseRun admits: an out-of-memory mark counts only on a failed run, and a
// timeout mark only with the runner's own 124.
func TestInfrastructureKillChecksTheExitCodes(t *testing.T) {
	for _, c := range []struct {
		run  Run
		want string
	}{
		{Run{ExitCode: 137, OutOfMemory: true}, VerificationOutOfMemory},
		{Run{ExitCode: 1, OutOfMemory: true}, VerificationOutOfMemory},
		{Run{ExitCode: 0, OutOfMemory: true}, ""},
		{Run{ExitCode: 124, TimedOut: true}, VerificationTimeout},
		{Run{ExitCode: 1, TimedOut: true}, ""},
		{Run{ExitCode: 0, TimedOut: true}, ""},
		{Run{ExitCode: 137, TimedOut: true}, ""},
		{Run{ExitCode: 124, TimedOut: true, OutOfMemory: true}, VerificationOutOfMemory},
		{Run{ExitCode: 0, TimedOut: true, OutOfMemory: true}, ""},
		{Run{ExitCode: 124}, ""},
		{Run{ExitCode: 137}, ""},
	} {
		if got := c.run.InfrastructureKill(); got != c.want {
			t.Fatalf("%+v: %q, want %q", c.run, got, c.want)
		}
	}
}

// The kill marks are runner observations with a fixed shape: a timeout is
// exactly exit 124, and an out-of-memory kill only matters on a failed run.
func TestParseRunBoundsTheKillMarks(t *testing.T) {
	for _, raw := range []string{
		`{"exitCode":1,"timedOut":true}`,
		`{"exitCode":0,"timedOut":true}`,
		`{"exitCode":137,"timedOut":true}`,
		`{"exitCode":0,"outOfMemory":true}`,
	} {
		if _, err := ParseRun([]byte(raw)); err == nil {
			t.Fatal("accepted", raw)
		}
	}
	for raw, kill := range map[string]string{
		`{"exitCode":124,"timedOut":true}`:                    VerificationTimeout,
		`{"exitCode":137,"outOfMemory":true}`:                 VerificationOutOfMemory,
		`{"exitCode":1,"outOfMemory":true}`:                   VerificationOutOfMemory,
		`{"exitCode":124,"timedOut":true,"outOfMemory":true}`: VerificationOutOfMemory,
		`{"exitCode":124}`:                                    "",
		`{"exitCode":137}`:                                    "",
	} {
		r, err := ParseRun([]byte(raw))
		if err != nil || r.InfrastructureKill() != kill {
			t.Fatal(raw, r.InfrastructureKill(), err)
		}
	}
}

var (
	timedOut    = Run{ExitCode: 124, TimedOut: true, Tests: map[string]string{id("a"): Pass}}
	outOfMemory = Run{ExitCode: 137, OutOfMemory: true}
)

// A killed run decides nothing: whichever run it is, the verification stops
// as an infrastructure outcome, never as a refusal and never as a pass.
func TestAKilledRunStopsTheVerificationAsInfrastructure(t *testing.T) {
	v := verification(true, 2)
	for name, c := range map[string]struct {
		e          Evidence
		want, run  string
		repetition int
	}{
		// Was the repairable candidate-failed.
		"candidate timeout": {Evidence{Baseline: baseline, Cross: cross, Candidate: runs(2, timedOut), Changes: changes}, VerificationTimeout, RunCandidate, 1},
		// Was candidate-failed too (137 after an OOM kill).
		"candidate out of memory": {Evidence{Baseline: baseline, Cross: cross, Candidate: runs(2, outOfMemory), Changes: changes}, VerificationOutOfMemory, RunCandidate, 1},
		// The second repetition alone was killed: was uncertain.
		"second repetition": {Evidence{Baseline: baseline, Cross: cross, Candidate: []Run{candidate, timedOut}, Changes: changes}, VerificationTimeout, RunCandidate, 2},
		// Was a pass: regressions were counted against a partial baseline.
		"baseline timeout": {Evidence{Baseline: timedOut, Cross: cross, Candidate: runs(2, candidate), Changes: changes}, VerificationTimeout, RunBaseline, 1},
		// Was the repairable no-failing-test (the partial cross report shows
		// no failure) or no-cross-report.
		"cross timeout":       {Evidence{Baseline: baseline, Cross: timedOut, Candidate: runs(2, candidate), Changes: changes}, VerificationTimeout, RunCross, 1},
		"cross out of memory": {Evidence{Baseline: baseline, Cross: outOfMemory, Candidate: runs(2, candidate), Changes: changes}, VerificationOutOfMemory, RunCross, 1},
		// An out-of-memory kill anywhere names the stop before a timeout.
		"out of memory first": {Evidence{Baseline: timedOut, Cross: cross, Candidate: []Run{candidate, outOfMemory}, Changes: changes}, VerificationOutOfMemory, RunCandidate, 2},
		// The runner stopped repeating after the killed repetition.
		"stopped repeating": {Evidence{Baseline: baseline, Cross: cross, Candidate: []Run{timedOut}, Changes: changes}, VerificationTimeout, RunCandidate, 1},
	} {
		d := Decide(v, c.e)
		if d.Passed || d.Reason != c.want || !InfrastructureReason(d.Reason) || PassedReason(d.Reason) {
			t.Fatalf("%s: %+v", name, d)
		}
		if reason, run, repetition := InfrastructureStop(c.e); reason != c.want || run != c.run || repetition != c.repetition {
			t.Fatalf("%s: stop %s %s %d", name, reason, run, repetition)
		}
	}
	// Without a report, too.
	if d := Decide(verification(false, 1), Evidence{Baseline: Run{ExitCode: 0}, Cross: Run{ExitCode: 124, TimedOut: true}, Candidate: runs(1, Run{}), Changes: changes}); d.Reason != VerificationTimeout {
		t.Fatal("weak decision", d.Reason)
	}
}

// The dependency maintenance policy grants nothing past a kill. The delta
// qualifies for the maintenance rule (a version update only, with a sealed
// overlay and no test change), so the kill rule, not "no-test-change", is
// what stops each case; without the kill the same evidence passes by that
// rule.
func TestDependencyMaintenanceGrantsNothingPastAKill(t *testing.T) {
	v := dependencyDecision()
	if d := DecideWith(v, unchanged(), maintenance); !d.Passed || d.Reason != DependencyMaintenance {
		t.Fatal("the control must pass by the maintenance rule", d)
	}
	passing := unchanged().Baseline
	killedPassing := Run{ExitCode: 124, TimedOut: true, Tests: passing.Tests}
	for name, c := range map[string]struct {
		change func(*Evidence)
		want   string
	}{
		"baseline timeout":    {func(e *Evidence) { e.Baseline = killedPassing }, VerificationTimeout},
		"cross out of memory": {func(e *Evidence) { e.Cross = Run{ExitCode: 137, OutOfMemory: true, Tests: passing.Tests} }, VerificationOutOfMemory},
		"candidate timeout":   {func(e *Evidence) { e.Candidate = runs(2, killedPassing) }, VerificationTimeout},
		"second repetition":   {func(e *Evidence) { e.Candidate = []Run{passing, killedPassing} }, VerificationTimeout},
		"stopped repeating":   {func(e *Evidence) { e.Candidate = []Run{killedPassing} }, VerificationTimeout},
		"candidate out of memory": {func(e *Evidence) {
			e.Candidate = []Run{passing, {ExitCode: 1, OutOfMemory: true, Tests: passing.Tests}}
		}, VerificationOutOfMemory},
	} {
		e := unchanged()
		c.change(&e)
		d := DecideWith(v, e, maintenance)
		if d.Passed || d.Reason != c.want || d.Summary.DependencyMaintenance || len(d.Summary.DependencyVersionChanges) != 1 {
			t.Fatalf("%s: %+v", name, d)
		}
	}
}

// An exit code alone is not the runner's observation: the repository's own
// 124 or 137 stays a candidate failure, as before.
func TestExitCodesAloneStayCandidateFailures(t *testing.T) {
	for _, code := range []int{124, 125, 137, 143} {
		e := Evidence{Baseline: baseline, Cross: cross, Candidate: runs(2, Run{ExitCode: code, Tests: candidate.Tests}), Changes: changes}
		if d := Decide(verification(true, 2), e); d.Reason != "candidate-failed" {
			t.Fatal(code, d.Reason)
		}
		if reason, _, _ := InfrastructureStop(e); reason != "" {
			t.Fatal(code, reason)
		}
	}
}

// Fewer candidate runs than Repeat are evidence only when the runner stopped
// repeating after a killed one; the delta refusals still come first.
func TestStoppedRepeatingIsBoundedAndDeltaRefusalsComeFirst(t *testing.T) {
	v := verification(true, 3)
	for name, candidates := range map[string][]Run{
		"short without a kill":    {candidate},
		"kill before the last":    {timedOut, candidate},
		"two kills":               {timedOut, outOfMemory},
		"exit 124 without a mark": {{ExitCode: 124}},
	} {
		if d := Decide(v, Evidence{Baseline: baseline, Cross: cross, Candidate: candidates, Changes: changes}); d.Reason != "incomplete-evidence" {
			t.Fatal(name, d.Reason)
		}
	}
	if d := Decide(v, Evidence{Baseline: baseline, Cross: cross, Candidate: []Run{candidate, timedOut}, Changes: changes}); d.Reason != VerificationTimeout || d.Summary.CandidateRuns != 2 {
		t.Fatal("stopped at the second repetition", d)
	}
	if d := Decide(v, Evidence{Baseline: baseline, Cross: cross, Candidate: []Run{timedOut}, Changes: append(changes, Change{Path: "Makefile"})}); d.Reason != "harness-changed" {
		t.Fatal("a delta refusal does not depend on the runs", d.Reason)
	}
}
