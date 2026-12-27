package execution_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergeflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergewriter"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publicationflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// These tests cover the repository scope of the stranding journal and the
// repository disconnect (issue #1641, epic #1639) on the actual journal.
// The fixture's policy repository is A; repository B is another repository
// whose rows share the database, as after a repository rotation. Under
// policy A nothing of B may be observed, superseded, claimed or deleted.

const otherRepository = "os-santiago/ai-sdlc-eval-b"

// relabel moves the fixture's only issue (its plan, intake head and
// revision, generations and publications) to repository. Fixture-only: the
// disposable database's replication role defers the foreign keys.
func relabel(t *testing.T, h *strandingHarness, repository string) {
	t.Helper()
	for _, table := range []string{"plans", "intake_heads", "intake_revisions", "execution_requests", "publication_requests"} {
		h.replica(t, `UPDATE `+table+` SET repository='`+repository+`'`)
	}
}

// scoped is the harness's selection bound to the fixture's policy
// repository, as mergeflow's selection is.
func (h *strandingHarness) scoped() store.MergeSelection {
	s := h.selection()
	s.Repository = h.f.Policy.Repository
	return s
}

// A configuration change strands the fixture's publication only while it
// belongs to the policy repository: once it belongs to B it is neither
// recorded nor reported, a stranded record of B is neither reported, settled
// into a supersession, nor removed, and neither write fence admits it. The
// same publication back in A is stranded at once (the control).
func TestStrandingsNeverObserveAnotherRepository(t *testing.T) {
	h := newStrandingHarness(t)
	ctx := context.Background()
	if h.f.Policy.Repository == otherRepository {
		t.Fatal("fixture policy repository is the other repository")
	}
	h.closing(t)
	relabel(t, h, otherRepository)
	h.review = strings.Repeat("d", 64)
	if state := h.step(t, true); state != mergeflow.StrandingIdle || h.writes != 0 || h.rows(t) != 0 || len(h.reports) != 0 {
		t.Fatal("another repository's publication was stranded under the policy repository", state, h.writes, h.reports)
	}
	// A selection without its repository reads nothing.
	unscoped := h.selection()
	if _, e := h.f.DB.ObserveMergeStrandings(ctx, unscoped); e == nil {
		t.Fatal("an observation without a repository was admitted")
	}
	if _, _, e := h.f.DB.BeginMergeSupersession(ctx, unscoped); e == nil {
		t.Fatal("a supersession without a repository was admitted")
	}
	// A settled, unreported stranded record of B, as B's own release manager
	// left it before the rotation.
	branch := "ai-sdlc/issue-3-" + strings.Repeat("b", 32)
	if _, e := h.f.Admin.Pool.Exec(`INSERT INTO merge_strandings(publication_id,repository,issue_number,generation,pull_request,branch,reason,first_observed_at,observed_at)
 VALUES($1,$2,3,1,17,$3,'review-configuration',clock_timestamp()-interval '2 hours',clock_timestamp()-interval '2 hours')`, h.f.PublicationID, otherRepository, branch); e != nil {
		t.Fatal(e)
	}
	for range 2 {
		if state := h.step(t, true); state != mergeflow.StrandingIdle || h.writes != 0 || len(h.reports) != 0 {
			t.Fatal("another repository's stranded record was reported or superseded", state, h.writes, h.reports)
		}
	}
	var reported *string
	var state string
	if e := h.f.Admin.Pool.QueryRow(`SELECT state,reported_reason FROM merge_strandings WHERE publication_id=$1`, h.f.PublicationID).Scan(&state, &reported); e != nil || state != "stranded" || reported != nil {
		t.Fatal("another repository's stranded record changed", state, reported, e)
	}
	// Neither write fence admits an intent of B, whether it names B or
	// claims the policy repository.
	if _, e := h.f.Admin.Pool.Exec(`UPDATE merge_strandings SET state='intent',started_at=clock_timestamp()`); e != nil {
		t.Fatal(e)
	}
	b := store.MergeStranding{PublicationID: h.f.PublicationID, Repository: otherRepository, Issue: 3, PullRequest: 17, Branch: branch, Reason: store.StrandedReviewConfiguration}
	if live, _ := h.f.DB.MergeSupersessionLive(ctx, h.scoped(), b); live {
		t.Fatal("the write fence admitted another repository's intent")
	}
	b.Repository = h.f.Policy.Repository
	if live, e := h.f.DB.MergeSupersessionLive(ctx, h.scoped(), b); live || e != nil {
		t.Fatal("the write fence admitted another repository's intent named as the policy repository's", live, e)
	}
	// Control: the same publication in the policy repository is stranded.
	if _, e := h.f.Admin.Pool.Exec(`DELETE FROM merge_strandings`); e != nil {
		t.Fatal(e)
	}
	relabel(t, h, h.f.Policy.Repository)
	h.step(t, false)
	if len(h.reports) != 1 || h.reports[0].Repository != h.f.Policy.Repository || h.reports[0].Reason != store.StrandedReviewConfiguration {
		t.Fatal("the policy repository's publication was not stranded", h.reports)
	}
}

// A retry of an issue of B leaves B's earlier pull request alone under
// policy A: it is not recorded, superseded or written to, and neither is its
// branch deleted. Back in A the same retry supersedes it (the control); a
// pending branch deletion moved to B is never sent.
func TestRetriedPublicationOfAnotherRepositoryIsNeverSuperseded(t *testing.T) {
	h := mergeStopped(t)
	h.closing(t)
	relabel(t, h, otherRepository)
	recordRetry(t, h)
	publishRetry(t, h)
	if state := h.step(t, true); state != mergeflow.StrandingIdle || h.writes != 0 || h.rows(t) != 0 {
		t.Fatal("another repository's retried pull request was superseded", state, h.writes)
	}
	relabel(t, h, h.f.Policy.Repository)
	if state := h.step(t, true); state != mergeflow.StrandingSuperseded || h.writes != 1 {
		t.Fatal("the policy repository's retried pull request was not superseded", state, h.writes)
	}
	if state, _ := h.branchState(t); state != store.RetiredBranchRetry {
		t.Fatal("no pending branch deletion", state)
	}
	h.replica(t, `UPDATE merge_strandings SET repository='`+otherRepository+`'`)
	deleter := &branchHarness{outcome: mergewriter.BranchDeleted}
	if state, e := h.runtime().RetiredBranches(context.Background(), h.f.DB, deleter); e != nil || state != mergeflow.RetiredBranchIdle || deleter.writes != 0 {
		t.Fatal("another repository's branch was deleted with the policy repository's client", state, e, deleter.writes)
	}
	if state, _ := h.branchState(t); state != store.RetiredBranchRetry {
		t.Fatal("another repository's pending branch deletion changed", state)
	}
}

// A rotation to another repository during a supersession send stops it at
// the write fence: the forge client now targets that repository.
func TestSupersessionFenceRefusesARotationDuringTheSend(t *testing.T) {
	h := newStrandingHarness(t)
	h.review = strings.Repeat("d", 64)
	h.step(t, false)
	h.settle(t)
	f := h.f
	policy := f.Policy
	r := mergeflow.Runtime{DB: f.DB,
		Policy: func() (authority.Policy, intake.Config, string, error) { return policy, f.Intake, h.profile, nil },
		Review: func() (publicationflow.ReviewPolicy, error) {
			return publicationflow.ReviewPolicy{Profile: f.ReviewProfile, Configuration: h.review}, nil
		}}
	var fenced error
	h.supersede = func(ctx context.Context, fence mergewriter.SupersedeFence) (string, int64, error) {
		if fence(ctx) != nil {
			t.Error("the write fence refused a live stranding before the rotation")
		}
		policy.Repository = otherRepository
		fenced = fence(ctx)
		return "", 0, mergewriter.ErrSupersedeNotSent
	}
	if state, e := r.Strandings(context.Background(), f.DB, h, nil); e != nil || state != mergeflow.StrandingSupersessionNotSent || h.writes != 1 {
		t.Fatal("supersession", state, e, h.writes)
	}
	if fenced == nil {
		t.Fatal("the write fence admitted a supersession after a rotation to another repository")
	}
}

// seedOtherRepository copies the fixture's plan, work item, generation and
// publication into repository B as a second issue (7) with a running work
// item, a queued generation and a recorded stranded publication. Fixture
// only: rows are copied under the replication role.
func seedOtherRepository(t *testing.T, h *strandingHarness) (work, queued, publication string) {
	t.Helper()
	plan, work := store.NewID(), store.NewID()
	queued, stopped, publication := "execution-"+strings.Repeat("7", 64), "execution-"+strings.Repeat("8", 64), "publication-"+strings.Repeat("7", 64)
	h.replica(t, `INSERT INTO plans(id,repository,correlation_id) SELECT '`+plan+`','`+otherRepository+`',correlation_id FROM plans LIMIT 1`)
	h.replica(t, `INSERT INTO work_items(plan_id,id,uuid,issue_numbers,acceptance_criteria,depends_on,status)
 SELECT '`+plan+`',id,'`+work+`','[7]',acceptance_criteria,depends_on,'running' FROM work_items LIMIT 1`)
	for _, row := range []struct{ id, state, reason string }{{stopped, "stopped", "aborted"}, {queued, "queued", ""}} {
		h.replica(t, `INSERT INTO execution_requests(id,work_item_uuid,attempt,repository,authority_revision,payload_digest,payload,receipt,expires_at,state,stop_reason)
 SELECT '`+row.id+`','`+work+`',attempt+(CASE WHEN '`+row.state+`'='queued' THEN 1 ELSE 0 END),'`+otherRepository+`',authority_revision,payload_digest,payload,receipt,expires_at,'`+row.state+`','`+row.reason+`'
 FROM execution_requests WHERE id=(SELECT candidate_id FROM publication_requests WHERE id='`+h.f.PublicationID+`')`)
	}
	h.replica(t, `INSERT INTO publication_requests(id,review_id,verification_id,candidate_id,repository,payload_digest,payload,receipt,expires_at,state,claim_token,claim_until,plan_digest,commit_time,reason,proof)
 SELECT '`+publication+`','review-'||repeat('7',64),'verification-'||repeat('7',64),'`+stopped+`','`+otherRepository+`',payload_digest,payload,receipt,expires_at,state,claim_token,claim_until,plan_digest,commit_time,reason,proof
 FROM publication_requests WHERE id='`+h.f.PublicationID+`'`)
	if _, e := h.f.Admin.Pool.Exec(`INSERT INTO merge_strandings(publication_id,repository,issue_number,generation,pull_request,branch,reason)
 VALUES($1,$2,7,1,70,'ai-sdlc/issue-7-'||repeat('7',32),'authority')`, publication, otherRepository); e != nil {
		t.Fatal(e)
	}
	return work, queued, publication
}

func disconnection(repository string) store.RepositoryConnection {
	return store.RepositoryConnection{Repository: repository, AuthorityRevision: strings.Repeat("1", 64), ProjectSHA256: strings.Repeat("2", 64),
		IntakeDigest: strings.Repeat("3", 64), Actor: "operator@example", Reason: "evaluation run finished"}
}

// Disconnecting B ends B's work only: its running work item fails, its
// queued generation stops with repository-disconnected and its stranded
// record is dropped, in one transaction with the audit record. A's work
// item, queued generation and stranding are untouched, and A's release
// manager still strands A's publication. The disconnect is refused, changing
// nothing, while B has work in flight or to a component identity, and the
// audit record can be neither updated nor deleted, even by the owner.
func TestDisconnectRepositoryEndsOnlyThatRepositorysWork(t *testing.T) {
	h := newStrandingHarness(t)
	ctx := context.Background()
	// The fixture database is shared across tests; the append-only record
	// refuses DELETE and TRUNCATE, so the test starts from an empty record
	// with the owner's TRUNCATE guard (migration 0100) disabled for the statement.
	if _, e := h.f.Admin.Pool.Exec(`ALTER TABLE repository_connections DISABLE TRIGGER repository_connection_no_truncate;
ALTER TABLE repository_connect_plans DISABLE TRIGGER repository_connect_plan_no_truncate;
ALTER TABLE repository_home_plans DISABLE TRIGGER repository_home_plan_no_truncate;
ALTER TABLE repository_home_revisions DISABLE TRIGGER repository_home_revision_no_truncate;
TRUNCATE repository_home_plans, repository_home_revisions, repository_connect_plans, repository_connections;
ALTER TABLE repository_home_revisions ENABLE TRIGGER repository_home_revision_no_truncate;
ALTER TABLE repository_home_plans ENABLE TRIGGER repository_home_plan_no_truncate;
ALTER TABLE repository_connect_plans ENABLE TRIGGER repository_connect_plan_no_truncate;
ALTER TABLE repository_connections ENABLE TRIGGER repository_connection_no_truncate;`); e != nil {
		t.Fatal(e)
	}
	// The installation serves A: a disconnect of B is admitted only once a
	// connection to another repository is recorded (rebind first, #1642).
	if e := h.f.Admin.RecordRepositoryConnection(ctx, disconnection(h.f.Policy.Repository)); e != nil {
		t.Fatal(e)
	}
	h.review = strings.Repeat("d", 64)
	h.step(t, false)
	if h.rows(t) != 1 {
		t.Fatal("the policy repository's stranding was not recorded")
	}
	work, queued, publication := seedOtherRepository(t, h)
	// A queued generation of A's work item, which a disconnect of B must
	// leave queued.
	ownQueued := "execution-" + strings.Repeat("9", 64)
	h.replica(t, `INSERT INTO execution_requests(id,work_item_uuid,attempt,repository,authority_revision,payload_digest,payload,receipt,expires_at,state,stop_reason)
 SELECT '`+ownQueued+`',work_item_uuid,attempt+7,repository,authority_revision,payload_digest,payload,receipt,expires_at,'queued',''
 FROM execution_requests WHERE id=(SELECT candidate_id FROM publication_requests WHERE id='`+h.f.PublicationID+`')`)
	snapshot := func() string {
		t.Helper()
		var s string
		if e := h.f.Admin.Pool.QueryRow(`SELECT concat_ws('|',
 (SELECT string_agg(uuid::text||':'||status,',' ORDER BY uuid) FROM work_items),
 (SELECT string_agg(id||':'||state||':'||stop_reason,',' ORDER BY id) FROM execution_requests),
 (SELECT string_agg(publication_id||':'||state,',' ORDER BY publication_id) FROM merge_strandings),
 (SELECT count(*) FROM repository_connections))`).Scan(&s); e != nil {
			t.Fatal(e)
		}
		return s
	}
	before := snapshot()
	// A component identity is refused.
	if _, e := h.f.DB.DisconnectRepository(ctx, disconnection(otherRepository)); !errors.Is(e, store.ErrRepositoryConnection) || snapshot() != before {
		t.Fatal("a component identity disconnected a repository", e)
	}
	// Work in flight refuses the disconnect: a claimed generation, then a
	// fresh supersession intent.
	h.replica(t, `UPDATE execution_requests SET state='claimed',claim_token=gen_random_uuid(),claim_until=clock_timestamp()+interval '5 minutes' WHERE id='`+queued+`'`)
	before = snapshot()
	if _, e := h.f.Admin.DisconnectRepository(ctx, disconnection(otherRepository)); !errors.Is(e, store.ErrRepositoryBusy) || snapshot() != before {
		t.Fatal("a disconnect with a claimed generation was not refused unchanged", e)
	}
	h.replica(t, `UPDATE execution_requests SET state='queued',claim_token=NULL,claim_until=NULL WHERE id='`+queued+`'`)
	if _, e := h.f.Admin.Pool.Exec(`UPDATE merge_strandings SET state='intent',started_at=clock_timestamp() WHERE publication_id=$1`, publication); e != nil {
		t.Fatal(e)
	}
	before = snapshot()
	if _, e := h.f.Admin.DisconnectRepository(ctx, disconnection(otherRepository)); !errors.Is(e, store.ErrRepositoryBusy) || snapshot() != before {
		t.Fatal("a disconnect with a fresh supersession intent was not refused unchanged", e)
	}
	if _, e := h.f.Admin.Pool.Exec(`UPDATE merge_strandings SET state='stranded',started_at=NULL WHERE publication_id=$1`, publication); e != nil {
		t.Fatal(e)
	}
	before = snapshot()
	// An invalid connection record is refused before any change.
	bad := disconnection(otherRepository)
	bad.Reason = "line\nbreak"
	if _, e := h.f.Admin.DisconnectRepository(ctx, bad); !errors.Is(e, store.ErrRepositoryConnection) || snapshot() != before {
		t.Fatal("an invalid disconnect record was admitted", e)
	}
	result, e := h.f.Admin.DisconnectRepository(ctx, disconnection(otherRepository))
	if e != nil || result != (store.RepositoryDisconnect{WorkItems: 1, Executions: 1, Strandings: 1}) {
		t.Fatal("disconnect", result, e)
	}
	var running, stranded, connections int
	var reason string
	if e := h.f.Admin.Pool.QueryRow(`SELECT
 (SELECT count(*) FROM work_items w JOIN plans p ON p.id=w.plan_id WHERE p.repository=$1 AND w.status NOT IN ('completed','failed')),
 (SELECT count(*) FROM merge_strandings WHERE repository=$1),
 (SELECT count(*) FROM repository_connections WHERE repository=$1 AND state='disconnected' AND actor='operator@example'),
 (SELECT stop_reason FROM execution_requests WHERE id=$2 AND state='stopped')`, otherRepository, queued).Scan(&running, &stranded, &connections, &reason); e != nil {
		t.Fatal(e)
	}
	if running != 0 || stranded != 0 || connections != 1 || reason != store.RepositoryDisconnectedStop {
		t.Fatal("the disconnected repository still has work", running, stranded, connections, reason)
	}
	var status string
	if e := h.f.Admin.Pool.QueryRow(`SELECT status FROM work_items WHERE uuid=$1`, work).Scan(&status); e != nil || status != "failed" {
		t.Fatal("the disconnected repository's work item", status, e)
	}
	// The policy repository is untouched.
	var ownRunning, ownQueuedLeft, ownStranded int
	if e := h.f.Admin.Pool.QueryRow(`SELECT
 (SELECT count(*) FROM work_items w JOIN plans p ON p.id=w.plan_id WHERE p.repository=$1 AND w.status='running'),
 (SELECT count(*) FROM execution_requests WHERE id=$2 AND state='queued'),
 (SELECT count(*) FROM merge_strandings WHERE repository=$1 AND state='stranded')`, h.f.Policy.Repository, ownQueued).Scan(&ownRunning, &ownQueuedLeft, &ownStranded); e != nil {
		t.Fatal(e)
	}
	if ownRunning != 1 || ownQueuedLeft != 1 || ownStranded != 1 {
		t.Fatal("a disconnect of another repository changed the policy repository's work", ownRunning, ownQueuedLeft, ownStranded)
	}
	h.step(t, false)
	if h.rows(t) != 1 {
		t.Fatal("the policy repository's stranding did not survive the disconnect")
	}
	// The audit record is append-only, even for the owner.
	if _, e := h.f.Admin.Pool.Exec(`UPDATE repository_connections SET reason='rewritten'`); e == nil {
		t.Fatal("a repository connection record was updated")
	}
	if _, e := h.f.Admin.Pool.Exec(`DELETE FROM repository_connections`); e == nil {
		t.Fatal("a repository connection record was deleted")
	}
	if e := h.f.Admin.RecordRepositoryConnection(ctx, disconnection(h.f.Policy.Repository)); e != nil {
		t.Fatal("connection record", e)
	}
	if e := h.f.DB.RecordRepositoryConnection(ctx, disconnection(h.f.Policy.Repository)); e == nil {
		t.Fatal("a component identity recorded a repository connection")
	}
	var recorded int
	if e := h.f.Admin.Pool.QueryRow(`SELECT count(*) FROM repository_connections WHERE repository=$1 AND state='connected'`, h.f.Policy.Repository).Scan(&recorded); e != nil || recorded != 2 {
		t.Fatal("connected record", recorded, e)
	}
}
