package execution

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
)

// fakeReadError carries a read step and its transport classification like a
// podtransport read failure.
type fakeReadError struct {
	step      string
	transient bool
}

func (e fakeReadError) Error() string       { return "mailbox read failed at " + e.step }
func (e fakeReadError) ReadStep() string    { return e.step }
func (e fakeReadError) TransientRead() bool { return e.transient }

var (
	transientExec = fakeReadError{"helper-transport-exec", true}
	brokenEnvelop = fakeReadError{"envelope", false}
)

// scriptedToolSession answers reads from a script: an error, or nil for the
// next queued request (ErrPending when none is queued).
type scriptedToolSession struct {
	fakeToolSession
	script []error
	reads  int
}

func (s *scriptedToolSession) ReadToolRequest(ctx context.Context) (modelmailbox.Envelope, error) {
	s.reads++
	if len(s.script) > 0 {
		err := s.script[0]
		s.script = s.script[1:]
		if err != nil {
			return modelmailbox.Envelope{}, err
		}
	}
	return s.fakeToolSession.ReadToolRequest(ctx)
}

// captureReadLog records readLog lines for the test.
func captureReadLog(t *testing.T) func() []string {
	t.Helper()
	var mu sync.Mutex
	var lines []string
	previous := readLog
	readLog = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	t.Cleanup(func() { readLog = previous })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}
}

func stopStage(err error) string {
	var stopped driveStop
	if errors.As(err, &stopped) {
		return stopped.stage
	}
	return ""
}

// One or two transient read failures are "not observed this poll": the call
// is then read, run once and answered. The streak is logged with its step.
func TestToolReadToleratesTransientFailuresThenAnswers(t *testing.T) {
	for _, failures := range []int{1, 2} {
		t.Run(fmt.Sprint(failures), func(t *testing.T) {
			logs := captureReadLog(t)
			first := toolRequest(1, `{"tool":"build_test","target":"rest-villains","diff":""}`)
			session := &scriptedToolSession{fakeToolSession: fakeToolSession{requests: []modelmailbox.Envelope{first, first}}}
			for range failures {
				session.script = append(session.script, transientExec)
			}
			runs := 0
			d := &toolDispatch{session: session, run: func(context.Context, tektontasks.ToolCall) (tektontasks.ToolResult, error) {
				runs++
				return okRun(context.Background(), tektontasks.ToolCall{})
			}}
			for range failures + 3 {
				if err := d.poll(context.Background()); err != nil {
					t.Fatal("transient read failure stopped the run", err)
				}
			}
			if runs != 1 || len(session.published) != 1 || session.published[0].Sequence != 1 {
				t.Fatal("the call must run exactly once", runs, len(session.published))
			}
			got := strings.Join(logs(), "\n")
			if strings.Count(got, "generator tool read tolerated: step=helper-transport-exec") != failures || !strings.Contains(got, "recovered: consecutive="+fmt.Sprint(failures)) {
				t.Fatalf("tolerance not logged with its step:\n%s", got)
			}
		})
	}
}

// maxConsecutiveReadFailures transient failures in a row stop the run with
// the step; a read that observed the mailbox ends the streak.
func TestToolReadStopsAfterConsecutiveTransientFailures(t *testing.T) {
	logs := captureReadLog(t)
	session := &scriptedToolSession{script: []error{transientExec, transientExec, nil, transientExec, transientExec, transientExec}}
	d := &toolDispatch{session: session, run: okRun}
	var err error
	polls := 0
	for err == nil && polls < 10 {
		polls++
		err = d.poll(context.Background())
	}
	if stopStage(err) != "execution-tool-read-helper-transport-exec" || polls != 6 {
		t.Fatalf("stopped at poll %d with %v", polls, err)
	}
	if got := strings.Join(logs(), "\n"); !strings.Contains(got, "stopping: step=helper-transport-exec transient=true consecutive=3 limit=3") {
		t.Fatalf("final stop not logged:\n%s", got)
	}
	if DiagnosticStage(ControllerError{stopStage(err)}) != "execution-tool-read-helper-transport-exec" {
		t.Fatal("diagnostic", DiagnosticStage(ControllerError{stopStage(err)}))
	}
}

// Integrity failures stop at once, whatever the streak: an invalid envelope,
// a non-transient step, an unclassified error and a cancelled ctx.
func TestToolReadIntegrityFailuresStopAtOnce(t *testing.T) {
	captureReadLog(t)
	for name, tc := range map[string]struct {
		script []error
		want   string
	}{
		"envelope":           {[]error{brokenEnvelop}, "execution-tool-read-envelope"},
		"envelope in streak": {[]error{transientExec, brokenEnvelop}, "execution-tool-read-envelope"},
		"helper exit":        {[]error{fakeReadError{"helper-exit-1", false}}, "execution-tool-read-helper-exit-1"},
		"unknown step":       {[]error{fakeReadError{"sensitive", true}}, "execution-tool-read"},
		"unclassified":       {[]error{errors.New("transport")}, "execution-tool-read"},
	} {
		t.Run(name, func(t *testing.T) {
			d := &toolDispatch{session: &scriptedToolSession{script: tc.script}, run: func(context.Context, tektontasks.ToolCall) (tektontasks.ToolResult, error) {
				t.Fatal("ran")
				return tektontasks.ToolResult{}, nil
			}}
			var err error
			for range tc.script {
				if err = d.poll(context.Background()); err != nil {
					break
				}
			}
			if stopStage(err) != tc.want {
				t.Fatalf("got %v, want %s", err, tc.want)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := (&toolDispatch{session: &scriptedToolSession{script: []error{transientExec}}, run: okRun}).poll(ctx); err == nil {
		t.Fatal("a failed read after the claim ended was tolerated")
	}
}

// A streak never outlasts the shortest answer window a request pending since
// its start could have: past toolReadStreakBound the next failure stops.
func TestToolReadStreakRespectsTheAnswerDeadline(t *testing.T) {
	logs := captureReadLog(t)
	now := time.Now()
	previous := controllerNow
	controllerNow = func() time.Time { return now }
	t.Cleanup(func() { controllerNow = previous })
	d := &toolDispatch{session: &scriptedToolSession{script: []error{transientExec, transientExec}}, run: okRun}
	if err := d.poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(toolReadStreakBound)
	if err := d.poll(context.Background()); stopStage(err) != "execution-tool-read-helper-transport-exec" {
		t.Fatal("tolerated past the answer deadline", err)
	}
	if got := strings.Join(logs(), "\n"); !strings.Contains(got, "consecutive=2 window=") {
		t.Fatalf("deadline stop not logged:\n%s", got)
	}
	if toolReadStreakBound <= 0 || toolReadStreakBound >= 120*time.Second || modelReadStreakBound <= 0 || modelReadStreakBound >= 60*time.Second {
		t.Fatal("streak bounds must stay inside the shortest request windows less the answer margin")
	}
}

// scriptedModelSession is driverSession with a scripted read error sequence.
type scriptedModelSession struct {
	driverSession
	script []error
}

func (s *scriptedModelSession) ReadRequest(ctx context.Context) (modelmailbox.Envelope, error) {
	if len(s.script) > 0 {
		err := s.script[0]
		s.script = s.script[1:]
		if err != nil {
			return modelmailbox.Envelope{}, err
		}
	}
	return s.driverSession.ReadRequest(ctx)
}

// The model request read follows the same rule: transient failures are read
// again, nothing is delivered for them, and every request is delivered once.
func TestModelReadToleratesTransientFailures(t *testing.T) {
	captureReadLog(t)
	allow := func(context.Context) error { return nil }
	s := &scriptedModelSession{driverSession: driverSession{requests: []modelmailbox.Envelope{req(1), req(2), req(2)}, exitAfter: 3},
		script: []error{transientExec, transientExec, nil, fakeReadError{"before-observation", true}}}
	delivered := 0
	if err := driveModel(context.Background(), s, allow, func(context.Context, modelmailbox.Envelope) error { delivered++; return nil }); err != nil || delivered != 2 {
		t.Fatalf("delivered %d, err %v", delivered, err)
	}
	for name, tc := range map[string]struct {
		script []error
		want   string
	}{
		"consecutive": {[]error{transientExec, transientExec, transientExec}, "execution-read-helper-transport-exec"},
		"envelope":    {[]error{brokenEnvelop}, "execution-read-envelope"},
		"after":       {[]error{transientExec, fakeReadError{"after-observation", false}}, "execution-read-after-observation"},
	} {
		t.Run(name, func(t *testing.T) {
			s := &scriptedModelSession{driverSession: driverSession{exitAfter: -1}, script: tc.script}
			err := driveModel(context.Background(), s, allow, func(context.Context, modelmailbox.Envelope) error {
				t.Fatal("delivered")
				return nil
			})
			if stopStage(err) != tc.want {
				t.Fatalf("got %v, want %s", err, tc.want)
			}
		})
	}
}

// A tolerated after-observation failure can still carry the request it
// validated. It was not delivered, so it keeps the unanswered-request guard:
// a zero exit before it is delivered stops as execution-sequence, while the
// next read delivers it as usual. A carried request equal to the last
// delivered one stays tolerated.
func TestModelReadKeepsTheGuardOnACarriedRequest(t *testing.T) {
	captureReadLog(t)
	allow := func(context.Context) error { return nil }
	t.Run("unanswered at a zero exit", func(t *testing.T) {
		s := &driverSession{requests: []modelmailbox.Envelope{req(1)}, exitAfter: 1, readErr: fakeReadError{"after-observation", true}, errorOnRead: 1}
		err := driveModel(context.Background(), s, allow, func(context.Context, modelmailbox.Envelope) error {
			t.Fatal("delivered a request the read did not hand off")
			return nil
		})
		if stopStage(err) != "execution-sequence" {
			t.Fatalf("got %v, want the unanswered-request guard", err)
		}
	})
	t.Run("unanswered at an exit seen by the read", func(t *testing.T) {
		s := &scriptedExitSession{driverSession: driverSession{requests: []modelmailbox.Envelope{req(1)}, exitAfter: -1, readErr: fakeReadError{"after-observation", true}, errorOnRead: 1}}
		err := driveModel(context.Background(), s, allow, func(context.Context, modelmailbox.Envelope) error {
			t.Fatal("delivered a request the read did not hand off")
			return nil
		})
		if stopStage(err) != "execution-sequence" {
			t.Fatalf("got %v, want the unanswered-request guard", err)
		}
	})
	t.Run("delivered on the next read", func(t *testing.T) {
		s := &driverSession{requests: []modelmailbox.Envelope{req(1), req(1), req(1)}, exitAfter: 3, readErr: fakeReadError{"after-observation", true}, errorOnRead: 1}
		delivered := 0
		err := driveModel(context.Background(), s, allow, func(context.Context, modelmailbox.Envelope) error { delivered++; return nil })
		if err != nil || delivered != 1 {
			t.Fatalf("delivered %d, err %v", delivered, err)
		}
	})
	t.Run("substituted on the next read", func(t *testing.T) {
		changed := req(1)
		changed.Payload = []byte("substitution")
		s := &driverSession{requests: []modelmailbox.Envelope{req(1), changed}, exitAfter: 3, readErr: fakeReadError{"after-observation", true}, errorOnRead: 1}
		delivered := 0
		err := driveModel(context.Background(), s, allow, func(context.Context, modelmailbox.Envelope) error { delivered++; return nil })
		if stopStage(err) != "execution-sequence" || delivered != 0 {
			t.Fatalf("delivered %d, err %v; want the substituted carried request refused before delivery", delivered, err)
		}
	})
	t.Run("substituted on a second tolerated read", func(t *testing.T) {
		changed := req(1)
		changed.Payload = []byte("substitution")
		// Every read fails after observation: the second must not replace
		// the first carried request with its substitute.
		s := &driverSession{requests: []modelmailbox.Envelope{req(1), changed}, exitAfter: -1, readErr: fakeReadError{"after-observation", true}}
		delivered := 0
		err := driveModel(context.Background(), s, allow, func(context.Context, modelmailbox.Envelope) error { delivered++; return nil })
		if stopStage(err) != "execution-sequence" || delivered != 0 {
			t.Fatalf("delivered %d, err %v; want the substitution refused", delivered, err)
		}
	})
	t.Run("delivered duplicate", func(t *testing.T) {
		s := &driverSession{requests: []modelmailbox.Envelope{req(1), req(1)}, exitAfter: 3, readErr: fakeReadError{"after-observation", true}, errorOnRead: 2}
		delivered := 0
		err := driveModel(context.Background(), s, allow, func(context.Context, modelmailbox.Envelope) error { delivered++; return nil })
		if err != nil || delivered != 1 {
			t.Fatalf("delivered %d, err %v", delivered, err)
		}
	})
}

// scriptedExitSession is a driverSession whose second read sees the
// writer's exit (podtransport.ErrWorkerExited) with nothing to read.
type scriptedExitSession struct {
	driverSession
}

func (s *scriptedExitSession) ReadRequest(ctx context.Context) (modelmailbox.Envelope, error) {
	if s.read >= 1 {
		s.read++
		return modelmailbox.Envelope{}, podtransport.ErrWorkerExited
	}
	return s.driverSession.ReadRequest(ctx)
}

// The model read's streak is bounded the same way as the tool read's: the
// shortest window a request pending since the streak began can have
// (modelReadStreakBound), measured from its first failed read.
func TestModelReadStreakRespectsTheAnswerDeadline(t *testing.T) {
	logs := captureReadLog(t)
	now := time.Now()
	previous := controllerNow
	controllerNow = func() time.Time { return now }
	t.Cleanup(func() { controllerNow = previous })
	polls := 0
	allow := func(context.Context) error {
		polls++
		if polls == 2 {
			now = now.Add(modelReadStreakBound)
		}
		return nil
	}
	s := &scriptedModelSession{driverSession: driverSession{exitAfter: -1}, script: []error{transientExec, transientExec}}
	err := driveModel(context.Background(), s, allow, func(context.Context, modelmailbox.Envelope) error {
		t.Fatal("delivered")
		return nil
	})
	if stopStage(err) != "execution-read-helper-transport-exec" {
		t.Fatal("tolerated past the answer deadline", err)
	}
	if got := strings.Join(logs(), "\n"); !strings.Contains(got, "generator model read stopping: step=helper-transport-exec transient=true consecutive=2 window=") {
		t.Fatalf("deadline stop not logged:\n%s", got)
	}
}

// expiredRead is an envelope-expired read failure with its controller-clock
// timing, like podtransport's.
type expiredRead struct {
	fakeReadError
	passed, read time.Duration
	behind       bool
}

func (e expiredRead) WindowEndedBeforeRead() bool { return e.behind }

func (e expiredRead) ExpiryObservation() (time.Duration, time.Duration, bool) {
	return e.passed, e.read, true
}

// An expired request stops at once as execution-read-envelope-expired, and
// the stop line says how long its window had passed, how long the read took
// and which cause that proves (issue #1842): only integers and fixed words.
func TestExpiredRequestStopNamesTheWindowAndTheClock(t *testing.T) {
	allow := func(context.Context) error { return nil }
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"pod clock behind": {expiredRead{fakeReadError{"envelope-expired", false}, 95 * time.Second, 300 * time.Millisecond, true},
			"generator model read stopping: step=envelope-expired transient=false consecutive=1 windowPassedMs=95000 readMs=300 podClock=behind"},
		"aged during read": {expiredRead{fakeReadError{"envelope-expired", false}, 200 * time.Millisecond, 1500 * time.Millisecond, false},
			"generator model read stopping: step=envelope-expired transient=false consecutive=1 windowPassedMs=200 readMs=1500 podClock=window-ended-during-read"},
		"verdict from the wall-clock instants, not the durations": {expiredRead{fakeReadError{"envelope-expired", false}, 2200 * time.Millisecond, 400 * time.Millisecond, false},
			"windowPassedMs=2200 readMs=400 podClock=window-ended-during-read"},
		"other rule has no timing": {fakeReadError{"envelope-messages", false},
			"generator model read stopping: step=envelope-messages transient=false consecutive=1"},
		"timing on another step is ignored": {expiredRead{fakeReadError{"envelope-identity", false}, time.Minute, time.Second, true},
			"generator model read stopping: step=envelope-identity transient=false consecutive=1"},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureReadLog(t)
			s := &scriptedModelSession{driverSession: driverSession{exitAfter: -1}, script: []error{tc.err}}
			err := driveModel(context.Background(), s, allow, func(context.Context, modelmailbox.Envelope) error {
				t.Fatal("delivered")
				return nil
			})
			step := tc.err.(interface{ ReadStep() string }).ReadStep()
			if stopStage(err) != "execution-read-"+step {
				t.Fatalf("got %v, want execution-read-%s", err, step)
			}
			got := strings.Join(logs(), "\n")
			if !strings.Contains(got, tc.want) {
				t.Fatalf("log %q, want %q", got, tc.want)
			}
			if !strings.Contains(tc.want, "windowPassedMs") && strings.Contains(got, "windowPassedMs") {
				t.Fatalf("timing logged for %s: %q", step, got)
			}
		})
	}
}
