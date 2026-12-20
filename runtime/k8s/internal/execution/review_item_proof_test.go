package execution

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelbroker"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// readyReviewProof runs a review's journal up to its final commit (effects,
// two bound model calls ending with final, export and cleanup) and returns
// the claim and the proof FinishReview expects, without the per-item
// section.
func readyReviewProof(t *testing.T, final string) (*lifecycleFixture, *store.DB, store.ReviewClaim, map[string]any) {
	t.Helper()
	f, db, r := reviewJournalFixtureConfigured(t, nil, nil)
	ctx := context.Background()
	c := claimReview(t, db, r)
	var tree string
	if f.Admin.Pool.QueryRow(`SELECT candidate_tree_sha256 FROM execution_candidates WHERE request_id=$1`, r.CandidateID).Scan(&tree) != nil {
		t.Fatal("candidate tree")
	}
	pod := store.NewID()
	for _, kind := range []string{"config", "pod", "import", "start"} {
		e, err := db.BeginReviewEffect(ctx, c, kind)
		if err != nil {
			t.Fatal(err)
		}
		uid, digest := pod, ""
		if kind == "config" {
			uid = store.NewID()
		}
		if kind == "import" {
			digest = tree
		}
		if err := db.AcknowledgeReviewEffect(ctx, e, uid, digest); err != nil {
			t.Fatalf("acknowledge %s effect: %v", kind, err)
		}
	}
	for sequence := 1; sequence <= 2; sequence++ {
		call, e := db.BeginReviewModelCall(ctx, c, pod, sequence, []byte(`{"model":"review-model","messages":[{"role":"user","content":"review"}]}`))
		if e != nil {
			t.Fatal(e)
		}
		message := map[string]any{"role": "assistant", "content": final}
		finish := "stop"
		if sequence == 1 {
			message["content"] = nil
			message["tool_calls"] = []any{map[string]any{"id": "read-1", "type": "function", "function": map[string]string{"name": "read_file", "arguments": `{"path":"src/a.js"}`}}}
			finish = "tool_calls"
		}
		response, _ := json.Marshal(map[string]any{"model": "review-model", "choices": []any{map[string]any{"index": 0, "finish_reason": finish, "message": message}}})
		observed, e := modelbroker.ObserveReviewResponse(response, "review-model")
		if e != nil {
			t.Fatal(e)
		}
		raw, _ := json.Marshal(observed)
		if db.CompleteReviewModelCall(ctx, call, response, raw) != nil || db.AcknowledgeReviewModelCall(ctx, call, authority.Digest(response)) != nil {
			t.Fatal("model receipt")
		}
	}
	evidence, e := db.ReadReviewModelEvidence(ctx, c)
	if e != nil {
		t.Fatal(e)
	}
	effect, e := db.BeginReviewEffect(ctx, c, "export")
	if e != nil {
		t.Fatalf("begin export effect: %v", e)
	}
	if err := db.AcknowledgeReviewEffect(ctx, effect, pod, tree); err != nil {
		t.Fatalf("acknowledge export effect: %v", err)
	}
	if db.ConfirmReviewCleanup(ctx, c) != nil {
		t.Fatal("cleanup")
	}
	raw, _ := json.Marshal(evidence)
	proof := map[string]any{"version": "ai-sdlc.independent-review-proof/v1", "reviewID": r.ID, "verificationID": r.VerificationID, "candidateID": r.CandidateID, "behaviorSHA256": r.BehaviorDigest, "profileSHA256": r.ProfileDigest, "configurationSHA256": r.ConfigurationDigest, "assignmentSHA256": r.AssignmentDigest, "candidateTreeSHA256": tree, "modelEvidenceSHA256": authority.Digest(raw), "verdict": "approve", "sourceUnchanged": true, "publicationAuthorized": false}
	return f, db, c, proof
}

// The review store commits a per-item section exactly for a candidate that
// journaled a declaration, and only one that reviews that candidate's round
// items and declaration; an ordinary candidate's proof has none.
func TestReviewProofBindsThePerItemSection(t *testing.T) {
	ctx := context.Background()
	items := []externalreview.Item{{Thread: "PRRT_a", Path: "src/a.js", Line: 1, Text: "vacuous"}, {Thread: "PRRT_b", Path: "src/a.js", Line: 7, Text: "rename"}}
	encoded, _ := externalreview.EncodeItems(items)
	digest, _ := externalreview.FeedbackDigest(items)
	f, db, c, proof := readyReviewProof(t, "Inspected source.\nITEM PRRT_a: addressed\nITEM PRRT_b: not_addressed\nVERDICT: approve")
	encode := func() []byte { v, _ := json.Marshal(proof); return v }
	section := externalreview.ItemReview{FeedbackSHA256: digest, Addressed: []string{"PRRT_a", "PRRT_b"}, Approved: []string{"PRRT_a"}}
	// An ordinary candidate: no section.
	proof["externalReview"] = section
	if db.FinishReview(ctx, c, encode()) == nil {
		t.Fatal("a per-item section was committed for an ordinary candidate")
	}
	// The candidate journaled a declaration (as an external repair child's
	// capture does): the section is now required and must bind it.
	if _, e := f.Admin.Pool.Exec(`UPDATE execution_candidates SET external_review_items=$2,external_review_addressed=$3 WHERE request_id=$1`, proof["candidateID"], encoded, `["PRRT_a","PRRT_b"]`); e != nil {
		t.Fatal(e)
	}
	for name, bad := range map[string]any{
		"no section":            nil,
		"other items":           externalreview.ItemReview{FeedbackSHA256: strings.Repeat("0", 64), Addressed: []string{"PRRT_a", "PRRT_b"}, Approved: []string{"PRRT_a"}},
		"other declaration":     externalreview.ItemReview{FeedbackSHA256: digest, Addressed: []string{"PRRT_a"}, Approved: []string{"PRRT_a"}},
		"approved not declared": externalreview.ItemReview{FeedbackSHA256: digest, Addressed: []string{"PRRT_a"}, Approved: []string{"PRRT_b"}},
		"unknown ID":            externalreview.ItemReview{FeedbackSHA256: digest, Addressed: []string{"PRRT_a", "PRRT_z"}, Approved: []string{}},
	} {
		if bad == nil {
			delete(proof, "externalReview")
		} else {
			proof["externalReview"] = bad
		}
		if db.FinishReview(ctx, c, encode()) == nil {
			t.Fatal("review proof accepted:", name)
		}
	}
	proof["externalReview"] = section
	if e := db.FinishReview(ctx, c, encode()); e != nil {
		t.Fatal("bound per-item proof refused", e)
	}
}

// A CI-failure repair round's candidate journals its declaration of check
// items (CHECK_ IDs, migration 0087), and the independent review's per-item
// section binds them exactly as it binds review threads: only the round's
// items and that declaration, with approved items declared ones.
func TestReviewProofBindsCheckItems(t *testing.T) {
	ctx := context.Background()
	build, lint := "CHECK_"+strings.Repeat("ab", 12), "CHECK_"+strings.Repeat("cd", 12)
	items := []externalreview.Item{{Thread: build, Path: "src/a.js", Line: 1, Text: `Required check "build" concluded "failure" on the pull request head.`}, {Thread: lint, Text: `Required check "lint" concluded "failure" on the pull request head.`}}
	if externalreview.ItemsKind(items) != "check" {
		t.Fatal("fixture is not a check round")
	}
	encoded, _ := externalreview.EncodeItems(items)
	digest, _ := externalreview.FeedbackDigest(items)
	f, db, c, proof := readyReviewProof(t, "Inspected source.\nITEM "+build+": addressed\nITEM "+lint+": not_addressed\nVERDICT: approve")
	encode := func() []byte { v, _ := json.Marshal(proof); return v }
	declared := externalreview.EncodeAddressed([]string{build, lint})
	if _, e := f.Admin.Pool.Exec(`UPDATE execution_candidates SET external_review_items=$2,external_review_addressed=$3 WHERE request_id=$1`, proof["candidateID"], encoded, declared); e != nil {
		t.Fatal("the check round's declaration was refused:", e)
	}
	for name, bad := range map[string]any{
		"no section":            nil,
		"other items":           externalreview.ItemReview{FeedbackSHA256: strings.Repeat("0", 64), Addressed: []string{build, lint}, Approved: []string{build}},
		"other declaration":     externalreview.ItemReview{FeedbackSHA256: digest, Addressed: []string{build}, Approved: []string{build}},
		"approved not declared": externalreview.ItemReview{FeedbackSHA256: digest, Addressed: []string{build}, Approved: []string{lint}},
		"unknown ID":            externalreview.ItemReview{FeedbackSHA256: digest, Addressed: []string{build, "CHECK_" + strings.Repeat("ef", 12)}, Approved: []string{}},
		"thread ID":             externalreview.ItemReview{FeedbackSHA256: digest, Addressed: []string{build, "PRRT_a"}, Approved: []string{build}},
		"malformed ID":          externalreview.ItemReview{FeedbackSHA256: digest, Addressed: []string{build, strings.ToUpper(lint)}, Approved: []string{build}},
	} {
		if bad == nil {
			delete(proof, "externalReview")
		} else {
			proof["externalReview"] = bad
		}
		if db.FinishReview(ctx, c, encode()) == nil {
			t.Fatal("review proof accepted:", name)
		}
	}
	proof["externalReview"] = externalreview.ItemReview{FeedbackSHA256: digest, Addressed: []string{build, lint}, Approved: []string{build}}
	if e := db.FinishReview(ctx, c, encode()); e != nil {
		t.Fatal("bound check item proof refused", e)
	}
}
