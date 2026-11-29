package execution_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// republicationEffects claims the republication id and acknowledges tree,
// commit and republish, the republish receipt at moved; it returns the claim
// and the proof FinishRepublication expects for commit.
func republicationEffects(t *testing.T, f execution.PublishedMergeTestFixture, id, commit, moved string) (store.PublicationClaim, []byte) {
	t.Helper()
	ctx := context.Background()
	claim, e := f.DB.ClaimPublication(ctx, id, strings.Repeat("f", 64))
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
			receipt.SHA, receipt.Branch, receipt.PullRequest = moved, publishedBranch, 17
		}
		if e = f.DB.AcknowledgePublicationEffect(ctx, effect, receipt); e != nil {
			t.Fatal("receipt", kind, e)
		}
	}
	evidence, e := f.DB.ReadPublicationEffects(ctx, claim)
	if e != nil || len(evidence) != 3 {
		t.Fatal(evidence, e)
	}
	raw, _ := json.Marshal(evidence)
	proof, _ := json.Marshal(map[string]any{"version": "ai-sdlc.publication-proof/v1", "publicationID": id, "planSHA256": claim.PlanDigest, "effectsSHA256": authority.Digest(raw),
		"commitSHA": commit, "branch": publishedBranch, "pullRequest": 17, "mergeAuthorized": false, "deploymentAuthorized": false})
	return claim, proof
}

// FinishRepublication records a round as pushed only while the round is
// before its deadline, and only when the branch was fast-forwarded to the
// very commit the journal created.
func TestFinishRepublicationRefusesALateRoundOrAnotherHead(t *testing.T) {
	child, start := "execution-"+strings.Repeat("5", 64), "execution-"+strings.Repeat("2", 64)
	commit := strings.Repeat("d", 40)
	t.Run("past-deadline", func(t *testing.T) {
		f := execution.NewPublishedMergeTestFixture(t)
		l := insertExternalRound(t, f, externalRoundRow{round: 1, parent: publishedHead, state: "planned", handoff: handoffID('1'), childCandidate: child, startID: start, deadline: 3 * time.Second})
		id := externalRepublication(t, f, l.ID(), child, "4")
		claim, proof := republicationEffects(t, f, id, commit, commit)
		time.Sleep(time.Until(time.UnixMilli(l.DeadlineAt)) + 200*time.Millisecond)
		if e := f.DB.FinishRepublication(context.Background(), claim, proof, l.ID()); e == nil {
			t.Fatal("a round past its deadline was recorded as pushed")
		}
		var state string
		if f.Admin.Pool.QueryRow(`SELECT state FROM external_review_rounds WHERE id=$1`, l.ID()).Scan(&state); state == "pushed" {
			t.Fatal("late round pushed")
		}
	})
	t.Run("republished-another-commit", func(t *testing.T) {
		f := execution.NewPublishedMergeTestFixture(t)
		l := insertExternalRound(t, f, externalRoundRow{round: 1, parent: publishedHead, state: "planned", handoff: handoffID('1'), childCandidate: child, startID: start})
		id := externalRepublication(t, f, l.ID(), child, "4")
		claim, proof := republicationEffects(t, f, id, commit, strings.Repeat("7", 40))
		if e := f.DB.FinishRepublication(context.Background(), claim, proof, l.ID()); e == nil {
			t.Fatal("a republish to another commit was recorded as the round's push")
		}
	})
	// Control: the same journal with the branch at the commit, in time, pushes.
	t.Run("control", func(t *testing.T) {
		f := execution.NewPublishedMergeTestFixture(t)
		l := insertExternalRound(t, f, externalRoundRow{round: 1, parent: publishedHead, state: "planned", handoff: handoffID('1'), childCandidate: child, startID: start, deadline: 3 * time.Second})
		id := externalRepublication(t, f, l.ID(), child, "4")
		claim, proof := republicationEffects(t, f, id, commit, commit)
		if e := f.DB.FinishRepublication(context.Background(), claim, proof, l.ID()); e != nil {
			t.Fatal(e)
		}
	})
}

// The 0044 constraints on rounds and child allowances, as the database
// administrator (no code path can bypass them):
//   - a pushed round has a hand-off and a republication (S01) and a result
//     tree, and only a pushed round has one (S05);
//   - at most one live child allowance per work item (S02);
//   - reserved counters never exceed their limits (S08).
func TestExternalReviewRoundConstraints(t *testing.T) {
	f := execution.NewPublishedMergeTestFixture(t)
	l := insertExternalRound(t, f, externalRoundRow{round: 1, parent: publishedHead, state: "planned", handoff: handoffID('1'), childCandidate: "execution-" + strings.Repeat("5", 64), startID: "execution-" + strings.Repeat("2", 64)})
	exec := func(statement string, args ...any) error {
		tx, e := f.Admin.Pool.Begin()
		if e != nil {
			t.Fatal(e)
		}
		defer tx.Rollback()
		if _, e = tx.Exec(`SET LOCAL session_replication_role = replica`); e != nil {
			t.Fatal(e)
		}
		if _, e = tx.Exec(statement, args...); e != nil {
			return e
		}
		return tx.Commit()
	}
	pushed := `UPDATE external_review_rounds SET state='pushed',result_head=repeat('d',40),finished_at=clock_timestamp()`
	// In order: the valid push last, since it commits.
	for _, c := range []struct {
		name      string
		statement string
		ok        bool
	}{
		{"pushed without a hand-off", pushed + `,result_tree=repeat('e',40),handoff_id=NULL,republication_id='publication-'||repeat('9',64) WHERE id=$1`, false},
		{"pushed without republication", pushed + `,result_tree=repeat('e',40),republication_id=NULL WHERE id=$1`, false},
		{"pushed without a result tree", pushed + `,result_tree='',republication_id='publication-'||repeat('9',64) WHERE id=$1`, false},
		{"planned with a result tree", `UPDATE external_review_rounds SET result_tree=repeat('e',40) WHERE id=$1`, false},
		{"pushed with all three (valid)", pushed + `,result_tree=repeat('e',40),republication_id='publication-'||repeat('9',64) WHERE id=$1`, true},
	} {
		if e := exec(c.statement, l.ID()); (e == nil) != c.ok {
			t.Error(c.name, e)
		}
	}
	work := "00000000-0000-4000-8000-000000000001"
	budget := func(allocation, state string, reserved, max int) error {
		return exec(`INSERT INTO external_repair_model_budgets(allocation_id,work_item_uuid,max_calls,max_input_bytes,max_output_bytes,response_limit,expires_at,state,reserved_calls,stop_reason)
 VALUES($1::uuid,$2::uuid,$5,1024,1024,1,clock_timestamp()+interval '1 hour',$3,$4,CASE WHEN $3='stopped' THEN 'execution-expired' ELSE '' END)`, allocation, work, state, reserved, max)
	}
	if e := budget("00000000-0000-4000-8000-0000000000a1", "reserved", 0, 2); e != nil {
		t.Fatal("first live allowance", e)
	}
	if budget("00000000-0000-4000-8000-0000000000a2", "active", 0, 2) == nil {
		t.Error("a second live allowance of the work item was accepted")
	}
	if e := budget("00000000-0000-4000-8000-0000000000a3", "stopped", 1, 2); e != nil {
		t.Error("a stopped allowance beside the live one was refused", e)
	}
	if budget("00000000-0000-4000-8000-0000000000a4", "stopped", 3, 2) == nil {
		t.Error("reserved calls above the limit were accepted")
	}
	for _, column := range []string{"reserved_input_bytes", "reserved_output_bytes"} {
		if exec(`UPDATE external_repair_model_budgets SET `+column+`=1025 WHERE allocation_id='00000000-0000-4000-8000-0000000000a1'`) == nil {
			t.Error(column, "above the limit was accepted")
		}
	}
}
