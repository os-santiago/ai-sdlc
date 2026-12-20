package executor

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStartBoundExclusiveAndDeadline(t *testing.T) {
	expected := Start{"ai-sdlc.executor-start/v1", "12345678-1234-1234-1234-123456789abc", strings.Repeat("a", 64), strings.Repeat("b", 64)}
	parent := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	if WaitStart(ctx, parent, expected) == nil {
		t.Fatal("missing start accepted")
	}
	cancel()
	if PublishStart(parent, expected) != nil {
		t.Fatal("valid start rejected")
	}
	if PublishStart(parent, expected) == nil {
		t.Fatal("repeated start accepted")
	}
	if WaitStart(context.Background(), parent, expected) != nil {
		t.Fatal("matching start rejected")
	}
	expected.TreeSHA256 = strings.Repeat("c", 64)
	if WaitStart(context.Background(), parent, expected) == nil {
		t.Fatal("wrong tree accepted")
	}
	parent = t.TempDir()
	if os.Symlink("/etc/passwd", filepath.Join(parent, "start.json")) != nil {
		t.Fatal("link fixture")
	}
	if WaitStart(context.Background(), parent, expected) == nil {
		t.Fatal("link accepted")
	}
}

// The stop marker (#1054) is exclusive like the start marker, and the watch
// returns only for the exact Pod and assignment: a planted file, a link or a
// marker for another assignment never stops a run.
func TestStopMarkerBoundExclusiveAndIgnoresOthers(t *testing.T) {
	stopPoll = 5 * time.Millisecond
	t.Cleanup(func() { stopPoll = 100 * time.Millisecond })
	expected := Stop{StopVersion, "12345678-1234-1234-1234-123456789abc", strings.Repeat("a", 64)}
	if PublishStop(t.TempDir(), Stop{"ai-sdlc.executor-start/v1", expected.PodUID, expected.AssignmentSHA256}) == nil {
		t.Fatal("wrong version accepted")
	}
	watch := func(parent string, want Stop) error {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()
		return WatchStop(ctx, parent, want)
	}
	parent := t.TempDir()
	if watch(parent, expected) == nil {
		t.Fatal("missing stop observed")
	}
	other := expected
	other.AssignmentSHA256 = strings.Repeat("b", 64)
	if PublishStop(parent, other) != nil {
		t.Fatal("valid stop rejected")
	}
	if watch(parent, expected) == nil {
		t.Fatal("stop for another assignment observed")
	}
	if PublishStop(parent, expected) == nil {
		t.Fatal("repeated stop accepted")
	}
	parent = t.TempDir()
	if PublishStop(parent, expected) != nil || watch(parent, expected) != nil {
		t.Fatal("matching stop not observed")
	}
	for name, plant := range map[string]func(string) error{
		"garbage": func(p string) error { return os.WriteFile(filepath.Join(p, "stop.json"), []byte("{}"), 0600) },
		"link":    func(p string) error { return os.Symlink("/etc/passwd", filepath.Join(p, "stop.json")) },
		"extra": func(p string) error {
			return os.WriteFile(filepath.Join(p, "stop.json"), []byte(`{"version":"ai-sdlc.executor-stop/v1","podUID":"12345678-1234-1234-1234-123456789abc","assignmentSHA256":"`+strings.Repeat("a", 64)+`","x":1}`), 0600)
		},
	} {
		parent = t.TempDir()
		if plant(parent) != nil {
			t.Fatal("fixture", name)
		}
		if watch(parent, expected) == nil {
			t.Fatal("planted stop observed", name)
		}
	}
}

// The launcher's watch kills SCC only for a generation profile and reports
// whether the stop was seen; a review is never stopped this way.
func TestWatchStopKillsOnlyGenerations(t *testing.T) {
	stopPoll = 5 * time.Millisecond
	t.Cleanup(func() { stopPoll = 100 * time.Millisecond })
	expected := Stop{StopVersion, "12345678-1234-1234-1234-123456789abc", strings.Repeat("a", 64)}
	review := watchStop(context.Background(), Profile{Version: ReviewProfileVersion}, expected, func() { t.Error("review killed") })
	if review() {
		t.Fatal("review stopped")
	}
	stopDirectory = t.TempDir()
	t.Cleanup(func() { stopDirectory = WorkspaceDirectory })
	idle := watchStop(context.Background(), Profile{Version: ProfileVersion}, expected, func() { t.Error("killed without a stop") })
	time.Sleep(20 * time.Millisecond)
	if idle() {
		t.Fatal("stop reported without a marker")
	}
	killed := make(chan struct{})
	generation := watchStop(context.Background(), Profile{Version: ProfileVersion}, expected, func() { close(killed) })
	if PublishStop(stopDirectory, expected) != nil {
		t.Fatal("publish")
	}
	select {
	case <-killed:
	case <-time.After(5 * time.Second):
		t.Fatal("generation not killed on its stop")
	}
	if !generation() {
		t.Fatal("stop not reported")
	}
	if ModelFailureExitCode != 27 || ModelFailureExitCode == StepBudgetExitCode || ModelFailureExitCode == TimeBudgetExitCode {
		t.Fatal("model-failure exit code", ModelFailureExitCode)
	}
}

// A stop ends a running child through the launcher's own kill path: the
// process group is killed, runObserved reports ErrProcess, and the run maps
// to the model-failure code. An exit the child made on its own keeps its own
// classification even when a stop was seen, and the run's own deadline keeps
// its 124.
func TestStopKillsTheRunningChild(t *testing.T) {
	stopPoll = 5 * time.Millisecond
	t.Cleanup(func() { stopPoll = 100 * time.Millisecond })
	stopDirectory = t.TempDir()
	t.Cleanup(func() { stopDirectory = WorkspaceDirectory })
	expected := Stop{StopVersion, "12345678-1234-1234-1234-123456789abc", strings.Repeat("a", 64)}
	runCtx, stopRun := context.WithTimeout(context.Background(), 30*time.Second)
	defer stopRun()
	sccCtx, stopSCC := context.WithCancel(runCtx)
	defer stopSCC()
	stopped := watchStop(sccCtx, Profile{Version: ProfileVersion}, expected, stopSCC)
	go func() {
		time.Sleep(50 * time.Millisecond)
		_ = PublishStop(stopDirectory, expected)
	}()
	started := time.Now()
	_, err := runObserved(sccCtx, "/bin/sleep", t.TempDir(), nil, []string{"20"}, nil, nil)
	byStop := stopped()
	if time.Since(started) > 10*time.Second || !stoppedOnRequest(byStop, err, runCtx.Err() != nil) {
		t.Fatal("stopped child", err, byStop, time.Since(started))
	}
	if stoppedOnRequest(true, &exec.ExitError{}, false) || stoppedOnRequest(true, ErrProcess, true) || stoppedOnRequest(false, ErrProcess, false) {
		t.Fatal("misclassified stop")
	}
}
