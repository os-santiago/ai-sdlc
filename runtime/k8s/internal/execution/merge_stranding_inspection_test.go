package execution_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// These tests cover the upgrade preflight's stranding inspection (issue
// #1674) on the actual journal, through the provisioned release-manager
// role: only a publication the merge loop may still merge is a candidate,
// exactly the publications any selection change strands.

func (h *strandingHarness) inspect(t *testing.T, repository string) store.StrandingInspection {
	t.Helper()
	got, e := h.f.DB.InspectStrandingCandidates(context.Background(), repository)
	if e != nil {
		t.Fatal("inspection", e)
	}
	return got
}

func expectInspection(t *testing.T, got store.StrandingInspection, candidates, superseding []int) {
	t.Helper()
	if !reflect.DeepEqual(got.Candidates, candidates) || !reflect.DeepEqual(got.Superseding, superseding) {
		t.Fatalf("inspection = %+v, want candidates %v superseding %v", got, candidates, superseding)
	}
}

// The fixture's publication (a running work item, the issue's current
// generation, a passed and cleaned-up review, no merge) is a candidate, and
// it is exactly the one a configuration change strands. It stays a
// candidate once stranded.
func TestStrandingInspectionListsThePublicationsAnUpgradeStrands(t *testing.T) {
	h := newStrandingHarness(t)
	expectInspection(t, h.inspect(t, h.f.Policy.Repository), []int{17}, []int{})
	h.review = "d" + h.review[1:]
	h.step(t, false)
	if len(h.reports) != 1 || h.reports[0].PullRequest != 17 {
		t.Fatal("the candidate was not the publication the upgrade stranded", h.reports)
	}
	expectInspection(t, h.inspect(t, h.f.Policy.Repository), []int{17}, []int{})
	// Another repository's inspection never lists it.
	expectInspection(t, h.inspect(t, otherRepository), []int{}, []int{})
}

// Publications out of the merge loop's reach are orphans: neither a
// candidate nor superseding, so they never block an upgrade.
func TestStrandingInspectionLeavesOrphansOut(t *testing.T) {
	for name, orphan := range map[string]func(*testing.T, *strandingHarness){
		// A closed issue or withdrawn work: the work item is no longer running.
		"work item not running": func(t *testing.T, h *strandingHarness) {
			h.replica(t, `UPDATE work_items SET status='blocked'`)
		},
		// A retry recorded a newer generation that has not published.
		"older generation": func(t *testing.T, h *strandingHarness) { recordRetry(t, h) },
		"another repository": func(t *testing.T, h *strandingHarness) {
			relabel(t, h, otherRepository)
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newStrandingHarness(t)
			orphan(t, h)
			expectInspection(t, h.inspect(t, h.f.Policy.Repository), []int{}, []int{})
		})
	}
}

// A terminal merge stop (required-check-failed) takes the publication out
// of the merge loop: not a candidate. Its retry, once published, makes the
// release manager supersede it whatever the upgrade.
func TestStrandingInspectionAfterATerminalMergeStop(t *testing.T) {
	h := mergeStopped(t)
	expectInspection(t, h.inspect(t, h.f.Policy.Repository), []int{}, []int{})
	recordRetry(t, h)
	publishRetry(t, h)
	expectInspection(t, h.inspect(t, h.f.Policy.Repository), []int{}, []int{17})
}

// Only the release manager inspects, only one valid repository, and nothing
// is written.
func TestStrandingInspectionRefusals(t *testing.T) {
	h := newStrandingHarness(t)
	ctx := context.Background()
	if _, e := h.f.Admin.InspectStrandingCandidates(ctx, h.f.Policy.Repository); e == nil {
		t.Fatal("another database identity inspected")
	}
	for _, repository := range []string{"", "owner", "owner/repo/x", "owner/repo' OR '1'='1"} {
		if _, e := h.f.DB.InspectStrandingCandidates(ctx, repository); e == nil {
			t.Fatal("invalid repository inspected", repository)
		}
	}
	if n := h.count(t, `SELECT count(*) FROM merge_strandings`); n != 0 {
		t.Fatal("the inspection wrote the journal", n)
	}
}

// queueMerge records a queued merge request for the fixture publication.
func (h *strandingHarness) queueMerge(t *testing.T) {
	t.Helper()
	h.replica(t, `INSERT INTO merge_requests(id,publication_id,record_digest,gate_digest,authority_revision,payload_digest,payload,receipt,gate,policy,expires_at)
 VALUES('merge-'||repeat('a',64),'`+h.f.PublicationID+`',repeat('a',64),repeat('a',64),repeat('a',64),repeat('a',64),
  convert_to('{}','UTF8'),convert_to('{}','UTF8'),convert_to('{}','UTF8'),convert_to('{}','UTF8'),clock_timestamp()+interval '1 hour')`)
}

// A live (queued or claimed) merge request takes the publication out of
// the merge loop only while it lives (issue #1674 audit): the expiry sweep
// turns a request with nothing sent into failed/not-sent, an open reason,
// and the upgrade's release manager restart drops the claim, so the
// configuration change then strands it. The preflight counts it as a
// candidate in each state, and the controller's own observation does not
// strand it while the request lives.
func TestStrandingInspectionCountsALiveMergeRequest(t *testing.T) {
	h := newStrandingHarness(t)
	h.queueMerge(t)
	expectInspection(t, h.inspect(t, h.f.Policy.Repository), []int{17}, []int{})
	h.replica(t, `UPDATE merge_requests SET state='claimed',claim_token=gen_random_uuid(),claim_until=clock_timestamp()+interval '90 seconds'`)
	expectInspection(t, h.inspect(t, h.f.Policy.Repository), []int{17}, []int{})
	h.review = "d" + h.review[1:]
	h.step(t, false)
	if len(h.reports) != 0 {
		t.Fatal("a publication with a live merge request was stranded", h.reports)
	}
	// The claim lapses with nothing sent: the configuration change strands it.
	h.replica(t, `UPDATE merge_requests SET state='failed',reason='`+store.MergeNotSent+`',claim_token=NULL,claim_until=NULL`)
	h.step(t, false)
	if len(h.reports) != 1 || h.reports[0].PullRequest != 17 {
		t.Fatal("the lapsed request's publication was not stranded", h.reports)
	}
	expectInspection(t, h.inspect(t, h.f.Policy.Repository), []int{17}, []int{})
}

// A row whose recorded pull request or branch is not a valid publication's
// is never returned, as the stranding journal never records it.
func TestStrandingInspectionFiltersInvalidRows(t *testing.T) {
	for name, proof := range map[string]string{
		"pull request zero": `jsonb_set(convert_from(proof,'UTF8')::jsonb,'{pullRequest}','0')`,
		"pull request too large": `jsonb_set(convert_from(proof,'UTF8')::jsonb,'{pullRequest}','2147483648')`,
		"foreign branch":         `jsonb_set(convert_from(proof,'UTF8')::jsonb,'{branch}','"feature/x"')`,
	} {
		t.Run(name, func(t *testing.T) {
			h := newStrandingHarness(t)
			if name == "pull request too large" {
				// An integer cast would refuse the whole read: the row filter
				// must come first, so this one is checked as a refusal.
				h.replica(t, `UPDATE published_records SET proof=convert_to((`+proof+`)::text,'UTF8')`)
				if _, e := h.f.DB.InspectStrandingCandidates(context.Background(), h.f.Policy.Repository); e == nil {
					t.Fatal("an out-of-range pull request was returned")
				}
				return
			}
			h.replica(t, `UPDATE published_records SET proof=convert_to((`+proof+`)::text,'UTF8')`)
			expectInspection(t, h.inspect(t, h.f.Policy.Repository), []int{}, []int{})
		})
	}
}

// More pull requests than the caller reads are refused, never truncated.
func TestStrandingInspectionRefusesMoreThanItsLimit(t *testing.T) {
	h := newStrandingHarness(t)
	ctx := context.Background()
	if got, e := h.f.DB.InspectStrandingCandidatesWithin(ctx, h.f.Policy.Repository, 1); e != nil || len(got.Candidates) != 1 {
		t.Fatal("within the limit", got, e)
	}
	if got, e := h.f.DB.InspectStrandingCandidatesWithin(ctx, h.f.Policy.Repository, 0); e == nil {
		t.Fatal("more than the limit was returned", got)
	}
	for _, limit := range []int{-1, store.MaxStrandingInspection + 1} {
		if _, e := h.f.DB.InspectStrandingCandidatesWithin(ctx, h.f.Policy.Repository, limit); e == nil {
			t.Fatal("limit admitted", limit)
		}
	}
}
