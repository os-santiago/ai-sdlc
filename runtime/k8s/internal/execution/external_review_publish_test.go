package execution_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreviewflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergeflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergewriter"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publicationflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// The published fixture (NewPublishedMergeTestFixture): head c..c, Git tree
// a..a, branch ai-sdlc/issue-3-b..b, pull request 17.
var (
	publishedHead   = strings.Repeat("c", 40)
	publishedTree   = strings.Repeat("a", 40)
	publishedBranch = "ai-sdlc/issue-3-" + strings.Repeat("b", 32)
)

// externalRound inserts one round as the database administrator. Foreign
// keys are skipped (session_replication_role) because the fixture has no
// signed child generation; CHECK and UNIQUE constraints still apply. A
// pushed round with a republication gets its child lineage and published
// republication rows (InsertRepublicationForTest).
type externalRoundRow struct {
	round                   int
	parent, state           string
	resultHead, resultTree  string
	handoff, republication  string
	deadline                time.Duration
	childCandidate, startID string
	// unboundRepublication leaves a pushed round's republication_id
	// pointing at no published request of the round's child.
	unboundRepublication bool
}

func insertExternalRound(t *testing.T, f execution.PublishedMergeTestFixture, r externalRoundRow) externalreview.Lineage {
	t.Helper()
	now := time.Now()
	if r.deadline == 0 {
		r.deadline = 30 * time.Minute
	}
	l := externalreview.Lineage{Version: externalreview.LineageVersion, PublicationID: f.PublicationID, ParentCandidateID: "execution-" + strings.Repeat("2", 64),
		Round: r.round, BaseSHA: strings.Repeat("a", 40), ParentHeadSHA: r.parent, FeedbackSHA256: authority.Digest([]byte{byte(r.round)}),
		StartedAt: now.UnixMilli(), DeadlineAt: now.Add(r.deadline).UnixMilli()}
	lineage, _ := json.Marshal(l)
	items := `[{"thread":"PRRT_bot","path":"src/main/java/A.java","text":"vacuous"}]`
	finished := "NULL"
	if r.state != "planned" {
		finished = "clock_timestamp()"
	}
	var handoff, republication any
	if r.handoff != "" {
		handoff = r.handoff
	}
	if r.republication != "" {
		republication = r.republication
	}
	tx, e := f.Admin.Pool.Begin()
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	if _, e = tx.Exec(`SET LOCAL session_replication_role = replica`); e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(`INSERT INTO external_review_rounds(id,publication_id,round,lineage,lineage_sha256,items,feedback_sha256,deadline_at,state,result_head,result_tree,handoff_id,republication_id,finished_at,created_at)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,`+finished+`,clock_timestamp()-interval '1 minute')`,
		l.ID(), f.PublicationID, r.round, lineage, authority.Digest(lineage), []byte(items), l.FeedbackSHA256, time.UnixMilli(l.DeadlineAt), r.state, r.resultHead, r.resultTree, handoff, republication); e != nil {
		t.Fatal(e)
	}
	if r.childCandidate != "" {
		if _, e = tx.Exec(`INSERT INTO external_repair_executions(child_request_id,round_id,work_item_uuid,start_candidate_id,child_allocation_id,attempt,handoff_digest,child_payload,expires_at)
 VALUES($1,$2,gen_random_uuid(),$3,gen_random_uuid(),2,repeat('d',64),'{}',clock_timestamp()+interval '20 minutes')`, r.childCandidate, l.ID(), r.startID); e != nil {
			t.Fatal(e)
		}
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	// A pushed round's republication is a real published request for the
	// round's own child, as FinishRepublication leaves it.
	if r.state == "pushed" && r.republication != "" && !r.unboundRepublication {
		n := r.republication[len(r.republication)-1]
		child, start := r.childCandidate, r.startID
		if child == "" {
			child = "execution-" + strings.Repeat(string(n), 64)
		}
		if start == "" {
			start = "execution-" + strings.Repeat("2", 64)
		}
		if id := execution.InsertRepublicationForTest(t, f.Admin, l.ID(), child, start, "published", n); id != r.republication {
			t.Fatal("republication fixture", id)
		}
	}
	return l
}

func handoffID(n byte) string { return "external-repair-command-" + strings.Repeat(string(n), 64) }

func TestExternalReviewMergeHeadFollowsOnlyThePushedChain(t *testing.T) {
	for _, scenario := range []string{"none", "planned", "pushed", "two-pushed", "wrong-parent", "pushed-after-open", "same-head", "unbound-republication", "unpublished-republication"} {
		t.Run(scenario, func(t *testing.T) {
			f := execution.NewPublishedMergeTestFixture(t)
			d, e1 := strings.Repeat("d", 40), strings.Repeat("e", 40)
			want, wantTree, refused := publishedHead, publishedTree, false
			switch scenario {
			case "planned":
				insertExternalRound(t, f, externalRoundRow{round: 1, parent: publishedHead, state: "planned"})
			case "pushed":
				insertExternalRound(t, f, externalRoundRow{round: 1, parent: publishedHead, state: "pushed", resultHead: d, resultTree: e1, handoff: handoffID('1'), republication: "publication-" + strings.Repeat("9", 64)})
				want, wantTree = d, e1
			case "two-pushed":
				insertExternalRound(t, f, externalRoundRow{round: 1, parent: publishedHead, state: "pushed", resultHead: d, resultTree: e1, handoff: handoffID('1'), republication: "publication-" + strings.Repeat("9", 64)})
				insertExternalRound(t, f, externalRoundRow{round: 2, parent: d, state: "pushed", resultHead: strings.Repeat("f", 40), resultTree: strings.Repeat("1", 40), handoff: handoffID('2'), republication: "publication-" + strings.Repeat("8", 64)})
				want, wantTree = strings.Repeat("f", 40), strings.Repeat("1", 40)
			case "wrong-parent":
				// A pushed round that does not fast-forward from the published
				// head is not a chain the merge may expect.
				insertExternalRound(t, f, externalRoundRow{round: 1, parent: strings.Repeat("7", 40), state: "pushed", resultHead: d, resultTree: e1, handoff: handoffID('1'), republication: "publication-" + strings.Repeat("9", 64)})
				refused = true
			case "pushed-after-open":
				insertExternalRound(t, f, externalRoundRow{round: 1, parent: publishedHead, state: "expired"})
				insertExternalRound(t, f, externalRoundRow{round: 2, parent: publishedHead, state: "pushed", resultHead: d, resultTree: e1, handoff: handoffID('2'), republication: "publication-" + strings.Repeat("9", 64)})
				refused = true
			case "unbound-republication":
				// A pushed round whose republication is not a published
				// request for its own child is not part of the chain.
				insertExternalRound(t, f, externalRoundRow{round: 1, parent: publishedHead, state: "pushed", resultHead: d, resultTree: e1, handoff: handoffID('1'), republication: f.PublicationID, unboundRepublication: true})
				refused = true
			case "unpublished-republication":
				l := insertExternalRound(t, f, externalRoundRow{round: 1, parent: publishedHead, state: "pushed", resultHead: d, resultTree: e1, handoff: handoffID('1'), republication: "publication-" + strings.Repeat("9", 64), unboundRepublication: true})
				execution.InsertRepublicationForTest(t, f.Admin, l.ID(), "execution-"+strings.Repeat("9", 64), "execution-"+strings.Repeat("2", 64), "failed", '9')
				refused = true
			case "same-head":
				insertExternalRound(t, f, externalRoundRow{round: 1, parent: publishedHead, state: "pushed", resultHead: publishedHead, resultTree: e1, handoff: handoffID('1'), republication: "publication-" + strings.Repeat("9", 64)})
				refused = true
			}
			head, tree, e := f.DB.ExternalReviewMergeHead(context.Background(), f.PublicationID, publishedHead, publishedTree)
			if refused {
				if e == nil {
					t.Fatal("broken chain accepted", head)
				}
			} else if e != nil || head != want || tree != wantTree {
				t.Fatal("merge head", head, tree, e)
			}
			// The merge controller expects exactly that head, and the store
			// refuses a merge request for any other.
			observed := ""
			writes := 0
			r := mergeflow.Runtime{DB: f.DB, Policy: func() (authority.Policy, intake.Config, string, error) { return f.Policy, f.Intake, f.Profile, nil }, Review: func() (publicationflow.ReviewPolicy, error) {
				return publicationflow.ReviewPolicy{Profile: f.ReviewProfile, Configuration: f.ReviewConfiguration}, nil
			}, Identity: func() (authority.Identity, error) { return f.Identity, nil }, GatePolicy: func(string) (mergegate.Policy, error) { return mergegate.PilotPolicy(), nil }}
			r.Gates = mergeGatesFunc(func(_ context.Context, e mergegate.Expected, _ mergegate.Policy) (mergegate.Observation, error) {
				observed = e.HeadSHA + "/" + e.TreeSHA
				return mergegate.Observation{Expected: e, PolicySHA256: strings.Repeat("a", 64), ChecksSHA256: strings.Repeat("b", 64), ReviewsSHA256: strings.Repeat("c", 64), Ready: true, Reasons: []string{}, ObservedAt: time.Now()}, nil
			})
			r.Writer = mergeWriterFunc(func(ctx context.Context, e mergegate.Expected, issue int, fence mergewriter.Fence) (mergewriter.Receipt, error) {
				if fence(ctx, strings.Repeat("f", 64)) != nil {
					return mergewriter.Receipt{}, errors.New("presend denied")
				}
				writes++
				if fence(ctx, strings.Repeat("f", 64)) != nil {
					return mergewriter.Receipt{}, errors.New("postsend denied")
				}
				return mergewriter.Receipt{Version: "ai-sdlc.merge-receipt/v1", CommitSHA: strings.Repeat("2", 40), HeadSHA: e.HeadSHA, BaseSHA: e.BaseSHA, TreeSHA: e.TreeSHA, PullRequest: e.PullRequest}, nil
			})
			state, e := r.PollOnce(context.Background())
			if refused {
				if e == nil || writes != 0 {
					t.Fatal("merged against a broken chain", state, writes)
				}
				return
			}
			if e != nil || state != "merge-complete" || writes != 1 || observed != want+"/"+wantTree {
				t.Fatal(state, e, writes, observed)
			}
		})
	}
}

// externalRepublication queues a publication request bound to round (as the
// signed publication handoff does) for candidate. The store reads only the
// binding; the publication flow verifies the signed chain.
func externalRepublication(t *testing.T, f execution.PublishedMergeTestFixture, roundID, candidate, n string) string {
	t.Helper()
	id := "publication-" + strings.Repeat(n, 64)
	payload, _ := json.Marshal(map[string]any{"candidateId": candidate, "externalReview": map[string]any{"roundID": roundID, "publicationID": f.PublicationID, "parentHeadSHA": publishedHead}})
	tx, e := f.Admin.Pool.Begin()
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	if _, e = tx.Exec(`SET LOCAL session_replication_role = replica`); e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(`INSERT INTO publication_requests(id,review_id,verification_id,candidate_id,repository,payload_digest,payload,receipt,expires_at)
 VALUES($1,'review-'||repeat($5,64),'verification-'||repeat($5,64),$2,'os-santiago/homedir',$3,$4,'{}',clock_timestamp()+interval '10 minutes')`, id, candidate, authority.Digest(payload), payload, n); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	return id
}

func TestExternalRepublishJournalPushesTheRoundOnce(t *testing.T) {
	f := execution.NewPublishedMergeTestFixture(t)
	ctx := context.Background()
	child, start := "execution-"+strings.Repeat("5", 64), "execution-"+strings.Repeat("2", 64)
	l := insertExternalRound(t, f, externalRoundRow{round: 1, parent: publishedHead, state: "planned", handoff: handoffID('1'), childCandidate: child, startID: start})
	// The target is the original pull request, at the published head.
	target, e := f.DB.ReadExternalRepublishTarget(ctx, l.ID(), child)
	if e != nil || target.Branch != publishedBranch || target.PullRequest != 17 || target.ParentHeadSHA != publishedHead || target.StartCandidateID != start || target.Round != 1 {
		t.Fatal("republish target", target, e)
	}
	if _, e = f.DB.ReadExternalRepublishTarget(ctx, l.ID(), "execution-"+strings.Repeat("6", 64)); e == nil {
		t.Fatal("a candidate the round did not derive was a target")
	}
	id := externalRepublication(t, f, l.ID(), child, "4")
	claim, e := f.DB.ClaimPublication(ctx, id, strings.Repeat("f", 64))
	if e != nil {
		t.Fatal(e)
	}
	commit := strings.Repeat("d", 40)
	for _, kind := range []string{"tree", "commit"} {
		effect, e := f.DB.BeginPublicationEffect(ctx, claim, kind, authority.Digest([]byte(kind)))
		if e != nil {
			t.Fatal(kind, e)
		}
		receipt := store.PublicationReceipt{Version: "ai-sdlc.publication-receipt/v1", Kind: kind, SHA: commit}
		if kind == "tree" {
			receipt.SHA = strings.Repeat("e", 40)
		}
		if f.DB.AcknowledgePublicationEffect(ctx, effect, receipt) != nil {
			t.Fatal("receipt", kind)
		}
	}
	// An external review candidate never creates a branch or pull request.
	if _, e = f.DB.BeginPublicationEffect(ctx, claim, "branch", authority.Digest([]byte("branch"))); e == nil {
		t.Fatal("a republication created a branch")
	}
	// The refused branch stopped the claim; claim again (no effect was sent).
	var state string
	if f.Admin.Pool.QueryRow(`SELECT state FROM publication_requests WHERE id=$1`, id).Scan(&state); state != "failed" {
		t.Fatal("refused effect left the request", state)
	}
	if _, e = f.Admin.Pool.Exec(`DELETE FROM publication_effects WHERE request_id=$1`, id); e != nil {
		t.Fatal(e)
	}
	if _, e = f.Admin.Pool.Exec(`UPDATE publication_requests SET state='queued',reason='',claim_token=NULL,claim_until=NULL,plan_digest=NULL,commit_time=NULL WHERE id=$1`, id); e != nil {
		t.Fatal(e)
	}
	claim, e = f.DB.ClaimPublication(ctx, id, strings.Repeat("f", 64))
	if e != nil {
		t.Fatal(e)
	}
	for _, kind := range []string{"tree", "commit", "republish"} {
		effect, e := f.DB.BeginPublicationEffect(ctx, claim, kind, authority.Digest([]byte(kind)))
		if e != nil {
			t.Fatal(kind, e)
		}
		receipt := store.PublicationReceipt{Version: "ai-sdlc.publication-receipt/v1", Kind: kind, SHA: commit}
		switch kind {
		case "tree":
			receipt.SHA = strings.Repeat("e", 40)
		case "republish":
			receipt.Branch, receipt.PullRequest = publishedBranch, 17
		}
		if f.DB.AcknowledgePublicationEffect(ctx, effect, receipt) != nil {
			t.Fatal("receipt", kind)
		}
	}
	evidence, e := f.DB.ReadPublicationEffects(ctx, claim)
	if e != nil || len(evidence) != 3 {
		t.Fatal(evidence, e)
	}
	raw, _ := json.Marshal(evidence)
	proof := map[string]any{"version": "ai-sdlc.publication-proof/v1", "publicationID": id, "planSHA256": claim.PlanDigest, "effectsSHA256": authority.Digest(raw), "commitSHA": commit, "branch": publishedBranch, "pullRequest": 17, "mergeAuthorized": false, "deploymentAuthorized": false}
	encoded, _ := json.Marshal(proof)
	// A republication is never a published record of its own.
	if f.DB.FinishPublication(ctx, claim, encoded) == nil {
		t.Fatal("a republication became a published record")
	}
	wrong := strings.Replace(string(encoded), `"pullRequest":17`, `"pullRequest":18`, 1)
	if f.DB.FinishRepublication(ctx, claim, []byte(wrong), l.ID()) == nil {
		t.Fatal("a proof naming another pull request was accepted")
	}
	if f.DB.FinishRepublication(ctx, claim, encoded, insertExternalRound(t, f, externalRoundRow{round: 2, parent: publishedHead, state: "expired"}).ID()) == nil {
		t.Fatal("another round was pushed")
	}
	if e = f.DB.FinishRepublication(ctx, claim, encoded, l.ID()); e != nil {
		t.Fatal(e)
	}
	var head, tree, republication, pushed string
	if e = f.Admin.Pool.QueryRow(`SELECT r.state,r.result_head,r.result_tree,r.republication_id FROM external_review_rounds r WHERE r.id=$1`, l.ID()).Scan(&pushed, &head, &tree, &republication); e != nil || pushed != "pushed" || head != commit || tree != strings.Repeat("e", 40) || republication != id {
		t.Fatal("pushed round", pushed, head, tree, republication, e)
	}
	if f.Admin.Pool.QueryRow(`SELECT state FROM publication_requests WHERE id=$1`, id).Scan(&state); state != "published" {
		t.Fatal("republication state", state)
	}
	var records int
	if f.Admin.Pool.QueryRow(`SELECT count(*) FROM published_records`).Scan(&records); records != 1 {
		t.Fatal("republication wrote a published record", records)
	}
	if h, tr, e := f.DB.ExternalReviewMergeHead(ctx, f.PublicationID, publishedHead, publishedTree); e != nil || h != commit || tr != strings.Repeat("e", 40) {
		t.Fatal("merge head after the push", h, tr, e)
	}
	// A pushed round is no longer a target: it is never pushed twice.
	if _, e = f.DB.ReadExternalRepublishTarget(ctx, l.ID(), child); e == nil {
		t.Fatal("a pushed round is still a target")
	}
	if start2, child2, e := f.DB.ExternalReviewRoundCandidates(ctx, l.ID()); e != nil || start2 != start || child2 != child {
		t.Fatal("round candidates", start2, child2, e)
	}
}

func TestExternalRepublishTargetRefusesStaleRounds(t *testing.T) {
	for _, scenario := range []string{"not-handed-off", "expired", "merge-sent", "earlier-round-open"} {
		t.Run(scenario, func(t *testing.T) {
			f := execution.NewPublishedMergeTestFixture(t)
			child, start := "execution-"+strings.Repeat("5", 64), "execution-"+strings.Repeat("2", 64)
			r := externalRoundRow{round: 1, parent: publishedHead, state: "planned", handoff: handoffID('1'), childCandidate: child, startID: start}
			switch scenario {
			case "not-handed-off":
				r.handoff = ""
			case "expired":
				r.deadline = time.Second
			case "earlier-round-open":
				insertExternalRound(t, f, externalRoundRow{round: 1, parent: publishedHead, state: "expired"})
				r.round = 2
			}
			l := insertExternalRound(t, f, r)
			if scenario == "expired" {
				time.Sleep(1100 * time.Millisecond)
			}
			if scenario == "merge-sent" {
				tx, e := f.Admin.Pool.Begin()
				if e != nil {
					t.Fatal(e)
				}
				if _, e = tx.Exec(`SET LOCAL session_replication_role = replica`); e != nil {
					t.Fatal(e)
				}
				if _, e = tx.Exec(`INSERT INTO merge_requests(id,publication_id,record_digest,gate_digest,authority_revision,payload_digest,payload,receipt,expires_at,gate,policy)
 VALUES('merge-'||repeat('1',64),$1,repeat('a',64),repeat('b',64),repeat('c',64),repeat('d',64),'{}','{}',clock_timestamp()+interval '1 minute','{}','{}')`, f.PublicationID); e != nil {
					t.Fatal(e)
				}
				if e = tx.Commit(); e != nil {
					t.Fatal(e)
				}
			}
			if _, e := f.DB.ReadExternalRepublishTarget(context.Background(), l.ID(), child); e == nil {
				t.Fatal("stale round was a republish target", scenario)
			}
		})
	}
}

// After a push, each item of the round whose thread is still unresolved is
// answered once: addressed and resolved when the repair changed its file,
// not-reproduced (never resolved) otherwise. Triage never answers a thread a
// round owns, even when the push made it outdated.
func TestExternalReviewAddressedRepliesAfterThePush(t *testing.T) {
	cfg := enabledPolicy()
	f, threads, forge, planner, subject := plannerFixture(t, &cfg)
	ctx := context.Background()
	result := strings.Repeat("d", 40)
	tx, e := f.Admin.Pool.Begin()
	if e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(`SET LOCAL session_replication_role = replica`); e != nil {
		t.Fatal(e)
	}
	items := []externalreview.Item{{Thread: "PRRT_bot", Path: "src/main/java/A.java", Line: 3, Text: "The assertion is vacuous."}, {Thread: "PRRT_kept", Path: "src/main/java/B.java", Text: "rename this"}}
	itemsRaw, _ := json.Marshal(items)
	digest, _ := externalreview.FeedbackDigest(items)
	now := time.Now()
	l := externalreview.Lineage{Version: externalreview.LineageVersion, PublicationID: f.PublicationID, ParentCandidateID: subject.CandidateID, Round: 1,
		BaseSHA: subject.Expected.BaseSHA, ParentHeadSHA: subject.Expected.HeadSHA, FeedbackSHA256: digest, StartedAt: now.UnixMilli(), DeadlineAt: now.Add(time.Hour).UnixMilli()}
	lineage, _ := json.Marshal(l)
	if _, e = tx.Exec(`INSERT INTO external_review_rounds(id,publication_id,round,lineage,lineage_sha256,items,feedback_sha256,deadline_at,state,result_head,result_tree,handoff_id,republication_id,finished_at)
 VALUES($1,$2,1,$3,$4,$5,$6,$7,'pushed',$8,repeat('e',40),$9,'publication-'||repeat('9',64),clock_timestamp())`, l.ID(), f.PublicationID, lineage, authority.Digest(lineage), itemsRaw, digest, time.UnixMilli(l.DeadlineAt), result, handoffID('1')); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	planner.Changes = func(_ context.Context, id string) ([]string, error) {
		if id != l.ID() {
			return nil, errors.New("wrong round")
		}
		return []string{"src/main/java/A.java"}, nil
	}
	threads.threads = []externalreview.Thread{
		{ID: "PRRT_bot", CommentID: 1, Author: "coderabbitai", Path: "src/main/java/A.java", Line: 3, Body: "The assertion is vacuous.", Outdated: true},
		{ID: "PRRT_kept", CommentID: 2, Author: "coderabbitai", Path: "src/main/java/B.java", Body: "rename this"},
	}
	out, e := planner.Step(ctx, subject)
	if e != nil || out.State != "addressed" || out.Replied != 2 || out.Resolved != 1 || out.Items != 0 || out.NotApplicable != 0 {
		t.Fatal("addressed step", out, e)
	}
	if strings.Join(forge.replies, ",") != "PRRT_bot,PRRT_kept" || strings.Join(forge.resolves, ",") != "PRRT_bot" {
		t.Fatal("forge writes", forge.replies, forge.resolves)
	}
	var kind, round, code, state, resolve string
	if e = f.Admin.Pool.QueryRow(`SELECT kind,COALESCE(round_id,''),code,state,resolve_state FROM external_review_replies WHERE thread_id='PRRT_bot'`).Scan(&kind, &round, &code, &state, &resolve); e != nil ||
		kind != "addressed" || round != l.ID() || code != "" || state != "sent" || resolve != "resolved" {
		t.Fatal("addressed journal", kind, round, code, state, resolve, e)
	}
	if e = f.Admin.Pool.QueryRow(`SELECT kind,code,resolve_state FROM external_review_replies WHERE thread_id='PRRT_kept'`).Scan(&kind, &code, &resolve); e != nil || kind != "not-applicable" || code != "not-reproduced" || resolve != "none" {
		t.Fatal("not-reproduced journal", kind, code, resolve, e)
	}
	// Nothing is answered twice.
	out, e = planner.Step(ctx, subject)
	if e != nil || len(forge.replies) != 2 || len(forge.resolves) != 1 || out.Replied != 0 {
		t.Fatal("second step wrote again", out, e, forge.replies)
	}
}

// pushedRound records round 1 of the planner fixture's publication as pushed
// with items, and makes the planner see items[0].Path as the file the repair
// changed.
func pushedRound(t *testing.T, f execution.PublishedMergeTestFixture, planner *externalreviewflow.Planner, subject externalreviewflow.Subject, items []externalreview.Item) externalreview.Lineage {
	t.Helper()
	itemsRaw, _ := json.Marshal(items)
	digest, _ := externalreview.FeedbackDigest(items)
	now := time.Now()
	l := externalreview.Lineage{Version: externalreview.LineageVersion, PublicationID: f.PublicationID, ParentCandidateID: subject.CandidateID, Round: 1,
		BaseSHA: subject.Expected.BaseSHA, ParentHeadSHA: subject.Expected.HeadSHA, FeedbackSHA256: digest, StartedAt: now.UnixMilli(), DeadlineAt: now.Add(time.Hour).UnixMilli()}
	lineage, _ := json.Marshal(l)
	tx, e := f.Admin.Pool.Begin()
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	if _, e = tx.Exec(`SET LOCAL session_replication_role = replica`); e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(`INSERT INTO external_review_rounds(id,publication_id,round,lineage,lineage_sha256,items,feedback_sha256,deadline_at,state,result_head,result_tree,handoff_id,republication_id,finished_at)
 VALUES($1,$2,1,$3,$4,$5,$6,$7,'pushed',repeat('d',40),repeat('e',40),$8,'publication-'||repeat('9',64),clock_timestamp())`, l.ID(), f.PublicationID, lineage, authority.Digest(lineage), itemsRaw, digest, time.UnixMilli(l.DeadlineAt), handoffID('1')); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	execution.InsertRepublicationForTest(t, f.Admin, l.ID(), "execution-"+strings.Repeat("9", 64), subject.CandidateID, "published", '9')
	planner.Changes = func(context.Context, string) ([]string, error) { return []string{items[0].Path}, nil }
	return l
}

// The audit scenario: a CodeRabbit thread the pushed repair addressed, in
// which a maintainer replied ("don't merge until Y"), is never answered as
// addressed nor resolved, so the merge gate keeps holding the pull request.
// The participant rule is applied on the step's read and again right before
// the reply and right before the resolution, so a reply that arrives during
// the round, or between ai-sdlc's reply and its resolution, is honored too.
// ai-sdlc's own login counts only for its journaled sent replies, by comment
// ID and unedited (in gh-cli mode it is the maintainer's account).
func TestExternalReviewAddressedNeverAnswersAThreadAPersonJoined(t *testing.T) {
	bot := externalreview.Thread{ID: "PRRT_bot", CommentID: 1, Author: "coderabbitai", Path: "src/main/java/A.java", Line: 3, Body: "The assertion is vacuous."}
	for name, c := range map[string]struct {
		authors         []string // the step's read
		joined          []string // the per-write re-read, when it differs
		joinAfterReply  bool     // the re-read changes only once ai-sdlc replied
		joinBeforeFence bool     // the change lands between the pre-check and the write fence
		editOwnReply    bool     // the account owner edits ai-sdlc's reply after it was sent
		replies         int
		resolves        int
		state, resolve  string // journal, "" for no row
	}{
		"bot only":                       {[]string{"coderabbitai"}, nil, false, false, false, 1, 1, "sent", "resolved"},
		"maintainer replied before":      {[]string{"coderabbitai", "maintainer"}, nil, false, false, false, 0, 0, "", ""},
		"step read had a person":         {[]string{"coderabbitai", "maintainer"}, []string{"coderabbitai"}, false, false, false, 0, 0, "", ""},
		"maintainer replied mid-round":   {[]string{"coderabbitai"}, []string{"coderabbitai", "maintainer"}, false, false, false, 0, 0, "", ""},
		"maintainer replied in the race": {[]string{"coderabbitai"}, []string{"coderabbitai", "maintainer"}, false, true, false, 0, 0, "uncertain", "none"},
		"maintainer replied after reply": {[]string{"coderabbitai"}, []string{"coderabbitai", "ai-sdlc-bot", "maintainer"}, true, false, false, 1, 0, "sent", "none"},
		"own login without a journal":    {[]string{"coderabbitai", "ai-sdlc-bot"}, nil, false, false, false, 0, 0, "", ""},
		"own login after its reply":      {[]string{"coderabbitai"}, []string{"coderabbitai", "ai-sdlc-bot"}, true, false, false, 1, 1, "sent", "resolved"},
		"own login twice after reply":    {[]string{"coderabbitai"}, []string{"coderabbitai", "ai-sdlc-bot", "ai-sdlc-bot"}, true, false, false, 1, 0, "sent", "none"},
		"own reply edited after reply":   {[]string{"coderabbitai"}, []string{"coderabbitai", "ai-sdlc-bot"}, true, false, true, 1, 0, "sent", "none"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := enabledPolicy()
			f, threads, forge, planner, subject := plannerFixture(t, &cfg)
			pushedRound(t, f, &planner, subject, []externalreview.Item{{Thread: bot.ID, Path: bot.Path, Line: 3, Text: "The assertion is vacuous."}})
			th := bot
			th.Comments, th.Authors = len(c.authors), c.authors
			threads.threads = []externalreview.Thread{th}
			join := func() {
				threads.joined = map[string][]string{bot.ID: c.joined}
				if c.editOwnReply {
					threads.edited = map[string]bool{bot.ID: true}
				}
			}
			switch {
			case c.joined != nil && c.joinAfterReply:
				forge.afterReply = join
			case c.joined != nil && c.joinBeforeFence:
				forge.beforeReply = join
			case c.joined != nil:
				join()
			}
			out, e := planner.Step(context.Background(), subject)
			if e != nil || len(forge.replies) != c.replies || len(forge.resolves) != c.resolves {
				t.Fatal("forge writes", out, e, forge.replies, forge.resolves)
			}
			var state, resolve string
			_ = f.Admin.Pool.QueryRow(`SELECT state,resolve_state FROM external_review_replies WHERE thread_id=$1`, bot.ID).Scan(&state, &resolve)
			if state != c.state || resolve != c.resolve {
				t.Fatal("journal", state, resolve)
			}
			if threads.participantReads == 0 && c.authors[len(c.authors)-1] == "coderabbitai" {
				t.Fatal("no per-write re-read")
			}
			// Nothing more is written on a later step.
			if _, e = planner.Step(context.Background(), subject); e != nil || len(forge.replies) != c.replies || len(forge.resolves) != c.resolves {
				t.Fatal("a later step wrote", e, forge.replies, forge.resolves)
			}
		})
	}
}

// Until items are declared and reviewed one by one, a changed file does not
// tell which of several items on it the repair fixed: two bot items on one
// file both get the addressed reply, and neither is resolved.
func TestExternalReviewAddressedLeavesSharedFileItemsUnresolved(t *testing.T) {
	cfg := enabledPolicy()
	f, threads, forge, planner, subject := plannerFixture(t, &cfg)
	path := "src/main/java/A.java"
	pushedRound(t, f, &planner, subject, []externalreview.Item{
		{Thread: "PRRT_one", Path: path, Line: 3, Text: "The assertion is vacuous."},
		{Thread: "PRRT_two", Path: path, Line: 9, Text: "This branch is never taken."},
	})
	threads.threads = []externalreview.Thread{
		{ID: "PRRT_one", CommentID: 1, Author: "coderabbitai", Path: path, Line: 3, Body: "The assertion is vacuous."},
		{ID: "PRRT_two", CommentID: 2, Author: "coderabbitai", Path: path, Line: 9, Body: "This branch is never taken."},
	}
	out, e := planner.Step(context.Background(), subject)
	if e != nil || out.Replied != 2 || out.Resolved != 0 || len(forge.replies) != 2 || len(forge.resolves) != 0 {
		t.Fatal("shared-file items", out, e, forge.replies, forge.resolves)
	}
	for _, thread := range []string{"PRRT_one", "PRRT_two"} {
		var kind, state, resolveState string
		var resolve bool
		if e = f.Admin.Pool.QueryRow(`SELECT kind,state,resolve,resolve_state FROM external_review_replies WHERE thread_id=$1`, thread).Scan(&kind, &state, &resolve, &resolveState); e != nil ||
			kind != "addressed" || state != "sent" || resolve || resolveState != "none" {
			t.Fatal("journal", thread, kind, state, resolve, resolveState, e)
		}
	}
	// A later step does not resolve them either.
	if _, e = planner.Step(context.Background(), subject); e != nil || len(forge.resolves) != 0 {
		t.Fatal("resolved later", e, forge.resolves)
	}
}
