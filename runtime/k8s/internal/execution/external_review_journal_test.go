package execution_test

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

func externalRound(f execution.PublishedMergeTestFixture, round int, id byte, deadline time.Time) store.ExternalReviewRound {
	return store.ExternalReviewRound{ID: "external-repair-" + strings.Repeat(string(id), 64), PublicationID: f.PublicationID, Round: round,
		Lineage: []byte(`{"round":1}`), Items: []byte(`[{"thread":"PRRT_a"}]`), LineageSHA256: strings.Repeat("b", 64), FeedbackSHA256: strings.Repeat("c", 64), DeadlineAt: deadline}
}

// The round journal keeps one open round per publication, never repeats a
// round number, refuses a deadline already past, and expires open rounds.
func TestExternalReviewRoundJournal(t *testing.T) {
	f := execution.NewPublishedMergeTestFixture(t)
	ctx := context.Background()
	soon := time.Now().Add(time.Hour)
	if e := f.DB.PlanExternalReviewRound(ctx, externalRound(f, 1, 'a', soon)); e != nil {
		t.Fatal("first round refused", e)
	}
	for name, r := range map[string]store.ExternalReviewRound{
		"second open round": externalRound(f, 2, 'd', soon),
		"repeated round":    externalRound(f, 1, 'e', soon),
		"past deadline":     externalRound(f, 2, 'f', time.Now().Add(-time.Second)),
		"unknown publication": func() store.ExternalReviewRound {
			r := externalRound(f, 2, '9', soon)
			r.PublicationID = "publication-" + strings.Repeat("0", 64)
			return r
		}(),
		"malformed id": func() store.ExternalReviewRound {
			r := externalRound(f, 2, 'a', soon)
			r.ID = "external-repair-x"
			return r
		}(),
		"round 4": externalRound(f, 4, '8', soon),
	} {
		if e := f.DB.PlanExternalReviewRound(ctx, r); e == nil {
			t.Error("round accepted:", name)
		}
	}
	rounds, e := f.DB.ExternalReviewRounds(ctx, f.PublicationID)
	if e != nil || len(rounds) != 1 || rounds[0].State != "planned" || rounds[0].Round != 1 || string(rounds[0].Items) != `[{"thread":"PRRT_a"}]` {
		t.Fatal("rounds", rounds, e)
	}
	if _, e = f.Admin.Pool.Exec(`UPDATE external_review_rounds SET created_at=clock_timestamp()-interval '2 hours', deadline_at=clock_timestamp()-interval '1 second'`); e != nil {
		t.Fatal(e)
	}
	if e = f.DB.ExpireExternalReviewRounds(ctx); e != nil {
		t.Fatal(e)
	}
	if rounds, e = f.DB.ExternalReviewRounds(ctx, f.PublicationID); e != nil || rounds[0].State != "expired" {
		t.Fatal("round not expired", rounds, e)
	}
	// An expired round still holds its number; the next one is round 2.
	if e = f.DB.PlanExternalReviewRound(ctx, externalRound(f, 2, 'd', soon)); e != nil {
		t.Fatal("next round refused after expiry", e)
	}
}

// A thread gets at most one reply row; a reply's outcome is recorded once;
// resolution needs a sent reply that allows it.
func TestExternalReviewReplyJournal(t *testing.T) {
	f := execution.NewPublishedMergeTestFixture(t)
	ctx := context.Background()
	reply := store.ExternalReviewReply{PublicationID: f.PublicationID, ThreadID: "PRRT_one", Kind: "not-applicable", Code: "outdated", BodySHA256: strings.Repeat("d", 64)}
	if created, e := f.DB.BeginExternalReviewReply(ctx, reply); e != nil || !created {
		t.Fatal("reply intent", created, e)
	}
	if created, e := f.DB.BeginExternalReviewReply(ctx, reply); e != nil || created {
		t.Fatal("second reply intent for one thread", created, e)
	}
	if ok, e := f.DB.BeginExternalReviewResolve(ctx, f.PublicationID, "PRRT_one"); e != nil || ok {
		t.Fatal("resolution before a sent reply, or without permission", ok, e)
	}
	if e := f.DB.FinishExternalReviewReply(ctx, f.PublicationID, "PRRT_one", "sent", "PRRC_c"); e != nil {
		t.Fatal(e)
	}
	if e := f.DB.FinishExternalReviewReply(ctx, f.PublicationID, "PRRT_one", "uncertain", ""); e == nil {
		t.Fatal("reply outcome recorded twice")
	}
	// An outdated thread answered without resolution becomes resolvable
	// once the policy allows it; one with any other code never does.
	scope := reply
	scope.ThreadID, scope.Code = "PRRT_scope", "outside-publication-scope"
	if created, e := f.DB.BeginExternalReviewReply(ctx, scope); e != nil || !created {
		t.Fatal(created, e)
	}
	if e := f.DB.FinishExternalReviewReply(ctx, f.PublicationID, "PRRT_scope", "sent", "PRRC_c"); e != nil {
		t.Fatal(e)
	}
	if ok, e := f.DB.BeginExternalReviewResolve(ctx, f.PublicationID, "PRRT_scope"); e != nil || ok {
		t.Fatal("resolution of a code that needs a person", ok, e)
	}
	if ok, e := f.DB.BeginExternalReviewResolve(ctx, f.PublicationID, "PRRT_one"); e != nil || !ok {
		t.Fatal("outdated thread answered earlier not resolvable", ok, e)
	}
	if e := f.DB.FinishExternalReviewResolve(ctx, f.PublicationID, "PRRT_one", "uncertain"); e != nil {
		t.Fatal(e)
	}
	if ok, e := f.DB.BeginExternalReviewResolve(ctx, f.PublicationID, "PRRT_one"); e != nil || ok {
		t.Fatal("uncertain resolution retried", ok, e)
	}
	allowed := reply
	allowed.ThreadID, allowed.Resolve = "PRRT_two", true
	if created, e := f.DB.BeginExternalReviewReply(ctx, allowed); e != nil || !created {
		t.Fatal(created, e)
	}
	if e := f.DB.FinishExternalReviewReply(ctx, f.PublicationID, "PRRT_two", "sent", "PRRC_c"); e != nil {
		t.Fatal(e)
	}
	if ok, e := f.DB.BeginExternalReviewResolve(ctx, f.PublicationID, "PRRT_two"); e != nil || !ok {
		t.Fatal("allowed resolution refused", ok, e)
	}
	if ok, e := f.DB.BeginExternalReviewResolve(ctx, f.PublicationID, "PRRT_two"); e != nil || ok {
		t.Fatal("resolution intent twice", ok, e)
	}
	if e := f.DB.FinishExternalReviewResolve(ctx, f.PublicationID, "PRRT_two", "resolved"); e != nil {
		t.Fatal(e)
	}
	replied, e := f.DB.ExternalReviewReplied(ctx, f.PublicationID)
	if e != nil || len(replied) != 3 || !replied["PRRT_one"] || !replied["PRRT_two"] {
		t.Fatal("replied threads", replied, e)
	}
	for name, bad := range map[string]store.ExternalReviewReply{
		"addressed without round":     {PublicationID: f.PublicationID, ThreadID: "PRRT_3", Kind: "addressed", BodySHA256: strings.Repeat("d", 64)},
		"not-applicable without code": {PublicationID: f.PublicationID, ThreadID: "PRRT_3", Kind: "not-applicable", BodySHA256: strings.Repeat("d", 64)},
		"malformed thread":            {PublicationID: f.PublicationID, ThreadID: "PRRT_x'); --", Kind: "not-applicable", Code: "outdated", BodySHA256: strings.Repeat("d", 64)},
		"unknown kind":                {PublicationID: f.PublicationID, ThreadID: "PRRT_3", Kind: "approve", Code: "outdated", BodySHA256: strings.Repeat("d", 64)},
		"author not allowed":          {PublicationID: f.PublicationID, ThreadID: "PRRT_3", Kind: "not-applicable", Code: "author-not-allowed", BodySHA256: strings.Repeat("d", 64)},
		"over limit":                  {PublicationID: f.PublicationID, ThreadID: "PRRT_3", Kind: "not-applicable", Code: "over-thread-limit", BodySHA256: strings.Repeat("d", 64)},
		"resolvable needs a person":   {PublicationID: f.PublicationID, ThreadID: "PRRT_3", Kind: "not-applicable", Code: "test-harness", BodySHA256: strings.Repeat("d", 64), Resolve: true},
	} {
		if _, e := f.DB.BeginExternalReviewReply(ctx, bad); e == nil {
			t.Error("reply accepted:", name)
		}
	}
	if e := f.DB.FinishExternalReviewReply(ctx, f.PublicationID, "PRRT_one", "deleted", ""); e == nil {
		t.Fatal("unknown outcome accepted")
	}
}

// The table constraints hold even for a writer that bypasses the store
// functions: no resolution without a sent reply that allows it, no finished
// state without its time, no pushed round without a result.
func TestExternalReviewJournalConstraints(t *testing.T) {
	f := execution.NewPublishedMergeTestFixture(t)
	for name, statement := range map[string]string{
		"resolve outside-scope":    `INSERT INTO external_review_replies(publication_id,thread_id,kind,code,body_sha256,resolve,state,finished_at) VALUES($1,'PRRT_a','not-applicable','outside-publication-scope',repeat('d',64),true,'sent',clock_timestamp())`,
		"resolve unreadable":       `INSERT INTO external_review_replies(publication_id,thread_id,kind,code,body_sha256,resolve,state,finished_at) VALUES($1,'PRRT_a','not-applicable','unreadable',repeat('d',64),true,'sent',clock_timestamp())`,
		"reply to author":          `INSERT INTO external_review_replies(publication_id,thread_id,kind,code,body_sha256,resolve) VALUES($1,'PRRT_a','not-applicable','author-not-allowed',repeat('d',64),false)`,
		"reply over limit":         `INSERT INTO external_review_replies(publication_id,thread_id,kind,code,body_sha256,resolve) VALUES($1,'PRRT_a','not-applicable','over-thread-limit',repeat('d',64),false)`,
		"resolve intent no time":   `INSERT INTO external_review_replies(publication_id,thread_id,kind,code,body_sha256,resolve,state,finished_at,resolve_state) VALUES($1,'PRRT_a','not-applicable','outdated',repeat('d',64),true,'sent',clock_timestamp(),'intent')`,
		"resolve time without row": `INSERT INTO external_review_replies(publication_id,thread_id,kind,code,body_sha256,resolve,state,finished_at,resolve_started_at) VALUES($1,'PRRT_a','not-applicable','outdated',repeat('d',64),true,'sent',clock_timestamp(),clock_timestamp())`,
		"resolution not allowed":   `INSERT INTO external_review_replies(publication_id,thread_id,kind,code,body_sha256,resolve,state,finished_at,resolve_state) VALUES($1,'PRRT_a','not-applicable','outdated',repeat('d',64),false,'sent',clock_timestamp(),'intent')`,
		"resolution before sent":   `INSERT INTO external_review_replies(publication_id,thread_id,kind,code,body_sha256,resolve,resolve_state) VALUES($1,'PRRT_a','not-applicable','outdated',repeat('d',64),true,'intent')`,
		"sent without time":        `INSERT INTO external_review_replies(publication_id,thread_id,kind,code,body_sha256,resolve,state) VALUES($1,'PRRT_a','not-applicable','outdated',repeat('d',64),false,'sent')`,
		"intent with time":         `INSERT INTO external_review_replies(publication_id,thread_id,kind,code,body_sha256,resolve,finished_at) VALUES($1,'PRRT_a','not-applicable','outdated',repeat('d',64),false,clock_timestamp())`,
		"addressed without round":  `INSERT INTO external_review_replies(publication_id,thread_id,kind,body_sha256,resolve) VALUES($1,'PRRT_a','addressed',repeat('d',64),true)`,
		"pushed without result":    `INSERT INTO external_review_rounds(id,publication_id,round,lineage,lineage_sha256,items,feedback_sha256,deadline_at,state,finished_at) VALUES('external-repair-'||repeat('a',64),$1,1,'{}',repeat('b',64),'[]',repeat('c',64),clock_timestamp()+interval '1 hour','pushed',clock_timestamp())`,
		"planned with result":      `INSERT INTO external_review_rounds(id,publication_id,round,lineage,lineage_sha256,items,feedback_sha256,deadline_at,result_head) VALUES('external-repair-'||repeat('a',64),$1,1,'{}',repeat('b',64),'[]',repeat('c',64),clock_timestamp()+interval '1 hour',repeat('e',40))`,
		"deadline not after start": `INSERT INTO external_review_rounds(id,publication_id,round,lineage,lineage_sha256,items,feedback_sha256,deadline_at) VALUES('external-repair-'||repeat('a',64),$1,1,'{}',repeat('b',64),'[]',repeat('c',64),clock_timestamp()-interval '1 second')`,
	} {
		if _, e := f.Admin.Pool.Exec(statement, f.PublicationID); e == nil {
			t.Error("constraint not enforced:", name)
		}
	}
}

// The store's resolvable set is externalreview.Resolvable: for every code, a
// sent not-applicable reply may begin resolution exactly when the code is
// resolvable.
func TestExternalReviewResolvableCodesMatchTheStore(t *testing.T) {
	f := execution.NewPublishedMergeTestFixture(t)
	ctx := context.Background()
	for i, code := range externalreview.Codes {
		if !externalreview.Answered(code) {
			continue
		}
		thread := "PRRT_code" + strconv.Itoa(i)
		if created, e := f.DB.BeginExternalReviewReply(ctx, store.ExternalReviewReply{PublicationID: f.PublicationID, ThreadID: thread, Kind: "not-applicable", Code: code, BodySHA256: strings.Repeat("d", 64)}); e != nil || !created {
			t.Fatal(code, created, e)
		}
		if e := f.DB.FinishExternalReviewReply(ctx, f.PublicationID, thread, "sent", "PRRC_c"); e != nil {
			t.Fatal(e)
		}
		if ok, e := f.DB.BeginExternalReviewResolve(ctx, f.PublicationID, thread); e != nil || ok != externalreview.Resolvable(code) {
			t.Errorf("code %s: store resolvable=%v, policy %v (%v)", code, ok, externalreview.Resolvable(code), e)
		}
	}
}

// A reply or resolution left in intent (a release manager killed between the
// intent and its outcome) is swept to uncertain after ExternalReviewIntentAge,
// never before; uncertain is final, so the reply is never resent; the sweep
// then lets the configuration upgrade fence pass.
func TestExternalReviewSweepStrandedIntents(t *testing.T) {
	f := execution.NewPublishedMergeTestFixture(t)
	ctx := context.Background()
	reply := store.ExternalReviewReply{PublicationID: f.PublicationID, ThreadID: "PRRT_stranded", Kind: "not-applicable", Code: "outdated", BodySHA256: strings.Repeat("d", 64), Resolve: true}
	if created, e := f.DB.BeginExternalReviewReply(ctx, reply); e != nil || !created {
		t.Fatal(created, e)
	}
	resolving := reply
	resolving.ThreadID = "PRRT_resolving"
	if created, e := f.DB.BeginExternalReviewReply(ctx, resolving); e != nil || !created {
		t.Fatal(created, e)
	}
	if e := f.DB.FinishExternalReviewReply(ctx, f.PublicationID, "PRRT_resolving", "sent", "PRRC_c"); e != nil {
		t.Fatal(e)
	}
	if ok, e := f.DB.BeginExternalReviewResolve(ctx, f.PublicationID, "PRRT_resolving"); e != nil || !ok {
		t.Fatal(ok, e)
	}
	if n, e := f.DB.SweepExternalReviewIntents(ctx); e != nil || n != 0 {
		t.Fatal("fresh intents swept", n, e)
	}
	if _, e := f.Admin.Pool.Exec(`UPDATE external_review_replies SET created_at=clock_timestamp()-interval '11 minutes' WHERE thread_id='PRRT_stranded'`); e != nil {
		t.Fatal(e)
	}
	if n, e := f.DB.SweepExternalReviewIntents(ctx); e != nil || n != 1 {
		t.Fatal("stranded reply not swept", n, e)
	}
	if _, e := f.Admin.Pool.Exec(`UPDATE external_review_replies SET resolve_started_at=clock_timestamp()-interval '9 minutes' WHERE thread_id='PRRT_resolving'`); e != nil {
		t.Fatal(e)
	}
	if n, e := f.DB.SweepExternalReviewIntents(ctx); e != nil || n != 0 {
		t.Fatal("young resolution swept", n, e)
	}
	if _, e := f.Admin.Pool.Exec(`UPDATE external_review_replies SET resolve_started_at=clock_timestamp()-interval '11 minutes' WHERE thread_id='PRRT_resolving'`); e != nil {
		t.Fatal(e)
	}
	if n, e := f.DB.SweepExternalReviewIntents(ctx); e != nil || n != 1 {
		t.Fatal("stranded resolution not swept", n, e)
	}
	var state, resolveState string
	if f.Admin.Pool.QueryRow(`SELECT state FROM external_review_replies WHERE thread_id='PRRT_stranded'`).Scan(&state) != nil || state != "uncertain" {
		t.Fatal("stranded reply", state)
	}
	if f.Admin.Pool.QueryRow(`SELECT resolve_state FROM external_review_replies WHERE thread_id='PRRT_resolving'`).Scan(&resolveState) != nil || resolveState != "uncertain" {
		t.Fatal("stranded resolution", resolveState)
	}
	if created, e := f.DB.BeginExternalReviewReply(ctx, reply); e != nil || created {
		t.Fatal("swept reply sent again", created, e)
	}
	if ok, e := f.DB.BeginExternalReviewResolve(ctx, f.PublicationID, "PRRT_resolving"); e != nil || ok {
		t.Fatal("swept resolution retried", ok, e)
	}
	var blocked bool
	if f.Admin.Pool.QueryRow(`SELECT EXISTS(SELECT 1 FROM external_review_replies WHERE state='intent' OR resolve_state='intent')`).Scan(&blocked) != nil || blocked {
		t.Fatal("intent left after the sweep")
	}
}

// The write fence's publication check: live while published for the
// candidate with no merge attempt or only provably unsent ones, no longer
// live once merged, and never for another candidate.
func TestExternalReviewPublicationLiveness(t *testing.T) {
	h := newRetryHarness(t)
	ctx := context.Background()
	var candidate string
	if e := h.f.Admin.Pool.QueryRow(`SELECT candidate_id FROM publication_requests WHERE id=$1`, h.f.PublicationID).Scan(&candidate); e != nil {
		t.Fatal(e)
	}
	live := func() bool {
		ok, e := h.f.DB.ExternalReviewPublicationLive(ctx, h.f.PublicationID, candidate)
		if e != nil {
			t.Fatal(e)
		}
		return ok
	}
	if !live() {
		t.Fatal("published record not live")
	}
	if ok, e := h.f.DB.ExternalReviewPublicationLive(ctx, h.f.PublicationID, "execution-"+strings.Repeat("9", 64)); e != nil || ok {
		t.Fatal("other candidate live", ok, e)
	}
	h.stopBeforeSend(t, "gate-changed-checks")
	if !live() {
		t.Fatal("a provably unsent attempt ended liveness")
	}
	h.age(t)
	h.changing = false
	if state, e := h.r.PollOnce(ctx); e != nil || state != "merge-complete" {
		t.Fatal(state, e)
	}
	if live() {
		t.Fatal("merged publication still live")
	}
}

// Only a reply journaled as sent vouches for a comment by the publication
// login: an uncertain or still-intent reply does not.
func TestExternalReviewSentRepliesCountsOnlySent(t *testing.T) {
	f := execution.NewPublishedMergeTestFixture(t)
	ctx := context.Background()
	for thread, state := range map[string]string{"PRRT_sent": "sent", "PRRT_lost": "uncertain", "PRRT_open": ""} {
		if created, e := f.DB.BeginExternalReviewReply(ctx, store.ExternalReviewReply{PublicationID: f.PublicationID, ThreadID: thread, Kind: "not-applicable", Code: "outdated", BodySHA256: strings.Repeat("d", 64)}); e != nil || !created {
			t.Fatal(thread, created, e)
		}
		if state != "" {
			comment := ""
			if state == "sent" {
				comment = "PRRC_sent1"
			}
			if e := f.DB.FinishExternalReviewReply(ctx, f.PublicationID, thread, state, comment); e != nil {
				t.Fatal(e)
			}
		}
	}
	sent, e := f.DB.ExternalReviewSentReplies(ctx, f.PublicationID)
	if e != nil || len(sent) != 1 || len(sent["PRRT_sent"]) != 1 || sent["PRRT_sent"][0] != "PRRC_sent1" {
		t.Fatal("sent replies", sent, e)
	}
	// A sent reply must record its comment, and only a sent one may.
	if created, e := f.DB.BeginExternalReviewReply(ctx, store.ExternalReviewReply{PublicationID: f.PublicationID, ThreadID: "PRRT_more", Kind: "not-applicable", Code: "outdated", BodySHA256: strings.Repeat("d", 64)}); e != nil || !created {
		t.Fatal(created, e)
	}
	for _, c := range []struct{ state, comment string }{{"sent", ""}, {"uncertain", "PRRC_x"}, {"sent", "bad id!"}} {
		if f.DB.FinishExternalReviewReply(ctx, f.PublicationID, "PRRT_more", c.state, c.comment) == nil {
			t.Fatal("outcome accepted", c)
		}
	}
	// The table refuses a comment on a reply that is not sent.
	if _, e := f.Admin.Pool.Exec(`UPDATE external_review_replies SET comment_id='PRRC_y' WHERE thread_id='PRRT_lost'`); e == nil {
		t.Fatal("a comment ID on an uncertain reply was stored")
	}
}
