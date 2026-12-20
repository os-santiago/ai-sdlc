package executor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestProcessBounds(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		success      bool
	}{
		{"success", "printf ok", true},
		{"failure", "exit 7", false},
		{"output", "while :; do printf '%01000d' 0; done", false},
		{"deadline", "sleep 10", false},
		{"inherited-pipe", "sleep 10 & exit 0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			started := time.Now()
			err := runBounded(ctx, "/bin/sh", t.TempDir(), []string{"PATH=/usr/bin:/bin"}, []string{"-c", tc.script})
			if (err == nil) != tc.success {
				t.Fatalf("unexpected result: %v", err)
			}
			if time.Since(started) > 2*time.Second {
				t.Fatal("subprocess exceeded external bound")
			}
		})
	}
}

func TestProcessKillsDescendantAfterDirectChildExit(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := runBounded(ctx, "/bin/sh", dir, []string{"PATH=/usr/bin:/bin"},
		[]string{"-c", "sleep 10 & echo $! > descendant.pid; exit 0"})
	if err == nil {
		t.Fatal("inherited pipe unexpectedly completed without its bound")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "descendant.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		t.Fatal("child did not publish its PID")
	}
	// Only this fixture's child is cleaned up if the group-kill regression
	// leaves it running. A zombie has terminated and must not be mistaken alive.
	deadline := time.Now().Add(time.Second)
	for {
		stat, readErr := os.ReadFile(fmtProcStat(pid))
		if errors.Is(readErr, os.ErrNotExist) {
			return
		}
		if readErr != nil {
			t.Fatal(readErr)
		}
		fields := strings.Fields(string(stat)[strings.LastIndexByte(string(stat), ')')+1:])
		if len(fields) > 0 && (fields[0] == "Z" || fields[0] == "X") {
			return
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("descendant survived the bounded subprocess")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func fmtProcStat(pid int) string { return "/proc/" + strconv.Itoa(pid) + "/stat" }

// runObserved names how the child ended with its original value, which the
// launcher's own exit code can collapse (issue #1030), and copies only its
// stderr to the observer.
func TestProcessReportsOriginalTermination(t *testing.T) {
	// Cases the child ends by itself get a bound a loaded runner cannot hit,
	// so the reported termination is the child's own; "deadline" is the only
	// case the external bound must end.
	for _, tc := range []struct {
		name, script, label string
		bound               time.Duration
	}{
		{"success", "printf ok", "exit:0", time.Minute},
		{"unknown-code", "echo boom >&2; exit 7", "exit:7", time.Minute},
		{"signal", "kill -SEGV $$", "signal:SIGSEGV", time.Minute},
		{"killed", "kill -KILL $$", "signal:SIGKILL", time.Minute},
		{"output", "while :; do printf '%01000d' 0; done", SCCOutputLimit, time.Minute},
		{"deadline", "sleep 10", "signal:SIGKILL", 500 * time.Millisecond},
		{"inherited-pipe", "sleep 10 & exit 0", SCCIOHeld, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), tc.bound)
			defer cancel()
			tail := &stderrTail{}
			label, _ := runObserved(ctx, "/bin/sh", t.TempDir(), []string{"PATH=/usr/bin:/bin"}, []string{"-c", tc.script}, nil, tail)
			if label != tc.label {
				t.Fatalf("label %q, want %q", label, tc.label)
			}
			if tc.name == "deadline" {
				if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
					t.Fatalf("deadline case ended before its bound: %v", ctx.Err())
				}
			} else if ctx.Err() != nil {
				t.Fatalf("the external bound ended %s, not the child: %v", tc.name, ctx.Err())
			}
			if tc.name == "unknown-code" && tail.Text() != "boom" {
				t.Fatalf("stderr not observed: %q", tail.Text())
			}
			if tc.name == "success" && tail.Text() != "" {
				t.Fatal("stdout reached the stderr observer")
			}
		})
	}
	if label, err := runObserved(context.Background(), "/nonexistent/scc", t.TempDir(), nil, nil, nil, nil); label != SCCStartFailed || err == nil {
		t.Fatal("start failure not named", label, err)
	}
}

// The launcher writes the record only into an existing termination message
// file (the kubelet creates it), replacing what was there.
func TestWriteSCCTerminationReplacesTheMessage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termination-log")
	saved := terminationMessagePath
	terminationMessagePath = path
	t.Cleanup(func() { terminationMessagePath = saved })
	writeSCCTermination(SCCTermination{Label: "exit:7"})
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("record created a missing termination message file")
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("forged by a tool ", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	writeSCCTermination(SCCTermination{Label: "signal:SIGSEGV", Tail: "Error: \x1b[1mcrash\x1b[0m"})
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "ai-sdlc.scc-termination/v1 scc=signal:SIGSEGV runEnded=false\nError: crash" {
		t.Fatalf("unexpected record %q %v", raw, err)
	}
}
