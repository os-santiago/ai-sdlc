package execution_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	calls, currents int
	threads         []externalreview.Thread
	moved           bool
	// joined replaces a thread's comment authors on the per-write re-read
	// (ThreadParticipants) only: a person replying after the step's read.
	joined map[string][]string
	// participantReads counts ThreadParticipants calls.
	participantReads int
	// edited marks ai-sdlc's own comments on a thread edited.
	edited map[string]bool
}

// ThreadParticipants re-reads one thread as the forge would right before a
// write: joined authors when set, otherwise the thread as listed; a thread
// no longer listed reads as resolved.
func (p *plannerThreads) ThreadParticipants(_ context.Context, _ mergegate.Expected, id string) (externalreview.Thread, bool, error) {
	p.participantReads++
	if authors, ok := p.joined[id]; ok {
		return p.comments(externalreview.Thread{ID: id, Author: authors[0], Comments: len(authors), Authors: authors}), false, nil
	}
	for _, t := range p.threads {
		if t.ID == id {
			return p.comments(t), false, nil
		}
	}
	return externalreview.Thread{}, true, nil
}

func (p *plannerThreads) UnresolvedThreads(context.Context, mergegate.Expected) ([]externalreview.Thread, error) {
	p.calls++
	out := append([]externalreview.Thread{}, p.threads...)
	for i := range out {
		out[i] = p.comments(out[i])
	}
	return out, nil
}

// comments fills a fake thread's comments as the forge reports them: one by
// its author unless Authors is set; the first comment by ai-sdlc's own login
// (ai-sdlc-bot) has the ID plannerForge.Reply returns for the thread, any
// other a fixed one of its own; edited marks that first own comment edited.
func (p *plannerThreads) comments(t externalreview.Thread) externalreview.Thread {
	if t.Authors == nil {
		t.Comments, t.Authors = 1, []string{t.Author}
	}
	t.CommentIDs, t.Edited = make([]string, len(t.Authors)), make([]bool, len(t.Authors))
	own := false
	for i, a := range t.Authors {
		t.CommentIDs[i] = fmt.Sprintf("PRRC_%s_%d", t.ID, i)
		if a == "ai-sdlc-bot" && !own {
			// Only the first comment by the login can be ai-sdlc's reply;
			// any later one is another comment, with its own ID.
			own = true
			t.CommentIDs[i], t.Edited[i] = replyComment(t.ID), p.edited[t.ID]
		}
	}
	return t
}

// replyComment is the comment ID plannerForge.Reply returns for a thread.
func replyComment(thread string) string { return "PRRC_reply_" + thread }

func (p *plannerThreads) Current(context.Context, mergegate.Expected) error {
	p.currents++
	if p.moved {
		return errors.New("moved")
	}
	return nil
}

type plannerForge struct {
	replies, resolves []string
	// bodies are the reply bodies sent, in order.
	bodies            []string
	fail, failResolve bool
	// comment, when set, replaces the comment ID a reply returns.
	comment     string
	beforeReply func()
	// afterReply runs once a reply was sent, before any resolution.
	afterReply func()
	// beforeResolve runs before a resolution's write fence.
	beforeResolve func()
}

func (f *plannerForge) Reply(ctx context.Context, fence externalreview.WriteFence, thread, body string) (string, error) {
	if f.beforeReply != nil {
		f.beforeReply()
	}
	if fence(ctx) != nil {
		return "", errors.New("fenced")
	}
	if !externalreview.ValidReply(body) {
		return "", errors.New("not a template")
	}
	f.replies = append(f.replies, thread)
	f.bodies = append(f.bodies, body)
	if f.fail {
		return "", errors.New("lost response")
	}
	if f.afterReply != nil {
		f.afterReply()
	}
	if f.comment != "" {
		return f.comment, nil
	}
	return replyComment(thread), nil
}

func (f *plannerForge) Resolve(ctx context.Context, fence externalreview.WriteFence, thread string) error {
	if f.beforeResolve != nil {
		f.beforeResolve()
	}
	if fence(ctx) != nil {
		return errors.New("fenced")
	}
	f.resolves = append(f.resolves, thread)
	if f.failResolve {
		return errors.New("lost response")
	}
	return nil
}

type plannerScope struct{}

func (plannerScope) Allows(path string) bool  { return strings.HasPrefix(path, "src/") }
func (plannerScope) Harness(path string) bool { return strings.HasPrefix(path, "src/test/resources/") }

func plannerFixture(t *testing.T, cfg *externalreview.Config) (execution.PublishedMergeTestFixture, *plannerThreads, *plannerForge, externalreviewflow.Planner, externalreviewflow.Subject) {
	f := execution.NewPublishedMergeTestFixture(t)
	// PRRT_bot is addressable; PRRT_scope (outside the scope) and
	// PRRT_stale (outdated) are not applicable from the listed reviewer;
	// PRRT_maintainer is a maintainer's thread the policy does not list.
	threads := &plannerThreads{threads: []externalreview.Thread{
		{ID: "PRRT_bot", CommentID: 1, Author: "coderabbitai", Path: "src/main/java/A.java", Line: 3, Body: "<!-- x --> The assertion is vacuous."},
		{ID: "PRRT_maintainer", CommentID: 2, Author: "maintainer", Path: "src/main/java/A.java", Body: "Do not merge: this needs a design review."},
		{ID: "PRRT_scope", CommentID: 3, Author: "coderabbitai", Path: "README.md", Body: "update the readme"},
		{ID: "PRRT_stale", CommentID: 4, Author: "coderabbitai", Path: "src/main/java/A.java", Outdated: true, Body: "old finding"},
	}}
	forge := &plannerForge{}
	planner := externalreviewflow.Planner{DB: f.DB, Policy: func() (externalreview.Config, error) { return *cfg, nil }, Threads: threads, Forge: forge, Self: "ai-sdlc-bot"}
	var candidate string
	if e := f.Admin.Pool.QueryRow(`SELECT candidate_id FROM publication_requests WHERE id=$1`, f.PublicationID).Scan(&candidate); e != nil {
		t.Fatal(e)
	}
	subject := externalreviewflow.Subject{PublicationID: f.PublicationID, CandidateID: candidate, Scope: plannerScope{},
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

func replyRow(t *testing.T, f execution.PublishedMergeTestFixture, thread string) (state, resolveState string, resolve bool) {
	t.Helper()
	if e := f.Admin.Pool.QueryRow(`SELECT state,resolve_state,resolve FROM external_review_replies WHERE thread_id=$1`, thread).Scan(&state, &resolveState, &resolve); e != nil {
		return "", "", false
	}
	return
}

// Enabled, it answers each not-applicable thread of the listed reviewer once
// with its template (never resolving by default), never answers the
// maintainer's thread, plans the addressable one without recording a round,
// and never answers a thread twice.
func TestExternalReviewPlannerRepliesOnceAndPlans(t *testing.T) {
	cfg := enabledPolicy()
	f, _, forge, planner, subject := plannerFixture(t, &cfg)
	ctx := context.Background()
	out, e := planner.Step(ctx, subject)
	if e != nil || out.State != "plan-ready" || out.Items != 1 || out.NotApplicable != 3 || out.Replied != 2 || strings.Join(forge.replies, ",") != "PRRT_scope,PRRT_stale" || len(forge.resolves) != 0 {
		t.Fatal("first step", out, e, forge.replies, forge.resolves)
	}
	if out, e = planner.Step(ctx, subject); e != nil || out.Replied != 0 || len(forge.replies) != 2 {
		t.Fatal("thread answered twice", out, e, forge.replies)
	}
	var rounds int
	if f.Admin.Pool.QueryRow(`SELECT count(*) FROM external_review_rounds`).Scan(&rounds) != nil || rounds != 0 {
		t.Fatal("planning recorded a round", rounds)
	}
	if state, resolveState, _ := replyRow(t, f, "PRRT_scope"); state != "sent" || resolveState != "none" {
		t.Fatal("reply journal", state, resolveState)
	}
	if state, _, _ := replyRow(t, f, "PRRT_maintainer"); state != "" {
		t.Fatal("maintainer thread journaled", state)
	}
}

// A maintainer's "do not merge" thread stays unanswered and unresolved with
// resolveNotApplicable on, in every step; so do an out-of-scope thread (a
// person must decide) and every thread of a non-listed author whatever its
// state. Only the listed reviewer's outdated thread is resolved.
func TestExternalReviewPlannerNeverResolvesHumanThreads(t *testing.T) {
	cfg := enabledPolicy()
	cfg.ResolveNotApplicable = true
	f, threads, forge, planner, subject := plannerFixture(t, &cfg)
	threads.threads = append(threads.threads,
		externalreview.Thread{ID: "PRRT_maintainer_stale", CommentID: 5, Author: "maintainer", Path: "src/main/java/A.java", Outdated: true, Body: "still do not merge"},
		externalreview.Thread{ID: "PRRT_maintainer_scope", CommentID: 6, Author: "maintainer", Path: "README.md", Body: "do not merge"})
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, e := planner.Step(ctx, subject); e != nil {
			t.Fatal(e)
		}
	}
	if strings.Join(forge.resolves, ",") != "PRRT_stale" || strings.Join(forge.replies, ",") != "PRRT_scope,PRRT_stale" {
		t.Fatal("writes", forge.replies, forge.resolves)
	}
	for _, thread := range []string{"PRRT_maintainer", "PRRT_maintainer_stale", "PRRT_maintainer_scope"} {
		if state, _, _ := replyRow(t, f, thread); state != "" {
			t.Fatal("maintainer thread journaled", thread, state)
		}
	}
	if _, resolveState, resolve := replyRow(t, f, "PRRT_scope"); resolve || resolveState != "none" {
		t.Fatal("out-of-scope thread resolvable", resolve, resolveState)
	}
	if _, resolveState, resolve := replyRow(t, f, "PRRT_stale"); !resolve || resolveState != "resolved" {
		t.Fatal("outdated thread", resolve, resolveState)
	}
}

// A reply whose outcome is unknown is recorded uncertain and never sent
// again; a policy disabled, an actor list changed, a publication no longer
// live or a moved head before the write fences it.
func TestExternalReviewPlannerUncertaintyAndFence(t *testing.T) {
	ctx := context.Background()
	cfg := enabledPolicy()
	f, _, forge, planner, subject := plannerFixture(t, &cfg)
	forge.fail = true
	if out, e := planner.Step(ctx, subject); e != nil || out.Uncertain != 2 || out.Replied != 0 {
		t.Fatal("lost reply", out, e)
	}
	forge.fail = false
	if _, e := planner.Step(ctx, subject); e != nil || len(forge.replies) != 2 {
		t.Fatal("uncertain reply sent again", forge.replies, e)
	}
	if state, _, _ := replyRow(t, f, "PRRT_scope"); state != "uncertain" {
		t.Fatal("uncertain not recorded", state)
	}

	for name, change := range map[string]func(*externalreview.Config, *plannerThreads, *externalreviewflow.Subject){
		"disabled": func(c *externalreview.Config, _ *plannerThreads, _ *externalreviewflow.Subject) { c.Enabled = false },
		"resolve flag": func(c *externalreview.Config, _ *plannerThreads, _ *externalreviewflow.Subject) {
			c.ResolveNotApplicable = true
		},
		"actors": func(c *externalreview.Config, _ *plannerThreads, _ *externalreviewflow.Subject) {
			c.Actors = []string{"coderabbitai", "other"}
		},
		"thread bound": func(c *externalreview.Config, _ *plannerThreads, _ *externalreviewflow.Subject) { c.MaxThreads = 4 },
		"moved head":   func(_ *externalreview.Config, p *plannerThreads, _ *externalreviewflow.Subject) { p.moved = true },
	} {
		cfg := enabledPolicy()
		_, threads, forge, planner, subject := plannerFixture(t, &cfg)
		forge.beforeReply = func() { change(&cfg, threads, &subject) }
		planner.Step(ctx, subject)
		if len(forge.replies) != 0 {
			t.Errorf("%s not fenced: %v", name, forge.replies)
		}
	}

	// A subject whose candidate is not the publication's is not live.
	cfg2 := enabledPolicy()
	_, _, forge2, planner2, subject2 := plannerFixture(t, &cfg2)
	subject2.CandidateID = "execution-" + strings.Repeat("9", 64)
	planner2.Step(ctx, subject2)
	if len(forge2.replies) != 0 {
		t.Fatal("other candidate not fenced", forge2.replies)
	}
}

// Resolution follows the policy over time: a thread answered while
// resolution was off is resolved once it is turned on; a resolution whose
// outcome is lost is uncertain and never retried; a resolution that failed
// to begin is retried by the next step; a stranded intent is swept.
func TestExternalReviewPlannerResolutionLifecycle(t *testing.T) {
	ctx := context.Background()
	cfg := enabledPolicy()
	f, _, forge, planner, subject := plannerFixture(t, &cfg)
	if _, e := planner.Step(ctx, subject); e != nil || len(forge.resolves) != 0 {
		t.Fatal("resolved while off", forge.resolves, e)
	}
	cfg.ResolveNotApplicable = true
	if _, e := planner.Step(ctx, subject); e != nil || strings.Join(forge.resolves, ",") != "PRRT_stale" || len(forge.replies) != 2 {
		t.Fatal("earlier answer not resolved", forge.resolves, forge.replies, e)
	}
	if _, resolveState, _ := replyRow(t, f, "PRRT_stale"); resolveState != "resolved" {
		t.Fatal("resolution not recorded", resolveState)
	}

	cfg2 := enabledPolicy()
	cfg2.ResolveNotApplicable = true
	f2, _, forge2, planner2, subject2 := plannerFixture(t, &cfg2)
	forge2.failResolve = true
	planner2.Step(ctx, subject2)
	forge2.failResolve = false
	planner2.Step(ctx, subject2)
	if len(forge2.resolves) != 1 {
		t.Fatal("uncertain resolution retried", forge2.resolves)
	}
	if _, resolveState, _ := replyRow(t, f2, "PRRT_stale"); resolveState != "uncertain" {
		t.Fatal("uncertain resolution", resolveState)
	}

	// The resolution intent cannot begin (the release manager lacks the
	// resolution columns for one step): the step fails after the reply, and
	// the next step, which does not reply again, resolves.
	cfg3 := enabledPolicy()
	cfg3.ResolveNotApplicable = true
	f3, _, forge3, planner3, subject3 := plannerFixture(t, &cfg3)
	if _, e := f3.Admin.Pool.Exec(`REVOKE UPDATE ON external_review_replies FROM aisdlc_release_manager; GRANT UPDATE(state,comment_id,finished_at) ON external_review_replies TO aisdlc_release_manager`); e != nil {
		t.Fatal(e)
	}
	if _, e := planner3.Step(ctx, subject3); e == nil || len(forge3.resolves) != 0 {
		t.Fatal("resolution began without the grant", e, forge3.resolves)
	}
	if state, resolveState, _ := replyRow(t, f3, "PRRT_stale"); state != "sent" || resolveState != "none" {
		t.Fatal("failed begin changed the row", state, resolveState)
	}
	if _, e := f3.Admin.Pool.Exec(`GRANT UPDATE(state,resolve,resolve_state,resolve_started_at,finished_at) ON external_review_replies TO aisdlc_release_manager`); e != nil {
		t.Fatal(e)
	}
	replies := len(forge3.replies)
	if _, e := planner3.Step(ctx, subject3); e != nil || strings.Join(forge3.resolves, ",") != "PRRT_stale" || len(forge3.replies) != replies {
		t.Fatal("failed resolution not retried", forge3.resolves, forge3.replies, e)
	}
}

// The per-step write bound: with MaxThreads 1, one thread is answered per
// step and the next waits for the next step.
func TestExternalReviewPlannerBoundsWritesPerStep(t *testing.T) {
	cfg := enabledPolicy()
	cfg.MaxThreads = 1
	_, _, forge, planner, subject := plannerFixture(t, &cfg)
	ctx := context.Background()
	if out, e := planner.Step(ctx, subject); e != nil || len(forge.replies) != 1 || out.Replied != 1 {
		t.Fatal("first step", out, e, forge.replies)
	}
	if _, e := planner.Step(ctx, subject); e != nil || len(forge.replies) != 2 {
		t.Fatal("second step", e, forge.replies)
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

// After a pushed round moved the head from the published A to B, the next
// round is anchored at A (the chain root) and parented at B: with a second
// round allowed it is plan-ready at head B, and refused at any other head.
func TestExternalReviewPlannerAuthorizesTheNextRoundAfterAPush(t *testing.T) {
	cfg := enabledPolicy()
	cfg.MaxRounds = 2
	f, threads, _, planner, subject := plannerFixture(t, &cfg)
	ctx := context.Background()
	published, pushed := subject.Expected.HeadSHA, strings.Repeat("d", 40)
	now := time.Now()
	// Round 1 addressed an earlier thread, which is resolved now.
	items := []externalreview.Item{{Thread: "PRRT_old", Path: "src/main/java/A.java", Text: "an earlier finding"}}
	itemsRaw, _ := json.Marshal(items)
	digest, _ := externalreview.FeedbackDigest(items)
	lineage := externalreview.Lineage{Version: externalreview.LineageVersion, PublicationID: f.PublicationID, ParentCandidateID: subject.CandidateID, Round: 1,
		BaseSHA: subject.Expected.BaseSHA, ParentHeadSHA: published, FeedbackSHA256: digest, StartedAt: now.UnixMilli(), DeadlineAt: now.Add(time.Hour).UnixMilli()}
	raw, _ := json.Marshal(lineage)
	if e := f.DB.PlanExternalReviewRound(ctx, store.ExternalReviewRound{ID: lineage.ID(), PublicationID: f.PublicationID, Round: 1, Lineage: raw, Items: itemsRaw, LineageSHA256: strings.Repeat("b", 64), FeedbackSHA256: lineage.FeedbackSHA256, DeadlineAt: now.Add(time.Hour)}); e != nil {
		t.Fatal(e)
	}
	// Fixture-only: the rows the republish stage leaves for a push (the
	// round's child and its published republication).
	republication := execution.InsertRepublicationForTest(t, f.Admin, lineage.ID(), "execution-"+strings.Repeat("9", 64), subject.CandidateID, "published", '9')
	if _, e := f.Admin.Pool.Exec(`UPDATE external_review_rounds SET state='pushed',result_head=$1,result_tree=repeat('e',40),handoff_id='external-repair-command-'||repeat('1',64),republication_id=$2,finished_at=clock_timestamp()`, pushed, republication); e != nil {
		t.Fatal(e)
	}
	threads.threads = threads.threads[:1]
	subject.Expected.HeadSHA = pushed
	if out, e := planner.Step(ctx, subject); e != nil || out.State != "plan-ready" {
		t.Fatal("next round after a push", out, e)
	}
	subject.Expected.HeadSHA = strings.Repeat("9", 40)
	if out, e := planner.Step(ctx, subject); e != nil || out.State != "lineage-refused" {
		t.Fatal("round at a head off the chain", out, e)
	}
}

// The re-audit scenario: a listed reviewer's thread in which a maintainer
// replied ("still wrong, don't merge") and that then became outdated is
// never answered or resolved, with resolveNotApplicable on. A thread
// answered while it was the reviewer's alone, which a maintainer joins
// before resolution is turned on, is not resolved either. Replies by
// ai-sdlc itself do not make a thread a person's.
func TestExternalReviewPlannerNeverResolvesAThreadAPersonJoined(t *testing.T) {
	cfg := enabledPolicy()
	cfg.ResolveNotApplicable = true
	f, threads, forge, planner, subject := plannerFixture(t, &cfg)
	ctx := context.Background()
	threads.threads = []externalreview.Thread{
		{ID: "PRRT_joined", CommentID: 10, Author: "coderabbitai", Path: "src/main/java/A.java", Outdated: true, Body: "vacuous assertion",
			Comments: 2, Authors: []string{"coderabbitai", "maintainer"}},
		{ID: "PRRT_ours", CommentID: 11, Author: "coderabbitai", Path: "src/main/java/A.java", Outdated: true, Body: "old finding",
			Comments: 2, Authors: []string{"coderabbitai", "coderabbitai"}},
	}
	for i := 0; i < 2; i++ {
		if _, e := planner.Step(ctx, subject); e != nil {
			t.Fatal(e)
		}
	}
	if strings.Join(forge.replies, ",") != "PRRT_ours" || strings.Join(forge.resolves, ",") != "PRRT_ours" {
		t.Fatal("writes", forge.replies, forge.resolves)
	}
	if state, _, _ := replyRow(t, f, "PRRT_joined"); state != "" {
		t.Fatal("joined thread journaled", state)
	}

	cfg2 := enabledPolicy()
	f2, threads2, forge2, planner2, subject2 := plannerFixture(t, &cfg2)
	threads2.threads = []externalreview.Thread{{ID: "PRRT_stale", CommentID: 4, Author: "coderabbitai", Path: "src/main/java/A.java", Outdated: true, Body: "old finding"}}
	if _, e := planner2.Step(ctx, subject2); e != nil || strings.Join(forge2.replies, ",") != "PRRT_stale" {
		t.Fatal("first answer", forge2.replies, e)
	}
	threads2.threads[0].Comments, threads2.threads[0].Authors = 3, []string{"coderabbitai", "ai-sdlc-bot", "maintainer"}
	cfg2.ResolveNotApplicable = true
	for i := 0; i < 2; i++ {
		if _, e := planner2.Step(ctx, subject2); e != nil {
			t.Fatal(e)
		}
	}
	if len(forge2.resolves) != 0 || len(forge2.replies) != 1 {
		t.Fatal("thread a maintainer joined was resolved", forge2.resolves, forge2.replies)
	}
	if _, resolveState, resolve := replyRow(t, f2, "PRRT_stale"); resolve || resolveState != "none" {
		t.Fatal("resolution intent recorded", resolve, resolveState)
	}
}

// The final re-verification scenario: the publication login is the
// installing maintainer's own account (gh-cli mode). ai-sdlc answers an
// outdated reviewer thread while resolution is off; the maintainer then
// replies "still wrong, don't merge" from that same account, and resolution
// is turned on. The thread now has two comments by the publication login
// but only one journaled reply, so it is a person's: never resolved. With
// only ai-sdlc's own journaled reply, it is resolved; a comment by the
// publication login before ai-sdlc ever replied also makes it a person's.
func TestExternalReviewPlannerDoesNotTrustThePublicationLogin(t *testing.T) {
	ctx := context.Background()
	stale := externalreview.Thread{ID: "PRRT_stale", CommentID: 4, Author: "coderabbitai", Path: "src/main/java/A.java", Outdated: true, Body: "old finding"}

	cfg := enabledPolicy()
	f, threads, forge, planner, subject := plannerFixture(t, &cfg)
	threads.threads = []externalreview.Thread{stale}
	if _, e := planner.Step(ctx, subject); e != nil || strings.Join(forge.replies, ",") != "PRRT_stale" {
		t.Fatal("first answer", forge.replies, e)
	}
	threads.threads[0].Comments, threads.threads[0].Authors = 3, []string{"coderabbitai", "ai-sdlc-bot", "ai-sdlc-bot"}
	cfg.ResolveNotApplicable = true
	for i := 0; i < 2; i++ {
		if _, e := planner.Step(ctx, subject); e != nil {
			t.Fatal(e)
		}
	}
	if len(forge.resolves) != 0 || len(forge.replies) != 1 {
		t.Fatal("operator's own reply trusted as ai-sdlc's", forge.resolves, forge.replies)
	}
	if _, resolveState, resolve := replyRow(t, f, "PRRT_stale"); resolve || resolveState != "none" {
		t.Fatal("resolution intent recorded", resolve, resolveState)
	}

	cfg2 := enabledPolicy()
	_, threads2, forge2, planner2, subject2 := plannerFixture(t, &cfg2)
	threads2.threads = []externalreview.Thread{stale}
	if _, e := planner2.Step(ctx, subject2); e != nil {
		t.Fatal(e)
	}
	threads2.threads[0].Comments, threads2.threads[0].Authors = 2, []string{"coderabbitai", "ai-sdlc-bot"}
	cfg2.ResolveNotApplicable = true
	if _, e := planner2.Step(ctx, subject2); e != nil || strings.Join(forge2.resolves, ",") != "PRRT_stale" {
		t.Fatal("ai-sdlc's own journaled reply not accepted", forge2.resolves, e)
	}

	cfg3 := enabledPolicy()
	cfg3.ResolveNotApplicable = true
	_, threads3, forge3, planner3, subject3 := plannerFixture(t, &cfg3)
	early := stale
	early.Comments, early.Authors = 2, []string{"coderabbitai", "ai-sdlc-bot"}
	threads3.threads = []externalreview.Thread{early}
	if _, e := planner3.Step(ctx, subject3); e != nil || len(forge3.replies) != 0 || len(forge3.resolves) != 0 {
		t.Fatal("publication login comment before any reply trusted", forge3.replies, forge3.resolves, e)
	}
}

// A person who replies between the step's read and a not-applicable reply,
// or between that reply and its resolution, prevents the write: the write
// fence re-reads the thread. A reply whose answer names no well-formed
// comment is uncertain, so it vouches for nothing and is never resolved.
func TestExternalReviewPlannerRereadsTheThreadBeforeEachWrite(t *testing.T) {
	ctx := context.Background()
	stale := externalreview.Thread{ID: "PRRT_stale", CommentID: 4, Author: "coderabbitai", Path: "src/main/java/A.java", Outdated: true, Body: "old finding"}
	joined := map[string][]string{"PRRT_stale": {"coderabbitai", "maintainer"}}
	for name, c := range map[string]struct {
		before, after   bool
		comment         string
		replies         int
		state, resolved string
	}{
		"joined before the reply": {true, false, "", 0, "uncertain", "none"},
		"joined after the reply":  {false, true, "", 1, "sent", "uncertain"},
		"malformed comment ID":    {false, false, "bad id!", 1, "uncertain", "none"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := enabledPolicy()
			cfg.ResolveNotApplicable = true
			f, threads, forge, planner, subject := plannerFixture(t, &cfg)
			threads.threads = []externalreview.Thread{stale}
			forge.comment = c.comment
			if c.before {
				forge.beforeReply = func() { threads.joined = joined }
			}
			if c.after {
				forge.afterReply = func() { threads.joined = joined }
			}
			if _, e := planner.Step(ctx, subject); e != nil || len(forge.replies) != c.replies || len(forge.resolves) != 0 {
				t.Fatal("writes", e, forge.replies, forge.resolves)
			}
			if state, resolveState, _ := replyRow(t, f, "PRRT_stale"); state != c.state || resolveState != c.resolved {
				t.Fatal("journal", state, resolveState)
			}
		})
	}
}
