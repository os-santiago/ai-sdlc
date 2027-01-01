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
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publicationflow"
)

const itemChild = "execution-" + "8888888888888888888888888888888888888888888888888888888888888888"

// roundItemReview is the per-item section a review of items records.
func roundItemReview(t *testing.T, items []externalreview.Item, addressed, approved []string) *externalreview.ItemReview {
	t.Helper()
	digest, e := externalreview.FeedbackDigest(items)
	if e != nil {
		t.Fatal(e)
	}
	return &externalreview.ItemReview{FeedbackSHA256: digest, Addressed: addressed, Approved: approved}
}

// insertRoundReview records the evidence of a pushed round l: its child
// execution, the child's passed independent review with the per-item section
// review (none when nil), and the published republication whose command
// binds the child, the round and the review proof's digest. mutate may
// change the command and the proof before they are stored.
func insertRoundReview(t *testing.T, f execution.PublishedMergeTestFixture, l externalreview.Lineage, republication string, review *externalreview.ItemReview, mutate func(command, proof map[string]any)) {
	t.Helper()
	proof := map[string]any{"version": "ai-sdlc.independent-review-proof/v1", "reviewID": "review-" + strings.Repeat("8", 64), "candidateID": itemChild, "verdict": "approve",
		"sourceUnchanged": true, "publicationAuthorized": false}
	if review != nil {
		proof["externalReview"] = review
	}
	command := map[string]any{"version": "ai-sdlc.publication-command/v1", "candidateId": itemChild,
		"externalReview": map[string]any{"roundID": l.ID(), "feedbackSHA256": l.FeedbackSHA256}}
	if mutate != nil {
		mutate(command, proof)
	}
	proofRaw, _ := json.Marshal(proof)
	if _, ok := command["independentReviewSHA256"]; !ok {
		command["independentReviewSHA256"] = authority.Digest(proofRaw)
	}
	payload, _ := json.Marshal(command)
	tx, e := f.Admin.Pool.Begin()
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	if _, e = tx.Exec(`SET LOCAL session_replication_role = replica`); e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(`INSERT INTO external_repair_executions(child_request_id,round_id,work_item_uuid,start_candidate_id,child_allocation_id,attempt,handoff_digest,child_payload,expires_at)
 VALUES($1,$2,gen_random_uuid(),$3,gen_random_uuid(),2,repeat('d',64),'{}',clock_timestamp()+interval '20 minutes')`, itemChild, l.ID(), l.ParentCandidateID); e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(`INSERT INTO review_runs(id,verification_id,candidate_id,work_item_uuid,behavior_digest,profile_digest,configuration_digest,assignment_digest,expires_at,state,claim_token,claim_until,cleanup_state,proof)
 VALUES('review-'||repeat('8',64),'verification-'||repeat('8',64),$1,gen_random_uuid(),repeat('a',64),repeat('b',64),repeat('c',64),repeat('d',64),clock_timestamp()+interval '10 minutes','passed',gen_random_uuid(),clock_timestamp()+interval '1 minute','complete',$2)`, itemChild, proofRaw); e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(`INSERT INTO publication_requests(id,review_id,verification_id,candidate_id,repository,payload_digest,payload,receipt,expires_at,state,reason,claim_token,claim_until,plan_digest,commit_time,proof)
 VALUES($1,'review-'||repeat('8',64),'verification-'||repeat('8',64),$2,'os-santiago/homedir',$3,$4,'{}',clock_timestamp()+interval '10 minutes','published','',gen_random_uuid(),
 clock_timestamp()+interval '1 minute',repeat('f',64),date_trunc('second',clock_timestamp()),'{}'::bytea)`, republication, itemChild, authority.Digest(payload), payload); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
}

// insertPushedItemsRound records round 1 of the planner fixture's
// publication as pushed with items, its republication being
// publication-999...; the caller records the evidence (insertRoundReview).
func insertPushedItemsRound(t *testing.T, f execution.PublishedMergeTestFixture, subject externalreviewflow.Subject, items []externalreview.Item) externalreview.Lineage {
	t.Helper()
	itemsRaw, _ := json.Marshal(items)
	digest, e := externalreview.FeedbackDigest(items)
	if e != nil {
		t.Fatal(e)
	}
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
	return l
}

// Two items of a round share a file. The resolution follows the item, not
// the file: only an item both declared by the generator and approved by the
// independent review is answered as addressed and resolved; every other item
// of the round gets the not-reproduced template and stays unresolved, whether
// or not the generator declared it. The shared-file guard is gone: an
// approved item is resolved although another item shares its file.
func TestExternalReviewResolvesOnlyDeclaredAndApprovedItems(t *testing.T) {
	const path = "src/main/java/A.java"
	items := []externalreview.Item{{Thread: "PRRT_fixed", Path: path, Line: 3, Text: "The assertion is vacuous."}, {Thread: "PRRT_other", Path: path, Line: 9, Text: "Rename this."}}
	for name, c := range map[string]struct {
		addressed, approved []string
		legacy              bool // a proof without a per-item section
		resolved            string
		notReproduced       string
		untouched           bool // the repair changed no file of the items
	}{
		"both declared, one approved":     {[]string{"PRRT_fixed", "PRRT_other"}, []string{"PRRT_fixed"}, false, "PRRT_fixed", "PRRT_other", false},
		"one declared and approved":       {[]string{"PRRT_fixed"}, []string{"PRRT_fixed"}, false, "PRRT_fixed", "PRRT_other", false},
		"both declared and approved":      {[]string{"PRRT_fixed", "PRRT_other"}, []string{"PRRT_fixed", "PRRT_other"}, false, "PRRT_fixed,PRRT_other", "", false},
		"declared, none approved":         {[]string{"PRRT_fixed", "PRRT_other"}, []string{}, false, "", "PRRT_fixed,PRRT_other", false},
		"nothing declared":                {[]string{}, []string{}, false, "", "PRRT_fixed,PRRT_other", false},
		"proof without a per-item review": {nil, nil, true, "", "PRRT_fixed,PRRT_other", false},
		"approved but file untouched":     {[]string{"PRRT_fixed"}, []string{"PRRT_fixed"}, false, "", "PRRT_fixed,PRRT_other", true},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := enabledPolicy()
			f, threads, forge, planner, subject := plannerFixture(t, &cfg)
			l := insertPushedItemsRound(t, f, subject, items)
			var review *externalreview.ItemReview
			if !c.legacy {
				review = roundItemReview(t, items, c.addressed, c.approved)
			}
			insertRoundReview(t, f, l, "publication-"+strings.Repeat("9", 64), review, nil)
			changed := []string{path}
			if c.untouched {
				changed = []string{"src/main/java/Other.java"}
			}
			planner.Changes = func(_ context.Context, id string) ([]string, error) {
				if id != l.ID() {
					return nil, errors.New("wrong round")
				}
				return changed, nil
			}
			threads.threads = []externalreview.Thread{
				{ID: "PRRT_fixed", CommentID: 1, Author: "coderabbitai", Path: path, Line: 3, Body: "The assertion is vacuous."},
				{ID: "PRRT_other", CommentID: 2, Author: "coderabbitai", Path: path, Line: 9, Body: "Rename this."},
			}
			out, e := planner.Step(context.Background(), subject)
			if e != nil || out.State != "addressed" || out.Replied != 2 || strings.Join(forge.replies, ",") != "PRRT_fixed,PRRT_other" || strings.Join(forge.resolves, ",") != c.resolved {
				t.Fatal("step", out, e, forge.replies, forge.resolves)
			}
			for _, thread := range []string{"PRRT_fixed", "PRRT_other"} {
				var kind, code, resolve string
				if e := f.Admin.Pool.QueryRow(`SELECT kind,code,resolve_state FROM external_review_replies WHERE thread_id=$1`, thread).Scan(&kind, &code, &resolve); e != nil {
					t.Fatal(thread, e)
				}
				wantResolved := strings.Contains(c.resolved, thread)
				if wantResolved && (kind != "addressed" || code != "" || resolve != "resolved") {
					t.Fatal("approved item", thread, kind, code, resolve)
				}
				if !wantResolved && (kind != "not-applicable" || code != externalreview.CodeNotReproduced || resolve != "none") {
					t.Fatal("unapproved item", thread, kind, code, resolve)
				}
			}
			// Every body is a template: no ID, path or text of the review.
			for _, body := range forge.bodies {
				if !externalreview.ValidReply(body) || strings.Contains(body, "PRRT_") || strings.Contains(body, path) {
					t.Fatal("reply is not a template", body)
				}
			}
		})
	}
}

// The evidence of a pushed round is bound end to end: the republication
// command names the round's own child, the round and its items, and the
// review digest of the proof read; the proof approves that child and its
// per-item section reviews exactly the round's items. Any break stops the
// step before any forge write; nothing is answered from evidence that does
// not bind.
func TestExternalReviewRoundEvidenceMustBind(t *testing.T) {
	items := []externalreview.Item{{Thread: "PRRT_fixed", Path: "src/main/java/A.java", Line: 3, Text: "The assertion is vacuous."}}
	other := []externalreview.Item{{Thread: "PRRT_elsewhere", Path: "src/main/java/A.java", Line: 3, Text: "The assertion is vacuous."}}
	for name, mutate := range map[string]func(t *testing.T, command, proof map[string]any){
		"review digest": func(_ *testing.T, command, _ map[string]any) {
			command["independentReviewSHA256"] = strings.Repeat("0", 64)
		},
		"another child": func(_ *testing.T, command, _ map[string]any) {
			command["candidateId"] = "execution-" + strings.Repeat("7", 64)
		},
		"another round": func(_ *testing.T, command, _ map[string]any) {
			command["externalReview"].(map[string]any)["roundID"] = "external-repair-" + strings.Repeat("7", 64)
		},
		"other round items": func(_ *testing.T, command, _ map[string]any) {
			command["externalReview"].(map[string]any)["feedbackSHA256"] = strings.Repeat("7", 64)
		},
		"no reference": func(_ *testing.T, command, _ map[string]any) { delete(command, "externalReview") },
		"proof of another": func(_ *testing.T, _, proof map[string]any) {
			proof["candidateID"] = "execution-" + strings.Repeat("7", 64)
		},
		"rejected":           func(_ *testing.T, _, proof map[string]any) { proof["verdict"] = "request_changes" },
		"other proof format": func(_ *testing.T, _, proof map[string]any) { proof["version"] = "ai-sdlc.independent-review-proof/v2" },
		"other items": func(t *testing.T, _, proof map[string]any) {
			proof["externalReview"] = roundItemReview(t, other, []string{"PRRT_elsewhere"}, []string{"PRRT_elsewhere"})
		},
		"approved, not declared": func(t *testing.T, _, proof map[string]any) {
			proof["externalReview"] = roundItemReview(t, items, []string{}, []string{"PRRT_fixed"})
		},
		"unknown declared ID": func(t *testing.T, _, proof map[string]any) {
			proof["externalReview"] = roundItemReview(t, items, []string{"PRRT_fixed", "PRRT_unknown"}, []string{"PRRT_fixed"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := enabledPolicy()
			f, threads, forge, planner, subject := plannerFixture(t, &cfg)
			l := insertPushedItemsRound(t, f, subject, items)
			insertRoundReview(t, f, l, "publication-"+strings.Repeat("9", 64), roundItemReview(t, items, []string{"PRRT_fixed"}, []string{"PRRT_fixed"}),
				func(command, proof map[string]any) { mutate(t, command, proof) })
			planner.Changes = func(context.Context, string) ([]string, error) { return []string{"src/main/java/A.java"}, nil }
			threads.threads = []externalreview.Thread{{ID: "PRRT_fixed", CommentID: 1, Author: "coderabbitai", Path: "src/main/java/A.java", Line: 3, Body: "The assertion is vacuous."}}
			if out, e := planner.Step(context.Background(), subject); e == nil || len(forge.replies) != 0 || len(forge.resolves) != 0 {
				t.Fatal("unbound evidence answered", out, e, forge.replies, forge.resolves)
			}
			var n int
			if f.Admin.Pool.QueryRow(`SELECT count(*) FROM external_review_replies`).Scan(&n); n != 0 {
				t.Fatal("unbound evidence journaled a reply", n)
			}
		})
	}
	// The review read must be the passed review of the round's own child.
	for name, statement := range map[string]string{
		"review not passed":           `UPDATE review_runs SET state='failed',reason='uncertain',proof=NULL WHERE id='review-'||repeat('8',64)`,
		"review of another candidate": `UPDATE review_runs SET candidate_id='execution-'||repeat('6',64) WHERE id='review-'||repeat('8',64)`,
	} {
		t.Run(name, func(t *testing.T) {
			cfg := enabledPolicy()
			f, threads, forge, planner, subject := plannerFixture(t, &cfg)
			l := insertPushedItemsRound(t, f, subject, items)
			insertRoundReview(t, f, l, "publication-"+strings.Repeat("9", 64), roundItemReview(t, items, []string{"PRRT_fixed"}, []string{"PRRT_fixed"}), nil)
			tx, e := f.Admin.Pool.Begin()
			if e != nil {
				t.Fatal(e)
			}
			defer tx.Rollback()
			if _, e = tx.Exec(`SET LOCAL session_replication_role = replica`); e != nil {
				t.Fatal(e)
			}
			if _, e = tx.Exec(statement); e != nil {
				t.Fatal(e)
			}
			if e = tx.Commit(); e != nil {
				t.Fatal(e)
			}
			planner.Changes = func(context.Context, string) ([]string, error) { return []string{"src/main/java/A.java"}, nil }
			threads.threads = []externalreview.Thread{{ID: "PRRT_fixed", CommentID: 1, Author: "coderabbitai", Path: "src/main/java/A.java", Line: 3, Body: "The assertion is vacuous."}}
			if out, e := planner.Step(context.Background(), subject); e == nil || len(forge.replies) != 0 {
				t.Fatal("unbound review answered", out, e, forge.replies)
			}
		})
	}
	// Control: the same evidence unchanged answers and resolves the item.
	cfg := enabledPolicy()
	f, threads, forge, planner, subject := plannerFixture(t, &cfg)
	l := insertPushedItemsRound(t, f, subject, items)
	insertRoundReview(t, f, l, "publication-"+strings.Repeat("9", 64), roundItemReview(t, items, []string{"PRRT_fixed"}, []string{"PRRT_fixed"}), nil)
	planner.Changes = func(context.Context, string) ([]string, error) { return []string{"src/main/java/A.java"}, nil }
	threads.threads = []externalreview.Thread{{ID: "PRRT_fixed", CommentID: 1, Author: "coderabbitai", Path: "src/main/java/A.java", Line: 3, Body: "The assertion is vacuous."}}
	if out, e := planner.Step(context.Background(), subject); e != nil || len(forge.resolves) != 1 {
		t.Fatal("bound evidence", out, e, forge.replies, forge.resolves)
	}
}

// A published record of an ordinary candidate never carries a per-item
// review: even a signed publication over a proof with such a section (which
// the handoff never signs) is refused by the published proof check.
func TestPublishedProofRefusesASectionWithoutAReference(t *testing.T) {
	ctx := context.Background()
	for _, tamper := range []bool{false, true} {
		var rewrite func([]byte) []byte
		if tamper {
			rewrite = func(raw []byte) []byte {
				var proof map[string]any
				if json.Unmarshal(raw, &proof) != nil {
					t.Fatal("proof")
				}
				proof["externalReview"] = externalreview.ItemReview{FeedbackSHA256: strings.Repeat("1", 64), Addressed: []string{"PRRT_a"}, Approved: []string{"PRRT_a"}}
				out, _ := json.Marshal(proof)
				return out
			}
		}
		f := execution.NewPublishedMergeTestFixtureWithReviewProof(t, rewrite)
		load := func() (authority.Policy, intake.Config, string, error) { return f.Policy, f.Intake, f.Profile, nil }
		review := func() (publicationflow.ReviewPolicy, error) {
			return publicationflow.ReviewPolicy{Profile: f.ReviewProfile, Configuration: f.ReviewConfiguration}, nil
		}
		_, _, e := publicationflow.CurrentPublishedProof(ctx, f.DB, load, review, f.PublicationID)
		if tamper == (e == nil) {
			t.Fatal("published proof", tamper, e)
		}
	}
}
