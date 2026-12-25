package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// These tests cover the one quiescence definition of a repository (issue
// #1642, epic #1639) on the real schema: one test per class of work in
// flight, its use by DisconnectRepository (refusals that name counts and
// change nothing), the "rebind first" precondition and the race between a
// concurrent handoff and a disconnect.

// quiescenceSentinel is in every seeded payload: no refusal may echo it.
const quiescenceSentinel = "private-payload-sentinel"

type quiescenceFixture struct {
	t                                                  *testing.T
	admin                                              *DB
	repository, item, generation, publication, merge   string
	build, provenance, promotion, deployment, revision string
}

// quiescenceHex is a per-repository digest placeholder ({hex:name}), so
// rows of the shared test database never collide across runs.
var quiescenceHex = regexp.MustCompile(`\{hex:[a-z]+\}`)

func qhex(parts ...any) string {
	sum := sha256.Sum256([]byte(fmt.Sprint(parts...)))
	return hex.EncodeToString(sum[:])
}

// newQuiescenceFixture seeds one quiescent repository: a running work item
// whose generation was captured and whose publication, merge, build,
// provenance, promotion and deployment requests all ended. Rows are seeded
// as the owner with foreign keys deferred to the replication role (CHECK
// constraints still apply); every repository is fresh, so rows of other
// tests never count.
func newQuiescenceFixture(t *testing.T, admin *DB) quiescenceFixture {
	t.Helper()
	repository := "quiescence/r" + strings.ReplaceAll(NewID(), "-", "")[:12]
	f := quiescenceFixture{t: t, admin: admin, repository: repository, item: NewID(),
		generation: "execution-" + qhex(repository, "g"), publication: "publication-" + qhex(repository, "p"),
		merge: "merge-" + qhex(repository, "m"), build: "build-" + qhex(repository, "b"),
		provenance: "verify-" + qhex(repository, "v"), promotion: "promote-" + qhex(repository, "r"),
		deployment: "deploy-" + qhex(repository, "d"), revision: qhex("authority")}
	plan := NewID()
	payload := `convert_to('{"issueNumber":7,"generation":1,"note":"` + quiescenceSentinel + `"}','UTF8')`
	f.seed(
		fmt.Sprintf(`INSERT INTO plans(id,repository,correlation_id) VALUES('%s','%s','quiescence-test')`, plan, repository),
		fmt.Sprintf(`INSERT INTO work_items(plan_id,id,uuid,issue_numbers,acceptance_criteria,status) VALUES('%s','issue-7','%s','[7]','["criterion"]','running')`, plan, f.item),
		fmt.Sprintf(`INSERT INTO execution_requests(id,work_item_uuid,attempt,repository,authority_revision,payload_digest,payload,receipt,expires_at,state,stop_reason)
 VALUES('%s','%s',1,'%s','%s','%s',%s,%s,clock_timestamp()+interval '1 hour','stopped','candidate-captured')`, f.generation, f.item, repository, f.revision, qhex(f.generation), payload, payload),
		fmt.Sprintf(`INSERT INTO publication_requests(id,review_id,verification_id,candidate_id,repository,payload_digest,payload,receipt,expires_at,state,reason)
 VALUES('%s','review-%s','verification-%s','%s','%s','%s',%s,%s,clock_timestamp()+interval '1 hour','failed','rejected')`,
			f.publication, qhex(repository, "rv"), qhex(repository, "vf"), f.generation, repository, qhex(f.publication), payload, payload),
		fmt.Sprintf(`INSERT INTO merge_requests(id,publication_id,record_digest,gate_digest,authority_revision,payload_digest,payload,receipt,gate,policy,expires_at,state,reason)
 VALUES('%s','%s','%s','%s','%s','%s',%s,%s,%s,%s,clock_timestamp()+interval '1 hour','failed','rejected')`,
			f.merge, f.publication, qhex(f.merge, 1), qhex(f.merge, 2), f.revision, qhex(f.merge), payload, payload, payload, payload),
		fmt.Sprintf(`INSERT INTO build_requests(id,merge_id,payload_digest,payload,receipt,inner_policy,outer_policy,expires_at,state,reason)
 VALUES('%s','%s','%s',%s,%s,%s,%s,clock_timestamp()+interval '1 hour','failed','rejected')`, f.build, f.merge, qhex(f.build), payload, payload, payload, payload),
		fmt.Sprintf(`INSERT INTO provenance_requests(id,build_id,payload_digest,payload,receipt,configuration,expires_at,state,reason)
 VALUES('%s','%s','%s',%s,%s,%s,clock_timestamp()+interval '1 hour','failed','rejected')`, f.provenance, f.build, qhex(f.provenance), payload, payload, payload),
		fmt.Sprintf(`INSERT INTO promotion_requests(id,provenance_id,payload_digest,payload,receipt,configuration,expires_at,state,reason)
 VALUES('%s','%s','%s',%s,%s,%s,clock_timestamp()+interval '1 hour','failed','rejected')`, f.promotion, f.provenance, qhex(f.promotion), payload, payload, payload),
		fmt.Sprintf(`INSERT INTO deployment_requests(id,promotion_id,payload_digest,payload,receipt,configuration,expires_at,state,reason)
 VALUES('%s','%s','%s',%s,%s,%s,clock_timestamp()+interval '1 hour','quarantined','rejected')`, f.deployment, f.promotion, qhex(f.deployment), payload, payload, payload),
	)
	// The test database is shared by the package's tests, and some of them
	// (execution recovery) select from every repository with a bound: the
	// fixture leaves no row behind.
	t.Cleanup(f.remove)
	return f
}

// remove deletes every row the fixture or a class seeded.
func (f quiescenceFixture) remove() {
	f.t.Helper()
	f.seed(
		`DELETE FROM outbox WHERE aggregate_id='{item}' OR left(aggregate_id,length('{repo}')+1)='{repo}#' OR (jsonb_typeof(payload)='object' AND payload->>'repository'='{repo}')`,
		`DELETE FROM authorized_outbox WHERE receipt->>'repository'='{repo}'`,
		`DELETE FROM verification_handoffs WHERE candidate_id='{gen}'`,
		`DELETE FROM execution_lifecycles WHERE request_id='{gen}'`,
		`DELETE FROM review_feedback WHERE review_id IN (SELECT id FROM review_runs WHERE candidate_id='{gen}')`,
		`DELETE FROM verification_refusals WHERE verification_id IN (SELECT id FROM verification_requests WHERE candidate_id='{gen}')`,
		`DELETE FROM review_repair_stops WHERE work_item_uuid='{item}'`,
		`DELETE FROM verification_repair_stops WHERE work_item_uuid='{item}'`,
		`DELETE FROM execution_repairs WHERE work_item_uuid='{item}'`,
		`DELETE FROM review_repair_handoffs WHERE work_item_uuid='{item}'`,
		`DELETE FROM verification_repair_handoffs WHERE work_item_uuid='{item}'`,
		`DELETE FROM model_budgets WHERE work_item_uuid='{item}'`,
		`DELETE FROM build_cleanups WHERE request_id='{build}'`,
		`DELETE FROM build_slots WHERE request_id='{build}'`,
		`DELETE FROM deployment_browser_cleanups WHERE id IN (SELECT id FROM deployment_browser_intents WHERE deployment_id='{deploy}')`,
		`DELETE FROM deployment_browser_evidence WHERE id IN (SELECT id FROM deployment_browser_intents WHERE deployment_id='{deploy}')`,
		`DELETE FROM deployment_browser_pods WHERE id IN (SELECT id FROM deployment_browser_intents WHERE deployment_id='{deploy}')`,
		`DELETE FROM deployment_browser_sends WHERE id IN (SELECT id FROM deployment_browser_intents WHERE deployment_id='{deploy}')`,
		`DELETE FROM deployment_browser_intents WHERE deployment_id='{deploy}'`,
		`DELETE FROM intake_observations WHERE repository='{repo}'`,
		`DELETE FROM intake_heads WHERE repository='{repo}'`,
		`DELETE FROM terminal_requests WHERE deployment_id IN (SELECT id FROM deployment_requests WHERE promotion_id='`+f.promotion+`')`,
		`DELETE FROM deployment_requests WHERE promotion_id='`+f.promotion+`'`,
		`DELETE FROM promotion_requests WHERE provenance_id='`+f.provenance+`'`,
		`DELETE FROM provenance_requests WHERE build_id='{build}'`,
		`DELETE FROM build_requests WHERE merge_id='{merge}'`,
		`DELETE FROM merge_requests WHERE publication_id='{pub}'`,
		`DELETE FROM publication_handoffs WHERE review_id IN (SELECT id FROM review_runs WHERE candidate_id='{gen}')`,
		`DELETE FROM verification_requests WHERE candidate_id='{gen}'`,
		`DELETE FROM review_runs WHERE candidate_id='{gen}'`,
		`DELETE FROM external_review_replies WHERE publication_id='{pub}'`,
		`DELETE FROM external_review_rounds WHERE publication_id='{pub}'`,
		`DELETE FROM merge_effects WHERE request_id='{merge}'`,
		`DELETE FROM publication_effects WHERE request_id='{pub}'`,
		`DELETE FROM terminal_requests WHERE deployment_id='{deploy}'`,
		`DELETE FROM delivery_runs WHERE repository='{repo}'`,
		`DELETE FROM merge_strandings WHERE repository='{repo}'`,
		`DELETE FROM stop_feedback WHERE repository='{repo}'`,
		`DELETE FROM admission_feedback WHERE repository='{repo}'`,
		`DELETE FROM readiness_feedback WHERE repository='{repo}'`,
		`DELETE FROM deployment_requests WHERE id='{deploy}'`,
		`DELETE FROM promotion_requests WHERE id='`+f.promotion+`'`,
		`DELETE FROM provenance_requests WHERE id='`+f.provenance+`'`,
		`DELETE FROM build_requests WHERE id='{build}'`,
		`DELETE FROM merge_requests WHERE id='{merge}'`,
		`DELETE FROM publication_requests WHERE id='{pub}'`,
		`DELETE FROM execution_requests WHERE repository='{repo}'`,
		`DELETE FROM work_items WHERE uuid='{item}'`,
		`DELETE FROM plans WHERE repository='{repo}'`,
	)
}

func (f quiescenceFixture) seed(statements ...string) {
	f.t.Helper()
	tx, err := f.admin.Pool.Begin()
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`SET LOCAL session_replication_role = replica`); err != nil {
		f.t.Fatal(err)
	}
	for _, s := range statements {
		s = strings.NewReplacer("{repo}", f.repository, "{item}", f.item, "{gen}", f.generation, "{pub}", f.publication,
			"{merge}", f.merge, "{build}", f.build, "{deploy}", f.deployment, "{prov}", f.provenance, "{promo}", f.promotion, "{payload}", `convert_to('{"issueNumber":7,"generation":1,"note":"`+quiescenceSentinel+`"}','UTF8')`).Replace(s)
		s = quiescenceHex.ReplaceAllStringFunc(s, func(m string) string { return qhex(f.repository, m[5:len(m)-1]) })
		if _, err = tx.Exec(s); err != nil {
			f.t.Fatalf("seed: %v\n%s", err, s)
		}
	}
	if err = tx.Commit(); err != nil {
		f.t.Fatal(err)
	}
}

func (f quiescenceFixture) inspect() RepositoryQuiescence {
	f.t.Helper()
	q, err := f.admin.InspectRepositoryQuiescence(context.Background(), f.repository)
	if err != nil {
		f.t.Fatal("inspection", err)
	}
	return q
}

// snapshot digests every row of the repository a disconnect may change,
// and the connection record.
func (f quiescenceFixture) snapshot() string {
	f.t.Helper()
	var s string
	if err := f.admin.Pool.QueryRow(`SELECT concat_ws('|',
 (SELECT string_agg(w.uuid::text||':'||w.status,',' ORDER BY w.uuid) FROM work_items w JOIN plans p ON p.id=w.plan_id WHERE p.repository=$1),
 (SELECT string_agg(id||':'||state||':'||stop_reason,',' ORDER BY id) FROM execution_requests WHERE repository=$1),
 (SELECT string_agg(publication_id||':'||state,',' ORDER BY publication_id) FROM merge_strandings WHERE repository=$1),
 (SELECT count(*) FROM repository_connections))`, f.repository).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

func quiescenceConnection(repository string) RepositoryConnection {
	return RepositoryConnection{Repository: repository, AuthorityRevision: qhex("policy"), ProjectSHA256: qhex("project"),
		IntakeDigest: qhex("intake"), Actor: "operator@example", Reason: "drained for a rotation"}
}

// rebound starts the connection record over and records that the
// installation serves another repository, as the rotation does before it
// disconnects the departing one. The record refuses DELETE and TRUNCATE;
// emptying it with the TRUNCATE guard disabled is fixture-only.
func rebound(t *testing.T, admin *DB) string {
	t.Helper()
	if _, err := admin.Pool.Exec(emptyRepositoryConnections); err != nil {
		t.Fatal(err)
	}
	home := "quiescence/home" + strings.ReplaceAll(NewID(), "-", "")[:8]
	if err := admin.RecordRepositoryConnection(context.Background(), quiescenceConnection(home)); err != nil {
		t.Fatal(err)
	}
	return home
}

// Repair, build and browser seeds shared by the class and bound cases.
const (
	seedReview = `INSERT INTO review_runs(id,verification_id,candidate_id,work_item_uuid,behavior_digest,profile_digest,configuration_digest,assignment_digest,expires_at,state,reason,cleanup_state)
 VALUES('review-{hex:rr}','verification-{hex:rr}','{gen}','{item}','{hex:a}','{hex:b}','{hex:c}','{hex:d}',clock_timestamp()+interval '1 hour','failed','request-changes','complete')`
	seedFeedback     = `INSERT INTO review_feedback(review_id,decision,digest) VALUES('review-{hex:rr}',{payload},'{hex:rr}')`
	seedVerification = `INSERT INTO verification_requests(id,candidate_id,payload_digest,payload,receipt,expires_at,state,reason,cleanup_state)
 VALUES('verification-{hex:vr}','{gen}','{hex:vr}',{payload},{payload},clock_timestamp()+interval '1 hour','failed','comparison-failed','complete')`
	seedRefusal = `INSERT INTO verification_refusals(verification_id,payload_digest,failure_digest) VALUES('verification-{hex:vr}','{hex:vr}','{hex:fd}')`
	seedBudget  = `INSERT INTO model_budgets(work_item_uuid,repository,source_sha,policy_digest,model,max_calls,max_input_bytes,max_output_bytes,expires_at)
 VALUES('{item}','{repo}','aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa','{hex:pd}','model',1,1,1,clock_timestamp()+interval '1 hour')`
	seedReviewForwarded = `INSERT INTO review_repair_handoffs(review_id,work_item_uuid,outcome,payload,payload_digest) VALUES('review-{hex:rr}','{item}','forwarded',{payload},'{hex:hp}')`
	seedReviewChild     = `INSERT INTO execution_repairs(work_item_uuid,parent_review_id,parent_candidate_id,parent_allocation_id,child_request_id,child_allocation_id,handoff_digest,child_payload,expires_at)
 VALUES('{item}','review-{hex:rr}','{gen}',gen_random_uuid(),'{gen}',gen_random_uuid(),'{hex:hd}',{payload},clock_timestamp()+interval '1 hour')`
	seedVerificationForwarded = `INSERT INTO verification_repair_handoffs(verification_id,work_item_uuid,outcome,payload,payload_digest) VALUES('verification-{hex:vr}','{item}','forwarded',{payload},'{hex:hp}')`
	seedVerificationChild     = `INSERT INTO execution_repairs(work_item_uuid,parent_verification_id,parent_candidate_id,parent_allocation_id,child_request_id,child_allocation_id,handoff_digest,child_payload,expires_at)
 VALUES('{item}','verification-{hex:vr}','{gen}',gen_random_uuid(),'{gen}',gen_random_uuid(),'{hex:hd}',{payload},clock_timestamp()+interval '1 hour')`
	seedBuildClaim = `UPDATE build_requests SET claim_token=gen_random_uuid(),claim_until=clock_timestamp() WHERE id='{build}'`
	seedSlot       = `INSERT INTO build_slots(slot_id,request_id,slot_digest,slot) VALUES('slot-{hex:sl}','{build}','{hex:sd}',{payload})`
	seedBrowser    = `INSERT INTO deployment_browser_intents(id,deployment_id,phase,claim_token,request,request_digest,snapshot,rollout,profile_digest,pod_digest,attempt_nonce,expires_at)
 VALUES('browser-{hex:bi}','{deploy}','baseline',gen_random_uuid(),{payload},'{hex:bq}',{payload},{payload},'{hex:bp}','{hex:bd}','{hex:bn}',clock_timestamp()+interval '10 seconds')`
	seedBrowserSend = `INSERT INTO deployment_browser_sends(id,claim_token) VALUES('browser-{hex:bi}',gen_random_uuid())`
	seedBrowserPod  = `INSERT INTO deployment_browser_pods(id,pod_uid) VALUES('browser-{hex:bi}',gen_random_uuid())`
)

// ago is a SQL timestamp d before the statement's clock.
func ago(d time.Duration) string { return "clock_timestamp()-interval '" + seconds(d) + "'" }

// Feedback intent seeds, one per journal, whose send started at the SQL
// timestamp started (the feedback intent age rule, issue #1756).
func stopFeedbackIntentSeed(started string) string {
	return `INSERT INTO stop_feedback(repository,issue_number,work_item_uuid,attempt,intake_generation,stage,stop,stopped_at,created_at,state,started_at)
 VALUES('{repo}',7,'{item}',1,1,'verification','verification-stopped',clock_timestamp()-interval '1 day',clock_timestamp()-interval '1 day','intent',` + started + `)`
}

func stopFeedbackNoteIntentSeed(started string) string {
	return `INSERT INTO stop_feedback(repository,issue_number,work_item_uuid,attempt,intake_generation,stage,stop,stopped_at,created_at,state,started_at,finished_at,comment_id,note_state,note_pull_request,note_created_at,note_started_at)
 VALUES('{repo}',8,'{item}',1,1,'verification','verification-stopped',clock_timestamp()-interval '1 day',clock_timestamp()-interval '1 day','sent',clock_timestamp()-interval '1 day',clock_timestamp()-interval '1 day',5,'intent',9,clock_timestamp()-interval '1 day',` + started + `)`
}

func admissionFeedbackIntentSeed(started string) string {
	return `INSERT INTO admission_feedback(repository,issue_number,revision,generation,decision,codes,reasons,created_at,state,started_at)
 VALUES('{repo}',7,'{hex:rev}',1,'rejected','scope','["scope"]',clock_timestamp()-interval '1 day','intent',` + started + `)`
}

func readinessFeedbackIntentSeed(started string) string {
	return `INSERT INTO readiness_feedback(repository,issue_number,held_since,cause,created_at,state,started_at)
 VALUES('{repo}',7,clock_timestamp()-interval '1 day','baseline-red',clock_timestamp()-interval '1 day','intent',` + started + `)`
}

// Seeds of the release manager's other forge journals (issue #1761), each
// with its bounded timestamp at the SQL timestamp at.
func strandingIntentSeed(started string) string {
	return `INSERT INTO merge_strandings(publication_id,repository,issue_number,generation,pull_request,branch,reason,first_observed_at,observed_at,state,started_at)
 VALUES('{pub}','{repo}',7,1,70,'ai-sdlc/issue-7-` + strings.Repeat("a", 32) + `','authority',clock_timestamp()-interval '1 day',clock_timestamp()-interval '1 day','intent',` + started + `)`
}

func retiredBranchSeed(finished string) string {
	return `INSERT INTO merge_strandings(publication_id,repository,issue_number,generation,pull_request,branch,reason,first_observed_at,observed_at,state,comment_id,started_at,finished_at,branch_state)
 VALUES('publication-{hex:rb}','{repo}',8,1,71,'ai-sdlc/issue-8-` + strings.Repeat("b", 32) + `','retried',clock_timestamp()-interval '1 day',clock_timestamp()-interval '1 day','superseded',4242,clock_timestamp()-interval '1 day',` + finished + `,'pending')`
}

func replyIntentSeed(created string) string {
	return `INSERT INTO external_review_replies(publication_id,thread_id,kind,code,body_sha256,resolve,created_at)
 VALUES('{pub}','PRRT_reply','not-applicable','outdated','` + qhex("body") + `',false,` + created + `)`
}

func resolveIntentSeed(started string) string {
	return `INSERT INTO external_review_replies(publication_id,thread_id,kind,code,body_sha256,resolve,created_at,state,finished_at,comment_id,resolve_state,resolve_started_at)
 VALUES('{pub}','PRRT_resolve','not-applicable','outdated','` + qhex("body") + `',true,clock_timestamp()-interval '1 day','sent',clock_timestamp()-interval '1 day','c1','intent',` + started + `)`
}

func roundSeed(deadline string) string {
	return `INSERT INTO external_review_rounds(id,publication_id,round,lineage,lineage_sha256,items,feedback_sha256,created_at,deadline_at)
 VALUES('external-repair-{hex:er}','{pub}',1,'[]','` + qhex("l") + `','[]','` + qhex("fb") + `',clock_timestamp()-interval '1 day',` + deadline + `)`
}

// in is a SQL timestamp d after the statement's clock.
func in(d time.Duration) string { return "clock_timestamp()+interval '" + seconds(d) + "'" }

// quiescenceClasses seeds, for each class, the smallest state that puts one
// row of the repository in it. Each must count exactly that class, refuse a
// disconnect (except awaitingMerge, which the drain parks or waits for) and
// leave every other repository quiescent.
var quiescenceClasses = []struct {
	name  string
	seed  []string
	want  RepositoryQuiescence
	drain bool // only the drain waits for it; a disconnect ends it
}{
	{"plain outbox by work item", []string{`INSERT INTO outbox(id,aggregate_type,aggregate_id,event_type,payload,correlation_id)
 VALUES(gen_random_uuid(),'work_item','{item}','WorkItemReady.v1',jsonb_build_object('note','` + quiescenceSentinel + `'),'c')`}, RepositoryQuiescence{Outbox: 1}, false},
	{"plain outbox by payload", []string{`INSERT INTO outbox(id,aggregate_type,aggregate_id,event_type,payload,correlation_id)
 VALUES(gen_random_uuid(),'release_gate','other','ReleaseGateDecided.v1',jsonb_build_object('repository','{repo}'),'c')`}, RepositoryQuiescence{Outbox: 1}, false},
	{"plain outbox by aggregate", []string{`INSERT INTO outbox(id,aggregate_type,aggregate_id,event_type,payload,correlation_id)
 VALUES(gen_random_uuid(),'admission','{repo}#7@r','IssueAdmissionDecided.v1','{}','c')`}, RepositoryQuiescence{Outbox: 1}, false},
	{"authorized outbox", []string{`INSERT INTO authorized_outbox(producer,event_id,target,operation,receipt,payload)
 VALUES('orchestrator',gen_random_uuid()::text,'verifier','verify',jsonb_build_object('repository','{repo}'),{payload})`}, RepositoryQuiescence{AuthorizedOutbox: 1}, false},
	{"claimed generation", []string{`UPDATE execution_requests SET state='claimed',stop_reason='',claim_token=gen_random_uuid(),claim_until=clock_timestamp()+interval '5 minutes' WHERE id='{gen}'`},
		RepositoryQuiescence{Executions: 1}, false},
	{"queued verification", []string{`INSERT INTO verification_requests(id,candidate_id,payload_digest,payload,receipt,expires_at)
 VALUES('verification-{hex:qv}','{gen}','{hex:qv}',{payload},{payload},clock_timestamp()+interval '1 hour')`}, RepositoryQuiescence{Verifications: 1}, false},
	{"queued review", []string{`INSERT INTO review_runs(id,verification_id,candidate_id,work_item_uuid,behavior_digest,profile_digest,configuration_digest,assignment_digest,expires_at)
 VALUES('review-{hex:qr}','verification-{hex:qr}','{gen}','{item}','` + qhex(1) + `','` + qhex(2) + `','` + qhex(3) + `','` + qhex(4) + `',clock_timestamp()+interval '1 hour')`},
		RepositoryQuiescence{Reviews: 1}, false},
	{"queued publication", []string{`UPDATE publication_requests SET state='queued',reason='' WHERE id='{pub}'`}, RepositoryQuiescence{Publications: 1}, false},
	{"queued merge", []string{`UPDATE merge_requests SET state='queued',reason='' WHERE id='{merge}'`}, RepositoryQuiescence{Merges: 1}, false},
	{"claimed delivery run", []string{`INSERT INTO delivery_runs(id,merge_id,module,repository,issue_number,source_sha,merge_record_sha256,merged_at,state,stage,claim_token,claim_until)
 VALUES('delivery-{hex:dr}','{merge}','api','{repo}',7,'` + strings.Repeat("a", 40) + `','{hex:mr}',clock_timestamp(),'claimed','build',gen_random_uuid(),clock_timestamp()+interval '5 minutes')`},
		RepositoryQuiescence{DeliveryRuns: 1}, false},
	{"queued build request", []string{`UPDATE build_requests SET state='queued',reason='' WHERE id='{build}'`}, RepositoryQuiescence{DeliveryRequests: 1}, false},
	{"queued terminal request", []string{`INSERT INTO terminal_requests(id,deployment_id,payload_digest,payload,receipt,configuration,plan,expires_at)
 VALUES('complete-{hex:tr}','{deploy}','{hex:tr}',{payload},{payload},{payload},{payload},clock_timestamp()+interval '1 hour')`},
		RepositoryQuiescence{TerminalRequests: 1}, false},
	{"fresh stranding intent", []string{`INSERT INTO merge_strandings(publication_id,repository,issue_number,generation,pull_request,branch,reason,state,started_at)
 VALUES('{pub}','{repo}',7,1,70,'ai-sdlc/issue-7-` + strings.Repeat("a", 32) + `','authority','intent',clock_timestamp())`}, RepositoryQuiescence{StrandingIntents: 1}, false},
	{"pending retired branch deletion", []string{`INSERT INTO merge_strandings(publication_id,repository,issue_number,generation,pull_request,branch,reason,state,comment_id,started_at,finished_at,branch_state)
 VALUES('{pub}','{repo}',7,1,70,'ai-sdlc/issue-7-` + strings.Repeat("b", 32) + `','retried','superseded',4242,clock_timestamp(),clock_timestamp(),'pending')`},
		RepositoryQuiescence{RetiredBranchDeletions: 1}, false},
	// Issue #1761: inside the send window, 30 seconds before the age (or
	// the deadline), a row is still work in flight.
	{"stranding intent inside its intent age", []string{strandingIntentSeed(ago(SupersessionIntentAge - 30*time.Second))}, RepositoryQuiescence{StrandingIntents: 1}, false},
	{"retired branch deletion inside its age", []string{retiredBranchSeed(ago(RetiredBranchAge - 30*time.Second))}, RepositoryQuiescence{RetiredBranchDeletions: 1}, false},
	{"external review reply intent inside its intent age", []string{replyIntentSeed(ago(ExternalReviewIntentAge - 30*time.Second))}, RepositoryQuiescence{ExternalReviewReplies: 1}, false},
	{"external review resolve intent inside its intent age", []string{resolveIntentSeed(ago(ExternalReviewIntentAge - 30*time.Second))}, RepositoryQuiescence{ExternalReviewReplies: 1}, false},
	{"planned external review round before its deadline", []string{roundSeed(in(30 * time.Second))}, RepositoryQuiescence{ExternalReviewRounds: 1}, false},
	{"uncertain merge effect", []string{`INSERT INTO merge_effects(request_id,token,request_digest) VALUES('{merge}',gen_random_uuid(),'{hex:me}')`},
		RepositoryQuiescence{UncertainEffects: 1}, false},
	{"uncertain publication effect", []string{`INSERT INTO publication_effects(request_id,kind,token,request_digest) VALUES('{pub}','branch',gen_random_uuid(),'{hex:pe}')`},
		RepositoryQuiescence{UncertainEffects: 1}, false},
	{"planned external review round", []string{`INSERT INTO external_review_rounds(id,publication_id,round,lineage,lineage_sha256,items,feedback_sha256,deadline_at)
 VALUES('external-repair-{hex:er}','{pub}',1,'[]','` + qhex("l") + `','[]','` + qhex("fb") + `',clock_timestamp()+interval '1 hour')`},
		RepositoryQuiescence{ExternalReviewRounds: 1}, false},
	{"external review reply intent", []string{`INSERT INTO external_review_replies(publication_id,thread_id,kind,code,body_sha256,resolve)
 VALUES('{pub}','PRRT_quiescence','not-applicable','outdated','` + qhex("body") + `',false)`}, RepositoryQuiescence{ExternalReviewReplies: 1}, false},
	{"external review resolve intent", []string{`INSERT INTO external_review_replies(publication_id,thread_id,kind,code,body_sha256,resolve,state,finished_at,comment_id,resolve_state,resolve_started_at)
 VALUES('{pub}','PRRT_resolve','not-applicable','outdated','` + qhex("body") + `',true,'sent',clock_timestamp(),'c1','intent',clock_timestamp())`},
		RepositoryQuiescence{ExternalReviewReplies: 1}, false},
	{"stop feedback intent", []string{`INSERT INTO stop_feedback(repository,issue_number,work_item_uuid,attempt,intake_generation,stage,stop,stopped_at,state,started_at)
 VALUES('{repo}',7,'{item}',1,1,'verification','verification-stopped',clock_timestamp(),'intent',clock_timestamp())`}, RepositoryQuiescence{FeedbackIntents: 1}, false},
	{"stop feedback note intent", []string{`INSERT INTO stop_feedback(repository,issue_number,work_item_uuid,attempt,intake_generation,stage,stop,stopped_at,state,started_at,finished_at,comment_id,note_state,note_pull_request,note_created_at,note_started_at)
 VALUES('{repo}',7,'{item}',1,1,'verification','verification-stopped',clock_timestamp(),'sent',clock_timestamp(),clock_timestamp(),5,'intent',9,clock_timestamp(),clock_timestamp())`}, RepositoryQuiescence{FeedbackIntents: 1}, false},
	{"pending stop feedback note", []string{`INSERT INTO stop_feedback(repository,issue_number,work_item_uuid,attempt,intake_generation,stage,stop,stopped_at,state,started_at,finished_at,comment_id,note_state,note_pull_request,note_created_at)
 VALUES('{repo}',7,'{item}',1,1,'verification','verification-stopped',clock_timestamp(),'uncertain',clock_timestamp(),clock_timestamp(),NULL,'pending',9,clock_timestamp())`}, RepositoryQuiescence{FeedbackIntents: 1}, false},
	{"admission feedback intent", []string{`INSERT INTO admission_feedback(repository,issue_number,revision,generation,decision,codes,reasons,state,started_at)
 VALUES('{repo}',7,'` + qhex("rev") + `',1,'rejected','scope','["scope"]','intent',clock_timestamp())`}, RepositoryQuiescence{FeedbackIntents: 1}, false},
	{"readiness feedback intent", []string{`INSERT INTO readiness_feedback(repository,issue_number,held_since,cause,state,started_at)
 VALUES('{repo}',7,clock_timestamp(),'baseline-red','intent',clock_timestamp())`}, RepositoryQuiescence{FeedbackIntents: 1}, false},
	// A feedback intent still inside its intent age (issue #1756) is work
	// in flight: its send may be mid-request.
	{"stop feedback intent inside its intent age", []string{stopFeedbackIntentSeed(ago(StopFeedbackIntentAge - time.Minute))}, RepositoryQuiescence{FeedbackIntents: 1}, false},
	{"stop feedback note intent inside its intent age", []string{stopFeedbackNoteIntentSeed(ago(StopFeedbackIntentAge - time.Minute))}, RepositoryQuiescence{FeedbackIntents: 1}, false},
	{"admission feedback intent inside its intent age", []string{admissionFeedbackIntentSeed(ago(AdmissionFeedbackIntentAge - time.Minute))}, RepositoryQuiescence{FeedbackIntents: 1}, false},
	{"readiness feedback intent inside its intent age", []string{readinessFeedbackIntentSeed(ago(ReadinessFeedbackIntentAge - time.Minute))}, RepositoryQuiescence{FeedbackIntents: 1}, false},
	{"sent verification handoff without request", []string{`INSERT INTO verification_handoffs(candidate_id,command_id,payload_digest,state)
 VALUES('{gen}','verification-{hex:vh}','{hex:vh}','sent')`}, RepositoryQuiescence{VerificationHandoffs: 1}, false},
	{"pending stop feedback", []string{`INSERT INTO stop_feedback(repository,issue_number,work_item_uuid,attempt,intake_generation,stage,stop,stopped_at)
 VALUES('{repo}',7,'{item}',1,1,'verification','verification-stopped',clock_timestamp())`}, RepositoryQuiescence{FeedbackIntents: 1}, false},
	{"captured candidate without verification handoff", []string{`INSERT INTO execution_lifecycles(request_id,claim_token,claim_until,binding_digest,source_digest,source_bytes,namespace,pod_name,config_name,phase,cleanup_state)
 VALUES('{gen}',gen_random_uuid(),clock_timestamp(),'{hex:lkb}','{hex:lks}',1,'ai-sdlc-executions','executor-'||gen_random_uuid()::text||'-1','assignment-'||left('{hex:lkc}',32),'candidate-captured','complete')`}, RepositoryQuiescence{PendingHandoffs: 1}, false},
	{"passed verification without review", []string{`INSERT INTO verification_requests(id,candidate_id,payload_digest,payload,receipt,expires_at,state,cleanup_state,proof,claim_token,claim_until)
 VALUES('verification-{hex:pv}','{gen}','{hex:pv}',{payload},{payload},clock_timestamp()+interval '1 hour','passed','complete',{payload},gen_random_uuid(),clock_timestamp())`},
		RepositoryQuiescence{PendingHandoffs: 1}, false},
	{"passed review without publication handoff", []string{`INSERT INTO review_runs(id,verification_id,candidate_id,work_item_uuid,behavior_digest,profile_digest,configuration_digest,assignment_digest,expires_at,state,cleanup_state,proof,claim_token,claim_until)
 VALUES('review-{hex:pr}','verification-{hex:pr}','{gen}','{item}','{hex:a}','{hex:b}','{hex:c}','{hex:d}',clock_timestamp()+interval '1 hour','passed','complete',{payload},gen_random_uuid(),clock_timestamp())`},
		RepositoryQuiescence{PendingHandoffs: 1}, false},
	{"publication handoff without request", []string{`INSERT INTO review_runs(id,verification_id,candidate_id,work_item_uuid,behavior_digest,profile_digest,configuration_digest,assignment_digest,expires_at,state,cleanup_state,proof,claim_token,claim_until)
 VALUES('review-{hex:ph}','verification-{hex:ph}','{gen}','{item}','{hex:a}','{hex:b}','{hex:c}','{hex:d}',clock_timestamp()+interval '1 hour','passed','complete',{payload},gen_random_uuid(),clock_timestamp())`,
		`INSERT INTO publication_handoffs(review_id,command_id,payload_digest) VALUES('review-{hex:ph}','publication-{hex:ph}','{hex:ph}')`},
		RepositoryQuiescence{PendingHandoffs: 1}, false},
	{"generation cleanup pending", []string{`INSERT INTO execution_lifecycles(request_id,claim_token,claim_until,binding_digest,source_digest,source_bytes,namespace,pod_name,config_name,phase,cleanup_state)
 VALUES('{gen}',gen_random_uuid(),clock_timestamp(),'{hex:lpb}','{hex:lps}',1,'ai-sdlc-executions','executor-'||gen_random_uuid()::text||'-1','assignment-'||left('{hex:lpc}',32),'candidate-captured','pending')`}, RepositoryQuiescence{Cleanups: 1}, false},
	{"verification cleanup pending", []string{`INSERT INTO verification_requests(id,candidate_id,payload_digest,payload,receipt,expires_at,state,reason)
 VALUES('verification-{hex:vc}','{gen}','{hex:vc}',{payload},{payload},clock_timestamp()+interval '1 hour','failed','rejected')`}, RepositoryQuiescence{Cleanups: 1}, false},
	{"review cleanup pending", []string{`INSERT INTO review_runs(id,verification_id,candidate_id,work_item_uuid,behavior_digest,profile_digest,configuration_digest,assignment_digest,expires_at,state,reason)
 VALUES('review-{hex:rc}','verification-{hex:rc}','{gen}','{item}','{hex:a}','{hex:b}','{hex:c}','{hex:d}',clock_timestamp()+interval '1 hour','failed','rejected')`},
		RepositoryQuiescence{Cleanups: 1}, false},
	{"pending review repair", []string{`INSERT INTO review_runs(id,verification_id,candidate_id,work_item_uuid,behavior_digest,profile_digest,configuration_digest,assignment_digest,expires_at,state,reason,cleanup_state)
 VALUES('review-{hex:rr}','verification-{hex:rr}','{gen}','{item}','{hex:a}','{hex:b}','{hex:c}','{hex:d}',clock_timestamp()+interval '1 hour','failed','request-changes','complete')`,
		`INSERT INTO review_feedback(review_id,decision,digest) VALUES('review-{hex:rr}',{payload},'{hex:rr}')`}, RepositoryQuiescence{PendingRepairs: 1}, false},
	{"pending verification refusal", []string{`INSERT INTO verification_requests(id,candidate_id,payload_digest,payload,receipt,expires_at,state,reason,cleanup_state)
 VALUES('verification-{hex:vr}','{gen}','{hex:vr}',{payload},{payload},clock_timestamp()+interval '1 hour','failed','comparison-failed','complete')`,
		`INSERT INTO verification_refusals(verification_id,payload_digest,failure_digest) VALUES('verification-{hex:vr}','{hex:vr}','{hex:fd}')`}, RepositoryQuiescence{PendingRepairs: 1}, false},
	{"pending review repair of an expired original", []string{seedReview, seedFeedback, `UPDATE execution_requests SET expires_at=clock_timestamp()-interval '1 second' WHERE id='{gen}'`},
		RepositoryQuiescence{PendingRepairs: 1}, false},
	{"review repair decision without stop", []string{seedReview, seedFeedback, seedBudget,
		`INSERT INTO review_repair_handoffs(review_id,work_item_uuid,outcome) VALUES('review-{hex:rr}','{item}','not-authorized')`}, RepositoryQuiescence{PendingRepairs: 1}, false},
	{"forwarded review repair without child", []string{seedReview, seedFeedback, seedBudget, seedReviewForwarded}, RepositoryQuiescence{PendingRepairs: 1}, false},
	{"forwarded verification repair without child", []string{seedVerification, seedRefusal, seedBudget, seedVerificationForwarded}, RepositoryQuiescence{PendingRepairs: 1}, false},
	{"build cleanup pending", []string{seedBuildClaim, seedSlot}, RepositoryQuiescence{Cleanups: 1}, false},
	{"browser cleanup pending", []string{seedBrowser, seedBrowserSend, seedBrowserPod}, RepositoryQuiescence{Cleanups: 1}, false},
	{"merged without build request", []string{`INSERT INTO intake_heads(repository,issue_number,content_key,generation) VALUES('{repo}',7,'{hex:ck}',1)`,
		`INSERT INTO intake_observations(repository,issue_number,generation,config_digest,authority_revision,content_key,observed_at) VALUES('{repo}',7,1,'{hex:cd}','{hex:ar}','{hex:ck}',clock_timestamp())`, `DELETE FROM build_requests WHERE merge_id='{merge}'`, `UPDATE merge_requests SET state='merged',reason='',claim_token=gen_random_uuid(),claim_until=clock_timestamp(),proof={payload},merged_at=clock_timestamp() WHERE id='{merge}'`},
		RepositoryQuiescence{ReleaseHandoffs: 1}, false},
	{"built without provenance request", []string{`INSERT INTO intake_heads(repository,issue_number,content_key,generation) VALUES('{repo}',7,'{hex:ck}',1)`,
		`INSERT INTO intake_observations(repository,issue_number,generation,config_digest,authority_revision,content_key,observed_at) VALUES('{repo}',7,1,'{hex:cd}','{hex:ar}','{hex:ck}',clock_timestamp())`, `DELETE FROM provenance_requests WHERE build_id='{build}'`, `UPDATE build_requests SET state='built',reason='',claim_token=gen_random_uuid(),claim_until=clock_timestamp() WHERE id='{build}'`},
		RepositoryQuiescence{ReleaseHandoffs: 1}, false},
	{"verified without promotion request", []string{`INSERT INTO intake_heads(repository,issue_number,content_key,generation) VALUES('{repo}',7,'{hex:ck}',1)`,
		`INSERT INTO intake_observations(repository,issue_number,generation,config_digest,authority_revision,content_key,observed_at) VALUES('{repo}',7,1,'{hex:cd}','{hex:ar}','{hex:ck}',clock_timestamp())`, `DELETE FROM promotion_requests WHERE provenance_id='{prov}'`, `UPDATE provenance_requests SET state='verified',reason='',claim_token=gen_random_uuid() WHERE id='{prov}'`},
		RepositoryQuiescence{ReleaseHandoffs: 1}, false},
	{"planned without deployment request", []string{`INSERT INTO intake_heads(repository,issue_number,content_key,generation) VALUES('{repo}',7,'{hex:ck}',1)`,
		`INSERT INTO intake_observations(repository,issue_number,generation,config_digest,authority_revision,content_key,observed_at) VALUES('{repo}',7,1,'{hex:cd}','{hex:ar}','{hex:ck}',clock_timestamp())`, `DELETE FROM deployment_requests WHERE promotion_id='{promo}'`, `UPDATE promotion_requests SET state='planned',reason='',claim_token=gen_random_uuid() WHERE id='{promo}'`},
		RepositoryQuiescence{ReleaseHandoffs: 1}, false},
	{"deployed without terminal request", []string{`INSERT INTO intake_heads(repository,issue_number,content_key,generation) VALUES('{repo}',7,'{hex:ck}',1)`,
		`INSERT INTO intake_observations(repository,issue_number,generation,config_digest,authority_revision,content_key,observed_at) VALUES('{repo}',7,1,'{hex:cd}','{hex:ar}','{hex:ck}',clock_timestamp())`, `UPDATE deployment_requests SET state='deployed',reason='',claim_token=gen_random_uuid() WHERE id='{deploy}'`},
		RepositoryQuiescence{ReleaseHandoffs: 1}, false},
	{"completed terminal without production handoff", []string{`INSERT INTO terminal_requests(id,deployment_id,payload_digest,payload,receipt,configuration,plan,expires_at,state,claim_token,completed_at)
 VALUES('complete-{hex:rt}','{deploy}','{hex:rt}',{payload},{payload},{payload},{payload},clock_timestamp()+interval '1 hour','completed',gen_random_uuid(),clock_timestamp())`},
		RepositoryQuiescence{ReleaseHandoffs: 1}, false},
	{"publication awaiting merge after a not-sent attempt", []string{`UPDATE publication_requests SET state='published',reason='',claim_token=gen_random_uuid(),claim_until=clock_timestamp()+interval '1 minute',plan_digest='{hex:plan}',commit_time=clock_timestamp(),proof={payload} WHERE id='{pub}'`,
		`UPDATE merge_requests SET reason='not-sent' WHERE id='{merge}'`}, RepositoryQuiescence{AwaitingMerge: 1}, true},
	{"publication awaiting merge", []string{`DELETE FROM merge_requests WHERE id='{merge}'`, `UPDATE publication_requests SET state='published',reason='',claim_token=gen_random_uuid(),claim_until=clock_timestamp()+interval '1 minute',plan_digest='{hex:plan}',commit_time=clock_timestamp(),proof={payload} WHERE id='{pub}'`},
		RepositoryQuiescence{AwaitingMerge: 1}, true},
}

// endedByDisconnect are the classes that count only for a running work
// item: the disconnect fails the work item, which ends them, so it admits
// them instead of refusing.
var endedByDisconnect = map[string]bool{
	"passed review without publication handoff": true, "merged without build request": true, "built without provenance request": true,
	"verified without promotion request": true, "planned without deployment request": true, "deployed without terminal request": true,
	"completed terminal without production handoff": true,
}

func TestRepositoryQuiescenceCountsEachClass(t *testing.T) {
	admin := testDB(t)
	ctx := context.Background()
	for _, c := range quiescenceClasses {
		t.Run(c.name, func(t *testing.T) {
			rebound(t, admin)
			f := newQuiescenceFixture(t, admin)
			other := newQuiescenceFixture(t, admin)
			if q := f.inspect(); q != (RepositoryQuiescence{}) || q.Busy() || !q.Quiescent(false) || q.Summary() != "none" {
				t.Fatal("the seeded repository is not quiescent before the class", q.Summary())
			}
			f.seed(c.seed...)
			q := f.inspect()
			if q != c.want {
				t.Fatalf("counts %s, want %s", q.Summary(), c.want.Summary())
			}
			if o := other.inspect(); o != (RepositoryQuiescence{}) {
				t.Fatal("another repository counted the class", o.Summary())
			}
			if q.Quiescent(false) {
				t.Fatal("a repository with the class is quiescent")
			}
			if c.drain {
				// Awaiting merge is no work in flight: the drain parks it only
				// when told to, and a disconnect ends it.
				if q.Busy() || !q.Quiescent(true) {
					t.Fatal("awaiting merge is work in flight or cannot be parked")
				}
				return
			}
			if !q.Busy() || q.Quiescent(true) {
				t.Fatal("work in flight is parked as awaiting merge")
			}
			if endedByDisconnect[c.name] {
				// Only a running work item's review is handed on: the
				// disconnect fails the work item, which ends it.
				if result, err := admin.DisconnectRepository(ctx, quiescenceConnection(f.repository)); err != nil || result.WorkItems != 1 {
					t.Fatal("a disconnect did not end a pending review handoff", result, err)
				}
				return
			}
			before := f.snapshot()
			_, err := admin.DisconnectRepository(ctx, quiescenceConnection(f.repository))
			var busy RepositoryBusyError
			if !errors.Is(err, ErrRepositoryBusy) || !errors.As(err, &busy) || busy.Counts != c.want {
				t.Fatal("a disconnect with work in flight was not refused with its counts", err)
			}
			if !strings.Contains(err.Error(), c.want.Summary()) || strings.Contains(err.Error(), quiescenceSentinel) || strings.Contains(err.Error(), f.repository) {
				t.Fatal("the refusal does not name only the counts", err)
			}
			if f.snapshot() != before {
				t.Fatal("a refused disconnect changed the repository")
			}
		})
	}
}

// Rows that ended, or that can no longer produce an effect, are quiescent:
// a queued generation (a disconnect stops it, and the drain still waits for
// it), terminal rows, a delivered or exhausted message, an effect known
// unsent, finished feedback, a handoff whose request exists or whose
// generation expired, and a publication that merged.
func TestRepositoryQuiescenceIgnoresEndedWork(t *testing.T) {
	admin := testDB(t)
	ctx := context.Background()
	rebound(t, admin)
	f := newQuiescenceFixture(t, admin)
	f.seed(`UPDATE execution_requests SET state='queued',stop_reason='' WHERE id='{gen}'`)
	if q := f.inspect(); q != (RepositoryQuiescence{Executions: 1}) {
		t.Fatal("a queued generation is not counted", q.Summary())
	}
	result, err := admin.DisconnectRepository(ctx, quiescenceConnection(f.repository))
	if err != nil || result.Executions != 1 || result.WorkItems != 1 {
		t.Fatal("a disconnect did not stop the queued generation", result, err)
	}
	if q := f.inspect(); q != (RepositoryQuiescence{}) {
		t.Fatal("the disconnected repository is not quiescent", q.Summary())
	}

	g := newQuiescenceFixture(t, admin)
	g.seed(
		`INSERT INTO outbox(id,aggregate_type,aggregate_id,event_type,payload,correlation_id,published_at) VALUES(gen_random_uuid(),'work_item','{item}','WorkItemReady.v1','{}','c',clock_timestamp())`,
		`INSERT INTO authorized_outbox(producer,event_id,target,operation,receipt,payload,exhausted,attempts) VALUES('orchestrator',gen_random_uuid()::text,'verifier','verify',jsonb_build_object('repository','{repo}'),{payload},true,8)`,
		`INSERT INTO authorized_outbox(producer,event_id,target,operation,receipt,payload,published_at) VALUES('orchestrator',gen_random_uuid()::text,'verifier','verify',jsonb_build_object('repository','{repo}'),{payload},clock_timestamp())`,
		`INSERT INTO merge_effects(request_id,token,request_digest,not_sent_at) VALUES('{merge}',gen_random_uuid(),'{hex:ns}',clock_timestamp())`,
		`INSERT INTO merge_strandings(publication_id,repository,issue_number,generation,pull_request,branch,reason) VALUES('{pub}','{repo}',7,1,70,'ai-sdlc/issue-7-`+strings.Repeat("c", 32)+`','authority')`,
		`INSERT INTO stop_feedback(repository,issue_number,work_item_uuid,attempt,intake_generation,stage,stop,stopped_at,state,started_at,finished_at,comment_id)
 VALUES('{repo}',7,'{item}',1,1,'verification','verification-stopped',clock_timestamp(),'sent',clock_timestamp(),clock_timestamp(),5)`,
		`INSERT INTO readiness_feedback(repository,issue_number,held_since,cause,state,finished_at) VALUES('{repo}',8,clock_timestamp(),'baseline-red','superseded',clock_timestamp())`,
		`INSERT INTO execution_lifecycles(request_id,claim_token,claim_until,binding_digest,source_digest,source_bytes,namespace,pod_name,config_name,phase,cleanup_state)
 VALUES('{gen}',gen_random_uuid(),clock_timestamp(),'{hex:leb}','{hex:les}',1,'ai-sdlc-executions','executor-'||gen_random_uuid()::text||'-1','assignment-'||left('{hex:lec}',32),'candidate-captured','complete')`,
		`INSERT INTO verification_handoffs(candidate_id,command_id,payload_digest,state) VALUES('{gen}','verification-{hex:vx}','{hex:vx}','sent')`,
		`UPDATE execution_requests SET expires_at=clock_timestamp()-interval '1 second' WHERE id='{gen}'`,
		`UPDATE publication_requests SET state='published',reason='',claim_token=gen_random_uuid(),claim_until=clock_timestamp()+interval '1 minute',plan_digest='{hex:plan}',commit_time=clock_timestamp(),proof={payload} WHERE id='{pub}'`,
		`UPDATE merge_requests SET state='merged',reason='',claim_token=gen_random_uuid(),claim_until=clock_timestamp()+interval '1 minute',proof={payload},merged_at=clock_timestamp() WHERE id='{merge}'`,
	)
	if q := g.inspect(); q != (RepositoryQuiescence{}) {
		t.Fatal("ended work is counted", q.Summary())
	}
	// A captured candidate of an expired generation can no longer be handed
	// on.
	e := newQuiescenceFixture(t, admin)
	e.seed(`INSERT INTO execution_lifecycles(request_id,claim_token,claim_until,binding_digest,source_digest,source_bytes,namespace,pod_name,config_name,phase,cleanup_state)
 VALUES('{gen}',gen_random_uuid(),clock_timestamp(),'{hex:xb}','{hex:xs}',1,'ai-sdlc-executions','executor-'||gen_random_uuid()::text||'-1','assignment-'||left('{hex:xc}',32),'candidate-captured','complete')`,
		`UPDATE execution_requests SET expires_at=clock_timestamp()-interval '1 second' WHERE id='{gen}'`)
	if q := e.inspect(); q != (RepositoryQuiescence{}) {
		t.Fatal("an expired captured candidate is counted", q.Summary())
	}
}

// Disconnecting the repository the installation serves is refused: the
// rotation rebinds to another repository, and records it, first. With no
// connection record at all it is refused too.
func TestDisconnectRefusesTheServedRepository(t *testing.T) {
	admin := testDB(t)
	ctx := context.Background()
	rebound(t, admin)
	f := newQuiescenceFixture(t, admin)
	if _, err := admin.Pool.Exec(emptyRepositoryConnections); err != nil {
		t.Fatal(err)
	}
	before := f.snapshot()
	if _, err := admin.DisconnectRepository(ctx, quiescenceConnection(f.repository)); !errors.Is(err, ErrRepositoryServed) || f.snapshot() != before {
		t.Fatal("a disconnect with no connection record was admitted", err)
	}
	if err := admin.RecordRepositoryConnection(ctx, quiescenceConnection(f.repository)); err != nil {
		t.Fatal(err)
	}
	before = f.snapshot()
	if _, err := admin.DisconnectRepository(ctx, quiescenceConnection(f.repository)); !errors.Is(err, ErrRepositoryServed) || f.snapshot() != before {
		t.Fatal("the served repository was disconnected", err)
	}
	// Once the installation records another repository, the departing one
	// disconnects.
	if err := admin.RecordRepositoryConnection(ctx, quiescenceConnection("quiescence/elsewhere")); err != nil {
		t.Fatal(err)
	}
	if result, err := admin.DisconnectRepository(ctx, quiescenceConnection(f.repository)); err != nil || result.WorkItems != 1 {
		t.Fatal("the departing repository did not disconnect after the rebind", result, err)
	}
}

// Stale feedback intents never hold a disconnect (issue #1756): with every
// feedback journal's producer gone, intents at or past their intent age do
// not refuse it, and the disconnect leaves them in intent for the release
// manager's sweep rather than writing the journals itself. The same intents
// inside their age refuse it, naming only the count.
func TestDisconnectAdmitsStaleFeedbackIntents(t *testing.T) {
	admin := testDB(t)
	ctx := context.Background()
	intents := func(f quiescenceFixture) string {
		t.Helper()
		var s string
		if err := admin.Pool.QueryRow(`SELECT concat_ws('|',
 (SELECT string_agg(issue_number||':'||state||':'||coalesce(note_state,''),',' ORDER BY issue_number) FROM stop_feedback WHERE repository=$1),
 (SELECT string_agg(issue_number||':'||state,',' ORDER BY issue_number) FROM admission_feedback WHERE repository=$1),
 (SELECT string_agg(issue_number||':'||state,',' ORDER BY issue_number) FROM readiness_feedback WHERE repository=$1))`, f.repository).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	seeds := func(stop, admission, readiness string) []string {
		return []string{stopFeedbackIntentSeed(stop), stopFeedbackNoteIntentSeed(stop), admissionFeedbackIntentSeed(admission), readinessFeedbackIntentSeed(readiness)}
	}

	rebound(t, admin)
	fresh := newQuiescenceFixture(t, admin)
	fresh.seed(seeds(ago(StopFeedbackIntentAge-time.Minute), ago(AdmissionFeedbackIntentAge-time.Minute), ago(ReadinessFeedbackIntentAge-time.Minute))...)
	before, journals := fresh.snapshot(), intents(fresh)
	_, err := admin.DisconnectRepository(ctx, quiescenceConnection(fresh.repository))
	var busy RepositoryBusyError
	if !errors.As(err, &busy) || busy.Counts != (RepositoryQuiescence{FeedbackIntents: 4}) {
		t.Fatal("fresh feedback intents did not refuse the disconnect with their count", err)
	}
	if fresh.snapshot() != before || intents(fresh) != journals {
		t.Fatal("a refused disconnect changed the repository")
	}

	for name, started := range map[string][3]string{
		"past":      {ago(StopFeedbackIntentAge + time.Minute), ago(AdmissionFeedbackIntentAge + time.Minute), ago(ReadinessFeedbackIntentAge + time.Minute)},
		"just past": {ago(StopFeedbackIntentAge), ago(AdmissionFeedbackIntentAge), ago(ReadinessFeedbackIntentAge)},
	} {
		t.Run(name, func(t *testing.T) {
			rebound(t, admin)
			f := newQuiescenceFixture(t, admin)
			f.seed(seeds(started[0], started[1], started[2])...)
			if q := f.inspect(); q != (RepositoryQuiescence{}) {
				t.Fatal("stale feedback intents are counted", q.Summary())
			}
			journals := intents(f)
			if result, err := admin.DisconnectRepository(ctx, quiescenceConnection(f.repository)); err != nil || result.WorkItems != 1 {
				t.Fatal("stale feedback intents held the disconnect", result, err)
			}
			if got := intents(f); got != journals || strings.Count(got, "intent") != 4 {
				t.Fatal("the disconnect wrote the feedback journals", got)
			}
		})
	}
}

// Issue #1761: with every producer gone (nothing sweeps, selects or sends),
// a repository whose only rows are aged ones, one of every bounded class, is
// quiescent, so the drain, which polls only this report, ends, and the
// disconnect is admitted. Aging changes no row: only the disconnect records
// its stale supersession intent uncertain, as before.
func TestRepositoryQuiescenceWithOnlyAgedRowsAndNoProducers(t *testing.T) {
	admin := testDB(t)
	ctx := context.Background()
	rebound(t, admin)
	f := newQuiescenceFixture(t, admin)
	f.seed(stopFeedbackIntentSeed(ago(StopFeedbackIntentAge+time.Minute)), stopFeedbackNoteIntentSeed(ago(StopFeedbackIntentAge+time.Minute)),
		admissionFeedbackIntentSeed(ago(AdmissionFeedbackIntentAge+time.Minute)), readinessFeedbackIntentSeed(ago(ReadinessFeedbackIntentAge+time.Minute)),
		strandingIntentSeed(ago(SupersessionIntentAge+time.Minute)), retiredBranchSeed(ago(RetiredBranchAge+time.Minute)),
		replyIntentSeed(ago(ExternalReviewIntentAge+time.Minute)), resolveIntentSeed(ago(ExternalReviewIntentAge+time.Minute)), roundSeed(ago(time.Minute)))
	rows := func() string {
		t.Helper()
		var s string
		if err := admin.Pool.QueryRow(`SELECT concat_ws('|',
 (SELECT string_agg(issue_number||':'||state||':'||coalesce(note_state,''),',' ORDER BY issue_number) FROM stop_feedback WHERE repository=$1),
 (SELECT string_agg(state,',') FROM admission_feedback WHERE repository=$1),
 (SELECT string_agg(state,',') FROM readiness_feedback WHERE repository=$1),
 (SELECT string_agg(issue_number||':'||state||':'||coalesce(branch_state,''),',' ORDER BY issue_number) FROM merge_strandings WHERE repository=$1),
 (SELECT string_agg(thread_id||':'||state||':'||resolve_state,',' ORDER BY thread_id) FROM external_review_replies WHERE publication_id=$2),
 (SELECT string_agg(state,',') FROM external_review_rounds WHERE publication_id=$2))`, f.repository, f.publication).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	const seeded = "7:intent:,8:sent:intent|intent|intent|7:intent:,8:superseded:pending|PRRT_reply:intent:none,PRRT_resolve:sent:intent|planned"
	if got := rows(); got != seeded {
		t.Fatal("seeded rows", got)
	}
	// Every poll of the drain sees the same quiescent report: no producer
	// has to run for the rows to stop counting.
	for range 3 {
		if q := f.inspect(); q != (RepositoryQuiescence{}) || !q.Quiescent(false) {
			t.Fatal("aged rows hold the drain", q.Summary())
		}
	}
	if rows() != seeded {
		t.Fatal("an inspection changed a row")
	}
	result, err := admin.DisconnectRepository(ctx, quiescenceConnection(f.repository))
	if err != nil || result.WorkItems != 1 || result.StaleIntents != 1 {
		t.Fatal("aged rows held the disconnect", result, err)
	}
	if got := rows(); got != strings.Replace(seeded, "7:intent:,8:superseded", "7:uncertain:,8:superseded", 1) {
		t.Fatal("the disconnect changed more than its stale supersession intent", got)
	}
}

// A verification handoff written concurrently with a disconnect, at READ
// COMMITTED, is never missed: the disconnect waits for the writer's commit
// and then refuses, naming the handoff, with nothing changed.
func TestDisconnectWaitsForAConcurrentHandoff(t *testing.T) {
	admin := testDB(t)
	ctx := context.Background()
	rebound(t, admin)
	f := newQuiescenceFixture(t, admin)
	writer, err := admin.Pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err = writer.Exec(`SET LOCAL session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	if _, err = writer.Exec(`INSERT INTO verification_handoffs(candidate_id,command_id,payload_digest,state) VALUES($1,$2,$3,'sent')`,
		f.generation, "verification-"+qhex(f.repository, "race"), qhex(f.repository, "race")); err != nil {
		t.Fatal(err)
	}
	before := f.snapshot()
	type outcome struct {
		result RepositoryDisconnect
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := admin.DisconnectRepository(ctx, quiescenceConnection(f.repository))
		done <- outcome{result, err}
	}()
	select {
	case o := <-done:
		t.Fatal("a disconnect did not wait for a concurrent handoff", o.result, o.err)
	case <-time.After(500 * time.Millisecond):
	}
	if err = writer.Commit(); err != nil {
		t.Fatal(err)
	}
	o := <-done
	var busy RepositoryBusyError
	if !errors.As(o.err, &busy) || busy.Counts != (RepositoryQuiescence{VerificationHandoffs: 1}) {
		t.Fatal("a disconnect missed a concurrent handoff", o.result, o.err)
	}
	if f.snapshot() != before {
		t.Fatal("a refused disconnect changed the repository")
	}
}

// The inspection is the maintenance identity's: a role without row security
// bypass is refused, as is an invalid repository.
func TestRepositoryQuiescenceInspectionRefusals(t *testing.T) {
	admin := testDB(t)
	ctx := context.Background()
	if _, err := admin.InspectRepositoryQuiescence(ctx, "not a repository"); !errors.Is(err, ErrRepositoryQuiescence) {
		t.Fatal("an invalid repository was inspected", err)
	}
	// A component identity is refused (Postgres also refuses its reads with
	// row security off; the role check names the requirement).
	component := newFeedbackFixture(t).recorder
	if _, err := component.InspectRepositoryQuiescence(ctx, "a/b"); !errors.Is(err, ErrRepositoryMaintenanceIdentity) {
		t.Fatal("a component identity inspected a repository", err)
	}
	var nilDB *DB
	if _, err := nilDB.InspectRepositoryQuiescence(ctx, "a/b"); !errors.Is(err, ErrRepositoryQuiescence) {
		t.Fatal("a nil database was inspected", err)
	}
	conn, err := admin.Pool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// A maintenance transaction holding the lock exclusively (a migration,
	// fence or disconnect) refuses the inspection instead of blocking it.
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`SELECT pg_advisory_xact_lock(73421019)`); err != nil {
		t.Fatal(err)
	}
	_, err = admin.InspectRepositoryQuiescence(ctx, "a/b")
	if !errors.Is(err, ErrRepositoryQuiescence) || errors.Is(err, ErrRepositoryMaintenanceIdentity) {
		t.Fatal("an inspection ran under an exclusive maintenance lock, or called it a permanent refusal", err)
	}
	// Issue #1686: the refusal names the lock, so a drain reports it.
	if reason := QuiescenceRefusalReason(err); reason != QuiescenceReasonLockBusy || err.Error() != "repository quiescence inspection refused: maintenance-lock-busy" {
		t.Fatal("an exclusive maintenance lock was not reported as maintenance-lock-busy", reason, err)
	}
}

// Issue #1686: every refusal names a fixed reason class. The invalid
// repository and the missing pool are told apart from the lock, and a
// statement that waits past the lock timeout (a table the query reads held
// ACCESS EXCLUSIVE) is a statement-timeout, not a busy lock.
func TestRepositoryQuiescenceRefusalReasons(t *testing.T) {
	admin := testDB(t)
	ctx := context.Background()
	if _, err := admin.InspectRepositoryQuiescence(ctx, "not a repository"); QuiescenceRefusalReason(err) != QuiescenceReasonInvalidRequest {
		t.Fatal("an invalid repository was not an invalid request", err)
	}
	var nilDB *DB
	if _, err := nilDB.InspectRepositoryQuiescence(ctx, "a/b"); QuiescenceRefusalReason(err) != QuiescenceReasonConnectionFailed {
		t.Fatal("a missing database was not a failed connection", err)
	}
	conn, err := admin.Pool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`LOCK TABLE public.outbox IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	_, err = admin.InspectRepositoryQuiescence(ctx, "a/b")
	if reason := QuiescenceRefusalReason(err); reason != QuiescenceReasonStatementTimeout || !errors.Is(err, ErrRepositoryQuiescence) {
		t.Fatal("a statement past its lock timeout was not a statement-timeout", reason, err)
	}
	if elapsed := time.Since(started); elapsed > 9*time.Second {
		t.Fatal("the inspection waited past its own bounds", elapsed)
	}
	// The shared lock was granted: the timeout is not the maintenance lock.
	if strings.Contains(err.Error(), QuiescenceReasonLockBusy) {
		t.Fatal("a statement timeout was reported as a busy lock", err)
	}
}

// The classifier reads only error types and SQLSTATE codes, and returns only
// its fixed vocabulary.
func TestQuiescenceRefusalReasonClassifies(t *testing.T) {
	sentinel := "private-sentinel"
	for _, c := range []struct {
		err    error
		reason string
	}{
		{RepositoryQuiescenceRefusal{Reason: QuiescenceReasonLockBusy}, QuiescenceReasonLockBusy},
		{fmt.Errorf("wrapped: %w", RepositoryQuiescenceRefusal{Reason: QuiescenceReasonStatementTimeout}), QuiescenceReasonStatementTimeout},
		{RepositoryQuiescenceRefusal{Reason: sentinel}, QuiescenceReasonQueryFailed},
		{&pgconn.PgError{Code: "57014", Message: sentinel}, QuiescenceReasonStatementTimeout},
		{&pgconn.PgError{Code: "55P03", Message: sentinel}, QuiescenceReasonStatementTimeout},
		{&pgconn.PgError{Code: "08006", Message: sentinel}, QuiescenceReasonConnectionFailed},
		{&pgconn.PgError{Code: "57P01", Message: sentinel}, QuiescenceReasonConnectionFailed},
		{&pgconn.PgError{Code: "42P01", Message: sentinel}, QuiescenceReasonQueryFailed},
		{fmt.Errorf("begin transaction: %w", context.DeadlineExceeded), QuiescenceReasonStatementTimeout},
		{driver.ErrBadConn, QuiescenceReasonConnectionFailed},
		{io.ErrUnexpectedEOF, QuiescenceReasonConnectionFailed},
		{sql.ErrConnDone, QuiescenceReasonConnectionFailed},
		{&net.OpError{Op: "dial", Err: errors.New(sentinel)}, QuiescenceReasonConnectionFailed},
		{errors.New(sentinel), QuiescenceReasonQueryFailed},
	} {
		if got := QuiescenceRefusalReason(c.err); got != c.reason {
			t.Errorf("%T classified as %q, want %q", c.err, got, c.reason)
		}
		if refusal := quiescenceRefusal(c.err); strings.Contains(refusal.Error(), sentinel) || !errors.Is(refusal, ErrRepositoryQuiescence) {
			t.Errorf("a refusal echoed its cause or lost its kind: %v", refusal)
		}
	}
}

// Summary lists every class by its JSON name in report order; Busy reads
// every class but awaitingMerge.
func TestRepositoryQuiescenceSummaryNamesEveryClass(t *testing.T) {
	var q RepositoryQuiescence
	classes := q.classes()
	seen := map[string]bool{}
	for i, c := range classes {
		if seen[c.name] {
			t.Fatal("duplicate class", c.name)
		}
		seen[c.name] = true
		var one RepositoryQuiescence
		*one.classes()[i].count = 1
		if one.Summary() != c.name+"=1" {
			t.Fatal("summary", one.Summary(), c.name)
		}
		if one.Busy() != (c.name != "awaitingMerge") {
			t.Fatal("busy", c.name)
		}
	}
	if len(classes) != 22 {
		t.Fatal("class count", len(classes))
	}
}

// Each new class is bounded, so a feature that is off or a stage that ended
// for good never holds a drain: a terminally failed merge or exhausted merge
// attempts, a release step whose intake observation is too old for any
// release selector, pending feedback past its pending age, and a repair
// that was decided or whose original expired.
func TestRepositoryQuiescenceBoundsEachClass(t *testing.T) {
	admin := testDB(t)
	published := `UPDATE publication_requests SET state='published',reason='',claim_token=gen_random_uuid(),claim_until=clock_timestamp()+interval '1 minute',plan_digest='{hex:plan}',commit_time=clock_timestamp(),proof={payload} WHERE id='{pub}'`
	unbuilt := `DELETE FROM build_requests WHERE merge_id='{merge}'`
	merged := `UPDATE merge_requests SET state='merged',reason='',claim_token=gen_random_uuid(),claim_until=clock_timestamp(),proof={payload},merged_at=clock_timestamp() WHERE id='{merge}'`
	notSent := func(n int) string {
		return fmt.Sprintf(`INSERT INTO merge_requests(id,publication_id,record_digest,gate_digest,authority_revision,payload_digest,payload,receipt,gate,policy,expires_at,state,reason)
 VALUES('merge-{hex:n%c}','{pub}','{hex:rx}','{hex:ry}','{hex:rz}','{hex:n%c}',{payload},{payload},{payload},{payload},clock_timestamp()+interval '1 hour','failed','not-sent')`, 'a'+n, 'a'+n)
	}
	review := `INSERT INTO review_runs(id,verification_id,candidate_id,work_item_uuid,behavior_digest,profile_digest,configuration_digest,assignment_digest,expires_at,state,reason,cleanup_state)
 VALUES('review-{hex:rr}','verification-{hex:rr}','{gen}','{item}','{hex:a}','{hex:b}','{hex:c}','{hex:d}',clock_timestamp()+interval '1 hour','failed','request-changes','complete')`
	feedback := `INSERT INTO review_feedback(review_id,decision,digest) VALUES('review-{hex:rr}',{payload},'{hex:rr}')`
	for name, seed := range map[string][]string{
		// The base merge request fails for good (required check failed).
		"terminally failed merge": {published, `UPDATE merge_requests SET reason='required-check-failed' WHERE id='{merge}'`},
		// Three not-sent attempts: none left (the base row is a terminal
		// rejection, so it is relabelled not-sent too).
		"exhausted merge attempts": {published, `UPDATE merge_requests SET reason='not-sent' WHERE id='{merge}'`, notSent(1), notSent(2)},
		"stale intake observation": {unbuilt, merged, `INSERT INTO intake_heads(repository,issue_number,content_key,generation) VALUES('{repo}',7,'{hex:ck}',1)`,
			`INSERT INTO intake_observations(repository,issue_number,generation,config_digest,authority_revision,content_key,observed_at) VALUES('{repo}',7,1,'{hex:cd}','{hex:ar}','{hex:ck}',clock_timestamp()-interval '301 seconds')`},
		"release step of a finished work item": {unbuilt, merged, `INSERT INTO intake_heads(repository,issue_number,content_key,generation) VALUES('{repo}',7,'{hex:ck}',1)`,
			`INSERT INTO intake_observations(repository,issue_number,generation,config_digest,authority_revision,content_key,observed_at) VALUES('{repo}',7,1,'{hex:cd}','{hex:ar}','{hex:ck}',clock_timestamp())`,
			`UPDATE work_items SET status='completed' WHERE uuid='{item}'`},
		"stop feedback past its pending age": {`INSERT INTO stop_feedback(repository,issue_number,work_item_uuid,attempt,intake_generation,stage,stop,stopped_at,created_at)
 VALUES('{repo}',7,'{item}',1,1,'verification','verification-stopped',clock_timestamp(),clock_timestamp()-interval '25 hours')`},
		"stop feedback note past its pending age": {`INSERT INTO stop_feedback(repository,issue_number,work_item_uuid,attempt,intake_generation,stage,stop,stopped_at,state,started_at,finished_at,comment_id,note_state,note_pull_request,note_created_at)
 VALUES('{repo}',7,'{item}',1,1,'verification','verification-stopped',clock_timestamp(),'sent',clock_timestamp(),clock_timestamp(),5,'pending',9,clock_timestamp()-interval '25 hours')`},
		"stop feedback note intent past its intent age": {`INSERT INTO stop_feedback(repository,issue_number,work_item_uuid,attempt,intake_generation,stage,stop,stopped_at,state,started_at,finished_at,comment_id,note_state,note_pull_request,note_created_at,note_started_at)
 VALUES('{repo}',7,'{item}',1,1,'verification','verification-stopped',clock_timestamp(),'sent',clock_timestamp(),clock_timestamp(),5,'intent',9,clock_timestamp()-interval '20 minutes',clock_timestamp()-interval '11 minutes')`},
		// The feedback intent age rule (issue #1756): an intent past its
		// intent age, or that reached it by the time the inspection runs (seeded
		// at exactly the age, so a few milliseconds past it), is no longer work
		// in flight.
		"stop feedback intent past its intent age":           {stopFeedbackIntentSeed(ago(StopFeedbackIntentAge + time.Minute))},
		"stop feedback intent just past its intent age":      {stopFeedbackIntentSeed(ago(StopFeedbackIntentAge))},
		"stop feedback note intent just past its intent age": {stopFeedbackNoteIntentSeed(ago(StopFeedbackIntentAge))},
		"admission feedback intent past its intent age":      {admissionFeedbackIntentSeed(ago(AdmissionFeedbackIntentAge + time.Minute))},
		"admission feedback intent just past its intent age": {admissionFeedbackIntentSeed(ago(AdmissionFeedbackIntentAge))},
		"readiness feedback intent past its intent age":      {readinessFeedbackIntentSeed(ago(ReadinessFeedbackIntentAge + time.Minute))},
		"readiness feedback intent just past its intent age": {readinessFeedbackIntentSeed(ago(ReadinessFeedbackIntentAge))},
		// Issue #1761: past its age (or deadline), or just past it, a
		// row of the release manager's other forge journals is no longer
		// work in flight.
		"stranding intent past its intent age":                 {strandingIntentSeed(ago(SupersessionIntentAge + time.Minute))},
		"stranding intent just past its intent age":            {strandingIntentSeed(ago(SupersessionIntentAge))},
		"retired branch deletion past its age":                 {retiredBranchSeed(ago(RetiredBranchAge + time.Minute))},
		"retired branch deletion just past its age":            {retiredBranchSeed(ago(RetiredBranchAge))},
		"external review reply intent past its intent age":     {replyIntentSeed(ago(ExternalReviewIntentAge + time.Minute))},
		"external review reply intent just past its age":       {replyIntentSeed(ago(ExternalReviewIntentAge))},
		"external review resolve intent past its intent age":   {resolveIntentSeed(ago(ExternalReviewIntentAge + time.Minute))},
		"external review resolve intent just past its age":     {resolveIntentSeed(ago(ExternalReviewIntentAge))},
		"planned external review round past its deadline":      {roundSeed(ago(time.Minute))},
		"planned external review round just past its deadline": {roundSeed("clock_timestamp()")},
		"sent stop feedback note": {`INSERT INTO stop_feedback(repository,issue_number,work_item_uuid,attempt,intake_generation,stage,stop,stopped_at,state,started_at,finished_at,comment_id,note_state,note_pull_request,note_created_at,note_started_at,note_finished_at,note_comment_id)
 VALUES('{repo}',7,'{item}',1,1,'verification','verification-stopped',clock_timestamp(),'sent',clock_timestamp(),clock_timestamp(),5,'sent',9,clock_timestamp(),clock_timestamp(),clock_timestamp(),6)`},
		"admission feedback past its pending age": {`INSERT INTO admission_feedback(repository,issue_number,revision,generation,decision,codes,reasons,created_at)
 VALUES('{repo}',7,'{hex:rev}',1,'rejected','scope','["scope"]',clock_timestamp()-interval '8 days')`},
		"readiness feedback past its pending age": {`INSERT INTO readiness_feedback(repository,issue_number,held_since,cause,created_at) VALUES('{repo}',7,clock_timestamp(),'baseline-red',clock_timestamp()-interval '25 hours')`},
		"stopped review repair": {review, feedback, seedBudget, `INSERT INTO review_repair_handoffs(review_id,work_item_uuid,outcome) VALUES('review-{hex:rr}','{item}','not-authorized')`,
			`INSERT INTO review_repair_stops(review_id,work_item_uuid,payload,payload_digest) VALUES('review-{hex:rr}','{item}',{payload},'{hex:st}')`},
		"stopped verification repair": {seedVerification, seedRefusal, seedBudget, seedVerificationForwarded,
			`INSERT INTO verification_repair_stops(verification_id,work_item_uuid,payload,payload_digest) VALUES('verification-{hex:vr}','{item}',{payload},'{hex:st}')`},
		"review repair whose child request exists":       {review, feedback, seedBudget, seedReviewForwarded, seedReviewChild},
		"verification repair whose child request exists": {seedVerification, seedRefusal, seedBudget, seedVerificationForwarded, seedVerificationChild},
		"cleaned build":             {seedBuildClaim, seedSlot, `INSERT INTO build_cleanups(request_id,digest,proof) VALUES('{build}','{hex:bc}',{payload})`},
		"build without a slot":      {seedBuildClaim},
		"browser pod with evidence": {seedBrowser, seedBrowserSend, seedBrowserPod, `INSERT INTO deployment_browser_evidence(id,evidence,digest) VALUES('browser-{hex:bi}',{payload},'{hex:be}')`},
		"cleaned browser pod":       {seedBrowser, seedBrowserSend, seedBrowserPod, `INSERT INTO deployment_browser_cleanups(id,pod_uid) SELECT id,pod_uid FROM deployment_browser_pods WHERE id='browser-{hex:bi}'`},
		"not-sent browser pod":      {seedBrowser, seedBrowserSend, `INSERT INTO deployment_browser_pods(id,not_sent) VALUES('browser-{hex:bi}',true)`},
	} {
		t.Run(name, func(t *testing.T) {
			f := newQuiescenceFixture(t, admin)
			f.seed(seed...)
			if q := f.inspect(); q != (RepositoryQuiescence{}) {
				t.Fatal("a bounded class is counted", q.Summary())
			}
		})
	}
}

// The disconnect locks every table the quiescence query reads: a table read
// but not locked would let a concurrent writer slip past the check.
func TestRepositoryQuiescenceLocksEveryTableItReads(t *testing.T) {
	read := map[string]bool{}
	for _, m := range regexp.MustCompile(`public\.([a-z_]+)`).FindAllStringSubmatch(repositoryQuiescenceQuery, -1) {
		read[m[1]] = true
	}
	locked := map[string]bool{}
	for _, table := range repositoryQuiescenceTables {
		if locked[table] {
			t.Fatal("table locked twice", table)
		}
		locked[table] = true
	}
	for table := range read {
		if !locked[table] {
			t.Error("read but not locked:", table)
		}
	}
	for table := range locked {
		if !read[table] {
			t.Error("locked but not read:", table)
		}
	}
}
