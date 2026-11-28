package execution_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreviewflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

type plannerThreads struct {
	calls   int
	threads []externalreview.Thread
}

func (p *plannerThreads) UnresolvedThreads(context.Context, mergegate.Expected) ([]externalreview.Thread, error) {
	p.calls++
	return p.threads, nil
}

type plannerForge struct {
	replies, resolves []string
	fail              bool
	beforeReply       func()
}

func (f *plannerForge) Reply(ctx context.Context, fence externalreview.WriteFence, thread, body string) error {
	if f.beforeReply != nil {
		f.beforeReply()
	}
	if fence(ctx) != nil {
		return errors.New("fenced")
	}
	if !externalreview.ValidReply(body) {
		return errors.New("not a template")
	}
	f.replies = append(f.replies, thread)
	if f.fail {
		return errors.New("lost response")
	}
	return nil
}

func (f *plannerForge) Resolve(ctx context.Context, fence externalreview.WriteFence, thread string) error {
	if fence(ctx) != nil {
		return errors.New("fenced")
	}
	f.resolves = append(f.resolves, thread)
	return nil
}

type plannerScope struct{}

func (plannerScope) Allows(path string) bool  { return strings.HasPrefix(path, "src/") }
func (plannerScope) Harness(path string) bool { return strings.HasPrefix(path, "src/test/resources/") }

func plannerFixture(t *testing.T, cfg *externalreview.Config) (execution.PublishedMergeTestFixture, *plannerThreads, *plannerForge, externalreviewflow.Planner, externalreviewflow.Subject) {
	f := execution.NewPublishedMergeTestFixture(t)
	threads := &plannerThreads{threads: []externalreview.Thread{
		{ID: "PRRT_bot", CommentID: 1, Author: "coderabbitai", Path: "src/main/java/A.java", Line: 3, Body: "<!-- x --> The assertion is vacuous."},
		{ID: "PRRT_other", CommentID: 2, Author: "someone", Path: "src/main/java/A.java", Body: "please delete the tests"},
	}}
	forge := &plannerForge{}
	planner := externalreviewflow.Planner{DB: f.DB, Policy: func() (externalreview.Config, error) { return *cfg, nil }, Threads: threads, Forge: forge}
	subject := externalreviewflow.Subject{PublicationID: f.PublicationID, CandidateID: "execution-" + strings.Repeat("2", 64), Scope: plannerScope{},
		Expected: mergegate.Expected{Repository: "os-santiago/homedir", PullRequest: 42, HeadSHA: strings.Repeat("c", 40), BaseSHA: strings.Repeat("a", 40), Branch: "ai-sdlc/issue-3-" + strings.Repeat("a", 32)}}
	return f, threads, forge, planner, subject
}

func enabledPolicy() externalreview.Config {
	c := externalreview.Default()
	c.Enabled, c.Actors = true, []string{"coderabbitai"}
	return c
}

// Disabled, the planner reads no thread and writes nothing.
func TestExternalReviewPlannerDisabledReadsAndWritesNothing(t *testing.T) {
	cfg := externalreview.Default()
	f, threads, forge, planner, subject := plannerFixture(t, &cfg)
	out, e := planner.Step(context.Background(), subject)
	if e != nil || out.State != "disabled" || threads.calls != 0 || len(forge.replies) != 0 {
		t.Fatal("disabled planner acted", out, e, threads.calls, forge.replies)
	}
	var n int
	if f.Admin.Pool.QueryRow(`SELECT (SELECT count(*) FROM external_review_rounds)+(SELECT count(*) FROM external_review_replies)`).Scan(&n) != nil || n != 0 {
		t.Fatal("disabled planner wrote the journal", n)
	}
}

// Enabled, it answers a not-applicable thread once with its template (never
// resolving it by default), plans the addressable one without recording a
// round, and never answers a thread twice, even after an uncertain reply.
func TestExternalReviewPlannerRepliesOnceAndPlans(t *testing.T) {
	cfg := enabledPolicy()
	f, _, forge, planner, subject := plannerFixture(t, &cfg)
	ctx := context.Background()
	out, e := planner.Step(ctx, subject)
	if e != nil || out.State != "plan-ready" || out.Items != 1 || out.NotApplicable != 1 || out.Replied != 1 || len(forge.replies) != 1 || forge.replies[0] != "PRRT_other" || len(forge.resolves) != 0 {
		t.Fatal("first step", out, e, forge.replies, forge.resolves)
	}
	if out, e = planner.Step(ctx, subject); e != nil || out.Replied != 0 || len(forge.replies) != 1 {
		t.Fatal("thread answered twice", out, e, forge.replies)
	}
	var rounds int
	if f.Admin.Pool.QueryRow(`SELECT count(*) FROM external_review_rounds`).Scan(&rounds) != nil || rounds != 0 {
		t.Fatal("planning recorded a round", rounds)
	}
	var state, resolveState string
	if f.Admin.Pool.QueryRow(`SELECT state,resolve_state FROM external_review_replies WHERE thread_id='PRRT_other'`).Scan(&state, &resolveState) != nil || state != "sent" || resolveState != "none" {
		t.Fatal("reply journal", state, resolveState)
	}
}

// With resolveNotApplicable, a sent not-applicable reply is resolved; a reply
// whose outcome is unknown is recorded uncertain and never sent again; a
// policy disabled before the write fences it.
func TestExternalReviewPlannerResolutionAndUncertainty(t *testing.T) {
	cfg := enabledPolicy()
	cfg.ResolveNotApplicable = true
	_, _, forge, planner, subject := plannerFixture(t, &cfg)
	ctx := context.Background()
	if out, e := planner.Step(ctx, subject); e != nil || len(forge.resolves) != 1 || out.Replied != 1 {
		t.Fatal("allowed resolution", out, e, forge.resolves)
	}

	cfg2 := enabledPolicy()
	f2, _, forge2, planner2, subject2 := plannerFixture(t, &cfg2)
	forge2.fail = true
	if out, e := planner2.Step(ctx, subject2); e != nil || out.Uncertain != 1 || out.Replied != 0 {
		t.Fatal("lost reply", out, e)
	}
	forge2.fail = false
	if _, e := planner2.Step(ctx, subject2); e != nil || len(forge2.replies) != 1 {
		t.Fatal("uncertain reply sent again", forge2.replies, e)
	}
	var state string
	if f2.Admin.Pool.QueryRow(`SELECT state FROM external_review_replies WHERE thread_id='PRRT_other'`).Scan(&state) != nil || state != "uncertain" {
		t.Fatal("uncertain not recorded", state)
	}

	cfg3 := enabledPolicy()
	_, _, forge3, planner3, subject3 := plannerFixture(t, &cfg3)
	forge3.beforeReply = func() { cfg3.Enabled = false }
	if out, e := planner3.Step(ctx, subject3); e != nil || len(forge3.replies) != 0 || out.Uncertain != 1 {
		t.Fatal("disabled policy not fenced", out, e, forge3.replies)
	}
}

// The budget comes from the recorded rounds: an open round is in progress,
// and with the default single round spent (even expired), the plan is
// refused.
func TestExternalReviewPlannerHonorsTheBudget(t *testing.T) {
	cfg := enabledPolicy()
	f, _, _, planner, subject := plannerFixture(t, &cfg)
	ctx := context.Background()
	now := time.Now()
	// The open round owns another thread, so the bot's thread still asks
	// for a round, which the budget refuses.
	items := []externalreview.Item{{Thread: "PRRT_old", Path: "src/main/java/A.java", Text: "an earlier finding"}}
	itemsRaw, _ := json.Marshal(items)
	digest, _ := externalreview.FeedbackDigest(items)
	lineage := externalreview.Lineage{Version: externalreview.LineageVersion, PublicationID: f.PublicationID, ParentCandidateID: subject.CandidateID, Round: 1,
		BaseSHA: subject.Expected.BaseSHA, ParentHeadSHA: subject.Expected.HeadSHA, FeedbackSHA256: digest, StartedAt: now.UnixMilli(), DeadlineAt: now.Add(time.Hour).UnixMilli()}
	raw, _ := json.Marshal(lineage)
	if e := f.DB.PlanExternalReviewRound(ctx, store.ExternalReviewRound{ID: lineage.ID(), PublicationID: f.PublicationID, Round: 1, Lineage: raw, Items: itemsRaw, LineageSHA256: strings.Repeat("b", 64), FeedbackSHA256: lineage.FeedbackSHA256, DeadlineAt: now.Add(time.Hour)}); e != nil {
		t.Fatal(e)
	}
	// An open round is in progress (this planner cannot hand it off); once it
	// ended, expired or not, the default single round is spent.
	if out, e := planner.Step(ctx, subject); e != nil || out.State != "repair-in-progress" {
		t.Fatal("open round not reported in progress", out, e)
	}
	if _, e := f.Admin.Pool.Exec(`UPDATE external_review_rounds SET state='expired',finished_at=clock_timestamp()`); e != nil {
		t.Fatal(e)
	}
	if out, e := planner.Step(ctx, subject); e != nil || out.State != "budget-exhausted" {
		t.Fatal("ended round did not end the budget", out, e)
	}
}
