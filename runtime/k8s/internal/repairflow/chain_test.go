package repairflow

import (
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// childChain is the repair budget (issue #1876): which refused candidate
// may derive which repair, and where the child sits in the chain.
func TestChildChainIsThePerKindRepairBudget(t *testing.T) {
	const work = "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b"
	originalCandidate := "execution-" + strings.Repeat("a", 64)
	shared := executor.Profile{Version: executor.ProfileVersion, MaxRepairs: 1, VerificationRepair: true}
	perKind := executor.Profile{Version: executor.ProfileVersion, MaxRepairs: executor.MaxRepairsPerKind, VerificationRepair: true}
	reviewOnly := executor.Profile{Version: executor.ProfileVersion, MaxRepairs: 1}
	original := execution.Command{WorkItemID: work, Attempt: 1}
	child := func(verification bool) execution.Command {
		r := &repair.Reference{ParentCandidateID: originalCandidate, ParentReviewID: "review-1"}
		if verification {
			r = &repair.Reference{ParentCandidateID: originalCandidate, FailureSHA256: strings.Repeat("f", 64)}
		}
		return execution.Command{WorkItemID: work, Attempt: 2, Repair: r}
	}
	lineage := func(kind string, budget int) store.RepairChild {
		return store.RepairChild{WorkItem: work, ParentCandidateID: originalCandidate, Kind: kind, Attempt: 2, Budget: budget}
	}
	for name, c := range map[string]struct {
		profile      executor.Profile
		parent       execution.Command
		lineage      store.RepairChild
		found        bool
		verification bool
		want         store.RepairChain
		ok           bool
	}{
		"original, shared, verification":   {profile: shared, parent: original, verification: true, want: store.RepairChain{Attempt: 2, Budget: 1}, ok: true},
		"original, shared, review":         {profile: shared, parent: original, want: store.RepairChain{Attempt: 2, Budget: 1}, ok: true},
		"original, review repair only":     {profile: reviewOnly, parent: original, want: store.RepairChain{Attempt: 2, Budget: 1}, ok: true},
		"original, per-kind, verification": {profile: perKind, parent: original, verification: true, want: store.RepairChain{Attempt: 2, Budget: 2}, ok: true},
		"original, per-kind, review":       {profile: perKind, parent: original, want: store.RepairChain{Attempt: 2, Budget: 2}, ok: true},
		"original with a lineage row":      {profile: perKind, parent: original, lineage: lineage("review", 2), found: true, want: store.RepairChain{Attempt: 2, Budget: 2}},
		"verification then review":         {profile: perKind, parent: child(true), lineage: lineage("verification", 2), found: true, want: store.RepairChain{Attempt: 3, Budget: 2}, ok: true},
		"review then verification":         {profile: perKind, parent: child(false), lineage: lineage("review", 2), found: true, verification: true, want: store.RepairChain{Attempt: 3, Budget: 2}, ok: true},
		"verification twice":               {profile: perKind, parent: child(true), lineage: lineage("verification", 2), found: true, verification: true},
		"review twice":                     {profile: perKind, parent: child(false), lineage: lineage("review", 2), found: true},
		"second repair under shared":       {profile: shared, parent: child(true), lineage: lineage("verification", 1), found: true, want: store.RepairChain{Attempt: 3, Budget: 2}},
		"chain onto a shared-budget row":   {profile: perKind, parent: child(true), lineage: lineage("verification", 1), found: true, want: store.RepairChain{Attempt: 3, Budget: 2}},
		"child without its lineage row":    {profile: perKind, parent: child(true), want: store.RepairChain{Attempt: 3, Budget: 2}},
		"lineage of another kind":          {profile: perKind, parent: child(true), lineage: lineage("review", 2), found: true, want: store.RepairChain{Attempt: 3, Budget: 2}},
		"lineage of another work item": {profile: perKind, parent: child(true), found: true, want: store.RepairChain{Attempt: 3, Budget: 2},
			lineage: store.RepairChild{WorkItem: "1f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", ParentCandidateID: originalCandidate, Kind: "verification", Attempt: 2, Budget: 2}},
		"lineage of another original": {profile: perKind, parent: child(true), found: true, want: store.RepairChain{Attempt: 3, Budget: 2},
			lineage: store.RepairChild{WorkItem: work, ParentCandidateID: "execution-" + strings.Repeat("b", 64), Kind: "verification", Attempt: 2, Budget: 2}},
		"lineage at attempt 3": {profile: perKind, parent: child(true), found: true, want: store.RepairChain{Attempt: 3, Budget: 2},
			lineage: store.RepairChild{WorkItem: work, ParentCandidateID: originalCandidate, Kind: "verification", Attempt: 3, Budget: 2}},
		"third repair": {profile: perKind, parent: execution.Command{WorkItemID: work, Attempt: 3, Repair: child(false).Repair}, lineage: lineage("review", 2), found: true, verification: true},
		"per-kind without verification repair": {profile: executor.Profile{Version: executor.ProfileVersion, MaxRepairs: 2}, parent: child(false), lineage: lineage("review", 2), found: true, verification: true,
			want: store.RepairChain{Attempt: 3, Budget: 2}},
		"no repairs":            {profile: executor.Profile{Version: executor.ProfileVersion}, parent: original, verification: true},
		"three repairs":         {profile: executor.Profile{Version: executor.ProfileVersion, MaxRepairs: 3, VerificationRepair: true}, parent: original, verification: true},
		"external review child": {profile: perKind, parent: execution.Command{WorkItemID: work, Attempt: 2, ExternalReview: &externalreview.Reference{}}},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := childChain(c.profile, c.parent, c.lineage, c.found, c.verification)
			if ok != c.ok || (ok && got != c.want) || (!ok && got != c.want && got != (store.RepairChain{})) {
				t.Fatalf("childChain = %+v, %v; want %+v, %v", got, ok, c.want, c.ok)
			}
		})
	}
}
