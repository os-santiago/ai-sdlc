package enginetelemetry

import (
	"bytes"
	"errors"
	"io"
	"os"
	"time"
)

// Status is how one SCC run's self-report ended up.
type Status string

const (
	// StatusValid: exactly one schema-valid line whose exit code and
	// timing agree with the launcher's own observation.
	StatusValid Status = "valid"
	// StatusTampered: something was written, or the pipe was held open,
	// but it is not exactly one acceptable line.
	StatusTampered Status = "tampered"
	// StatusUnavailable: no line (SIGKILL, OOM, an early signal, a run that
	// never started), or the launcher could not read its own pipe.
	StatusUnavailable Status = "unavailable"
)

// The bounded reasons of a run that is not valid.
const (
	ReasonNone           = ""
	ReasonNoLine         = "no-line"         // EOF before any byte
	ReasonReadError      = "read-error"      // the launcher's own read failed
	ReasonNotStarted     = "not-started"     // SCC never started
	ReasonHeldOpen       = "held-open"       // no EOF within the bound after SCC exited
	ReasonOversize       = "oversize"        // more than MaxLineBytes bytes
	ReasonPartial        = "partial"         // bytes without a trailing newline
	ReasonMultiple       = "multiple"        // bytes after the first newline
	ReasonInvalid        = "invalid"         // the line is not a schema-valid, self-consistent summary
	ReasonExitMismatch   = "exit-mismatch"   // exitCode differs from the wait status
	ReasonTimingMismatch = "timing-mismatch" // timing exceeds the launcher's clock
)

// TamperedReasons and UnavailableReasons are the reasons of each status.
var (
	TamperedReasons    = []string{ReasonHeldOpen, ReasonOversize, ReasonPartial, ReasonMultiple, ReasonInvalid, ReasonExitMismatch, ReasonTimingMismatch}
	UnavailableReasons = []string{ReasonNoLine, ReasonReadError, ReasonNotStarted}
)

// DefaultGrace is how long the launcher keeps reading after SCC exited. SCC
// writes from its exit handler, before the process ends, so once its exit is
// observed and the launcher's own write end is closed, a pipe without
// another holder is at EOF at once; the grace only absorbs scheduling.
const DefaultGrace = 2 * time.Second

// TimingSlack is the tolerance of the timing cross-check: SCC measures
// milliseconds with Date.now, the launcher with both its clocks.
const TimingSlack = time.Second

// Read is what a Collector saw: at most MaxLineBytes+1 bytes and how reading
// ended.
type Read struct {
	Bytes []byte
	// EOF: every write end was closed.
	EOF bool
	// Overflow: more than MaxLineBytes bytes arrived; the rest was drained
	// and discarded.
	Overflow bool
	// TimedOut: no EOF within the grace after SCC exited.
	TimedOut bool
	// Failed: the read failed for a reason of the launcher's own.
	Failed bool
}

// Collector reads a telemetry pipe concurrently with the run, so a writer
// never waits on a full pipe: it keeps MaxLineBytes+1 bytes, drains the
// rest, and stops at EOF or the grace after the run ended (Finish).
type Collector struct {
	r    *os.File
	done chan struct{}
	read Read
}

// Collect starts reading r, the read end of the launcher's pipe. The caller
// keeps no other reference to r; Finish closes it.
func Collect(r *os.File) *Collector {
	c := &Collector{r: r, done: make(chan struct{})}
	go c.loop()
	return c
}

func (c *Collector) loop() {
	defer close(c.done)
	buf := make([]byte, 4096)
	for {
		n, err := c.r.Read(buf)
		switch {
		case n == 0 || c.read.Overflow:
			// Past the bound the pipe is still drained, and discarded, so
			// a writer that keeps writing never blocks on a full pipe and
			// the self-report cannot hold up SCC's exit.
		case len(c.read.Bytes)+n > MaxLineBytes:
			// Keep one byte past the bound to tell an oversize line apart
			// from a full one.
			c.read.Bytes = append(c.read.Bytes, buf[:MaxLineBytes+1-len(c.read.Bytes)]...)
			c.read.Overflow = true
		default:
			c.read.Bytes = append(c.read.Bytes, buf[:n]...)
		}
		switch {
		case err == nil:
		case errors.Is(err, io.EOF):
			c.read.EOF = true
			return
		case errors.Is(err, os.ErrDeadlineExceeded):
			c.read.TimedOut = true
			return
		default:
			c.read.Failed = true
			return
		}
	}
}

// Finish ends the collection once SCC's exit has been observed and the
// launcher's own write end is closed: it waits at most grace more for EOF,
// then closes the read end and returns what was read. It must be called
// exactly once.
func (c *Collector) Finish(grace time.Duration) Read {
	if c.r.SetReadDeadline(time.Now().Add(grace)) != nil {
		// A descriptor without deadline support cannot be bounded: close
		// it, which ends the read.
		_ = c.r.Close()
		<-c.done
		c.read.Failed = c.read.Failed || !(c.read.EOF || c.read.Overflow)
		return c.read
	}
	<-c.done
	_ = c.r.Close()
	return c.read
}

// Observation is what the launcher itself measured about the SCC process.
type Observation struct {
	// Started: the process started (a descriptor was handed over).
	Started bool
	// Exited and ExitCode: the process exited by itself with this code.
	// A process killed by a signal has Exited false.
	Exited   bool
	ExitCode int
	// Elapsed is the process lifetime on the launcher's clock (the larger
	// of its monotonic and wall readings).
	Elapsed time.Duration
}

// Run is one SCC run's self-report as the launcher judged it.
type Run struct {
	Status Status `json:"status"`
	// Reason is one of TamperedReasons or UnavailableReasons, "" when valid.
	Reason string `json:"reason"`
	// ObservedExit is the exit code the launcher observed, nil when the
	// process did not exit by itself (signal) or never started.
	ObservedExit *int `json:"observedExit"`
	// ElapsedMs is the launcher's own measure of the process lifetime.
	ElapsedMs int64 `json:"elapsedMs"`
	// Summary is the accepted line, nil unless Status is valid.
	Summary *Summary `json:"summary"`
}

// Evaluate applies the consumer contract to what was read and what the
// launcher observed. It never fails: every outcome is a Run.
func Evaluate(read Read, o Observation) Run {
	run := Run{ElapsedMs: max(o.Elapsed.Milliseconds(), 0)}
	if o.Exited {
		code := o.ExitCode
		run.ObservedExit = &code
	}
	reject := func(status Status, reason string) Run {
		run.Status, run.Reason = status, reason
		return run
	}
	switch {
	case !o.Started:
		return reject(StatusUnavailable, ReasonNotStarted)
	case read.Failed:
		return reject(StatusUnavailable, ReasonReadError)
	case read.Overflow || len(read.Bytes) > MaxLineBytes:
		return reject(StatusTampered, ReasonOversize)
	case read.TimedOut:
		// Nothing the launcher hands SCC keeps the write end open after
		// SCC exits: another process opened it.
		return reject(StatusTampered, ReasonHeldOpen)
	case len(read.Bytes) == 0:
		return reject(StatusUnavailable, ReasonNoLine)
	}
	newline := bytes.IndexByte(read.Bytes, '\n')
	switch {
	case newline < 0:
		return reject(StatusTampered, ReasonPartial)
	case newline != len(read.Bytes)-1:
		return reject(StatusTampered, ReasonMultiple)
	}
	summary, err := Parse(read.Bytes[:newline])
	if err != nil {
		return reject(StatusTampered, ReasonInvalid)
	}
	if reason := crossCheck(summary, run.ObservedExit, run.ElapsedMs); reason != ReasonNone {
		return reject(StatusTampered, reason)
	}
	run.Status, run.Summary = StatusValid, &summary
	return run
}

// crossCheck compares a schema-valid summary with the launcher's own
// observation: the exit code must be the wait status, and no engine clock
// may exceed the process lifetime the launcher measured. It also refuses a
// summary whose counts contradict themselves (countsConsistent) as invalid:
// the schema cannot state a sum, but the pinned engine guarantees it.
func crossCheck(s Summary, observedExit *int, elapsedMs int64) string {
	if observedExit == nil || s.ExitCode != *observedExit {
		return ReasonExitMismatch
	}
	limit := elapsedMs + TimingSlack.Milliseconds()
	if s.Timing.TotalMs > limit || s.Timing.RunMs > limit || s.Timing.ModelWaitMs > limit {
		return ReasonTimingMismatch
	}
	if !countsConsistent(s) {
		return ReasonInvalid
	}
	return ReasonNone
}

// countsConsistent holds the invariants the engine's summary keeps
// (sc-agent-cli src/utils/telemetry.ts): its tool calls are its ok, error
// and refused outcomes added with the same saturation at 2^53-1, and its
// failed model calls (failedSteps) are among its model calls (stepCount).
// A summary that breaks them is not a summary the engine wrote; counting it
// would let one forged run dominate the attempt's rates (issue #1671 audit).
func countsConsistent(s Summary) bool {
	return s.Tools.Calls == sat(sat(s.Tools.OK, s.Tools.Error), s.Tools.Refused) && s.FailedSteps <= s.StepCount
}
