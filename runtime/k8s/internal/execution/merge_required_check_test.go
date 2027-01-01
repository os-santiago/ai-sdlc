package execution_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergeflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// gateObserving makes every gate observation of the harness the given
// verdict for the expected pull request, or the given error.
func (h *retryHarness) gateObserving(ready, failed bool, reasons []string, err error) {
	h.r.Gates = mergeGatesFunc(func(_ context.Context, e mergegate.Expected, _ mergegate.Policy) (mergegate.Observation, error) {
		h.observations++
		if err != nil {
			return mergegate.Observation{}, err
		}
		o := mergegate.Observation{Expected: e, PolicySHA256: strings.Repeat("a", 64), ChecksSHA256: strings.Repeat("b", 64), ReviewsSHA256: strings.Repeat("c", 64),
			Ready: ready, RequiredCheckFailed: failed, Reasons: reasons, ObservedAt: time.Now()}
		if failed {
			o.FailedAt = h.failureTime()
		}
		return o, nil
	})
}

// Issue #964: a required check that concluded as failed on the published
// head stops the publication for good, through the merge journal, instead of
// waiting until its authority expires. Nothing is claimed or sent, nothing
// is quarantined, and the publication is never selected again.
func TestMergeRequiredCheckFailedStopsThePublication(t *testing.T) {
	h := newRetryHarness(t)
	ctx := context.Background()
	h.gateObserving(false, true, []string{mergegate.ReasonChecksNotPassed, mergegate.ReasonNativeMergeNotReady}, nil)
	var stopped *mergeflow.Wait
	h.r.Stopped = func(w mergeflow.Wait) { stopped = &w }
	waited := false
	h.r.Waiting = func(mergeflow.Wait) { waited = true }
	state, e := h.r.PollOnce(ctx)
	if e != nil || state != mergeflow.StateRequiredCheckFailed || h.writes != 0 || h.observations != 1 || waited {
		t.Fatal("required check failure did not stop", state, e, h.writes, h.observations, waited)
	}
	if stopped == nil || stopped.State != mergeflow.StateRequiredCheckFailed || stopped.PullRequest < 1 || strings.Join(stopped.Reasons, ",") != "checks-not-passed,native-merge-not-ready" {
		t.Fatal("stop description", stopped)
	}
	if h.count(t, `SELECT count(*) FROM merge_requests`) != 1 ||
		h.count(t, `SELECT count(*) FROM merge_requests WHERE state='failed' AND reason='`+store.MergeRequiredCheckFailed+`' AND claim_token IS NULL AND claim_until IS NULL AND proof IS NULL`) != 1 ||
		h.count(t, `SELECT count(*) FROM merge_effects`) != 0 {
		t.Fatal("the stop was not recorded as a failed, never claimed request")
	}
	if blocked, e := h.journal().MergeBlocked(ctx); e != nil || blocked {
		t.Fatal("a stop that sent nothing quarantined merges", blocked, e)
	}
	// Terminal: even once the command expired long ago, the publication is
	// not selected, observed or retried.
	h.age(t)
	if id, e := h.f.DB.NextMergePublication(ctx, mergeSelection(h.f)); e != nil || id != "" {
		t.Fatal("stopped publication selected", id, e)
	}
	if state, e := h.r.PollOnce(ctx); e != nil || state != "" || h.observations != 1 || h.writes != 0 {
		t.Fatal("stopped publication observed again", state, e, h.observations)
	}
	// The schema keeps it terminal: no second request beside it.
	if _, e := h.f.Admin.Pool.Exec(`INSERT INTO merge_requests(id,publication_id,record_digest,gate_digest,authority_revision,payload_digest,payload,receipt,gate,policy,expires_at)
 SELECT 'merge-'||repeat('e',64),publication_id,record_digest,gate_digest,authority_revision,payload_digest,payload,receipt,gate,policy,expires_at FROM merge_requests`); e == nil {
		t.Fatal("a second request beside a required-check stop was admitted")
	}
}

// A pending check (including a re-run in progress again) is a wait; an
// unavailable observation is a fault. Neither records anything.
func TestMergePendingOrUnavailableChecksDoNotStop(t *testing.T) {
	h := newRetryHarness(t)
	ctx := context.Background()
	h.gateObserving(false, false, []string{mergegate.ReasonChecksNotPassed}, nil)
	if state, e := h.r.PollOnce(ctx); e != nil || state != "merge-waiting-for-checks" {
		t.Fatal("pending check", state, e)
	}
	h.gateObserving(false, false, nil, mergegate.ErrGate)
	if state, e := h.r.PollOnce(ctx); e == nil || state != "merge-observation-unavailable" {
		t.Fatal("unavailable gate", state, e)
	}
	if h.count(t, `SELECT count(*) FROM merge_requests`) != 0 {
		t.Fatal("a wait or a transient fault recorded a request")
	}
	// Once the check passes, the publication merges as usual.
	h.gateObserving(true, false, []string{}, nil)
	if state, e := h.r.PollOnce(ctx); e != nil || state != "merge-complete" || h.writes != 1 {
		t.Fatal("passing check did not merge", state, e, h.writes)
	}
}

// The journal verifies which gate a command binds: a ready gate that also
// claims a failed check is never queued for a merge, and a refusal needs the
// failed check among the gate's reasons.
func TestMergeJournalBindsTheGateToTheRequest(t *testing.T) {
	h := newRetryHarness(t)
	ctx := context.Background()
	h.gateObserving(true, true, []string{}, nil)
	if state, e := h.r.PollOnce(ctx); e == nil || state != "merge-queue-denied" || h.writes != 0 {
		t.Fatal("contradictory ready gate queued", state, e)
	}
	h.gateObserving(false, true, []string{mergegate.ReasonNativeMergeNotReady}, nil)
	if state, e := h.r.PollOnce(ctx); e == nil || state != "merge-refusal-denied" {
		t.Fatal("refusal without a failed check recorded", state, e)
	}
	if h.count(t, `SELECT count(*) FROM merge_requests`) != 0 {
		t.Fatal("a refused gate recorded a request")
	}
}

// A publication whose earlier attempt provably sent nothing can still be
// stopped for a failed check by a later attempt.
func TestMergeRequiredCheckFailedAfterANotSentAttempt(t *testing.T) {
	h := newRetryHarness(t)
	ctx := context.Background()
	h.stopBeforeSend(t, "gate-changed-checks")
	h.age(t)
	h.gateObserving(false, true, []string{mergegate.ReasonChecksNotPassed}, nil)
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateRequiredCheckFailed {
		t.Fatal("later attempt not stopped", state, e)
	}
	if h.count(t, `SELECT count(*) FROM merge_requests WHERE reason='not-sent'`) != 1 || h.count(t, `SELECT count(*) FROM merge_requests WHERE reason='required-check-failed'`) != 1 {
		t.Fatal("attempt history")
	}
}

// While an external review round may still push a new head, a failed check
// on the current head is a wait, not a stop: the stop would otherwise bind a
// head the pull request is about to leave. Once the round can no longer
// push (here: its deadline passed), the stop is recorded.
func TestMergeRequiredCheckFailedWaitsForAnOpenExternalReviewRound(t *testing.T) {
	h := newRetryHarness(t)
	ctx := context.Background()
	lineage, _ := json.Marshal(map[string]any{"publicationID": h.f.PublicationID, "round": 1})
	round := store.ExternalReviewRound{ID: "external-repair-" + strings.Repeat("a", 64), PublicationID: h.f.PublicationID, Round: 1, Lineage: lineage,
		LineageSHA256: authority.Digest(lineage), Items: []byte(`[{"thread":"PRRT_a"}]`), FeedbackSHA256: strings.Repeat("c", 64), DeadlineAt: time.Now().Add(time.Hour)}
	if e := h.f.DB.PlanExternalReviewRound(ctx, round); e != nil {
		t.Fatal(e)
	}
	h.gateObserving(false, true, []string{mergegate.ReasonChecksNotPassed}, nil)
	if state, e := h.r.PollOnce(ctx); e != nil || state != "merge-waiting-for-checks" {
		t.Fatal("stop recorded during an open round", state, e)
	}
	if h.count(t, `SELECT count(*) FROM merge_requests`) != 0 {
		t.Fatal("a request was recorded during an open round")
	}
	if _, e := h.f.Admin.Pool.Exec(`UPDATE external_review_rounds SET deadline_at=clock_timestamp()-interval '1 second',created_at=clock_timestamp()-interval '1 hour'`); e != nil {
		t.Fatal(e)
	}
	if state, e := h.r.PollOnce(ctx); e != nil || state != mergeflow.StateRequiredCheckFailed {
		t.Fatal("stop after the round could no longer push", state, e)
	}
}

// A refusal binds the head the pull request keeps: when a round pushed a new
// head after the controller derived the expected one (here during the gate
// observation), the journal re-derives the head from the round chain and
// refuses the stale refusal, records nothing, and the publication backs off
// (ParkRefusalDenied) instead of stopping every poll.
func TestMergeRefusalForAStaleHeadIsRefusedAndBacksOff(t *testing.T) {
	h := newRetryHarness(t)
	ctx := context.Background()
	h.r.Rotation = &mergeflow.Rotation{}
	pushed := false
	h.r.Gates = mergeGatesFunc(func(_ context.Context, e mergegate.Expected, _ mergegate.Policy) (mergegate.Observation, error) {
		h.observations++
		if !pushed {
			pushed = true
			insertExternalRound(t, h.f, externalRoundRow{round: 1, parent: e.HeadSHA, state: "pushed", resultHead: strings.Repeat("d", 40), resultTree: strings.Repeat("e", 40),
				handoff: handoffID('1'), republication: "publication-" + strings.Repeat("9", 64)})
		}
		return mergegate.Observation{Expected: e, PolicySHA256: strings.Repeat("a", 64), ChecksSHA256: strings.Repeat("b", 64), ReviewsSHA256: strings.Repeat("c", 64),
			RequiredCheckFailed: true, Reasons: []string{mergegate.ReasonChecksNotPassed}, ObservedAt: time.Now(), FailedAt: h.failureTime()}, nil
	})
	if state, e := h.r.PollOnce(ctx); e == nil || state != "merge-refusal-denied" {
		t.Fatal("stale-head refusal", state, e)
	}
	if h.count(t, `SELECT count(*) FROM merge_requests`) != 0 {
		t.Fatal("a refusal for a head the pull request left was recorded")
	}
	if w := h.r.Rotation.Waits(); w.Parked[mergeflow.ParkRefusalDenied] != 1 {
		t.Fatal("denied refusal not parked", w.Parked)
	}
	if state, e := h.r.PollOnce(ctx); e != nil || state != "" || h.observations != 1 {
		t.Fatal("denied refusal retried every poll", state, e, h.observations)
	}
}
