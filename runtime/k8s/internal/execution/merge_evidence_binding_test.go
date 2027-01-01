package execution_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/checkretry"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergeflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
)

// Issue #1589 audit, finding 1: the failed checks that are not required
// were observed, but their listing then failed (a timeout): the release
// manager's adapter returns an empty classification with ErrUnavailable,
// without the failure's completion time. The bounded wait counts from the
// observation's own FailedAt, so the poll waits, whatever the clock does
// within the window, and writes nothing to the journal before the deadline;
// only then does it stop.
func TestMergeNonRequiredUnreadableListingWaitsUntilTheDeadline(t *testing.T) {
	h, infra, outcomes, stops := nonRequiredHarness(t, "quarkus-21-surefire-failure.log")
	ctx := context.Background()
	infra.classifyErr = checkretry.ErrUnavailable
	for _, offset := range []time.Duration{0, -time.Hour, mergeflow.NonRequiredCheckFailedWindow - 3*time.Minute} {
		now := time.Now().Add(offset)
		h.r.Now = func() time.Time { return now }
		if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateNonRequiredCheckWaiting || len(*stops) != 0 || infra.reruns != 0 {
			t.Fatal("an unreadable listing stopped before the deadline", offset, state, e)
		}
		if last := (*outcomes)[len(*outcomes)-1]; last.State != "non-required-wait" || last.Cause != "unavailable" || !last.NonRequired {
			t.Fatal("outcome", *outcomes)
		}
	}
	if h.count(t, `SELECT count(*) FROM merge_requests`) != 0 || h.writes != 0 {
		t.Fatal("journal written before the deadline")
	}
	h.r.Now = func() time.Time { return time.Now().Add(mergeflow.NonRequiredCheckFailedWindow) }
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateNonRequiredCheckFailed || len(*stops) != 1 {
		t.Fatal("not stopped at the deadline", state, e)
	}
	if last := (*outcomes)[len(*outcomes)-1]; last.State != "classification-unavailable" || last.Cause != "unavailable" {
		t.Fatal("stop outcome", *outcomes)
	}
}

// bindingCase is one scope of the infrastructure classification: the gate
// it observes and the fixture log of its failed run.
type bindingCase struct {
	name, log   string
	nonRequired bool
}

var bindingCases = []bindingCase{
	{"required-infrastructure", "ryuk-429.log", false},
	{"required-finding", "test-failure.log", false},
	{"non-required-infrastructure", "otel-16-maven-central-429.log", true},
	{"non-required-finding", "quarkus-21-surefire-failure.log", true},
}

// bindingHarness observes a terminal gate whose checks digest is
// *digest at the time of each observation; the failed run is past every
// window, so a decision on it would re-run or stop at once.
func bindingHarness(t *testing.T, c bindingCase, digest *string) (*retryHarness, *fixtureInfraRetry, *[]mergeflow.InfraOutcome, *int) {
	h, infra, outcomes := infraHarness(t, c.log)
	infra.completedAt = time.Now().Add(-61 * time.Minute)
	stops := new(int)
	h.r.Stopped = func(mergeflow.Wait) { *stops++ }
	h.r.Gates = mergeGatesFunc(func(_ context.Context, e mergegate.Expected, _ mergegate.Policy) (mergegate.Observation, error) {
		h.observations++
		o := mergegate.Observation{Expected: e, PolicySHA256: strings.Repeat("a", 64), ChecksSHA256: *digest, ReviewsSHA256: strings.Repeat("c", 64),
			Reasons: []string{mergegate.ReasonChecksNotPassed, mergegate.ReasonNativeMergeNotReady}, ObservedAt: time.Now(), FailedAt: h.failureTime()}
		o.RequiredCheckFailed, o.NonRequiredCheckFailed = !c.nonRequired, c.nonRequired
		return o, nil
	})
	return h, infra, outcomes, stops
}

// Finding 2: failed run A (61 minutes old) was observed; while the logs were
// read it was replaced on the same head by a newly failed run B, so the
// listing (and its classification) comes from another snapshot: the same
// head and flags, another checks digest and another failed run each poll.
// Nothing is decided on it, past every window: no re-run, no record, no
// stop, only a wait with the evidence-changed diagnostic. Once the listing
// is the observation's snapshot again, the controller decides as before.
func TestMergeClassificationOfAnotherSnapshotDecidesNothing(t *testing.T) {
	for _, c := range bindingCases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			digest := strings.Repeat("b", 64)
			h, infra, outcomes, stops := bindingHarness(t, c, &digest)
			for poll := 1; poll <= 3; poll++ {
				// Each poll a new failed run replaces the observed one
				// between the observation and the listing.
				observed := fmt.Sprintf("%064x", 2*poll)
				digest = observed
				infra.checks = fmt.Sprintf("%064x", 2*poll+1)
				infra.during = func() { digest = infra.checks }
				state, e := h.r.PollOnce(ctx)
				if e != nil || state != mergeflow.StateInfraRetryWaiting || infra.reruns != 0 || *stops != 0 {
					t.Fatal("decided on another snapshot's classification", poll, state, e, infra.reruns)
				}
				if last := (*outcomes)[len(*outcomes)-1]; last.State != "classification-unavailable" || last.Cause != "evidence-changed" || last.NonRequired != c.nonRequired {
					t.Fatal("outcome", *outcomes)
				}
			}
			if h.count(t, `SELECT count(*) FROM merge_requests`) != 0 || h.writes != 0 {
				t.Fatal("journal written on another snapshot's evidence")
			}
			// The rotation ended: the listing is the observation's snapshot.
			infra.checks = digest
			state, e := h.r.PollOnce(ctx)
			if e != nil || h.count(t, `SELECT count(*) FROM merge_requests`) != 1 {
				t.Fatal("bound classification not decided", state, e)
			}
		})
	}
}

// Finding 2, the stop side: the classification was the observation's, but
// the observation re-collected before a stop, a refusal or a re-run record
// has another checks digest with the same head and flags (a failed run
// replaced after the logs were read). It is a wait: nothing is recorded,
// re-run or stopped on the earlier evidence.
func TestMergeStopOnAChangedSnapshotWaits(t *testing.T) {
	for _, c := range bindingCases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			digest := strings.Repeat("b", 64)
			h, infra, outcomes, stops := bindingHarness(t, c, &digest)
			infra.during = func() { digest = strings.Repeat("e", 64) }
			state, e := h.r.PollOnce(ctx)
			if e != nil || state != mergeflow.StateInfraRetryWaiting || infra.reruns != 0 || *stops != 0 {
				t.Fatal("decided on an earlier observation", state, e, infra.reruns)
			}
			if last := (*outcomes)[len(*outcomes)-1]; last.State != "classification-unavailable" || last.Cause != "evidence-changed" {
				t.Fatal("outcome", *outcomes)
			}
			if h.count(t, `SELECT count(*) FROM merge_requests`) != 0 || h.writes != 0 {
				t.Fatal("journal written on an earlier observation")
			}
		})
	}
}

// The CI-failure repair hook reads the forge for up to
// RequiredCheckFailedTimeout before the refusal: a failed run replaced
// meanwhile (another checks digest, same head and flag) is a wait, and the
// next poll refuses on its own observation.
func TestMergeRequiredRefusalAfterTheHookBindsItsObservation(t *testing.T) {
	h := newRetryHarness(t)
	ctx := context.Background()
	digest := strings.Repeat("b", 64)
	h.r.Gates = mergeGatesFunc(func(_ context.Context, e mergegate.Expected, _ mergegate.Policy) (mergegate.Observation, error) {
		h.observations++
		return mergegate.Observation{Expected: e, PolicySHA256: strings.Repeat("a", 64), ChecksSHA256: digest, ReviewsSHA256: strings.Repeat("c", 64),
			RequiredCheckFailed: true, Reasons: []string{mergegate.ReasonChecksNotPassed}, ObservedAt: time.Now(), FailedAt: h.failureTime()}, nil
	})
	hooks := 0
	h.r.RequiredCheckFailed = func(context.Context, mergeflow.Wait) {
		hooks++
		if hooks == 1 {
			digest = strings.Repeat("e", 64)
		}
	}
	if state, e := h.r.PollOnce(ctx); e != nil || state == mergeflow.StateRequiredCheckFailed || h.count(t, `SELECT count(*) FROM merge_requests`) != 0 {
		t.Fatal("refused on the observation before the hook", state, e)
	}
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateRequiredCheckFailed || h.count(t, `SELECT count(*) FROM merge_requests`) != 1 {
		t.Fatal("not refused on a stable observation", state, e)
	}
	var gate string
	if e := h.f.Admin.Pool.QueryRow(`SELECT convert_from(gate,'UTF8')::jsonb->>'checksSHA256' FROM merge_requests`).Scan(&gate); e != nil || gate != digest {
		t.Fatal("refusal gate", gate, e)
	}
}

// The journal binds the failure time to the gate's kind: a refusal gate
// without failedAt, or a ready gate with one, is never recorded.
func TestMergeJournalBindsTheFailureTimeToTheGate(t *testing.T) {
	ctx := context.Background()
	h := newRetryHarness(t)
	h.failedAt = func() time.Time { return time.Time{} }
	h.gateObserving(false, true, []string{mergegate.ReasonChecksNotPassed}, nil)
	if state, e := h.r.PollOnce(ctx); e == nil || state != "merge-refusal-denied" || h.count(t, `SELECT count(*) FROM merge_requests`) != 0 {
		t.Fatal("refusal without a failure time recorded", state, e)
	}

	h2 := newRetryHarness(t)
	h2.r.Gates = mergeGatesFunc(func(_ context.Context, e mergegate.Expected, _ mergegate.Policy) (mergegate.Observation, error) {
		return mergegate.Observation{Expected: e, PolicySHA256: strings.Repeat("a", 64), ChecksSHA256: strings.Repeat("b", 64), ReviewsSHA256: strings.Repeat("c", 64),
			Ready: true, Reasons: []string{}, ObservedAt: time.Now(), FailedAt: time.Now().Add(-time.Minute)}, nil
	})
	if state, e := h2.r.PollOnce(ctx); e == nil || state != "merge-queue-denied" || h2.writes != 0 {
		t.Fatal("ready gate with a failure time queued", state, e)
	}
}
