package execution_test

import (
	"context"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
)

// External review repair's writes and the worker's round read are granted
// only to an installation that enables the feature; turning it off revokes
// them. The ledger queries' reads of the (then empty) child tables stay.
func TestExternalReviewGrantsFollowTheFeature(t *testing.T) {
	f := execution.NewPublishedMergeTestFixture(t)
	ctx := context.Background()
	passwords := map[string]string{}
	rows, e := f.Admin.Pool.Query(`SELECT component FROM managed_component_roles`)
	if e != nil {
		t.Fatal(e)
	}
	for rows.Next() {
		var role string
		if rows.Scan(&role) != nil {
			t.Fatal("component")
		}
		passwords[role] = strings.ReplaceAll(role, "-", "_") + strings.Repeat("q", 40)
	}
	rows.Close()
	has := func(query string, args ...any) bool {
		t.Helper()
		var ok bool
		if e := f.Admin.Pool.QueryRow(query, args...).Scan(&ok); e != nil {
			t.Fatal(e)
		}
		return ok
	}
	gated := map[string]func() bool{
		"worker reads rounds": func() bool {
			return has(`SELECT has_table_privilege('aisdlc_worker','external_review_rounds','SELECT')`)
		},
		"orchestrator reads rounds": func() bool {
			return has(`SELECT has_table_privilege('aisdlc_orchestrator','external_review_rounds','SELECT')`)
		},
		"orchestrator inserts a child": func() bool {
			return has(`SELECT has_column_privilege('aisdlc_orchestrator','external_repair_executions','round_id','INSERT')`)
		},
		"orchestrator inserts allowances": func() bool {
			return has(`SELECT has_column_privilege('aisdlc_orchestrator','external_repair_model_budgets','max_calls','INSERT')`)
		},
		"release manager hands off": func() bool {
			return has(`SELECT has_column_privilege('aisdlc_release_manager','external_review_rounds','handoff_id','UPDATE')`)
		},
		"release manager pushes": func() bool {
			return has(`SELECT has_column_privilege('aisdlc_release_manager','external_review_rounds','republication_id','UPDATE')`)
		},
	}
	kept := map[string]func() bool{
		"worker ledger reads": func() bool {
			return has(`SELECT has_table_privilege('aisdlc_worker','external_repair_executions','SELECT')`)
		},
		// Every reservation locks its allowance row (FOR UPDATE); nothing can
		// insert one without the orchestrator's gated grant.
		"worker allowance lock": func() bool {
			return has(`SELECT has_column_privilege('aisdlc_worker','external_repair_model_budgets','reserved_calls','UPDATE')`)
		},
		"stage A round writes": func() bool {
			return has(`SELECT has_column_privilege('aisdlc_release_manager','external_review_rounds','state','UPDATE')`)
		},
	}
	for _, enabled := range []bool{false, true, false} {
		if e := f.Admin.ProvisionRolesForExternalReview(ctx, passwords, "verification", true, true, true, false, false, false, false, enabled); e != nil {
			t.Fatal(e)
		}
		for name, check := range gated {
			if check() != enabled {
				t.Error(name, "with the feature", enabled)
			}
		}
		for name, check := range kept {
			if !check() {
				t.Error(name, "revoked with the feature", enabled)
			}
		}
	}
	// The feature requires verification, review, publication and merge.
	if f.Admin.ProvisionRolesForExternalReview(ctx, passwords, "verification", true, true, false, false, false, false, false, true) == nil {
		t.Fatal("external review granted without merge")
	}
	if e := f.Admin.ProvisionRolesForExternalReview(ctx, passwords, "verification", true, true, true, false, false, false, false, true); e != nil {
		t.Fatal(e)
	}
}

// The worker reads only a round whose child generation is live (its
// execution request queued or claimed and unexpired); the orchestrator
// reads every round.
func TestWorkerReadsOnlyTheRoundItsLiveChildNames(t *testing.T) {
	f := execution.NewPublishedMergeTestFixture(t)
	child := "execution-" + strings.Repeat("5", 64)
	l := insertExternalRound(t, f, externalRoundRow{round: 1, parent: publishedHead, state: "planned", handoff: handoffID('1'), childCandidate: child, startID: "execution-" + strings.Repeat("2", 64)})
	other := insertExternalRound(t, f, externalRoundRow{round: 2, parent: publishedHead, state: "expired"})
	visible := func(role string) []string {
		t.Helper()
		tx, e := f.Admin.Pool.Begin()
		if e != nil {
			t.Fatal(e)
		}
		defer tx.Rollback()
		if _, e = tx.Exec(`SET LOCAL ROLE ` + role); e != nil {
			t.Fatal(e)
		}
		rows, e := tx.Query(`SELECT id FROM external_review_rounds ORDER BY round`)
		if e != nil {
			t.Fatal(e)
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if rows.Scan(&id) != nil {
				t.Fatal("scan")
			}
			ids = append(ids, id)
		}
		return ids
	}
	if got := visible("aisdlc_worker"); len(got) != 0 {
		t.Fatal("worker read rounds without a live child", got)
	}
	setChild := func(state string) {
		t.Helper()
		tx, e := f.Admin.Pool.Begin()
		if e != nil {
			t.Fatal(e)
		}
		defer tx.Rollback()
		if _, e = tx.Exec(`SET LOCAL session_replication_role = replica`); e != nil {
			t.Fatal(e)
		}
		if _, e = tx.Exec(`DELETE FROM execution_requests WHERE id=$1`, child); e != nil {
			t.Fatal(e)
		}
		claim := "NULL::uuid"
		until := "NULL::timestamptz"
		if state == "claimed" {
			claim, until = "gen_random_uuid()", "clock_timestamp()+interval '1 minute'"
		}
		stop := ""
		if state == "stopped" {
			stop = "candidate-captured"
		}
		if _, e = tx.Exec(`INSERT INTO execution_requests(id,work_item_uuid,attempt,repository,authority_revision,payload_digest,payload,receipt,expires_at,state,claim_token,claim_until,stop_reason)
 VALUES($1,gen_random_uuid(),2,'os-santiago/homedir',repeat('a',64),repeat('b',64),'{}','{}',clock_timestamp()+interval '10 minutes',$2,`+claim+`,`+until+`,$3)`, child, state, stop); e != nil {
			t.Fatal(e)
		}
		if e = tx.Commit(); e != nil {
			t.Fatal(e)
		}
	}
	for _, c := range []struct {
		state string
		want  bool
	}{{"queued", true}, {"claimed", true}, {"stopped", false}} {
		setChild(c.state)
		got := visible("aisdlc_worker")
		if (len(got) == 1 && got[0] == l.ID()) != c.want || len(got) > 1 {
			t.Fatal("worker rounds with its child", c.state, got)
		}
	}
	if got := visible("aisdlc_orchestrator"); len(got) != 2 || got[1] != other.ID() {
		t.Fatal("orchestrator rounds", got)
	}
}
