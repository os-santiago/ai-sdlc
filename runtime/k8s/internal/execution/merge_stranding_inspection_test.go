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
