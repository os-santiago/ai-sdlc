package execution_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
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
	if e := f.DB.FinishExternalReviewReply(ctx, f.PublicationID, "PRRT_one", "sent"); e != nil {
		t.Fatal(e)
	}
	if e := f.DB.FinishExternalReviewReply(ctx, f.PublicationID, "PRRT_one", "uncertain"); e == nil {
		t.Fatal("reply outcome recorded twice")
	}
	if ok, e := f.DB.BeginExternalReviewResolve(ctx, f.PublicationID, "PRRT_one"); e != nil || ok {
		t.Fatal("resolution of a reply that does not allow it", ok, e)
	}
	allowed := reply
	allowed.ThreadID, allowed.Resolve = "PRRT_two", true
	if created, e := f.DB.BeginExternalReviewReply(ctx, allowed); e != nil || !created {
		t.Fatal(created, e)
	}
	if e := f.DB.FinishExternalReviewReply(ctx, f.PublicationID, "PRRT_two", "sent"); e != nil {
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
	if e != nil || len(replied) != 2 || !replied["PRRT_one"] || !replied["PRRT_two"] {
		t.Fatal("replied threads", replied, e)
	}
	for name, bad := range map[string]store.ExternalReviewReply{
		"addressed without round":     {PublicationID: f.PublicationID, ThreadID: "PRRT_3", Kind: "addressed", BodySHA256: strings.Repeat("d", 64)},
		"not-applicable without code": {PublicationID: f.PublicationID, ThreadID: "PRRT_3", Kind: "not-applicable", BodySHA256: strings.Repeat("d", 64)},
		"malformed thread":            {PublicationID: f.PublicationID, ThreadID: "PRRT_x'); --", Kind: "not-applicable", Code: "outdated", BodySHA256: strings.Repeat("d", 64)},
		"unknown kind":                {PublicationID: f.PublicationID, ThreadID: "PRRT_3", Kind: "approve", Code: "outdated", BodySHA256: strings.Repeat("d", 64)},
	} {
		if _, e := f.DB.BeginExternalReviewReply(ctx, bad); e == nil {
			t.Error("reply accepted:", name)
		}
	}
	if e := f.DB.FinishExternalReviewReply(ctx, f.PublicationID, "PRRT_one", "deleted"); e == nil {
		t.Fatal("unknown outcome accepted")
	}
}
