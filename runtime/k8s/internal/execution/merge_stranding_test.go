package execution_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergeflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergewriter"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publicationflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
)

// These tests cover stranded publications (issue #1508) on the actual
// journal: migration 0084's table and policies, the release manager's
// grants, the shared merge selection predicates and the supersession
// journal, through the provisioned release-manager role.

// strandingHarness is a merge runtime whose review configuration (which
// binds the worker and mailbox images) and execution profile can be changed
// as an upgrade would.
type strandingHarness struct {
	f               execution.PublishedMergeTestFixture
	review, profile string
	reports         []store.MergeStranding
	writes          int
	supersede       func(context.Context, mergewriter.SupersedeFence) (string, int64, error)
	pullRequest     int
	branch, body    string
	target          mergewriter.SupersedeTarget
	finishBound     time.Duration
}

func newStrandingHarness(t *testing.T) *strandingHarness {
	t.Helper()
	f := execution.NewPublishedMergeTestFixture(t)
	return &strandingHarness{f: f, review: f.ReviewConfiguration, profile: f.Profile}
}

func (h *strandingHarness) runtime() mergeflow.Runtime {
	f := h.f
	return mergeflow.Runtime{DB: f.DB, StrandingFinishTimeout: h.finishBound,
		Policy: func() (authority.Policy, intake.Config, string, error) { return f.Policy, f.Intake, h.profile, nil },
		Review: func() (publicationflow.ReviewPolicy, error) {
			return publicationflow.ReviewPolicy{Profile: f.ReviewProfile, Configuration: h.review}, nil
		}}
}

func (h *strandingHarness) Supersede(ctx context.Context, target mergewriter.SupersedeTarget, body string, fence mergewriter.SupersedeFence) (string, int64, error) {
	h.writes++
	h.target, h.pullRequest, h.branch, h.body = target, target.PullRequest, target.Branch, body
	return h.supersede(ctx, fence)
}

// publishedHead is the fixture publication's published commit.
func (h *strandingHarness) publishedHead(t *testing.T) string {
	t.Helper()
	var head string
	if e := h.f.Admin.Pool.QueryRow(`SELECT convert_from(proof,'UTF8')::jsonb->>'commitSHA' FROM published_records WHERE publication_id=$1`, h.f.PublicationID).Scan(&head); e != nil || len(head) != 40 {
		t.Fatal("published head", head, e)
	}
	return head
}

// step runs one stranding step with the harness as the forge writer when
// write is set.
func (h *strandingHarness) step(t *testing.T, write bool) string {
	t.Helper()
	var writer mergeflow.Superseder
	if write {
		writer = h
	}
	state, e := h.runtime().Strandings(context.Background(), h.f.DB, writer, func(s store.MergeStranding) { h.reports = append(h.reports, s) })
	if e != nil {
		t.Fatal("stranding step", state, e)
	}
	return state
}

func (h *strandingHarness) row(t *testing.T) (string, string, int64) {
	t.Helper()
	var reason, state string
	var comment *int64
	if e := h.f.Admin.Pool.QueryRow(`SELECT reason,state,comment_id FROM merge_strandings WHERE publication_id=$1`, h.f.PublicationID).Scan(&reason, &state, &comment); e != nil {
		t.Fatal("stranding row", e)
	}
	if comment == nil {
		return reason, state, 0
	}
	return reason, state, *comment
}

func (h *strandingHarness) rows(t *testing.T) int {
	t.Helper()
	var n int
	if e := h.f.Admin.Pool.QueryRow(`SELECT count(*) FROM merge_strandings`).Scan(&n); e != nil {
		t.Fatal(e)
	}
	return n
}

func (h *strandingHarness) settle(t *testing.T) {
	t.Helper()
	if _, e := h.f.Admin.Pool.Exec(`UPDATE merge_strandings SET first_observed_at=clock_timestamp()-interval '31 minutes'`); e != nil {
		t.Fatal(e)
	}
}

func (h *strandingHarness) selection() store.MergeSelection {
	f := h.f
	return store.MergeSelection{AuthorityRevision: f.Policy.Revision(), IntakeConfiguration: f.Intake.Digest(), ExecutionProfile: h.profile, ReviewProfile: f.ReviewProfile, ReviewConfiguration: h.review, RecipeRevision: verification.CurrentRecipeRevision(f.Policy.Repository)}
}

// An image-only upgrade changes the review configuration digest: the merge
// loop no longer selects the publication, and the stranding is recorded and
// reported once, with its pull request and closed reason. A later poll
// reports nothing again; a second change reports the new reason once; a
// rollback makes the publication selectable again and removes the record.
func TestImageUpgradeStrandingIsRecordedOnceAndRollbackReleasesIt(t *testing.T) {
	h := newStrandingHarness(t)
	ctx := context.Background()
	if id, e := h.f.DB.NextMergePublication(ctx, h.selection()); e != nil || id != h.f.PublicationID {
		t.Fatal("fixture publication not selectable before the upgrade", id, e)
	}
	if h.step(t, false) != mergeflow.StrandingIdle || len(h.reports) != 0 || h.rows(t) != 0 {
		t.Fatal("a selectable publication was recorded stranded", h.reports)
	}
	original := h.review
	h.review = strings.Repeat("d", 64)
	if id, e := h.f.DB.NextMergePublication(ctx, h.selection()); e != nil || id != "" {
		t.Fatal("the merge loop still selects a publication reviewed under another configuration", id, e)
	}
	h.step(t, false)
	if len(h.reports) != 1 || h.reports[0].PullRequest != 17 || h.reports[0].Reason != store.StrandedReviewConfiguration || h.reports[0].Issue != 3 ||
		h.reports[0].Branch != "ai-sdlc/issue-3-"+strings.Repeat("b", 32) || h.reports[0].State != "stranded" {
		t.Fatal("stranding not reported once with its pull request and reason", h.reports)
	}
	if line := mergeflow.StrandingLine(h.reports[0]); line != "merge reconciliation: merge-stranded pull_request=17 reason=review-configuration" {
		t.Fatal("stranding line", line)
	}
	for range 3 {
		h.step(t, false)
	}
	if len(h.reports) != 1 {
		t.Fatal("a recorded stranding was reported again on later polls", len(h.reports))
	}
	// A second change ahead in the evaluation order names its reason, once.
	h.profile = strings.Repeat("e", 64)
	h.step(t, false)
	h.step(t, false)
	if len(h.reports) != 2 || h.reports[1].Reason != store.StrandedExecutionProfile {
		t.Fatal("a changed stranding reason was not reported once", h.reports)
	}
	// Rollback: selectable again, the record is removed (it never reached
	// intent) and the merge loop selects the publication.
	h.profile, h.review = h.f.Profile, original
	h.step(t, false)
	if h.rows(t) != 0 {
		t.Fatal("a rollback left the stranding recorded")
	}
	if id, e := h.f.DB.NextMergePublication(ctx, h.selection()); e != nil || id != h.f.PublicationID {
		t.Fatal("a rolled back publication is not selectable again", id, e)
	}
}

// A publication that leaves the merge loop's reach for another reason (its
// work item withdrawn) is not stranded: its record is removed.
func TestWithdrawnPublicationIsNotStranded(t *testing.T) {
	h := newStrandingHarness(t)
	h.review = strings.Repeat("d", 64)
	h.step(t, false)
	if h.rows(t) != 1 {
		t.Fatal("stranding not recorded")
	}
	if _, e := h.f.Admin.Pool.Exec(`UPDATE work_items SET status='blocked'`); e != nil {
		t.Fatal(e)
	}
	h.step(t, false)
	if h.rows(t) != 0 {
		t.Fatal("a withdrawn publication stayed stranded")
	}
}

// Supersession waits StrandingSettle, closes the pull request once through
// the write fence, records the comment, and never writes again.
func TestStrandedPullRequestIsSupersededOnceAfterSettle(t *testing.T) {
	h := newStrandingHarness(t)
	h.review = strings.Repeat("d", 64)
	h.supersede = func(ctx context.Context, fence mergewriter.SupersedeFence) (string, int64, error) {
		if fence(ctx) != nil {
			t.Error("the write fence refused a live stranding")
			return "", 0, mergewriter.ErrSupersedeNotSent
		}
		return mergewriter.SupersedeClosed, 77, nil
	}
	if h.step(t, true) != mergeflow.StrandingIdle || h.writes != 0 {
		t.Fatal("a stranding was superseded before it settled", h.writes)
	}
	h.settle(t)
	if state := h.step(t, true); state != mergeflow.StrandingSuperseded || h.writes != 1 {
		t.Fatal("a settled stranding was not superseded once", state, h.writes)
	}
	if h.pullRequest != 17 || h.branch != "ai-sdlc/issue-3-"+strings.Repeat("b", 32) || !strings.Contains(h.body, "worker and model mailbox images") || !strings.Contains(h.body, "Issue #3") {
		t.Fatal("supersession sent to the wrong pull request or without its explanation", h.pullRequest, h.branch, h.body)
	}
	// The forge write is bound to the head the journal proved and the base.
	if h.target.HeadSHA != h.publishedHead(t) || h.target.BaseRef != "main" || h.target.Replacement != 0 {
		t.Fatal("supersession not bound to the proven head and base", h.target)
	}
	if reason, state, comment := h.row(t); reason != store.StrandedReviewConfiguration || state != store.SupersessionSuperseded || comment != 77 {
		t.Fatal("supersession outcome not recorded", reason, state, comment)
	}
	for range 3 {
		h.step(t, true)
	}
	if h.writes != 1 {
		t.Fatal("a superseded pull request was written again", h.writes)
	}
	// A rollback after the supersession keeps its record: the pull request
	// is closed and the issue is delivered again.
	h.review = h.f.ReviewConfiguration
	h.step(t, true)
	if _, state, _ := h.row(t); state != store.SupersessionSuperseded {
		t.Fatal("a rollback removed a superseded record", state)
	}
}

// A supersession that sent nothing returns to stranded and is tried again;
// one whose outcome is unknown is recorded uncertain and never sent again;
// one whose fence finds the publication no longer stranded sends nothing.
func TestSupersessionOutcomesAreRecordedAtMostOnce(t *testing.T) {
	h := newStrandingHarness(t)
	h.review = strings.Repeat("d", 64)
	h.step(t, true)
	h.settle(t)
	h.supersede = func(context.Context, mergewriter.SupersedeFence) (string, int64, error) {
		return "", 0, mergewriter.ErrSupersedeNotSent
	}
	if state := h.step(t, true); state != mergeflow.StrandingSupersessionNotSent || h.writes != 1 {
		t.Fatal("not-sent supersession", state, h.writes)
	}
	if _, state, _ := h.row(t); state != "stranded" {
		t.Fatal("a supersession that sent nothing did not return to stranded", state)
	}
	// Not before SupersessionRetry: then it is tried again.
	if h.step(t, true); h.writes != 1 {
		t.Fatal("a supersession that sent nothing was tried again before its retry time", h.writes)
	}
	if _, e := h.f.Admin.Pool.Exec(`UPDATE merge_strandings SET retry_at=clock_timestamp()-interval '1 second'`); e != nil {
		t.Fatal(e)
	}
	h.supersede = func(context.Context, mergewriter.SupersedeFence) (string, int64, error) {
		return "", 5, mergewriter.ErrSupersedeUncertain
	}
	if state := h.step(t, true); state != mergeflow.StrandingSupersessionUncertain || h.writes != 2 {
		t.Fatal("uncertain supersession", state, h.writes)
	}
	if _, state, comment := h.row(t); state != store.SupersessionUncertain || comment != 0 {
		t.Fatal("an uncertain supersession was not recorded uncertain", state, comment)
	}
	h.step(t, true)
	if h.writes != 2 {
		t.Fatal("an uncertain supersession was sent again", h.writes)
	}

	// The fence refuses a stranding the merge loop's reach no longer covers.
	g := newStrandingHarness(t)
	g.review = strings.Repeat("d", 64)
	g.step(t, true)
	g.settle(t)
	g.supersede = func(ctx context.Context, fence mergewriter.SupersedeFence) (string, int64, error) {
		if _, e := g.f.Admin.Pool.Exec(`UPDATE work_items SET status='blocked'`); e != nil {
			t.Error(e)
		}
		if fence(ctx) == nil {
			t.Error("the write fence admitted a withdrawn publication")
			return mergewriter.SupersedeClosed, 1, nil
		}
		return "", 0, mergewriter.ErrSupersedeNotSent
	}
	if state := g.step(t, true); state != mergeflow.StrandingSupersessionNotSent {
		t.Fatal("fenced supersession", state)
	}
	g.step(t, true)
	if g.rows(t) != 0 {
		t.Fatal("a withdrawn publication stayed stranded after its fence refused")
	}
}

// A pull request merged outside is recorded merged and gets nothing; one a
// person already closed is recorded superseded without a comment.
func TestSupersessionOfAPullRequestClosedOrMergedOutsideWritesNothing(t *testing.T) {
	for outcome, want := range map[string]string{mergewriter.SupersedeMergedOutside: store.SupersessionMerged, mergewriter.SupersedeAlreadyClosed: store.SupersessionSuperseded} {
		h := newStrandingHarness(t)
		h.review = strings.Repeat("d", 64)
		h.step(t, true)
		h.settle(t)
		h.supersede = func(context.Context, mergewriter.SupersedeFence) (string, int64, error) { return outcome, 0, nil }
		h.step(t, true)
		if _, state, comment := h.row(t); state != want || comment != 0 {
			t.Fatal(outcome, state, comment)
		}
	}
}

// A frozen authority records and reports a stranding but never writes.
func TestFrozenAuthorityNeverSupersedes(t *testing.T) {
	h := newStrandingHarness(t)
	h.f.Policy.Freeze = true
	h.review = strings.Repeat("d", 64)
	h.supersede = func(context.Context, mergewriter.SupersedeFence) (string, int64, error) {
		return mergewriter.SupersedeClosed, 1, nil
	}
	h.step(t, true)
	h.settle(t)
	h.step(t, true)
	if h.writes != 0 || len(h.reports) != 1 {
		t.Fatal("a frozen authority superseded a pull request", h.writes, len(h.reports))
	}
}

// The journal refuses an outcome for a row that is not in intent, and a
// comment ID on anything but a supersession.
func TestFinishMergeSupersessionRefusesOutOfOrderOutcomes(t *testing.T) {
	h := newStrandingHarness(t)
	h.review = strings.Repeat("d", 64)
	h.step(t, false)
	s := h.reportsOrFail(t)
	ctx := context.Background()
	if e := h.f.DB.FinishMergeSupersession(ctx, s, store.SupersessionSuperseded, 1); !errors.Is(e, store.ErrSupersession) {
		t.Fatal("a stranded row was finished without an intent", e)
	}
	if e := h.f.DB.FinishMergeSupersession(ctx, s, store.SupersessionMerged, 3); !errors.Is(e, store.ErrSupersession) {
		t.Fatal("a comment ID was accepted on a merged outcome", e)
	}
}

func (h *strandingHarness) reportsOrFail(t *testing.T) store.MergeStranding {
	t.Helper()
	if len(h.reports) != 1 {
		t.Fatal("expected one report", h.reports)
	}
	return h.reports[0]
}

// A publication whose head cannot be proven (here an external review round
// whose recorded lineage does not match its digest) is not sent: no
// target, the row returns to stranded and waits SupersessionRetry, so
// other strandings are not starved.
func TestSupersessionWithoutAProvenHeadSendsNothingAndBacksOff(t *testing.T) {
	h := newStrandingHarness(t)
	h.review = strings.Repeat("d", 64)
	h.supersede = func(context.Context, mergewriter.SupersedeFence) (string, int64, error) {
		return mergewriter.SupersedeClosed, 1, nil
	}
	h.step(t, true)
	h.settle(t)
	h.round(t, []byte(`{}`), strings.Repeat("1", 64), "stopped")
	if state := h.step(t, true); state != mergeflow.StrandingSupersessionNotSent || h.writes != 0 {
		t.Fatal("a supersession without a proven target was sent", state, h.writes)
	}
	var waiting bool
	if e := h.f.Admin.Pool.QueryRow(`SELECT state='stranded' AND retry_at>clock_timestamp() FROM merge_strandings`).Scan(&waiting); e != nil || !waiting {
		t.Fatal("a supersession that sent nothing did not back off", e)
	}
	// The next poll does not pick it again before the retry time.
	if state := h.step(t, true); state != mergeflow.StrandingIdle || h.writes != 0 {
		t.Fatal("a backed-off supersession was tried again at once", state)
	}
}

// A stranding left over by one observation (more than its report bound)
// is reported by a later one, exactly once.
func TestUnreportedStrandingIsReportedByALaterObservation(t *testing.T) {
	h := newStrandingHarness(t)
	h.review = strings.Repeat("d", 64)
	h.step(t, false)
	if _, e := h.f.Admin.Pool.Exec(`UPDATE merge_strandings SET reported_reason=NULL`); e != nil {
		t.Fatal(e)
	}
	h.step(t, false)
	h.step(t, false)
	if len(h.reports) != 2 || h.reports[1].PublicationID != h.f.PublicationID {
		t.Fatal("a left-over stranding was not reported exactly once more", h.reports)
	}
}

// A send slower than the outcome's recording bound is still recorded: the
// bound starts when the outcome is recorded, not before the forge calls
// (issue #1508 audit). A close that succeeded after a slow send is recorded
// superseded, so the intake delivers the issue again; a slow send that sent
// nothing returns to stranded with its retry time. The bound is shortened
// so the send outlasts it without a long sleep.
func TestSlowSupersessionOutcomesAreStillRecorded(t *testing.T) {
	const bound, send = 300 * time.Millisecond, 600 * time.Millisecond
	h := newStrandingHarness(t)
	h.finishBound = bound
	h.review = strings.Repeat("d", 64)
	h.supersede = func(ctx context.Context, fence mergewriter.SupersedeFence) (string, int64, error) {
		if fence(ctx) != nil {
			return "", 0, mergewriter.ErrSupersedeNotSent
		}
		time.Sleep(send)
		return mergewriter.SupersedeClosed, 77, nil
	}
	h.step(t, true)
	h.settle(t)
	if state := h.step(t, true); state != mergeflow.StrandingSuperseded || h.writes != 1 {
		t.Fatal("a slow successful supersession was not recorded", state, h.writes)
	}
	if _, state, comment := h.row(t); state != store.SupersessionSuperseded || comment != 77 {
		t.Fatal("a slow successful supersession was not recorded superseded", state, comment)
	}

	g := newStrandingHarness(t)
	g.finishBound = bound
	g.review = strings.Repeat("d", 64)
	g.supersede = func(context.Context, mergewriter.SupersedeFence) (string, int64, error) {
		time.Sleep(send)
		return "", 0, mergewriter.ErrSupersedeNotSent
	}
	g.step(t, true)
	g.settle(t)
	if state := g.step(t, true); state != mergeflow.StrandingSupersessionNotSent {
		t.Fatal("a slow not-sent supersession was not recorded", state)
	}
	var waiting bool
	if e := g.f.Admin.Pool.QueryRow(`SELECT state='stranded' AND retry_at>clock_timestamp() FROM merge_strandings`).Scan(&waiting); e != nil || !waiting {
		t.Fatal("a slow not-sent supersession lost its retry time", e)
	}
}

// A planned external review round may still push to the pull request: the
// stranding is not superseded while it is open.
func TestOpenExternalReviewRoundDefersSupersession(t *testing.T) {
	h := newStrandingHarness(t)
	h.review = strings.Repeat("d", 64)
	h.supersede = func(context.Context, mergewriter.SupersedeFence) (string, int64, error) {
		return mergewriter.SupersedeClosed, 1, nil
	}
	h.step(t, true)
	h.settle(t)
	lineage := []byte(`{"publicationID":"` + h.f.PublicationID + `","round":1,"parentHeadSHA":"` + h.publishedHead(t) + `"}`)
	h.round(t, lineage, authority.Digest(lineage), "planned")
	h.step(t, true)
	if h.writes != 0 {
		t.Fatal("a stranding with an open external review round was superseded")
	}
	if _, e := h.f.Admin.Pool.Exec(`UPDATE external_review_rounds SET state='stopped',finished_at=clock_timestamp()`); e != nil {
		t.Fatal(e)
	}
	h.step(t, true)
	if h.writes != 1 || h.target.HeadSHA != h.publishedHead(t) {
		t.Fatal("a stranding was not superseded at the published head after its unpushed round ended", h.writes, h.target)
	}
}

// A planned round past its deadline can no longer push: the stranding
// reconciliation expires it and supersedes the pull request.
func TestExpiredExternalReviewRoundNoLongerDefersSupersession(t *testing.T) {
	h := newStrandingHarness(t)
	h.review = strings.Repeat("d", 64)
	h.supersede = func(context.Context, mergewriter.SupersedeFence) (string, int64, error) {
		return mergewriter.SupersedeClosed, 1, nil
	}
	h.step(t, true)
	h.settle(t)
	lineage := []byte(`{"publicationID":"` + h.f.PublicationID + `","round":1,"parentHeadSHA":"` + h.publishedHead(t) + `"}`)
	h.round(t, lineage, authority.Digest(lineage), "planned")
	if _, e := h.f.Admin.Pool.Exec(`UPDATE external_review_rounds SET deadline_at=clock_timestamp()-interval '1 second', created_at=clock_timestamp()-interval '1 hour'`); e != nil {
		t.Fatal(e)
	}
	if state := h.step(t, true); state != mergeflow.StrandingSuperseded || h.writes != 1 {
		t.Fatal("an expired planned round still deferred the supersession", state, h.writes)
	}
	var state string
	if e := h.f.Admin.Pool.QueryRow(`SELECT state FROM external_review_rounds`).Scan(&state); e != nil || state != "expired" {
		t.Fatal("the round was not expired", state, e)
	}
}

// round records external review round 1 of the fixture publication.
func (h *strandingHarness) round(t *testing.T, lineage []byte, digest, state string) {
	t.Helper()
	finished := "NULL"
	if state != "planned" {
		finished = "clock_timestamp()"
	}
	if _, e := h.f.Admin.Pool.Exec(`INSERT INTO external_review_rounds(id,publication_id,round,lineage,lineage_sha256,items,feedback_sha256,state,deadline_at,finished_at)
 VALUES($1,$2,1,$3,$4,'[]',$5,$6,clock_timestamp()+interval '1 hour',`+finished+`)`, "external-repair-"+strings.Repeat("e", 64), h.f.PublicationID, lineage, digest, strings.Repeat("2", 64), state); e != nil {
		t.Fatal(e)
	}
}
