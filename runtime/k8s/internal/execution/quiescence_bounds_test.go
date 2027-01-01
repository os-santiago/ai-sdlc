package execution_test

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergeflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Issue #1761: repository quiescence stops counting a supersession intent, an
// external review reply or resolution intent and a pending retired branch
// deletion at its named age, so no write fence, selection or release may act
// on a row quiescence could already have stopped counting: each admits a row
// only within its age less store.FeedbackSendWindow. These tests age a row on
// the database clock to fixed offsets (inside the send bound, just past it,
// 30 seconds before the age and past the age) and check every path that
// could send for it, then check that quiescence counts exactly the rows the
// sweep leaves.

func agoSQL(d time.Duration) string {
	return "clock_timestamp()-interval '" + strconv.FormatInt(int64(d/time.Second), 10) + " seconds'"
}

// boundOffsets are the four fixed offsets for a row whose age is age; only
// the first is within the send bound.
func boundOffsets(age time.Duration) []struct {
	name     string
	at       string
	sendable bool
} {
	return []struct {
		name     string
		at       string
		sendable bool
	}{
		{"inside the send bound", agoSQL(age - store.FeedbackSendWindow - time.Minute), true},
		{"just past the send bound", agoSQL(age - store.FeedbackSendWindow), false},
		{"within the send window", agoSQL(age - 30*time.Second), false},
		{"past the age", agoSQL(age + time.Minute), false},
	}
}

func adminExec(t *testing.T, f execution.PublishedMergeTestFixture, query string, args ...any) {
	t.Helper()
	if _, e := f.Admin.Pool.Exec(query, args...); e != nil {
		t.Fatal(e)
	}
}

func TestSupersessionFenceAndNotSentRespectTheSendBound(t *testing.T) {
	h := newStrandingHarness(t)
	ctx := context.Background()
	h.review = strings.Repeat("d", 64)
	h.step(t, false)
	h.settle(t)
	s, ok, e := h.f.DB.BeginMergeSupersession(ctx, h.scoped())
	if e != nil || !ok {
		t.Fatal("begin", ok, e)
	}
	for _, c := range boundOffsets(store.SupersessionIntentAge) {
		adminExec(t, h.f, `UPDATE merge_strandings SET state='intent',started_at=`+c.at+`,retry_at=NULL WHERE publication_id=$1`, h.f.PublicationID)
		if live, e := h.f.DB.MergeSupersessionLive(ctx, h.scoped(), s); e != nil || live != c.sendable {
			t.Fatal("supersession fence "+c.name, live, e)
		}
		e := h.f.DB.FinishMergeSupersession(ctx, s, store.SupersessionNotSent, 0)
		if _, state, _ := h.row(t); (e == nil) != c.sendable || (c.sendable && state != "stranded") || (!c.sendable && state != "intent") {
			t.Fatal("not-sent release "+c.name, e, state)
		}
	}
}

func TestRetiredBranchSelectionAndFenceRespectTheSendBound(t *testing.T) {
	h := mergeStopped(t)
	ctx := context.Background()
	h.closing(t)
	recordRetry(t, h)
	publishRetry(t, h)
	if h.step(t, true) != mergeflow.StrandingSuperseded {
		t.Fatal("retried publication not superseded")
	}
	repository := h.f.Policy.Repository
	b, found, e := h.f.DB.NextRetiredBranch(ctx, repository)
	if e != nil || !found {
		t.Fatal("pending branch deletion", found, e)
	}
	for _, c := range boundOffsets(store.RetiredBranchAge) {
		adminExec(t, h.f, `UPDATE merge_strandings SET started_at=`+c.at+`,finished_at=`+c.at+` WHERE publication_id=$1`, h.f.PublicationID)
		if _, found, e := h.f.DB.NextRetiredBranch(ctx, repository); e != nil || found != c.sendable {
			t.Fatal("branch deletion selected "+c.name, found, e)
		}
		if live, e := h.f.DB.RetiredBranchLive(ctx, b); e != nil || live != c.sendable {
			t.Fatal("branch deletion fence "+c.name, live, e)
		}
		if state, _ := h.branchState(t); state != store.RetiredBranchRetry {
			t.Fatal("an aged branch deletion changed", state)
		}
	}
}

func TestExternalReviewIntentFenceRespectsTheSendBound(t *testing.T) {
	f := execution.NewPublishedMergeTestFixture(t)
	ctx := context.Background()
	reply := store.ExternalReviewReply{PublicationID: f.PublicationID, ThreadID: "PRRT_bound", Kind: "not-applicable", Code: "outdated", BodySHA256: strings.Repeat("d", 64), Resolve: true}
	if created, e := f.DB.BeginExternalReviewReply(ctx, reply); e != nil || !created {
		t.Fatal(created, e)
	}
	if live, e := f.DB.ExternalReviewIntentLive(ctx, f.PublicationID, reply.ThreadID, true); e != nil || live {
		t.Fatal("a reply intent was live as a resolution", live, e)
	}
	for _, c := range boundOffsets(store.ExternalReviewIntentAge) {
		adminExec(t, f, `UPDATE external_review_replies SET created_at=`+c.at+` WHERE publication_id=$1 AND thread_id=$2`, f.PublicationID, reply.ThreadID)
		if live, e := f.DB.ExternalReviewIntentLive(ctx, f.PublicationID, reply.ThreadID, false); e != nil || live != c.sendable {
			t.Fatal("reply fence "+c.name, live, e)
		}
	}
	adminExec(t, f, `UPDATE external_review_replies SET created_at=clock_timestamp() WHERE publication_id=$1 AND thread_id=$2`, f.PublicationID, reply.ThreadID)
	if e := f.DB.FinishExternalReviewReply(ctx, f.PublicationID, reply.ThreadID, "sent", "PRRC_bound"); e != nil {
		t.Fatal(e)
	}
	if live, e := f.DB.ExternalReviewIntentLive(ctx, f.PublicationID, reply.ThreadID, false); e != nil || live {
		t.Fatal("a sent reply was live", live, e)
	}
	if ok, e := f.DB.BeginExternalReviewResolve(ctx, f.PublicationID, reply.ThreadID); e != nil || !ok {
		t.Fatal(ok, e)
	}
	for _, c := range boundOffsets(store.ExternalReviewIntentAge) {
		adminExec(t, f, `UPDATE external_review_replies SET resolve_started_at=`+c.at+` WHERE publication_id=$1 AND thread_id=$2`, f.PublicationID, reply.ThreadID)
		if live, e := f.DB.ExternalReviewIntentLive(ctx, f.PublicationID, reply.ThreadID, true); e != nil || live != c.sendable {
			t.Fatal("resolution fence "+c.name, live, e)
		}
	}
}

// The planner's forge writes go through the journal half of the fence: an
// intent that reached its send bound between its begin and its write is
// neither replied to nor resolved.
func TestExternalReviewPlannerFencesAnAgedIntent(t *testing.T) {
	ctx := context.Background()
	cfg := enabledPolicy()
	f, _, forge, planner, subject := plannerFixture(t, &cfg)
	forge.beforeReply = func() {
		adminExec(t, f, `UPDATE external_review_replies SET created_at=`+agoSQL(store.ExternalReviewIntentAge-store.FeedbackSendWindow)+` WHERE state='intent' AND publication_id=$1`, f.PublicationID)
	}
	planner.Step(ctx, subject)
	if len(forge.replies) != 0 {
		t.Fatal("an aged reply intent was sent", forge.replies)
	}

	cfg2 := enabledPolicy()
	cfg2.ResolveNotApplicable = true
	f2, _, forge2, planner2, subject2 := plannerFixture(t, &cfg2)
	forge2.beforeResolve = func() {
		adminExec(t, f2, `UPDATE external_review_replies SET resolve_started_at=`+agoSQL(store.ExternalReviewIntentAge-store.FeedbackSendWindow)+` WHERE resolve_state='intent' AND publication_id=$1`, f2.PublicationID)
	}
	planner2.Step(ctx, subject2)
	if len(forge2.replies) == 0 || len(forge2.resolves) != 0 {
		t.Fatal("an aged resolution intent was sent", forge2.replies, forge2.resolves)
	}
}

// "Counted by repository quiescence" is the exact complement of "changed by
// the sweep" for supersession intents (ObserveMergeStrandings) and for
// external review replies and resolutions (SweepExternalReviewIntents): rows
// seeded at fixed offsets, each at least 30 seconds from the age, are either
// counted or swept to uncertain, never both and never neither.
func TestStrandingAndExternalReviewQuiescenceIsTheComplementOfTheSweeps(t *testing.T) {
	h := newStrandingHarness(t)
	ctx := context.Background()
	f := h.f
	repository := f.Policy.Repository
	offsets := []struct {
		d     time.Duration
		fresh bool
	}{{-2 * time.Minute, true}, {-30 * time.Second, true}, {30 * time.Second, false}, {5 * time.Minute, false}}
	fresh := 0
	for i, o := range offsets {
		if o.fresh {
			fresh++
		}
		h.replica(t, fmt.Sprintf(`INSERT INTO merge_strandings(publication_id,repository,issue_number,generation,pull_request,branch,reason,first_observed_at,observed_at,state,started_at)
 VALUES('publication-%s','%s',%d,1,%d,'ai-sdlc/issue-%d-%s','authority',clock_timestamp()-interval '1 day',clock_timestamp()-interval '1 day','intent',%s)`,
			strings.Repeat(strconv.Itoa(i+1), 64), repository, 90+i, 90+i, 90+i, strings.Repeat("e", 32), agoSQL(store.SupersessionIntentAge+o.d)))
		adminExec(t, f, fmt.Sprintf(`INSERT INTO external_review_replies(publication_id,thread_id,kind,code,body_sha256,resolve,created_at)
 VALUES($1,'PRRT_reply%d','not-applicable','outdated','%s',false,%s)`, i, strings.Repeat("d", 64), agoSQL(store.ExternalReviewIntentAge+o.d)), f.PublicationID)
		adminExec(t, f, fmt.Sprintf(`INSERT INTO external_review_replies(publication_id,thread_id,kind,code,body_sha256,resolve,created_at,state,finished_at,comment_id,resolve_state,resolve_started_at)
 VALUES($1,'PRRT_resolve%d','not-applicable','outdated','%s',true,clock_timestamp()-interval '1 day','sent',clock_timestamp()-interval '1 day','c%d','intent',%s)`, i, strings.Repeat("d", 64), i, agoSQL(store.ExternalReviewIntentAge+o.d)), f.PublicationID)
	}
	q, e := f.Admin.InspectRepositoryQuiescence(ctx, repository)
	if e != nil {
		t.Fatal(e)
	}
	if _, e := f.DB.ObserveMergeStrandings(ctx, h.scoped()); e != nil {
		t.Fatal(e)
	}
	if _, e := f.DB.SweepExternalReviewIntents(ctx); e != nil {
		t.Fatal(e)
	}
	strandings := h.count(t, `SELECT count(*) FROM merge_strandings WHERE repository='`+repository+`' AND state='uncertain'`)
	replies := h.count(t, `SELECT count(*) FROM external_review_replies WHERE publication_id='`+f.PublicationID+`' AND (state='uncertain' OR resolve_state='uncertain')`)
	total := len(offsets)
	if q.StrandingIntents != fresh || strandings != total-fresh {
		t.Fatal("stranding quiescence and the sweep disagree", q.StrandingIntents, strandings, total)
	}
	if q.ExternalReviewReplies != 2*fresh || replies != 2*(total-fresh) {
		t.Fatal("external review quiescence and the sweep disagree", q.ExternalReviewReplies, replies, 2*total)
	}
}

// The addressed-thread path (replyOnce) goes through the journal half of the
// fence too: an addressed reply whose intent reached its send bound before
// its write is never posted, and neither is a resolution whose intent did.
func TestExternalReviewAddressedReplyFencesAnAgedIntent(t *testing.T) {
	bot := externalreview.Thread{ID: "PRRT_bot", CommentID: 1, Author: "coderabbitai", Path: "src/main/java/A.java", Line: 3, Body: "The assertion is vacuous.",
		Comments: 1, Authors: []string{"coderabbitai"}}
	aged := agoSQL(store.ExternalReviewIntentAge - store.FeedbackSendWindow)

	cfg := enabledPolicy()
	f, threads, forge, planner, subject := plannerFixture(t, &cfg)
	pushedRound(t, f, &planner, subject, []externalreview.Item{{Thread: bot.ID, Path: bot.Path, Line: 3, Text: "The assertion is vacuous."}})
	threads.threads = []externalreview.Thread{bot}
	forge.beforeReply = func() {
		adminExec(t, f, `UPDATE external_review_replies SET created_at=`+aged+` WHERE state='intent' AND thread_id=$1`, bot.ID)
	}
	planner.Step(context.Background(), subject)
	if len(forge.replies) != 0 || len(forge.resolves) != 0 {
		t.Fatal("an aged addressed reply intent was sent", forge.replies, forge.resolves)
	}

	cfg2 := enabledPolicy()
	f2, threads2, forge2, planner2, subject2 := plannerFixture(t, &cfg2)
	pushedRound(t, f2, &planner2, subject2, []externalreview.Item{{Thread: bot.ID, Path: bot.Path, Line: 3, Text: "The assertion is vacuous."}})
	threads2.threads = []externalreview.Thread{bot}
	forge2.beforeResolve = func() {
		adminExec(t, f2, `UPDATE external_review_replies SET resolve_started_at=`+aged+` WHERE resolve_state='intent' AND thread_id=$1`, bot.ID)
	}
	planner2.Step(context.Background(), subject2)
	if len(forge2.replies) != 1 || len(forge2.resolves) != 0 {
		t.Fatal("an aged addressed resolution intent was sent", forge2.replies, forge2.resolves)
	}

	// Issue #1765 (#1763 audit, T1): the twin with fresh intents is replied
	// and resolved, so the refusals above come from the send bound and not
	// from a path that never resolves.
	cfg3 := enabledPolicy()
	f3, threads3, forge3, planner3, subject3 := plannerFixture(t, &cfg3)
	pushedRound(t, f3, &planner3, subject3, []externalreview.Item{{Thread: bot.ID, Path: bot.Path, Line: 3, Text: "The assertion is vacuous."}})
	threads3.threads = []externalreview.Thread{bot}
	planner3.Step(context.Background(), subject3)
	if len(forge3.replies) != 1 || len(forge3.resolves) != 1 {
		t.Fatal("a fresh addressed reply was not replied and resolved", forge3.replies, forge3.resolves)
	}
}
