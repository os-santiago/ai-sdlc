package execution

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelbroker"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// ApproveRepairReviewForTest passes verification id and approves its
// independent review with a complete review proof (exported tree, confirmed
// cleanup, durable model evidence), through the verifier role: the candidate
// is then the work item's passed review, the input of publication and
// delivery. It returns the passed review.
func ApproveRepairReviewForTest(t *testing.T, f RepairFixtureForTest, id string) store.PassedReview {
	t.Helper()
	ctx := context.Background()
	r := passRepairVerification(t, f, id)
	db := f.Verifier
	c := claimReview(t, db, r)
	var tree string
	if f.Admin.Pool.QueryRow(`SELECT candidate_tree_sha256 FROM execution_candidates WHERE request_id=$1`, r.CandidateID).Scan(&tree) != nil {
		t.Fatal("candidate tree")
	}
	pod := store.NewID()
	for _, kind := range []string{"config", "pod", "import", "start"} {
		effect, e := db.BeginReviewEffect(ctx, c, kind)
		if e != nil {
			t.Fatal(e)
		}
		uid, digest := pod, ""
		if kind == "config" {
			uid = store.NewID()
		}
		if kind == "import" {
			digest = tree
		}
		if e := db.AcknowledgeReviewEffect(ctx, effect, uid, digest); e != nil {
			t.Fatalf("acknowledge %s effect: %v", kind, e)
		}
	}
	for sequence := 1; sequence <= 2; sequence++ {
		call, e := db.BeginReviewModelCall(ctx, c, pod, sequence, []byte(`{"model":"review-model","messages":[{"role":"user","content":"review"}]}`))
		if e != nil {
			t.Fatal(e)
		}
		message := map[string]any{"role": "assistant", "content": "Inspected source.\nVERDICT: approve"}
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
	raw, _ := json.Marshal(evidence)
	effect, e := db.BeginReviewEffect(ctx, c, "export")
	if e != nil {
		t.Fatal(e)
	}
	if e = db.AcknowledgeReviewEffect(ctx, effect, pod, tree); e != nil {
		t.Fatal(e)
	}
	if e = db.ConfirmReviewCleanup(ctx, c); e != nil {
		t.Fatal(e)
	}
	proof, _ := json.Marshal(map[string]any{"version": "ai-sdlc.independent-review-proof/v1", "reviewID": r.ID, "verificationID": r.VerificationID, "candidateID": r.CandidateID,
		"behaviorSHA256": r.BehaviorDigest, "profileSHA256": r.ProfileDigest, "configurationSHA256": r.ConfigurationDigest, "assignmentSHA256": r.AssignmentDigest,
		"candidateTreeSHA256": tree, "modelEvidenceSHA256": authority.Digest(raw), "verdict": "approve", "sourceUnchanged": true, "publicationAuthorized": false})
	if e = db.FinishReview(ctx, c, proof); e != nil {
		t.Fatal("review proof", e)
	}
	passed, e := db.ReadPassedReview(ctx, id)
	if e != nil {
		t.Fatal("passed review", e)
	}
	return passed
}

// An external review repair child follows the published candidate, which is
// attempt 3 after two repairs (issue #1876), for at most three rounds: the
// signed command, the reservation (store) and the table check (0112) all
// admit attempt 6.
func TestExternalReviewAttemptFollowsTwoRepairs(t *testing.T) {
	if MaxRepairAttempt != 3 || MaxExternalReviewAttempt != 6 {
		t.Fatal("attempt bounds", MaxRepairAttempt, MaxExternalReviewAttempt)
	}
}
