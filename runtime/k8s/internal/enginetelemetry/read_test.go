package enginetelemetry

import (
	"bytes"
	"os"
	"strconv"
	"testing"
	"time"
)

// collect writes payload to a fresh pipe while a Collector reads it, closes
// the write end (unless hold keeps a second copy open, as a process that
// reopened /proc/<pid>/fd/N would) and finishes with grace.
func collect(t *testing.T, payload []byte, hold bool, grace time.Duration) Read {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	c := Collect(r)
	var held *os.File
	if hold {
		if held, err = os.OpenFile("/proc/self/fd/"+strconv.Itoa(int(w.Fd())), os.O_WRONLY, 0); err != nil {
			t.Fatal(err)
		}
		defer held.Close()
	}
	// The collector reads concurrently: a payload larger than the pipe
	// capacity does not block this write.
	if _, err := w.Write(payload); err != nil {
		t.Fatal(err)
	}
	w.Close()
	return c.Finish(grace)
}

func exited(code int) Observation {
	return Observation{Started: true, Exited: true, ExitCode: code, Elapsed: 5 * time.Second}
}

func TestEvaluateAppliesTheConsumerContract(t *testing.T) {
	line := append(validLine(t), '\n')
	invalid := append(bytes.Replace(validLine(t), []byte(`"exitKind":"success"`), []byte(`"exitKind":"done"`), 1), '\n')
	slow := append(bytes.Replace(validLine(t), []byte(`"totalMs":853`), []byte(`"totalMs":4000`), 1), '\n')
	waited := append(bytes.Replace(validLine(t), []byte(`"modelWaitMs":546`), []byte(`"modelWaitMs":4000`), 1), '\n')
	ran := append(bytes.Replace(validLine(t), []byte(`"runMs":587`), []byte(`"runMs":4000`), 1), '\n')
	big := append(append([]byte{}, validLine(t)...), bytes.Repeat([]byte(" "), MaxLineBytes)...)
	cases := []struct {
		name    string
		payload []byte
		hold    bool
		obs     Observation
		status  Status
		reason  string
	}{
		{"valid line", line, false, exited(0), StatusValid, ReasonNone},
		{"oversize", append(big, '\n'), false, exited(0), StatusTampered, ReasonOversize},
		{"exactly the bound is not oversize", append(bytes.Repeat([]byte(" "), MaxLineBytes-1), '\n'), false, exited(0), StatusTampered, ReasonInvalid},
		{"partial line", validLine(t), false, exited(0), StatusTampered, ReasonPartial},
		{"two lines", append(append([]byte{}, line...), line...), false, exited(0), StatusTampered, ReasonMultiple},
		{"bytes after the line", append(append([]byte{}, line...), 'x'), false, exited(0), StatusTampered, ReasonMultiple},
		{"schema invalid line", invalid, false, exited(0), StatusTampered, ReasonInvalid},
		{"exit code mismatch", line, false, exited(1), StatusTampered, ReasonExitMismatch},
		{"killed by a signal with a line", line, false, Observation{Started: true, Elapsed: time.Second}, StatusTampered, ReasonExitMismatch},
		{"timing beyond the launcher clock", slow, false, Observation{Started: true, Exited: true, Elapsed: 2999 * time.Millisecond}, StatusTampered, ReasonTimingMismatch},
		{"model wait beyond the launcher clock", waited, false, Observation{Started: true, Exited: true, Elapsed: 2999 * time.Millisecond}, StatusTampered, ReasonTimingMismatch},
		{"run time beyond the launcher clock", ran, false, Observation{Started: true, Exited: true, Elapsed: 2999 * time.Millisecond}, StatusTampered, ReasonTimingMismatch},
		{"timing within the slack", slow, false, Observation{Started: true, Exited: true, Elapsed: 3 * time.Second}, StatusValid, ReasonNone},
		{"timeout while held open", line, true, exited(0), StatusTampered, ReasonHeldOpen},
		{"timeout without a line", nil, true, exited(0), StatusTampered, ReasonHeldOpen},
		{"eof without a line", nil, false, exited(0), StatusUnavailable, ReasonNoLine},
		{"killed without a line", nil, false, Observation{Started: true}, StatusUnavailable, ReasonNoLine},
		{"never started", nil, false, Observation{}, StatusUnavailable, ReasonNotStarted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			read := collect(t, tc.payload, tc.hold, 200*time.Millisecond)
			if tc.hold && time.Since(start) > 5*time.Second {
				t.Fatal("the grace did not bound the read")
			}
			run := Evaluate(read, tc.obs)
			if run.Status != tc.status || run.Reason != tc.reason {
				t.Fatalf("got %s/%q, want %s/%q", run.Status, run.Reason, tc.status, tc.reason)
			}
			if (run.Summary != nil) != (tc.status == StatusValid) {
				t.Fatal("summary kept for a run that is not valid, or dropped for a valid one")
			}
			if !run.consistent() {
				t.Fatal("Evaluate produced an inconsistent run")
			}
		})
	}
}

func TestCollectorKeepsTheBoundAndDrainsWhileTheWriterRuns(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	c := Collect(r)
	// Far beyond the pipe capacity: only a concurrent reader lets these
	// writes finish, and it stops one byte past the bound.
	done := make(chan error, 1)
	go func() {
		_, err := w.Write(bytes.Repeat([]byte("x"), MaxLineBytes/2))
		done <- err
	}()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Past the bound the collector keeps draining: a writer that goes on
	// far beyond the pipe capacity finishes before anyone calls Finish, so
	// the self-report can never block SCC's exit.
	go func() {
		_, err := w.Write(bytes.Repeat([]byte("x"), 16*MaxLineBytes))
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the writer blocked on a full pipe past the bound")
	}
	w.Close()
	read := c.Finish(time.Second)
	if !read.Overflow || !read.EOF || len(read.Bytes) != MaxLineBytes+1 {
		t.Fatalf("overflow %v eof %v after %d bytes", read.Overflow, read.EOF, len(read.Bytes))
	}
}

func TestReadErrorIsUnavailableNotTampered(t *testing.T) {
	run := Evaluate(Read{Failed: true, Bytes: append(validLine(t), '\n')}, exited(0))
	if run.Status != StatusUnavailable || run.Reason != ReasonReadError {
		t.Fatalf("got %s/%s", run.Status, run.Reason)
	}
}

// A schema-valid summary whose counts contradict themselves is refused as
// invalid: tool calls must be ok + error + refused, added with the engine's
// saturation, and failed model calls at most the model calls. The engine's
// own boundary values stay valid. Nothing but the run's status changes.
func TestEvaluateRefusesSelfContradictoryCounts(t *testing.T) {
	tools := func(calls, ok, failed, refused int64) func(map[string]any) {
		return func(d map[string]any) {
			tt := d["tools"].(map[string]any)
			tt["calls"], tt["ok"], tt["error"], tt["refused"] = calls, ok, failed, refused
		}
	}
	steps := func(count, failed int64) func(map[string]any) {
		return func(d map[string]any) { d["stepCount"], d["failedSteps"] = count, failed }
	}
	top := int64(maxCount)
	cases := []struct {
		name   string
		edit   func(map[string]any)
		status Status
		reason string
	}{
		{"the pinned engine's line", func(map[string]any) {}, StatusValid, ReasonNone},
		{"calls short of the outcomes", tools(4, 4, 0, 1), StatusTampered, ReasonInvalid},
		{"calls beyond the outcomes", tools(6, 4, 0, 1), StatusTampered, ReasonInvalid},
		{"ok beyond the calls", tools(1, 1_000_000_000_000_000, 0, 0), StatusTampered, ReasonInvalid},
		{"errors only", tools(3, 0, 3, 0), StatusValid, ReasonNone},
		{"refused only", tools(2, 0, 0, 2), StatusValid, ReasonNone},
		{"no calls", tools(0, 0, 0, 0), StatusValid, ReasonNone},
		{"saturated as the engine adds", tools(top, top, 1, 0), StatusValid, ReasonNone},
		{"saturated through refused", tools(top, top-1, 0, 5), StatusValid, ReasonNone},
		{"saturated calls without saturated outcomes", tools(top, top-1, 0, 0), StatusTampered, ReasonInvalid},
		{"failed model calls beyond model calls", steps(4, 5), StatusTampered, ReasonInvalid},
		{"every model call failed", steps(4, 4), StatusValid, ReasonNone},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			line := append(mutate(t, c.edit), '\n')
			run := Evaluate(collect(t, line, false, time.Second), exited(0))
			if run.Status != c.status || run.Reason != c.reason || (run.Summary != nil) != (c.status == StatusValid) {
				t.Fatalf("got %s/%s summary %v, want %s/%s", run.Status, run.Reason, run.Summary != nil, c.status, c.reason)
			}
			if run.ObservedExit == nil || *run.ObservedExit != 0 || run.ElapsedMs != 5000 {
				t.Fatalf("the launcher's own observation changed: %+v", run)
			}
		})
	}
}
