package execution_test

import (
	"context"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergeflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergewriter"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// These tests cover retried publications (issue #1587) on the actual
// journal: migration 0089's reason, the retried selection and the shared
// supersession journal, through the provisioned release-manager role. The
// fixture publication (pull request 17 for issue 3) stops at merge with
// required-check-failed; the operator then retries the issue, which records
// a new intake generation that publishes pull request 18.

var retriedReplacementBranch = "ai-sdlc/issue-3-" + strings.Repeat("f", 32)

// mergeStopped runs one merge poll whose required check concluded failed on
// the fixture publication, and returns a stranding harness on the same
// fixture.
func mergeStopped(t *testing.T) *strandingHarness {
	t.Helper()
	h := newRetryHarness(t)
	h.gateObserving(false, true, []string{mergegate.ReasonChecksNotPassed}, nil)
	if state, e := h.r.PollOnce(context.Background()); e != nil || state != mergeflow.StateRequiredCheckFailed {
		t.Fatal("fixture merge did not stop at required-check-failed", state, e)
	}
	return &strandingHarness{f: h.f, review: h.f.ReviewConfiguration, profile: h.f.Profile}
}

// recordRetry advances the issue's intake head to the next generation, as
// the intake does when the trigger label is removed and added again.
func recordRetry(t *testing.T, h *strandingHarness) {
	t.Helper()
	if n := h.count(t, `SELECT count(*) FROM intake_heads`); n != 1 {
		t.Fatal("fixture intake head", n)
	}
	h.replica(t, `UPDATE intake_heads SET generation=generation+1`)
}

// publishRetry records the retried generation's publication: a copy of the
// fixture's generation, request and published record for the next intake
// generation, with its own branch and pull request. Fixture-only: rows are
// copied with foreign keys deferred to the disposable database's
// replication role; the selection reads only the journal columns copied.
func publishRetry(t *testing.T, h *strandingHarness) {
	t.Helper()
	h.replica(t, `INSERT INTO execution_requests(id,work_item_uuid,attempt,repository,authority_revision,payload_digest,payload,receipt,expires_at,state,stop_reason)
 SELECT 'execution-'||repeat('f',64),work_item_uuid,attempt+1,repository,authority_revision,payload_digest,
  convert_to(jsonb_set(convert_from(payload,'UTF8')::jsonb,'{generation}',to_jsonb((convert_from(payload,'UTF8')::jsonb->>'generation')::bigint+1))::text,'UTF8'),
  receipt,expires_at,'stopped','aborted'
 FROM execution_requests WHERE id=(SELECT candidate_id FROM publication_requests WHERE id='`+h.f.PublicationID+`')`)
	h.replica(t, `INSERT INTO publication_requests(id,review_id,verification_id,candidate_id,repository,payload_digest,payload,receipt,expires_at,state,claim_token,claim_until,plan_digest,commit_time,reason,proof)
 SELECT 'publication-'||repeat('f',64),'review-'||repeat('f',64),'verification-'||repeat('f',64),'execution-'||repeat('f',64),repository,payload_digest,payload,receipt,expires_at,state,claim_token,claim_until,plan_digest,commit_time,reason,proof
 FROM publication_requests WHERE id='`+h.f.PublicationID+`'`)
	h.replica(t, `INSERT INTO published_records(publication_id,payload_digest,payload,receipt,proof_digest,proof,effects_digest,effects,authority_expires_at,published_at)
 SELECT 'publication-'||repeat('f',64),payload_digest,payload,receipt,proof_digest,
  convert_to(jsonb_set(jsonb_set(jsonb_set(convert_from(proof,'UTF8')::jsonb,'{pullRequest}','18'),'{branch}',to_jsonb('`+retriedReplacementBranch+`'::text)),'{publicationID}',to_jsonb('publication-'||repeat('f',64)))::text,'UTF8'),
  effects_digest,effects,authority_expires_at,published_at
 FROM published_records WHERE publication_id='`+h.f.PublicationID+`'`)
}

func (h *strandingHarness) replica(t *testing.T, statement string) {
	t.Helper()
	ctx := context.Background()
	conn, e := h.f.Admin.Pool.Conn(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer conn.Close()
	if _, e = conn.ExecContext(ctx, `SET session_replication_role=replica`); e != nil {
		t.Fatal(e)
	}
	defer conn.ExecContext(ctx, `RESET session_replication_role`)
	if _, e = conn.ExecContext(ctx, statement); e != nil {
		t.Fatal(e)
	}
}

func (h *strandingHarness) count(t *testing.T, query string) int {
	t.Helper()
	var n int
	if e := h.f.Admin.Pool.QueryRow(query).Scan(&n); e != nil {
		t.Fatal(e)
	}
	return n
}

// closing makes the harness the forge: every supersession passes the write
// fence, then closes the pull request with comment 4242.
func (h *strandingHarness) closing(t *testing.T) {
	h.supersede = func(ctx context.Context, fence mergewriter.SupersedeFence) (string, int64, error) {
		if fence(ctx) != nil {
			t.Error("the write fence refused a live retried publication")
			return "", 0, mergewriter.ErrSupersedeNotSent
		}
		return mergewriter.SupersedeClosed, 4242, nil
	}
}

// A retry after a merge-stage stop leaves exactly one open ai-sdlc pull
// request for the issue: the earlier one stays open (and untouched) until
// the retried generation publishes, then it is superseded at once, without
// the configuration settle, with a comment linking the replacement, and
// never written to again. The replacement is never touched.
func TestRetryAfterMergeStopSupersedesTheEarlierPullRequest(t *testing.T) {
	h := mergeStopped(t)
	h.closing(t)
	// A merge-stage stop alone strands nothing: the pull request is the
	// issue's only one and an operator may still retry or inspect it.
	if state := h.step(t, true); state != mergeflow.StrandingIdle || h.writes != 0 || h.rows(t) != 0 {
		t.Fatal("a merge-stage stop was superseded without a retry", state, h.writes)
	}
	// The retry is recorded but has not published: the earlier pull request
	// is still the only one, so it stays open.
	recordRetry(t, h)
	if state := h.step(t, true); state != mergeflow.StrandingIdle || h.writes != 0 || h.rows(t) != 0 {
		t.Fatal("the earlier pull request was closed before its replacement existed", state, h.writes)
	}
	publishRetry(t, h)
	if state := h.step(t, true); state != mergeflow.StrandingSuperseded || h.writes != 1 {
		t.Fatal("the earlier pull request was not superseded once its replacement published", state, h.writes)
	}
	if h.pullRequest != 17 || h.branch != "ai-sdlc/issue-3-"+strings.Repeat("b", 32) || h.target.HeadSHA != h.publishedHead(t) || h.target.BaseRef != "main" {
		t.Fatal("supersession not bound to the earlier publication's pull request, branch and proven head", h.target)
	}
	if !strings.Contains(h.body, "pull request #18 (https://github.com/os-santiago/homedir/pull/18) replaces it") || !strings.Contains(h.body, "issue #3") || !strings.Contains(h.body, "`retried`") {
		t.Fatal("supersession comment does not link the replacement", h.body)
	}
	if len(h.reports) != 1 || h.reports[0].Reason != store.StrandedRetried || h.reports[0].PullRequest != 17 {
		t.Fatal("retried publication not reported once", h.reports)
	}
	if reason, state, comment := h.row(t); reason != store.StrandedRetried || state != store.SupersessionSuperseded || comment != 4242 {
		t.Fatal("retried supersession outcome not recorded", reason, state, comment)
	}
	for range 3 {
		h.step(t, true)
	}
	if h.writes != 1 || h.rows(t) != 1 || len(h.reports) != 1 {
		t.Fatal("a superseded pull request was written again, or the replacement was stranded", h.writes, h.rows(t), h.reports)
	}
	// The intake never re-delivers the issue because of a retried
	// supersession: its generation is not the issue's current one.
	if n := h.count(t, `SELECT count(*) FROM merge_strandings s JOIN intake_heads i ON i.repository=s.repository AND i.issue_number=s.issue_number AND i.generation=s.generation`); n != 0 {
		t.Fatal("a retried supersession is bound to the current generation", n)
	}
}

// A retried publication whose merge outcome is unknown (an uncertain merge
// request the merge reconciler still has to resolve) is not touched: closing
// it could race the merge. Once the merge journal settles it is superseded.
func TestRetriedPublicationWithAnUnsettledMergeIsNotSuperseded(t *testing.T) {
	h := mergeStopped(t)
	h.closing(t)
	recordRetry(t, h)
	publishRetry(t, h)
	if _, e := h.f.Admin.Pool.Exec(`UPDATE merge_requests SET reason='uncertain' WHERE publication_id=$1`, h.f.PublicationID); e != nil {
		t.Fatal(e)
	}
	if state := h.step(t, true); state != mergeflow.StrandingIdle || h.writes != 0 || h.rows(t) != 0 {
		t.Fatal("a publication with an uncertain merge was superseded", state, h.writes)
	}
	if _, e := h.f.Admin.Pool.Exec(`UPDATE merge_requests SET reason=$2 WHERE publication_id=$1`, h.f.PublicationID, store.MergeRequiredCheckFailed); e != nil {
		t.Fatal(e)
	}
	if state := h.step(t, true); state != mergeflow.StrandingSuperseded || h.writes != 1 {
		t.Fatal("a settled retried publication was not superseded", state, h.writes)
	}
}

// A retried supersession that sent nothing (for example the pull request's
// head moved, or someone else's pull request is at that number) returns to
// stranded and is tried again only after SupersessionRetry; nothing is ever
// sent to a pull request the forge does not show as the publication's.
func TestRetriedSupersessionNotSentIsRetriedLater(t *testing.T) {
	h := mergeStopped(t)
	recordRetry(t, h)
	publishRetry(t, h)
	h.supersede = func(context.Context, mergewriter.SupersedeFence) (string, int64, error) {
		return "", 0, mergewriter.ErrSupersedeNotSent
	}
	if state := h.step(t, true); state != mergeflow.StrandingSupersessionNotSent || h.writes != 1 {
		t.Fatal("not-sent retried supersession", state, h.writes)
	}
	if reason, state, _ := h.row(t); reason != store.StrandedRetried || state != "stranded" {
		t.Fatal("a retried supersession that sent nothing did not return to stranded", reason, state)
	}
	if h.step(t, true); h.writes != 1 {
		t.Fatal("a retried supersession was tried again before its retry time", h.writes)
	}
}
