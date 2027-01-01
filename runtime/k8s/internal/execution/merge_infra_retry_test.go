package execution_test

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/checkretry"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergeflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// fixtureInfraRetry classifies the expected head's failed required check by
// scanning a fixture job log with the shipped signature table, as
// checkretry.Client does with the forge's log, and counts re-runs.
type fixtureInfraRetry struct {
	t           *testing.T
	log         string                   // checkretry fixture log of the failed run
	completedAt time.Time                // the failed run's completion
	attempt     int64                    // run attempt of the failed job (0: the first)
	current     int64                    // GitHub's current attempt of the run (0: attempt)
	extraRun    bool                     // another workflow run (902) failed too
	sent        [][]mergegate.RunAttempt // the runs of each Rerun call
	runsPending bool                     // a job of the workflow run is still in progress
	classifyErr error
	// checks is the checks digest of the snapshot the failed runs are
	// listed from (checkretry.Classification.ChecksSHA256): the harness
	// gates' digest unless a test replaces it.
	checks   string
	rerunErr error
	reruns   int
	during   func() // runs once inside Classify
	// scopes records which classification each call asked for: "required"
	// (Classify) or "non-required" (ClassifyNonRequired, issue #1502).
	scopes []string
}

func (f *fixtureInfraRetry) Classify(ctx context.Context, e mergegate.Expected) (checkretry.Classification, error) {
	f.scopes = append(f.scopes, "required")
	return f.classify(ctx, e)
}

func (f *fixtureInfraRetry) ClassifyNonRequired(ctx context.Context, e mergegate.Expected) (checkretry.Classification, error) {
	f.scopes = append(f.scopes, "non-required")
	return f.classify(ctx, e)
}

func (f *fixtureInfraRetry) classify(_ context.Context, _ mergegate.Expected) (checkretry.Classification, error) {
	if f.classifyErr != nil {
		// As the release manager's adapter returns a listing that failed:
		// no completion time and no snapshot (issue #1589 audit).
		return checkretry.Classification{}, f.classifyErr
	}
	if during := f.during; during != nil {
		f.during = nil
		during()
	}
	file, err := os.Open("../checkretry/testdata/" + f.log)
	if err != nil {
		f.t.Fatal(err)
	}
	defer file.Close()
	signature, err := checkretry.DefaultTable().Scan(file, checkretry.MaxLogBytes)
	if err != nil {
		f.t.Fatal(err)
	}
	out := checkretry.Classification{Signature: signature, CompletedAt: f.completedAt, Runs: []mergegate.RunAttempt{}, ChecksSHA256: f.checks}
	if signature == "" {
		out.Cause = checkretry.CauseNoSignature
	} else {
		out.Runs = []mergegate.RunAttempt{{RunID: 901, Attempt: max(f.attempt, 1)}}
		out.Current = []mergegate.RunAttempt{{RunID: 901, Attempt: max(f.current, f.attempt, 1)}}
		if f.extraRun {
			out.Runs = append(out.Runs, mergegate.RunAttempt{RunID: 902, Attempt: 1})
			out.Current = append(out.Current, mergegate.RunAttempt{RunID: 902, Attempt: 1})
		}
		out.RunsCompleted = !f.runsPending
	}
	return out, nil
}

func (f *fixtureInfraRetry) Rerun(_ context.Context, c checkretry.Classification) error {
	if !c.Infrastructure() {
		f.t.Fatal("re-run of a failure without a signature")
	}
	f.reruns++
	f.sent = append(f.sent, c.Runs)
	if f.rerunErr == nil {
		// GitHub starts the next attempt of the run.
		f.current = max(f.current, f.attempt, 1) + 1
	}
	return f.rerunErr
}

func infraHarness(t *testing.T, log string) (*retryHarness, *fixtureInfraRetry, *[]mergeflow.InfraOutcome) {
	h := newRetryHarness(t)
	infra := &fixtureInfraRetry{t: t, log: log, completedAt: time.Now().Add(-2 * time.Minute), checks: strings.Repeat("b", 64)}
	// The gate's failure time is the failed run's completion, from the
	// same snapshot.
	h.failedAt = func() time.Time {
		if current, ok := h.r.InfraRetry.(*fixtureInfraRetry); ok {
			return current.completedAt
		}
		return infra.completedAt
	}
	outcomes := &[]mergeflow.InfraOutcome{}
	h.r.InfraRetry = infra
	h.r.Infra = func(o mergeflow.InfraOutcome) { *outcomes = append(*outcomes, o) }
	return h, infra, outcomes
}

func failedGate(h *retryHarness) {
	h.gateObserving(false, true, []string{mergegate.ReasonChecksNotPassed, mergegate.ReasonNativeMergeNotReady}, nil)
}

// Issue #1358: a required check that failed with the registry rate limit
// (the 429 fixture) is re-run once, recorded in the merge journal, and not
// refused. The re-run's own failure, even again on infrastructure, is
// refused as required-check-failed like any candidate failure (CI-failure
// repair decides on it), with the signature in the outcome; the head is
// never re-run twice.
func TestMergeInfraFailureIsRerunOnceThenRefused(t *testing.T) {
	h, infra, outcomes := infraHarness(t, "ryuk-429.log")
	ctx := context.Background()
	failedGate(h)
	var stopped *mergeflow.Wait
	h.r.Stopped = func(w mergeflow.Wait) { stopped = &w }
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetry || infra.reruns != 1 || stopped != nil {
		t.Fatal("infrastructure failure not re-run", state, e, infra.reruns)
	}
	if h.count(t, `SELECT count(*) FROM merge_requests`) != 1 ||
		h.count(t, `SELECT count(*) FROM merge_requests WHERE state='failed' AND reason='`+store.MergeRequiredCheckInfraRetry+`' AND claim_token IS NULL AND proof IS NULL`) != 1 ||
		h.count(t, `SELECT count(*) FROM merge_effects`) != 0 {
		t.Fatal("re-run not journaled as a never claimed record")
	}
	if blocked, e := h.journal().MergeBlocked(ctx); e != nil || blocked {
		t.Fatal("a re-run record quarantined merges", blocked, e)
	}
	if last := (*outcomes)[len(*outcomes)-1]; last.State != "rerun-requested" || last.Signature != "registry-rate-limit" {
		t.Fatal("outcome", *outcomes)
	}
	// The publication stays selectable at once: the record is no attempt.
	if id, e := h.f.DB.NextMergePublication(ctx, mergeSelection(h.f)); e != nil || id != h.f.PublicationID {
		t.Fatal("re-run publication not selectable", id, e)
	}
	// The re-run is pending: an ordinary wait.
	h.gateObserving(false, false, []string{mergegate.ReasonChecksNotPassed}, nil)
	if state, e := h.r.PollOnce(ctx); e != nil || state != "merge-waiting-for-checks" {
		t.Fatal("pending re-run", state, e)
	}
	// Still the old failed run (the recorded attempt): wait for the
	// re-run to show, without a second re-run or a refusal, whatever the
	// clocks say.
	failedGate(h)
	infra.completedAt = time.Now().Add(time.Hour)
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetryWaiting || infra.reruns != 1 {
		t.Fatal("old run taken as the second failure", state, e, infra.reruns)
	}
	var recorded string
	if e := h.f.Admin.Pool.QueryRow(`SELECT convert_from(gate,'UTF8')::jsonb->>'infraRetryRuns' FROM merge_requests`).Scan(&recorded); e != nil || recorded != `[{"runID": 901, "attempt": 1}]` {
		t.Fatal("record gate", recorded, e)
	}
	// The re-run (a newer attempt) failed again on infrastructure: refused
	// as required-check-failed, with CI-failure repair asked, even with a
	// completion time before the record.
	hooked := false
	h.r.RequiredCheckFailed = func(context.Context, mergeflow.Wait) { hooked = true }
	infra.attempt, infra.completedAt = 2, time.Now().Add(-time.Hour)
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateRequiredCheckFailed || infra.reruns != 1 || !hooked {
		t.Fatal("second failure not refused as required-check-failed", state, e, infra.reruns, hooked)
	}
	if stopped == nil || stopped.State != mergeflow.StateRequiredCheckFailed {
		t.Fatal("stop description", stopped)
	}
	if last := (*outcomes)[len(*outcomes)-1]; last.State != "infra-retry-exhausted" || last.Signature != "registry-rate-limit" {
		t.Fatal("outcome", *outcomes)
	}
	if h.count(t, `SELECT count(*) FROM merge_requests WHERE state='failed' AND reason='`+store.MergeRequiredCheckFailed+`'`) != 1 {
		t.Fatal("refusal cause")
	}
	h.age(t)
	if id, e := h.f.DB.NextMergePublication(ctx, mergeSelection(h.f)); e != nil || id != "" {
		t.Fatal("refused publication selected", id, e)
	}
}

// A test failure has no infrastructure signature: refused as before, with
// no re-run and no re-run record.
func TestMergeTestFailureIsRefusedUnchanged(t *testing.T) {
	h, infra, outcomes := infraHarness(t, "test-failure.log")
	ctx := context.Background()
	failedGate(h)
	hooked := false
	h.r.RequiredCheckFailed = func(context.Context, mergeflow.Wait) { hooked = true }
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateRequiredCheckFailed || infra.reruns != 0 || !hooked {
		t.Fatal("test failure not refused as before", state, e, infra.reruns, hooked)
	}
	if h.count(t, `SELECT count(*) FROM merge_requests`) != 1 || h.count(t, `SELECT count(*) FROM merge_requests WHERE reason='`+store.MergeRequiredCheckFailed+`'`) != 1 {
		t.Fatal("refusal record")
	}
	if len(*outcomes) != 1 || (*outcomes)[0].State != "not-infrastructure" || (*outcomes)[0].Cause != checkretry.CauseNoSignature {
		t.Fatal("outcome", *outcomes)
	}
}

// At most one re-run per head, durably: a restarted controller (a new
// runtime with a fresh forge client) never re-runs the recorded head again,
// and the journal itself refuses a second record. A re-run that never showed
// within the register window (not sent: a restart between the record and the
// forge call, or not accepted) is refused as required-check-failed with the
// diagnostic, never as a second infrastructure failure.
func TestMergeInfraRetryOncePerHeadAcrossRestarts(t *testing.T) {
	h, infra, _ := infraHarness(t, "ryuk-429.log")
	ctx := context.Background()
	failedGate(h)
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetry || infra.reruns != 1 {
		t.Fatal("first re-run", state, e)
	}
	// GitHub started the re-run's attempt (current 2).
	restarted := &fixtureInfraRetry{t: t, log: "ryuk-429.log", completedAt: infra.completedAt, current: 2, checks: infra.checks}
	h.r.InfraRetry = restarted
	// The re-run never showed (the old run is still the newest) and the
	// register window passed: the head is refused, never re-run again.
	h.r.Now = func() time.Time { return time.Now().Add(mergeflow.InfraRetryRegisterWindow + time.Minute) }
	outcomes := []mergeflow.InfraOutcome{}
	h.r.Infra = func(o mergeflow.InfraOutcome) { outcomes = append(outcomes, o) }
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateRequiredCheckFailed || restarted.reruns != 0 {
		t.Fatal("restart re-ran the head", state, e, restarted.reruns)
	}
	if len(outcomes) != 1 || outcomes[0].State != "rerun-not-registered" {
		t.Fatal("diagnostic", outcomes)
	}
	if h.count(t, `SELECT count(*) FROM merge_requests WHERE reason='`+store.MergeRequiredCheckFailed+`'`) != 1 {
		t.Fatal("refusal cause")
	}
	if h.count(t, `SELECT count(*) FROM merge_requests WHERE reason='`+store.MergeRequiredCheckInfraRetry+`'`) != store.MaxInfraRetriesPerHead {
		t.Fatal("re-run records")
	}
	// The schema keeps one request per publication besides re-run and
	// not-sent records.
	if _, e := h.f.Admin.Pool.Exec(`INSERT INTO merge_requests(id,publication_id,record_digest,gate_digest,authority_revision,payload_digest,payload,receipt,gate,policy,expires_at)
 SELECT 'merge-'||repeat('e',64),publication_id,record_digest,gate_digest,authority_revision,payload_digest,payload,receipt,gate,policy,expires_at FROM merge_requests WHERE reason='required-check-failed'`); e == nil {
		t.Fatal("a second request beside a refusal was admitted")
	}
}

// Two pollers that both found no record: the journal admits the first
// re-run record of the head and refuses the second (ErrInfraRetrySpent), so
// the second poller waits and never re-runs.
func TestMergeJournalAdmitsOneInfraRecordPerHead(t *testing.T) {
	h, infra, _ := infraHarness(t, "ryuk-429.log")
	ctx := context.Background()
	failedGate(h)
	first := &fixtureInfraRetry{t: t, log: "ryuk-429.log", completedAt: infra.completedAt, checks: infra.checks}
	infra.during = func() {
		// The other poller records and re-runs between this poller's
		// journal read and its own record.
		other := h.r
		other.InfraRetry = first
		if state, e := other.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetry {
			t.Fatal("first poller", state, e)
		}
	}
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetryWaiting || infra.reruns != 0 || first.reruns != 1 {
		t.Fatal("second poller", state, e, infra.reruns, first.reruns)
	}
	if h.count(t, `SELECT count(*) FROM merge_requests WHERE reason='`+store.MergeRequiredCheckInfraRetry+`'`) != 1 {
		t.Fatal("re-run records")
	}
	var head string
	if e := h.f.Admin.Pool.QueryRow(`SELECT convert_from(payload,'UTF8')::jsonb->>'headSHA' FROM merge_requests`).Scan(&head); e != nil {
		t.Fatal(e)
	}
	if _, ok, e := h.journal().InfraRetryOf(ctx, h.f.PublicationID, head); e != nil || !ok {
		t.Fatal("record of the head", ok, e)
	}
	if _, ok, e := h.journal().InfraRetryOf(ctx, h.f.PublicationID, strings.Repeat("e", 40)); e != nil || ok {
		t.Fatal("record of another head", ok, e)
	}
}

// Before the backoff passed nothing is recorded or re-run; a re-run that
// passes merges as usual.
func TestMergeInfraRetryBackoffThenMerges(t *testing.T) {
	h, infra, _ := infraHarness(t, "ryuk-429.log")
	ctx := context.Background()
	infra.completedAt = time.Now()
	failedGate(h)
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetryWaiting || infra.reruns != 0 || h.count(t, `SELECT count(*) FROM merge_requests`) != 0 {
		t.Fatal("re-run before the backoff", state, e, infra.reruns)
	}
	h.r.Now = func() time.Time { return time.Now().Add(mergeflow.InfraRetryBackoff + time.Second) }
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetry || infra.reruns != 1 {
		t.Fatal("re-run after the backoff", state, e, infra.reruns)
	}
	h.gateObserving(true, false, []string{}, nil)
	if state, e := h.r.PollOnce(ctx); e != nil || state != "merge-complete" || h.writes != 1 {
		t.Fatal("passing re-run did not merge", state, e, h.writes)
	}
}

// Without the Actions permission the classification or the re-run is
// refused by the forge: the controller keeps today's refusal and names the
// missing permission.
func TestMergeInfraRetryDegradesWithoutPermission(t *testing.T) {
	h, infra, outcomes := infraHarness(t, "ryuk-429.log")
	ctx := context.Background()
	failedGate(h)
	infra.rerunErr = checkretry.ErrPermission
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateRequiredCheckFailed || infra.reruns != 1 {
		t.Fatal("denied re-run not refused as before", state, e)
	}
	last := (*outcomes)[len(*outcomes)-1]
	if last.State != "rerun-failed" || last.Cause != "permission-actions-write" {
		t.Fatal("diagnostic", *outcomes)
	}
	if h.count(t, `SELECT count(*) FROM merge_requests WHERE reason='`+store.MergeRequiredCheckFailed+`'`) != 1 {
		t.Fatal("refusal record")
	}

	h2, infra2, outcomes2 := infraHarness(t, "ryuk-429.log")
	failedGate(h2)
	infra2.classifyErr = checkretry.ErrPermission
	if state, e := h2.r.PollOnce(ctx); e != nil || state != mergeflow.StateRequiredCheckFailed || infra2.reruns != 0 {
		t.Fatal("unreadable log not refused as before", state, e)
	}
	if (*outcomes2)[0].State != "classification-unavailable" || (*outcomes2)[0].Cause != "permission-actions-read" {
		t.Fatal("diagnostic", *outcomes2)
	}
}

// M2: GitHub re-runs the failed jobs of a completed workflow run only. While
// another job of the run is in progress nothing is recorded or re-run; once
// it completes the head is re-run. A run that never completes within the
// window keeps today's refusal, with the diagnostic.
func TestMergeInfraRetryWaitsForTheWorkflowRun(t *testing.T) {
	h, infra, outcomes := infraHarness(t, "ryuk-429.log")
	ctx := context.Background()
	failedGate(h)
	infra.runsPending = true
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetryWaiting || infra.reruns != 0 || h.count(t, `SELECT count(*) FROM merge_requests`) != 0 {
		t.Fatal("re-run of a workflow run in progress", state, e, infra.reruns)
	}
	if last := (*outcomes)[len(*outcomes)-1]; last.State != "run-pending" {
		t.Fatal("outcome", *outcomes)
	}
	infra.runsPending = false
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetry || infra.reruns != 1 {
		t.Fatal("completed run not re-run", state, e, infra.reruns)
	}

	h2, infra2, outcomes2 := infraHarness(t, "ryuk-429.log")
	failedGate(h2)
	infra2.runsPending = true
	h2.r.Now = func() time.Time { return time.Now().Add(mergeflow.InfraRunCompleteWindow) }
	if state, e := h2.r.PollOnce(ctx); e != nil || state != mergeflow.StateRequiredCheckFailed || infra2.reruns != 0 {
		t.Fatal("run that never completed not refused as before", state, e)
	}
	if last := (*outcomes2)[len(*outcomes2)-1]; last.State != "classification-unavailable" || last.Cause != "run-not-completed" {
		t.Fatal("diagnostic", *outcomes2)
	}
	if h2.count(t, `SELECT count(*) FROM merge_requests WHERE reason='`+store.MergeRequiredCheckInfraRetry+`'`) != 0 {
		t.Fatal("re-run spent on a run that never completed")
	}
}

// A re-run the forge refuses without naming a permission (a run not
// completed, a rate limit, a 5xx) is no permission diagnostic and no
// refusal: the record stays and the controller waits, then sends the re-run
// again within the register window while GitHub reports no newer attempt.
// Once a newer attempt shows, it never sends another.
func TestMergeInfraRetryTransientRerunIsSentAgain(t *testing.T) {
	for err, cause := range map[error]string{checkretry.ErrRefused: "forge-refused", checkretry.ErrRateLimited: "rate-limited", checkretry.ErrUnavailable: "unavailable"} {
		h, infra, outcomes := infraHarness(t, "ryuk-429.log")
		ctx := context.Background()
		failedGate(h)
		infra.rerunErr = err
		if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetryWaiting || infra.reruns != 1 {
			t.Fatal("transient re-run refusal not a wait", state, e)
		}
		if last := (*outcomes)[len(*outcomes)-1]; last.State != "rerun-failed" || last.Cause != cause {
			t.Fatal("diagnostic", cause, *outcomes)
		}
		if h.count(t, `SELECT count(*) FROM merge_requests WHERE reason='`+store.MergeRequiredCheckInfraRetry+`'`) != 1 || h.count(t, `SELECT count(*) FROM merge_requests`) != 1 {
			t.Fatal("records")
		}
		infra.rerunErr = nil
		if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetry || infra.reruns != 2 {
			t.Fatal("re-run not sent again", state, e, infra.reruns)
		}
		// GitHub now reports the next attempt: never sent again.
		if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetryWaiting || infra.reruns != 2 {
			t.Fatal("re-run sent after the attempt advanced", state, e, infra.reruns)
		}
		if h.count(t, `SELECT count(*) FROM merge_requests WHERE reason='`+store.MergeRequiredCheckInfraRetry+`'`) != 1 {
			t.Fatal("second record")
		}
	}
}

// A restart between the record and the forge call: the next poll finds the
// record and no newer attempt, and sends the head's one re-run.
func TestMergeInfraRetryCrashBeforeTheCallSendsIt(t *testing.T) {
	h, infra, _ := infraHarness(t, "ryuk-429.log")
	ctx := context.Background()
	failedGate(h)
	infra.rerunErr = context.Canceled // the process died during the call
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetryWaiting {
		t.Fatal("first poll", state, e)
	}
	restarted := &fixtureInfraRetry{t: t, log: "ryuk-429.log", completedAt: infra.completedAt, checks: infra.checks}
	h.r.InfraRetry = restarted
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetry || restarted.reruns != 1 {
		t.Fatal("restart did not send the recorded re-run", state, e, restarted.reruns)
	}
}

// Issue #1358 re-audit: a gate that turns ready or pending while the logs
// are classified is a wait, never a refusal the journal denies (which parked
// the publication as merge-refusal-denied with a false stop).
func TestMergeInfraGateFlipDuringClassificationWaits(t *testing.T) {
	for _, name := range []string{"ready", "pending"} {
		for _, log := range []string{"test-failure.log", "ryuk-429.log"} {
			h, infra, _ := infraHarness(t, log)
			ctx := context.Background()
			// The runtime is copied into each poll, so the gate reads a
			// shared flag that flips during the classification.
			flipped := false
			h.r.Gates = mergeGatesFunc(func(_ context.Context, e mergegate.Expected, _ mergegate.Policy) (mergegate.Observation, error) {
				o := mergegate.Observation{Expected: e, PolicySHA256: strings.Repeat("a", 64), ChecksSHA256: strings.Repeat("b", 64), ReviewsSHA256: strings.Repeat("c", 64), ObservedAt: time.Now(),
					RequiredCheckFailed: true, Reasons: []string{mergegate.ReasonChecksNotPassed, mergegate.ReasonNativeMergeNotReady}, FailedAt: h.failureTime()}
				switch {
				case flipped && name == "ready":
					o.RequiredCheckFailed, o.Ready, o.Reasons, o.FailedAt = false, true, []string{}, time.Time{}
				case flipped:
					o.RequiredCheckFailed, o.Reasons, o.FailedAt = false, []string{mergegate.ReasonChecksNotPassed}, time.Time{}
				}
				return o, nil
			})
			stopped := false
			h.r.Stopped = func(mergeflow.Wait) { stopped = true }
			infra.during = func() { flipped = true }
			state, e := h.r.PollOnce(ctx)
			if e != nil || state == "merge-refusal-denied" || state == mergeflow.StateRequiredCheckFailed || stopped || infra.reruns != 0 {
				t.Fatal("gate flip", name, log, state, e, stopped, infra.reruns)
			}
			if h.count(t, `SELECT count(*) FROM merge_requests`) != 0 {
				t.Fatal("recorded on a flipped gate", name, log)
			}
			if name == "ready" {
				if state, e := h.r.PollOnce(ctx); e != nil || state != "merge-complete" {
					t.Fatal("ready gate did not merge next poll", log, state, e)
				}
			}
		}
	}
}

// Before the record, a transient forge error waits while the window after
// the failure lasts, then keeps today's refusal.
func TestMergeInfraRetryWaitsOutTransientErrorsBeforeTheRecord(t *testing.T) {
	h, infra, _ := infraHarness(t, "ryuk-429.log")
	ctx := context.Background()
	failedGate(h)
	infra.classifyErr = checkretry.ErrUnavailable
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetryWaiting || h.count(t, `SELECT count(*) FROM merge_requests`) != 0 {
		t.Fatal("transient error refused before the record", state, e)
	}
	h.r.Now = func() time.Time { return time.Now().Add(mergeflow.InfraRunCompleteWindow) }
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateRequiredCheckFailed {
		t.Fatal("transient error after the window", state, e)
	}
}

// L1: once the re-run is recorded, a transient forge or log host error
// waits within the register window instead of refusing; after the window
// the refusal is today's.
func TestMergeInfraRetryWaitsOutTransientErrors(t *testing.T) {
	h, infra, outcomes := infraHarness(t, "ryuk-429.log")
	ctx := context.Background()
	failedGate(h)
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetry {
		t.Fatal("first re-run", state, e)
	}
	for _, err := range []error{checkretry.ErrUnavailable, checkretry.ErrRateLimited, context.DeadlineExceeded} {
		infra.classifyErr = err
		if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetryWaiting {
			t.Fatal("transient error refused the head", err, state, e)
		}
	}
	if last := (*outcomes)[len(*outcomes)-1]; last.State != "classification-unavailable" || last.Cause != "unavailable" {
		t.Fatal("diagnostic", *outcomes)
	}
	if h.count(t, `SELECT count(*) FROM merge_requests`) != 1 {
		t.Fatal("refused during the window")
	}
	h.r.Now = func() time.Time { return time.Now().Add(mergeflow.InfraRetryRegisterWindow + time.Minute) }
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateRequiredCheckFailed {
		t.Fatal("transient error after the window", state, e)
	}
}

// A resend after the record re-runs only the recorded runs: a workflow run
// that failed since the record is never re-run.
func TestMergeInfraRetryResendsOnlyTheRecordedRuns(t *testing.T) {
	h, infra, _ := infraHarness(t, "ryuk-429.log")
	ctx := context.Background()
	failedGate(h)
	infra.rerunErr = checkretry.ErrRefused
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetryWaiting || infra.reruns != 1 {
		t.Fatal("first call", state, e)
	}
	infra.rerunErr, infra.extraRun = nil, true
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetry || infra.reruns != 2 {
		t.Fatal("resend", state, e, infra.reruns)
	}
	if got := infra.sent[1]; len(got) != 1 || got[0] != (mergegate.RunAttempt{RunID: 901, Attempt: 1}) {
		t.Fatal("resent runs", got)
	}
}

// twoWorkflowInfra classifies two workflow runs (901 and 902) that failed
// on infrastructure, each with its own current attempt, and re-runs them as
// checkretry.Client.Rerun does: in order, stopping at the first refusal.
type twoWorkflowInfra struct {
	completedAt time.Time
	checks      string
	current     map[int64]int64 // GitHub's current attempt of each run
	passed      map[int64]bool  // the run's re-run passed: no longer failed
	refuse      map[int64]error // the forge's refusal of the run's re-run
	sent        [][]mergegate.RunAttempt
}

func (f *twoWorkflowInfra) Classify(ctx context.Context, e mergegate.Expected) (checkretry.Classification, error) {
	return f.ClassifyNonRequired(ctx, e)
}

func (f *twoWorkflowInfra) ClassifyNonRequired(context.Context, mergegate.Expected) (checkretry.Classification, error) {
	out := checkretry.Classification{Signature: "artifact-transfer", CompletedAt: f.completedAt, ChecksSHA256: f.checks, RunsCompleted: true, Runs: []mergegate.RunAttempt{}, Current: []mergegate.RunAttempt{}}
	for _, id := range []int64{901, 902} {
		if !f.passed[id] {
			out.Runs = append(out.Runs, mergegate.RunAttempt{RunID: id, Attempt: 1})
			out.Current = append(out.Current, mergegate.RunAttempt{RunID: id, Attempt: f.current[id]})
		}
	}
	return out, nil
}

func (f *twoWorkflowInfra) Rerun(_ context.Context, c checkretry.Classification) error {
	f.sent = append(f.sent, c.Runs)
	for _, run := range c.Runs {
		if e := f.refuse[run.RunID]; e != nil {
			return e
		}
		f.current[run.RunID]++
	}
	return nil
}

// Issue #1589 review: two workflows failed on infrastructure and both are
// recorded; the forge accepts workflow A's re-run and refuses B's with a
// rate limit. A's re-run passes, so A no longer shows among the failed runs.
// B's re-run is still pending on its recorded attempt: the next poll sends
// it (and never A's again), instead of taking the whole record as advanced
// and stopping the publication once the register window ends. Required and
// non-required checks decide alike.
func TestMergeInfraRetryPartialRerunResendsOnlyTheRefusedWorkflow(t *testing.T) {
	a, b := mergegate.RunAttempt{RunID: 901, Attempt: 1}, mergegate.RunAttempt{RunID: 902, Attempt: 1}
	for _, scope := range []string{"required", "non-required"} {
		var h *retryHarness
		var outcomes *[]mergeflow.InfraOutcome
		stops := &[]mergeflow.Wait{}
		if scope == "required" {
			h, _, outcomes = infraHarness(t, "ryuk-429.log")
			failedGate(h)
			h.r.Stopped = func(w mergeflow.Wait) { *stops = append(*stops, w) }
		} else {
			h, _, outcomes, stops = nonRequiredHarness(t, "ryuk-429.log")
		}
		ctx := context.Background()
		infra := &twoWorkflowInfra{completedAt: h.failureTime(), checks: strings.Repeat("b", 64), current: map[int64]int64{901: 1, 902: 1}, passed: map[int64]bool{}, refuse: map[int64]error{902: checkretry.ErrRateLimited}}
		h.r.InfraRetry = infra
		if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetryWaiting || len(infra.sent) != 1 || !slices.Equal(infra.sent[0], []mergegate.RunAttempt{a, b}) {
			t.Fatal(scope, "first call", state, e, infra.sent)
		}
		if last := (*outcomes)[len(*outcomes)-1]; last.State != "rerun-failed" || last.Cause != "rate-limited" {
			t.Fatal(scope, "diagnostic", *outcomes)
		}
		infra.passed[901], infra.refuse = true, nil
		if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetry || len(infra.sent) != 2 || !slices.Equal(infra.sent[1], []mergegate.RunAttempt{b}) {
			t.Fatal(scope, "refused workflow not re-sent alone", state, e, infra.sent)
		}
		// B's re-run started: nothing is pending, nothing is sent again.
		if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetryWaiting || len(infra.sent) != 2 {
			t.Fatal(scope, "re-run sent after every workflow advanced", state, e, infra.sent)
		}
		if last := (*outcomes)[len(*outcomes)-1]; last.State != "rerun-pending" {
			t.Fatal(scope, "outcome", *outcomes)
		}
		if len(*stops) != 0 || h.count(t, `SELECT count(*) FROM merge_requests WHERE reason='`+store.MergeRequiredCheckInfraRetry+`'`) != 1 || h.count(t, `SELECT count(*) FROM merge_requests`) != 1 {
			t.Fatal(scope, "records", *stops)
		}
	}
}
