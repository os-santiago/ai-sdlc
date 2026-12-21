package execution_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/checkretry"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergeflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// nonRequiredGate observes the head held only by failed checks that are not
// required (mergegate.Observation.NonRequiredCheckFailed, issue #1502): the
// required check passed, CodeQL default setup's analysis failed, and GitHub
// reports the pull request unstable.
func (h *retryHarness) nonRequiredGate() {
	h.r.Gates = mergeGatesFunc(func(_ context.Context, e mergegate.Expected, _ mergegate.Policy) (mergegate.Observation, error) {
		h.observations++
		return mergegate.Observation{Expected: e, PolicySHA256: strings.Repeat("a", 64), ChecksSHA256: strings.Repeat("b", 64), ReviewsSHA256: strings.Repeat("c", 64),
			NonRequiredCheckFailed: true, Reasons: []string{mergegate.ReasonChecksNotPassed, mergegate.ReasonNativeMergeNotReady}, ObservedAt: time.Now(), FailedAt: h.failureTime()}, nil
	})
}

func nonRequiredHarness(t *testing.T, log string) (*retryHarness, *fixtureInfraRetry, *[]mergeflow.InfraOutcome, *[]mergeflow.Wait) {
	h, infra, outcomes := infraHarness(t, log)
	h.nonRequiredGate()
	stops := &[]mergeflow.Wait{}
	h.r.Stopped = func(w mergeflow.Wait) { *stops = append(*stops, w) }
	h.r.RequiredCheckFailed = func(context.Context, mergeflow.Wait) {
		t.Fatal("CI-failure repair asked for a check that is not required")
	}
	return h, infra, outcomes, stops
}

// Issue #1502's case, from its real log: the required build passed and the
// CodeQL default-setup analysis (not required) failed on the autobuild's
// Maven distribution download. The failure is classified, the head's one
// re-run is recorded before the forge call, GitHub refuses it (403 "This
// workflow run cannot be retried"), and the publication stops at once with
// non-required-check-infra-failure, which frees the lane: no second re-run,
// no merge, no CI-failure repair, nothing quarantined.
func TestMergeNonRequiredInfraFailureThatCannotBeRerunStops(t *testing.T) {
	h, infra, outcomes, stops := nonRequiredHarness(t, "quarkus-116-codeql-autobuild-wget.log")
	ctx := context.Background()
	infra.rerunErr = checkretry.ErrNotRetryable
	state, e := h.r.PollOnce(ctx)
	if e != nil || state != mergeflow.StateNonRequiredCheckInfraFailure || infra.reruns != 1 || h.writes != 0 {
		t.Fatal("non-required infrastructure failure not stopped", state, e, infra.reruns, h.writes)
	}
	if !slices.Equal(infra.scopes, []string{"non-required"}) {
		t.Fatal("classification scope", infra.scopes)
	}
	last := (*outcomes)[len(*outcomes)-1]
	if last.State != "rerun-failed" || last.Signature != "artifact-transfer" || last.Cause != "not-retryable" || !last.NonRequired {
		t.Fatal("diagnostic", *outcomes)
	}
	if len(*stops) != 1 || (*stops)[0].State != mergeflow.StateNonRequiredCheckInfraFailure || (*stops)[0].Infra != last {
		t.Fatal("stop description", *stops)
	}
	if h.count(t, `SELECT count(*) FROM merge_requests WHERE state='failed' AND reason='`+store.MergeNonRequiredCheckInfraFailure+`' AND claim_token IS NULL`) != 1 ||
		h.count(t, `SELECT count(*) FROM merge_requests WHERE reason='`+store.MergeRequiredCheckInfraRetry+`'`) != 1 ||
		h.count(t, `SELECT count(*) FROM merge_requests`) != 2 || h.count(t, `SELECT count(*) FROM merge_effects`) != 0 {
		t.Fatal("journal")
	}
	var held bool
	if e := h.f.Admin.Pool.QueryRow(`SELECT (convert_from(gate,'UTF8')::jsonb->>'nonRequiredCheckFailed')::boolean FROM merge_requests WHERE reason='` + store.MergeNonRequiredCheckInfraFailure + `'`).Scan(&held); e != nil || !held {
		t.Fatal("refusal gate", held, e)
	}
	if blocked, e := h.journal().MergeBlocked(ctx); e != nil || blocked {
		t.Fatal("quarantined", blocked, e)
	}
	h.age(t)
	if id, e := h.f.DB.NextMergePublication(ctx, mergeSelection(h.f)); e != nil || id != "" {
		t.Fatal("stopped publication selected again", id, e)
	}
}

// The otel-example-quarkus case on a check that is not required: Maven
// Central's 429 is re-run once; the re-run's pending checks are an ordinary
// wait; the re-run's own failure on a newer attempt stops the publication
// as non-required-check-infra-failure, never a second re-run.
func TestMergeNonRequiredInfraFailureIsRerunOnceThenStops(t *testing.T) {
	h, infra, outcomes, stops := nonRequiredHarness(t, "otel-16-maven-central-429.log")
	ctx := context.Background()
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetry || infra.reruns != 1 || len(*stops) != 0 {
		t.Fatal("not re-run", state, e, infra.reruns)
	}
	if last := (*outcomes)[len(*outcomes)-1]; last.State != "rerun-requested" || last.Signature != "artifact-transfer" || !last.NonRequired {
		t.Fatal("outcome", *outcomes)
	}
	if h.count(t, `SELECT count(*) FROM merge_requests WHERE state='failed' AND reason='`+store.MergeRequiredCheckInfraRetry+`'`) != 1 {
		t.Fatal("re-run not journaled")
	}
	if id, e := h.f.DB.NextMergePublication(ctx, mergeSelection(h.f)); e != nil || id != h.f.PublicationID {
		t.Fatal("re-run publication not selectable", id, e)
	}
	h.gateObserving(false, false, []string{mergegate.ReasonChecksNotPassed}, nil)
	if state, e := h.r.PollOnce(ctx); e != nil || state != "merge-waiting-for-checks" {
		t.Fatal("pending re-run", state, e)
	}
	// The old failure is still the newest: wait for the re-run to show.
	h.nonRequiredGate()
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetryWaiting || infra.reruns != 1 {
		t.Fatal("old run taken as the re-run's failure", state, e, infra.reruns)
	}
	infra.attempt = 2
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateNonRequiredCheckInfraFailure || infra.reruns != 1 {
		t.Fatal("re-run's failure not stopped", state, e, infra.reruns)
	}
	if last := (*outcomes)[len(*outcomes)-1]; last.State != "infra-retry-exhausted" || last.Signature != "artifact-transfer" {
		t.Fatal("outcome", *outcomes)
	}
	if h.count(t, `SELECT count(*) FROM merge_requests WHERE reason='`+store.MergeNonRequiredCheckInfraFailure+`'`) != 1 {
		t.Fatal("stop record")
	}
}

// A re-run that passes merges as usual.
func TestMergeNonRequiredInfraRerunThatPassesMerges(t *testing.T) {
	h, infra, _, stops := nonRequiredHarness(t, "otel-16-maven-central-429.log")
	ctx := context.Background()
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateInfraRetry || infra.reruns != 1 {
		t.Fatal("not re-run", state, e)
	}
	h.gateObserving(true, false, []string{}, nil)
	if state, e := h.r.PollOnce(ctx); e != nil || state != "merge-complete" || h.writes != 1 || len(*stops) != 0 {
		t.Fatal("passing re-run did not merge", state, e, h.writes)
	}
}

// Issue #1502: a check that is not required and failed with a real finding
// (a real Quarkus test failure, no signature) still blocks under
// strictChecks: nothing is recorded or re-run while the bounded wait runs,
// whatever the clock does within it (moved back an hour too). Once the wait
// passed, the publication stops with non-required-check-failed and the lane
// is released.
func TestMergeNonRequiredRealFindingBlocksThenStopsAtTheDeadline(t *testing.T) {
	h, infra, outcomes, stops := nonRequiredHarness(t, "quarkus-21-surefire-failure.log")
	ctx := context.Background()
	for _, offset := range []time.Duration{0, -time.Hour, mergeflow.NonRequiredCheckFailedWindow - 3*time.Minute} {
		now := time.Now().Add(offset)
		h.r.Now = func() time.Time { return now }
		if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateNonRequiredCheckWaiting || infra.reruns != 0 || len(*stops) != 0 {
			t.Fatal("real finding did not block", offset, state, e)
		}
		if last := (*outcomes)[len(*outcomes)-1]; last.State != "non-required-wait" || last.Cause != checkretry.CauseNoSignature || !last.NonRequired {
			t.Fatal("outcome", *outcomes)
		}
	}
	if h.count(t, `SELECT count(*) FROM merge_requests`) != 0 {
		t.Fatal("recorded during the wait")
	}
	if id, e := h.f.DB.NextMergePublication(ctx, mergeSelection(h.f)); e != nil || id != h.f.PublicationID {
		t.Fatal("waiting publication not selectable", id, e)
	}
	h.r.Now = func() time.Time { return time.Now().Add(mergeflow.NonRequiredCheckFailedWindow) }
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateNonRequiredCheckFailed || infra.reruns != 0 || h.writes != 0 {
		t.Fatal("wait not bounded", state, e)
	}
	if len(*stops) != 1 || (*stops)[0].Infra.State != "not-infrastructure" || (*stops)[0].Infra.Cause != checkretry.CauseNoSignature {
		t.Fatal("stop description", *stops)
	}
	if h.count(t, `SELECT count(*) FROM merge_requests WHERE state='failed' AND reason='`+store.MergeNonRequiredCheckFailed+`'`) != 1 || h.count(t, `SELECT count(*) FROM merge_requests`) != 1 {
		t.Fatal("stop record")
	}
	h.age(t)
	if id, e := h.f.DB.NextMergePublication(ctx, mergeSelection(h.f)); e != nil || id != "" {
		t.Fatal("stopped publication selected again", id, e)
	}
}

// Without the Actions write permission the head's one re-run is refused by
// the forge: the publication stops at once with the diagnostic, and without
// the read permission the check blocks for the bounded wait like a finding.
func TestMergeNonRequiredInfraFailureDegradesWithoutPermission(t *testing.T) {
	h, infra, outcomes, _ := nonRequiredHarness(t, "quarkus-116-codeql-autobuild-wget.log")
	ctx := context.Background()
	infra.rerunErr = checkretry.ErrPermission
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateNonRequiredCheckInfraFailure || infra.reruns != 1 {
		t.Fatal("denied re-run not stopped", state, e)
	}
	if last := (*outcomes)[len(*outcomes)-1]; last.State != "rerun-failed" || last.Cause != "permission-actions-write" {
		t.Fatal("diagnostic", *outcomes)
	}

	h2, infra2, outcomes2, _ := nonRequiredHarness(t, "quarkus-116-codeql-autobuild-wget.log")
	infra2.classifyErr = checkretry.ErrPermission
	if state, e := h2.r.PollOnce(ctx); e != nil || state != mergeflow.StateNonRequiredCheckWaiting || infra2.reruns != 0 {
		t.Fatal("unreadable log did not block", state, e)
	}
	if last := (*outcomes2)[len(*outcomes2)-1]; last.State != "non-required-wait" || last.Cause != "permission-actions-read" {
		t.Fatal("diagnostic", *outcomes2)
	}
	h2.r.Now = func() time.Time { return time.Now().Add(mergeflow.NonRequiredCheckFailedWindow + time.Minute) }
	if state, e := h2.r.PollOnce(ctx); e != nil || state != mergeflow.StateNonRequiredCheckFailed {
		t.Fatal("unreadable log not stopped at the deadline", state, e)
	}
	if last := (*outcomes2)[len(*outcomes2)-1]; last.State != "classification-unavailable" || last.Cause != "permission-actions-read" {
		t.Fatal("diagnostic", *outcomes2)
	}
}

// A gate that turned ready while the logs were read is never stopped.
func TestMergeNonRequiredStopBindsAFreshObservation(t *testing.T) {
	h, infra, _, stops := nonRequiredHarness(t, "quarkus-21-surefire-failure.log")
	ctx := context.Background()
	h.r.Now = func() time.Time { return time.Now().Add(mergeflow.NonRequiredCheckFailedWindow + time.Minute) }
	// The running poll holds its own copy of the runtime: the gate it
	// re-observes turns pending once the logs were read.
	pending := false
	h.r.Gates = mergeGatesFunc(func(_ context.Context, e mergegate.Expected, _ mergegate.Policy) (mergegate.Observation, error) {
		o := mergegate.Observation{Expected: e, PolicySHA256: strings.Repeat("a", 64), ChecksSHA256: strings.Repeat("b", 64), ReviewsSHA256: strings.Repeat("c", 64),
			NonRequiredCheckFailed: true, Reasons: []string{mergegate.ReasonChecksNotPassed}, ObservedAt: time.Now(), FailedAt: h.failureTime()}
		if pending {
			o.NonRequiredCheckFailed = false
		}
		return o, nil
	})
	infra.during = func() { pending = true }
	if state, e := h.r.PollOnce(ctx); e != nil || state != "merge-waiting-for-checks" || len(*stops) != 0 || h.count(t, `SELECT count(*) FROM merge_requests`) != 0 {
		t.Fatal("stopped on a stale observation", state, e)
	}
}

// The non-required stop accepts only its own reasons.
func TestMergeJournalRefusesOtherNonRequiredReasons(t *testing.T) {
	h, _, _, _ := nonRequiredHarness(t, "quarkus-21-surefire-failure.log")
	for _, reason := range []string{store.MergeRequiredCheckFailed, store.MergeRequiredCheckInfraRetry, store.MergeNotSent, ""} {
		if e := h.journal().RefuseNonRequiredMerge(context.Background(), store.MergeRequest{}, reason); e == nil {
			t.Fatal("a non-required refusal admitted another reason", reason)
		}
	}
}

// Issue #1589's motivating case, from its real log: the required job
// "test (21)" of otel-example-quarkus PR #16 failed on Maven Central's 429.
// It is now an infrastructure failure, re-run once instead of refused (v2 of
// the signature table refused it as required-check-failed).
func TestMergeRequiredMavenCentral429IsRerun(t *testing.T) {
	h, infra, outcomes := infraHarness(t, "otel-16-maven-central-429.log")
	failedGate(h)
	h.r.RequiredCheckFailed = func(context.Context, mergeflow.Wait) { t.Fatal("refused an infrastructure failure") }
	if state, e := h.r.PollOnce(context.Background()); e != nil || state != mergeflow.StateInfraRetry || infra.reruns != 1 || !slices.Equal(infra.scopes, []string{"required"}) {
		t.Fatal("Maven Central 429 not re-run", state, e, infra.reruns, infra.scopes)
	}
	if last := (*outcomes)[len(*outcomes)-1]; last.State != "rerun-requested" || last.Signature != "artifact-transfer" || last.NonRequired {
		t.Fatal("outcome", *outcomes)
	}
}

// A required check whose workflow run the forge cannot re-run is refused at
// once as required-check-failed with cause not-retryable, instead of
// waiting out the register window for a re-run that cannot come; the stop
// names the classification.
func TestMergeRequiredNotRetryableIsRefusedAtOnce(t *testing.T) {
	h, infra, outcomes := infraHarness(t, "otel-16-maven-central-429.log")
	failedGate(h)
	infra.rerunErr = checkretry.ErrNotRetryable
	var stopped *mergeflow.Wait
	h.r.Stopped = func(w mergeflow.Wait) { stopped = &w }
	if state, e := h.r.PollOnce(context.Background()); e != nil || state != mergeflow.StateRequiredCheckFailed || infra.reruns != 1 {
		t.Fatal("not-retryable run not refused", state, e)
	}
	last := (*outcomes)[len(*outcomes)-1]
	if last.State != "rerun-failed" || last.Cause != "not-retryable" {
		t.Fatal("diagnostic", *outcomes)
	}
	if stopped == nil || stopped.Infra != last {
		t.Fatal("stop does not name the classification", stopped)
	}
	if h.count(t, `SELECT count(*) FROM merge_requests WHERE reason='`+store.MergeRequiredCheckFailed+`'`) != 1 {
		t.Fatal("refusal record")
	}
}
