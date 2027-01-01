package execution

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// ExternalRepairFixtureForTest is a published, merge-installed publication
// with the orchestrator's inputs, for external review repair derivation tests.
type ExternalRepairFixtureForTest struct {
	Admin, ReleaseManager, Orchestrator *store.DB
	Policy                              authority.Policy
	Identities                          map[string]authority.Identity
	Intake                              intake.Config
	Runtime                             RuntimeConfig
	Profile                             []byte
	Command                             Command
	PublicationID, CandidateID          string
}

func NewExternalRepairFixtureForTest(t *testing.T) ExternalRepairFixtureForTest {
	t.Helper()
	var lifecycle *lifecycleFixture
	published := newPublishedMergeFixture(t, func(f *lifecycleFixture) { lifecycle = f })
	u, e := url.Parse(os.Getenv("AI_SDLC_TEST_DATABASE_URL"))
	if e != nil {
		t.Fatal(e)
	}
	u.User = url.UserPassword("aisdlc_orchestrator", "orchestrator"+strings.Repeat("q", 40))
	orch, e := store.Open(context.Background(), u.String())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { orch.Close() })
	var profile executor.Profile
	if e = json.Unmarshal(lifecycle.inputs.Profile, &profile); e != nil {
		t.Fatal(e)
	}
	model := ModelPolicy{Limits: store.ModelLimits{Calls: 4, InputBytes: 512 * 1024, OutputBytes: 128 * 1024}, ResponseLimit: 32 * 1024}
	return ExternalRepairFixtureForTest{Admin: published.Admin, ReleaseManager: published.DB, Orchestrator: orch, Policy: lifecycle.Material.Policy,
		Identities: lifecycle.Material.Identities, Intake: lifecycle.Config, Profile: append([]byte(nil), lifecycle.inputs.Profile...),
		Runtime: RuntimeConfig{Version: "ai-sdlc.candidate-runtime/v1", Profile: profile, ADev: string(lifecycle.inputs.ADev), Placement: lifecycle.placement, Model: model},
		Command: lifecycle.command, PublicationID: published.PublicationID, CandidateID: lifecycle.command.ID()}
}

// InsertRepublicationForTest records, as the database administrator, the
// rows a real push leaves behind for round: the round's child generation
// lineage (unless it exists) and a publication request for that child in
// state (published: with a claim and a proof). Foreign keys are skipped
// (session_replication_role); CHECK and UNIQUE constraints still apply. It
// returns the request ID.
func InsertRepublicationForTest(t *testing.T, admin *store.DB, roundID, child, start, state string, n byte) string {
	t.Helper()
	id := "publication-" + strings.Repeat(string(n), 64)
	tx, e := admin.Pool.Begin()
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	if _, e = tx.Exec(`SET LOCAL session_replication_role = replica`); e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(`INSERT INTO external_repair_executions(child_request_id,round_id,work_item_uuid,start_candidate_id,child_allocation_id,attempt,handoff_digest,child_payload,expires_at)
 SELECT $1,$2,gen_random_uuid(),$3,gen_random_uuid(),2,repeat('d',64),'{}',clock_timestamp()+interval '20 minutes'
 WHERE NOT EXISTS(SELECT 1 FROM external_repair_executions WHERE round_id=$2)`, child, roundID, start); e != nil {
		t.Fatal(e)
	}
	var bound string
	if e = tx.QueryRow(`SELECT child_request_id FROM external_repair_executions WHERE round_id=$1`, roundID).Scan(&bound); e != nil {
		t.Fatal(e)
	}
	payload, _ := json.Marshal(map[string]any{"candidateId": bound, "externalReview": map[string]any{"roundID": roundID}})
	claimed, proof := "NULL", "NULL"
	if state == "published" || state == "claimed" {
		claimed = "gen_random_uuid()"
	}
	if state == "published" {
		proof = `'{}'::bytea`
	}
	reason := ""
	if state == "failed" {
		reason = "uncertain"
	}
	if _, e = tx.Exec(`INSERT INTO publication_requests(id,review_id,verification_id,candidate_id,repository,payload_digest,payload,receipt,expires_at,state,reason,claim_token,claim_until,plan_digest,commit_time,proof)
 SELECT $1,'review-'||repeat($5,64),'verification-'||repeat($5,64),$2,'os-santiago/homedir',$3,$4,'{}',clock_timestamp()+interval '10 minutes',$6,$7,c,
 CASE WHEN c IS NULL THEN NULL ELSE clock_timestamp()+interval '1 minute' END,CASE WHEN c IS NULL THEN NULL ELSE repeat('f',64) END,
 CASE WHEN c IS NULL THEN NULL ELSE date_trunc('second',clock_timestamp()) END,`+proof+` FROM (SELECT `+claimed+`::uuid AS c) k`,
		id, bound, authority.Digest(payload), payload, string(n), state, reason); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	return id
}
