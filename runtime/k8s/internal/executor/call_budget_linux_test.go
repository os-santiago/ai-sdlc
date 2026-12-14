package executor

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const callBudgetPod = "12345678-1234-1234-1234-123456789abc"

// The call budget marker (#957) is exclusive like the stop marker, and is
// recognized only for the exact Pod and call limit: a planted file, a link
// or a marker for another limit never ends a run.
func TestCallBudgetMarkerBoundExclusiveAndIgnoresOthers(t *testing.T) {
	stopPoll = 5 * time.Millisecond
	t.Cleanup(func() { stopPoll = 100 * time.Millisecond })
	expected := CallBudget{CallBudgetVersion, callBudgetPod, 48}
	for _, bad := range []CallBudget{{"ai-sdlc.executor-stop/v1", callBudgetPod, 48}, {CallBudgetVersion, "not-a-uid", 48}, {CallBudgetVersion, callBudgetPod, 0}, {CallBudgetVersion, callBudgetPod, 65}} {
		if PublishCallBudget(t.TempDir(), bad) == nil {
			t.Fatal("invalid marker published", bad)
		}
	}
	parent := t.TempDir()
	if callBudgetPresent(parent, expected) {
		t.Fatal("missing marker reported")
	}
	if PublishCallBudget(parent, CallBudget{CallBudgetVersion, callBudgetPod, 47}) != nil {
		t.Fatal("publish")
	}
	if callBudgetPresent(parent, expected) {
		t.Fatal("marker for another limit accepted")
	}
	if PublishCallBudget(parent, expected) == nil {
		t.Fatal("second marker accepted")
	}
	parent = t.TempDir()
	if PublishCallBudget(parent, expected) != nil || !callBudgetPresent(parent, expected) {
		t.Fatal("matching marker not recognized")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if WatchCallBudget(ctx, parent, expected) != nil {
		t.Fatal("watch missed the marker")
	}
	planted := t.TempDir()
	if os.WriteFile(filepath.Join(planted, "call-budget.json"), []byte(`{"version":"`+CallBudgetVersion+`","podUID":"`+callBudgetPod+`","calls":48,"extra":1}`), 0600) != nil {
		t.Fatal("plant")
	}
	if callBudgetPresent(planted, expected) {
		t.Fatal("planted marker with an extra field accepted")
	}
	linked := t.TempDir()
	if os.Symlink(filepath.Join(parent, "call-budget.json"), filepath.Join(linked, "call-budget.json")) != nil {
		t.Fatal("link fixture")
	}
	if callBudgetPresent(linked, expected) {
		t.Fatal("link accepted")
	}
	short, stop := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer stop()
	if WatchCallBudget(short, linked, expected) == nil {
		t.Fatal("watch accepted a link")
	}
}

// The mailbox's marker ends a running generation through the launcher's own
// kill path, and is reported even when SCC exited on the refused call before
// the watch's next poll. A review, or a generation without a call limit, is
// never ended this way.
func TestCallBudgetEndsTheRunningGeneration(t *testing.T) {
	stopPoll = 5 * time.Millisecond
	t.Cleanup(func() { stopPoll = 100 * time.Millisecond })
	stopDirectory = t.TempDir()
	t.Cleanup(func() { stopDirectory = WorkspaceDirectory })
	expected := CallBudget{CallBudgetVersion, callBudgetPod, 10}
	if watchCallBudget(context.Background(), Profile{Version: ReviewProfileVersion}, expected, func() { t.Error("review killed") })() {
		t.Fatal("review ended")
	}
	if watchCallBudget(context.Background(), Profile{Version: ProfileVersion}, CallBudget{}, func() { t.Error("unlimited killed") })() {
		t.Fatal("generation without a call limit ended")
	}
	idle := watchCallBudget(context.Background(), Profile{Version: ProfileVersion}, expected, func() { t.Error("killed without a marker") })
	time.Sleep(20 * time.Millisecond)
	if idle() {
		t.Fatal("call budget reported without a marker")
	}
	runCtx, stopRun := context.WithTimeout(context.Background(), 30*time.Second)
	defer stopRun()
	sccCtx, stopSCC := context.WithCancel(runCtx)
	defer stopSCC()
	spent := watchCallBudget(sccCtx, Profile{Version: ProfileVersion}, expected, stopSCC)
	go func() {
		time.Sleep(50 * time.Millisecond)
		_ = PublishCallBudget(stopDirectory, expected)
	}()
	started := time.Now()
	_, err := runObserved(sccCtx, "/bin/sleep", t.TempDir(), nil, []string{"20"}, nil)
	if !spent() || time.Since(started) > 10*time.Second || err == nil {
		t.Fatal("generation not ended at its call allocation", err, time.Since(started))
	}
	// SCC exits on the mailbox's refusal before the watch polls again: the
	// marker is still seen once SCC has ended.
	stopPoll = time.Hour
	stopDirectory = t.TempDir()
	late := watchCallBudget(context.Background(), Profile{Version: ProfileVersion}, expected, func() {})
	time.Sleep(20 * time.Millisecond)
	if PublishCallBudget(stopDirectory, expected) != nil || !late() {
		t.Fatal("marker published as SCC exited not seen")
	}
}

// A generation the mailbox ended at its call allocation exits on the step
// budget, exported and captured, whatever SCC's own end; the controller's
// stop after a failed model call keeps precedence, and a run without the
// marker keeps its own classification.
func TestCallBudgetEndMapsToTheStepBudgetExit(t *testing.T) {
	p := Profile{Version: ProfileVersion, MaxSeconds: 900}
	for name, end := range map[string]sccRun{
		"killed by the watch":       {err: ErrProcess, byCallBudget: true},
		"SCC failed on the refusal": {err: &exec.ExitError{}, byCallBudget: true},
		"SCC ended cleanly":         {byCallBudget: true},
	} {
		if got := launcherExit(Assignment{}, p, end, false, time.Second, time.Second); got != StepBudgetExitCode {
			t.Fatal(name, got)
		}
	}
	// At or after the time budget it is classified like SCC's exit 22 there.
	if got := launcherExit(Assignment{}, p, sccRun{err: ErrProcess, byCallBudget: true}, false, 900*time.Second, time.Second); got != TimeBudgetExitCode {
		t.Fatal("call budget end at the deadline", got)
	}
	if got := launcherExit(Assignment{}, p, sccRun{err: ErrProcess, byStop: true, byCallBudget: true}, false, time.Second, time.Second); got != ModelFailureExitCode {
		t.Fatal("controller stop lost its precedence", got)
	}
	if got := launcherExit(Assignment{}, p, sccRun{}, false, time.Second, time.Second); got != 0 {
		t.Fatal("clean run changed", got)
	}
	if got := launcherExit(Assignment{}, p, sccRun{err: ErrProcess}, false, time.Second, time.Second); got != 1 {
		t.Fatal("failed run changed", got)
	}
}

// The workload passes a generation's call limit to the mailbox, and only
// then: a generation without one, or a review, keeps its mailbox command (and
// so its workload bytes).
func TestWorkloadPassesTheCallLimitToTheMailbox(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	command := func(t *testing.T, edit func(*Assignment, *Profile)) []string {
		t.Helper()
		c, err := compileFixture(t, now, edit)
		if err != nil {
			t.Fatal(err)
		}
		containers := c.workload.Pod["spec"].(map[string]any)["containers"].([]any)
		var args []string
		for _, arg := range containers[1].(map[string]any)["command"].([]any) {
			args = append(args, arg.(string))
		}
		return args
	}
	base := command(t, nil)
	if slices.Contains(base, "--model-calls") {
		t.Fatal("call limit without an allocation", base)
	}
	first := command(t, func(a *Assignment, p *Profile) { p.MaxRepairs, a.ModelCalls = 1, 48 })
	if want := append(slices.Clone(base), "--model-calls", "48"); !slices.Equal(first, want) {
		t.Fatal("first attempt mailbox", first)
	}
	repairCommand := command(t, func(a *Assignment, p *Profile) {
		p.MaxRepairs, a.Attempt, a.Repair = 1, 2, repairAssignment()
		a.Repair.RemainingCalls, a.TreeSHA256 = 16, a.Repair.Reference.ParentTreeSHA256
	})
	if i := slices.Index(repairCommand, "--model-calls"); i < 0 || repairCommand[i+1] != "16" {
		t.Fatal("repair mailbox", repairCommand)
	}
}

// Both markers appear between polls: the call budget watch kills SCC first,
// and the cancelled stop watch never read its marker. The exact stop marker
// is checked again before the run is classified, so the controller's stop
// still wins (exit 27, the model-failure capture). A call budget alone, or a
// stop marker for another assignment, keeps the call budget end.
func TestStopWinsWhenBothMarkersAppearBetweenPolls(t *testing.T) {
	stopDirectory = t.TempDir()
	t.Cleanup(func() { stopDirectory = WorkspaceDirectory })
	p := Profile{Version: ProfileVersion, MaxSeconds: 900}
	markers := ends{stop: Stop{StopVersion, callBudgetPod, strings.Repeat("a", 64)}, calls: CallBudget{CallBudgetVersion, callBudgetPod, 10}}
	missed, spent := func() bool { return false }, func() bool { return true }
	if byStop, byBudget := collectEnds(p, markers, missed, spent); byStop || !byBudget {
		t.Fatal("call budget alone", byStop, byBudget)
	}
	other := markers.stop
	other.AssignmentSHA256 = strings.Repeat("b", 64)
	if PublishStop(stopDirectory, other) != nil {
		t.Fatal("publish")
	}
	if byStop, _ := collectEnds(p, markers, missed, spent); byStop {
		t.Fatal("stop for another assignment won")
	}
	stopDirectory = t.TempDir()
	if PublishStop(stopDirectory, markers.stop) != nil || PublishCallBudget(stopDirectory, markers.calls) != nil {
		t.Fatal("publish")
	}
	byStop, byBudget := collectEnds(p, markers, missed, spent)
	if !byStop || !byBudget {
		t.Fatal("stop lost to the call budget", byStop, byBudget)
	}
	if got := launcherExit(Assignment{}, p, sccRun{err: ErrProcess, byStop: byStop, byCallBudget: byBudget}, false, time.Second, time.Second); got != ModelFailureExitCode {
		t.Fatal("exit", got)
	}
	// Without a call budget end the stop watch alone decides, as before.
	if byStop, _ := collectEnds(p, markers, missed, missed); byStop {
		t.Fatal("stop re-read without a call budget end")
	}
}
