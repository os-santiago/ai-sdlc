package executor

import (
	"context"
	"encoding/json"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
	"golang.org/x/sys/unix"
)

// CallBudget is the model mailbox's marker that a generation spent its model
// call allocation (#957). The mailbox serves at most CallLimit calls; when the
// generation asks for one more, it publishes this marker instead of the
// request, so the call never reaches the controller's ledger, and the
// launcher ends SCC and exits on the step budget (StepBudgetExitCode): the
// workspace holds what SCC's completed steps wrote, and it is exported and
// captured for verification and review like any step-budget end.
//
// Like Stop, it is a synchronization marker, not authority. The generated
// tools can write the same volume, but a marker only ends the generation's
// own run early, which the generator can always do by finishing; the
// controller's ledger still bounds every call.
type CallBudget struct {
	Version string `json:"version"`
	PodUID  string `json:"podUID"`
	Calls   int    `json:"calls"`
}

// CallBudgetVersion is the version of a CallBudget marker.
const CallBudgetVersion = "ai-sdlc.executor-call-budget/v1"

func (c CallBudget) valid() bool {
	return c.Version == CallBudgetVersion && (modelmailbox.Identity{Attempt: "executor", PodUID: c.PodUID}).Validate() == nil && c.Calls >= 1 && c.Calls <= modelmailbox.MaxRequests
}

// callPublishAttempts bounds how often one PublishCallBudget tries to link
// its marker inside the request the mailbox refuses: a transient filesystem
// failure gets a few tries there, callPublishPause apart, so a generation
// whose agent ends on the first refusal still gets its marker, and its
// candidate, instead of ending without one (#1293). A marker already
// present is refused on every try, as before; the mailbox also retries a
// failed publication on later refused requests.
const callPublishAttempts = 3

// callPublishPause is how long PublishCallBudget waits between tries; a
// variable only for tests.
var callPublishPause = 250 * time.Millisecond

// callBudgetPublish links the marker; a variable only so the retry's tests
// substitute it.
var callBudgetPublish = publishControl

// PublishCallBudget links the call budget marker exclusively, like
// PublishStop: a second marker, or one already present, is refused. The
// retry's pause runs under the refused request's context, so a cancelled
// request cuts the wait short.
func PublishCallBudget(ctx context.Context, parent string, c CallBudget) error {
	if !c.valid() {
		return ErrInvalid
	}
	raw, _ := json.Marshal(c)
	return publishRetried(ctx, callPublishAttempts, callPublishPause, func() error {
		return callBudgetPublish(parent, "call-budget", raw)
	})
}

// publishRetried calls publish at most attempts times, pausing between
// tries: a marker publication that fails transiently inside a request gets
// a few tries there rather than only on the agent's next request, which may
// never come. The pause ends early when ctx does — the request the retry
// runs inside may be cancelled — and the publication then gets one last
// immediate try instead of the remaining pauses, so a cancelled request
// still leaves the marker when it can. The last error is returned, so a
// permanent failure is refused after the same bound.
func publishRetried(ctx context.Context, attempts int, pause time.Duration, publish func() error) error {
	for n := 1; ; n++ {
		err := publish()
		if err == nil || n >= attempts {
			return err
		}
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			if publish() == nil {
				return nil
			}
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// callBudgetPresent reports whether a call budget marker matching expected
// is present under parent now. Anything else under the marker's name (a
// file the generated tools planted that does not match, a link, a marker for
// another Pod or allocation) is not one.
func callBudgetPresent(parent string, expected CallBudget) bool {
	if !expected.valid() {
		return false
	}
	fd, err := openControl(parent)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	return callBudgetAt(fd, expected)
}

func callBudgetAt(fd int, expected CallBudget) bool {
	raw, found, e := readControl(fd, "call-budget")
	var observed CallBudget
	return e == nil && found && strictBound(raw, workspacebundle.Digest(raw), 1024, []string{"version", "podUID", "calls"}, &observed) == nil && observed == expected
}

// WatchCallBudget returns nil once a call budget marker matching expected is
// present, and ctx's error when ctx ends first.
func WatchCallBudget(ctx context.Context, parent string, expected CallBudget) error {
	if !expected.valid() {
		return ErrInvalid
	}
	fd, err := openControl(parent)
	if err != nil {
		return ErrInvalid
	}
	defer unix.Close(fd)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		if callBudgetAt(fd, expected) {
			return nil
		}
		timer.Reset(stopPoll)
	}
}

// watchCallBudget watches for the mailbox's call budget marker while a
// generation's SCC runs, and calls kill when it appears. The returned
// function ends the watch and reports whether the marker was seen, looking
// once more after SCC ended: SCC may exit on the mailbox's refusal before
// the watch's next poll. A generation without a call limit (calls 0) is never
// ended this way.
func watchCallBudget(ctx context.Context, p Profile, expected CallBudget, kill context.CancelFunc) func() bool {
	if p.Version != ProfileVersion || expected.Calls < 1 {
		return func() bool { return false }
	}
	ctx, cancel := context.WithCancel(ctx)
	seen := make(chan bool, 1)
	go func() {
		found := WatchCallBudget(ctx, stopDirectory, expected) == nil
		if found {
			kill()
		}
		seen <- found
	}()
	return func() bool {
		cancel()
		return <-seen || callBudgetPresent(stopDirectory, expected)
	}
}
