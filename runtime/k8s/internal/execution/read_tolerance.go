package execution

import (
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
)

// maxConsecutiveReadFailures is how many transient mailbox read failures in a
// row stop a generation: up to one fewer are tolerated as "not observed this
// poll" (#1008).
const maxConsecutiveReadFailures = 3

// Tolerated streak bounds. A failed read observed nothing, so the request it
// may have missed is unknown; the streak is bounded instead by the shortest
// window any such request can have, less toolAnswerMargin, measured from the
// start of the streak's first failed read. The bound is only checked when a
// failure ends the streak, so a request read after it may have waited longer
// already: still safe, because an expired request fails envelope validation
// and a live one's run ends at its own deadline (runCtx).
var (
	toolReadStreakBound  = time.Duration(executor.MinToolSeconds)*time.Second - toolAnswerMargin
	modelReadStreakBound = time.Duration(executor.DefaultCallSeconds)*time.Second - toolAnswerMargin
)

// readLog records tolerated read failures and the final stop; tests replace it.
var readLog = log.Printf

// mailboxReadFailure is the classification podtransport read failures carry
// (podtransport.TransientRead and ReadStep).
type mailboxReadFailure interface {
	ReadStep() string
	TransientRead() bool
}

// readTolerance tolerates a bounded streak of transient mailbox read
// failures. Integrity failures (an invalid or misbound envelope, another
// helper exit, a refused or invalid pod observation, a permission refusal, an
// expired session) are never tolerated. A read that returns anything else
// (a request, nothing pending) ends the streak.
type readTolerance struct {
	path     string
	bound    time.Duration
	failures int
	since    time.Time
}

// readStep is the bounded step of a failed mailbox read, or "".
func readStep(err error) string {
	var failed mailboxReadFailure
	if errors.As(err, &failed) && podtransport.KnownReadStep(failed.ReadStep()) {
		return failed.ReadStep()
	}
	return ""
}

// readLogStep names a failed read for the stop diagnostic: its bounded step,
// worker-exited for an exit observed before the read (which carries no step:
// callers handle it), or unclassified for any other error, so the log always
// says which case stopped the run.
func readLogStep(err error) string {
	switch step := readStep(err); {
	case step != "":
		return step
	case errors.Is(err, podtransport.ErrWorkerExited):
		return "worker-exited"
	}
	return "unclassified"
}

// tolerate reports whether the failed read that started at started may be
// treated as not observed. It logs the step and the consecutive count, both
// for a tolerated failure and for the one that stops.
func (t *readTolerance) tolerate(err error, started time.Time) bool {
	step := readLogStep(err)
	var failed mailboxReadFailure
	if !errors.As(err, &failed) || !failed.TransientRead() || !podtransport.KnownReadStep(failed.ReadStep()) {
		readLog("%s stopping: step=%s transient=false consecutive=%d%s", t.path, step, t.failures+1, expiryDetail(err))
		return false
	}
	if t.failures == 0 {
		t.since = started
	}
	t.failures++
	if t.failures >= maxConsecutiveReadFailures {
		readLog("%s stopping: step=%s transient=true consecutive=%d limit=%d", t.path, step, t.failures, maxConsecutiveReadFailures)
		return false
	}
	if !controllerNow().Before(t.since.Add(t.bound)) {
		readLog("%s stopping: step=%s transient=true consecutive=%d window=%s", t.path, step, t.failures, t.bound)
		return false
	}
	readLog("%s tolerated: step=%s consecutive=%d limit=%d", t.path, step, t.failures, maxConsecutiveReadFailures)
	return true
}

// expiryDetail is the stop line's timing of an envelope-expired read (issue
// #1842), or "" for any other failure: how long before the refusal the
// request's window ended and how long the read took, both by the
// controller's clock, and where the window ended. The read helper accepted
// the request on the pod's clock during the read, so a window that ended
// before the read started proves the pod clock behind (podClock=behind).
// Otherwise the window ended while the read was in flight
// (podClock=window-ended-during-read), which does not prove the cause: the
// request aged in the mailbox, or the pod clock is behind by less than the
// read took.
func expiryDetail(err error) string {
	var expired interface {
		ExpiryObservation() (passed, read time.Duration, ok bool)
		WindowEndedBeforeRead() bool
	}
	if readStep(err) != "envelope-"+modelmailbox.RuleExpired || !errors.As(err, &expired) {
		return ""
	}
	passed, read, ok := expired.ExpiryObservation()
	if !ok {
		return ""
	}
	clock := "window-ended-during-read"
	if expired.WindowEndedBeforeRead() {
		clock = "behind"
	}
	return fmt.Sprintf(" windowPassedMs=%d readMs=%d podClock=%s", passed.Milliseconds(), read.Milliseconds(), clock)
}

// reset ends the streak after a read that observed the mailbox.
func (t *readTolerance) reset() {
	if t.failures > 0 {
		readLog("%s recovered: consecutive=%d", t.path, t.failures)
	}
	t.failures = 0
	t.since = time.Time{}
}
