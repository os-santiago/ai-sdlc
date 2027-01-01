package execution_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreviewflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Issue #1766: on the addressed path a thread is replied to at most once, but
// a resolution whose intent failed to record on the step that sent the reply
// is resumed by a later step, through the same journal begin, intent fence
// and age bound (#1761) as a first attempt, and still at most once.

// resumeFixture is an addressed thread whose reply was sent on a first step
// while its resolution intent failed to record (the store refused the begin,
// as a lost database connection would): the reply row is sent with no
// resolution row, and the thread is still unresolved on the forge.
func resumeFixture(t *testing.T) (execution.PublishedMergeTestFixture, *plannerThreads, *plannerForge, externalreviewflow.Planner, externalreviewflow.Subject, externalreview.Thread) {
	t.Helper()
	bot := externalreview.Thread{ID: "PRRT_bot", CommentID: 1, Author: "coderabbitai", Path: "src/main/java/A.java", Line: 3, Body: "The assertion is vacuous.",
		Comments: 1, Authors: []string{"coderabbitai"}}
	cfg := enabledPolicy()
	f, threads, forge, planner, subject := plannerFixture(t, &cfg)
	pushedRound(t, f, &planner, subject, []externalreview.Item{{Thread: bot.ID, Path: bot.Path, Line: 3, Text: "The assertion is vacuous."}})
	threads.threads = []externalreview.Thread{bot}
	restore := failResolveBegin(t, f)
	if _, e := planner.Step(context.Background(), subject); e == nil {
		t.Fatal("the failed resolve-begin was not reported")
	}
	restore()
	if !slices.Equal(forge.replies, []string{bot.ID}) || len(forge.resolves) != 0 {
		t.Fatal("first step", forge.replies, forge.resolves)
	}
	if state, resolve := resolutionRow(t, f, bot.ID); state != "sent" || resolve != "none" {
		t.Fatal("the failed begin changed the row", state, resolve)
	}
	return f, threads, forge, planner, subject, bot
}

// failResolveBegin makes every resolution begin fail in the database (as a
// lost connection would) until the returned function is called.
func failResolveBegin(t *testing.T, f execution.PublishedMergeTestFixture) func() {
	t.Helper()
	adminExec(t, f, `CREATE FUNCTION fail_resolve_begin() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'injected resolve-begin failure'; END $$`)
	adminExec(t, f, `CREATE TRIGGER fail_resolve_begin BEFORE UPDATE ON external_review_replies FOR EACH ROW
 WHEN (OLD.resolve_state = 'none' AND NEW.resolve_state = 'intent') EXECUTE FUNCTION fail_resolve_begin()`)
	// The trigger lives in the shared test database: a t.Fatal before the
	// explicit restore must not leave it to fail later tests. Both the restore
	// and the cleanup are idempotent.
	restore := func() {
		adminExec(t, f, `DROP TRIGGER IF EXISTS fail_resolve_begin ON external_review_replies`)
		adminExec(t, f, `DROP FUNCTION IF EXISTS fail_resolve_begin()`)
	}
	t.Cleanup(restore)
	return restore
}

func resolutionRow(t *testing.T, f execution.PublishedMergeTestFixture, thread string) (string, string) {
	t.Helper()
	var state, resolve string
	if e := f.Admin.Pool.QueryRow(`SELECT state,resolve_state FROM external_review_replies WHERE publication_id=$1 AND thread_id=$2`,
		f.PublicationID, thread).Scan(&state, &resolve); e != nil {
		t.Fatal(e)
	}
	return state, resolve
}

// The positive case: the next step resolves the thread through a fresh,
// live intent (begun before the forge write, so the fence admits it) without
// replying again, records it once, and no later step writes again. A fence
// that always refused would leave the thread unresolved here.
func TestExternalReviewAddressedResumesAFailedResolveBegin(t *testing.T) {
	ctx := context.Background()
	f, _, forge, planner, subject, bot := resumeFixture(t)
	forge.beforeResolve = func() {
		if state, resolve := resolutionRow(t, f, bot.ID); state != "sent" || resolve != "intent" {
			t.Error("the resolution was written before its intent", state, resolve)
		}
		live, e := f.DB.ExternalReviewIntentLive(ctx, f.PublicationID, bot.ID, true)
		if e != nil || !live {
			t.Error("the resumed intent is not live before its write", live, e)
		}
	}
	out, e := planner.Step(ctx, subject)
	if e != nil || out.Resolved != 1 || out.Replied != 0 {
		t.Fatal("resume step", out, e)
	}
	if !slices.Equal(forge.replies, []string{bot.ID}) || !slices.Equal(forge.resolves, []string{bot.ID}) {
		t.Fatal("the resume replied again or did not resolve", forge.replies, forge.resolves)
	}
	if state, resolve := resolutionRow(t, f, bot.ID); state != "sent" || resolve != "resolved" {
		t.Fatal("the resolution was not recorded", state, resolve)
	}
	// At most once: the thread still listed (a stale read) is neither
	// replied to nor resolved again, and the step does not fail.
	forge.beforeResolve = nil
	if out, e = planner.Step(ctx, subject); e != nil || out.Resolved != 0 {
		t.Fatal("a later step", out, e)
	}
	if len(forge.replies) != 1 || len(forge.resolves) != 1 {
		t.Fatal("a later step wrote again", forge.replies, forge.resolves)
	}
}

// An intent that reached its send bound between its begin and its write is
// still fenced on the resumed path: the thread is not resolved, the outcome
// is uncertain (final), and no later step retries it.
func TestExternalReviewResumedResolutionFencesAnAgedIntent(t *testing.T) {
	ctx := context.Background()
	f, _, forge, planner, subject, bot := resumeFixture(t)
	forge.beforeResolve = func() {
		adminExec(t, f, `UPDATE external_review_replies SET resolve_started_at=`+agoSQL(store.ExternalReviewIntentAge-store.FeedbackSendWindow)+
			` WHERE resolve_state='intent' AND thread_id=$1`, bot.ID)
	}
	if _, e := planner.Step(ctx, subject); e != nil {
		t.Fatal(e)
	}
	if len(forge.resolves) != 0 {
		t.Fatal("an aged resumed resolution intent was sent", forge.resolves)
	}
	if _, resolve := resolutionRow(t, f, bot.ID); resolve != "uncertain" {
		t.Fatal("the fenced resolution was not recorded uncertain", resolve)
	}
	forge.beforeResolve = nil
	if _, e := planner.Step(ctx, subject); e != nil || len(forge.resolves) != 0 || len(forge.replies) != 1 {
		t.Fatal("an uncertain resolution was retried", e, forge.replies, forge.resolves)
	}
}

// A person who replied in the thread between the steps keeps it: the resumed
// resolution is not begun.
func TestExternalReviewResumedResolutionLeavesAThreadAPersonJoined(t *testing.T) {
	ctx := context.Background()
	f, threads, forge, planner, subject, bot := resumeFixture(t)
	threads.joined = map[string][]string{bot.ID: {"coderabbitai", "maintainer"}}
	out, e := planner.Step(ctx, subject)
	if e != nil || out.PersonJoined == 0 || len(forge.resolves) != 0 {
		t.Fatal("a joined thread was resolved", out, e, forge.resolves)
	}
	if _, resolve := resolutionRow(t, f, bot.ID); resolve != "none" {
		t.Fatal("a resolution was begun for a joined thread", resolve)
	}
}

// A reply whose outcome is uncertain is never resolved by a later step.
func TestExternalReviewUncertainAddressedReplyIsNotResumed(t *testing.T) {
	ctx := context.Background()
	bot := externalreview.Thread{ID: "PRRT_bot", CommentID: 1, Author: "coderabbitai", Path: "src/main/java/A.java", Line: 3, Body: "The assertion is vacuous.",
		Comments: 1, Authors: []string{"coderabbitai"}}
	cfg := enabledPolicy()
	f, threads, forge, planner, subject := plannerFixture(t, &cfg)
	pushedRound(t, f, &planner, subject, []externalreview.Item{{Thread: bot.ID, Path: bot.Path, Line: 3, Text: "The assertion is vacuous."}})
	threads.threads = []externalreview.Thread{bot}
	forge.fail = true
	if _, e := planner.Step(ctx, subject); e != nil {
		t.Fatal(e)
	}
	forge.fail = false
	if _, e := planner.Step(ctx, subject); e != nil {
		t.Fatal(e)
	}
	if len(forge.replies) != 1 || len(forge.resolves) != 0 {
		t.Fatal("an uncertain reply was sent again or resolved", forge.replies, forge.resolves)
	}
	if state, resolve := resolutionRow(t, f, bot.ID); state != "uncertain" || resolve != "none" {
		t.Fatal(state, resolve)
	}
}

// A resumed begin that fails again is reported, not swallowed: the step
// fails and the row is unchanged, so a later step resumes once more (audit
// R6 of #1777). Twin: the next step, without the fault, resolves.
func TestExternalReviewResumedBeginFailureIsReported(t *testing.T) {
	ctx := context.Background()
	f, _, forge, planner, subject, bot := resumeFixture(t)
	restore := failResolveBegin(t, f)
	if _, e := planner.Step(ctx, subject); !errors.Is(e, externalreviewflow.ErrPlanner) {
		t.Fatal("a failed resumed begin was not reported", e)
	}
	restore()
	if state, resolve := resolutionRow(t, f, bot.ID); state != "sent" || resolve != "none" {
		t.Fatal("the failed resumed begin changed the row", state, resolve)
	}
	if len(forge.resolves) != 0 || len(forge.replies) != 1 {
		t.Fatal("a failed resumed begin wrote", forge.replies, forge.resolves)
	}
	if out, e := planner.Step(ctx, subject); e != nil || out.Resolved != 1 || !slices.Equal(forge.resolves, []string{bot.ID}) {
		t.Fatal("the next step did not resume", out, e, forge.resolves)
	}
}

// A person who joins after the resumed step's re-read and before its write
// is caught by the thread re-check inside the write fence: nothing is
// resolved and the outcome is uncertain (final). The first-attempt path's
// window is tested in TestExternalReviewAddressedNeverAnswersAThreadAPersonJoined
// (audit R8 of #1777).
func TestExternalReviewResumedResolutionRechecksTheThreadInsideTheFence(t *testing.T) {
	ctx := context.Background()
	f, threads, forge, planner, subject, bot := resumeFixture(t)
	reads := threads.participantReads
	forge.beforeResolve = func() {
		if threads.participantReads == reads {
			t.Error("the resumed step did not re-read the thread before its begin")
		}
		threads.joined = map[string][]string{bot.ID: {"coderabbitai", "maintainer"}}
	}
	if _, e := planner.Step(ctx, subject); e != nil {
		t.Fatal(e)
	}
	if len(forge.resolves) != 0 {
		t.Fatal("a thread a person joined inside the window was resolved", forge.resolves)
	}
	if _, resolve := resolutionRow(t, f, bot.ID); resolve != "uncertain" {
		t.Fatal("the fenced resolution was not recorded uncertain", resolve)
	}
}
