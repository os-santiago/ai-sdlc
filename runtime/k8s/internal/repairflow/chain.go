package repairflow

import (
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// childChain decides whether a refused candidate's signed generation (parent)
// can derive a repair of the given kind (verification true, review false)
// under the installed generation profile, and where the child sits in the
// work item's repair chain (issue #1876). lineage is the parent's own
// lineage row (found is false for an original).
//
//   - An original (attempt 1, no repair, no lineage row) derives a first
//     repair (attempt 2) under the shared budget (maxRepairs 1) or the
//     per-kind budget (maxRepairs 2), recorded with that budget.
//   - A first repair's child (attempt 2) derives a second repair (attempt 3)
//     only under the per-kind budget, only for a refusal of the other kind
//     (a repair never follows a repair of the same kind), and only when its
//     lineage row was itself derived under the per-kind budget, for the same
//     work item and original. The database repeats this (0112).
//
// Everything else (a third repair, a second repair of the same kind, a
// second repair under the shared budget, an external review child) is a
// terminal rejection: the repair budget is spent.
func childChain(profile executor.Profile, parent execution.Command, lineage store.RepairChild, found, verification bool) (store.RepairChain, bool) {
	if !profile.RepairAllowed() || !execution.RepairParentShape(parent, verification) {
		return store.RepairChain{}, false
	}
	budget := 1
	if profile.PerKindRepairs() {
		budget = executor.MaxRepairsPerKind
	}
	if parent.Attempt == 1 {
		return store.RepairChain{Attempt: 2, Budget: budget}, !found
	}
	kind := "review"
	if parent.Repair.Verification() {
		kind = "verification"
	}
	ok := profile.PerKindRepairs() && found && lineage.Attempt == 2 && lineage.Budget == executor.MaxRepairsPerKind && lineage.Kind == kind &&
		lineage.WorkItem == parent.WorkItemID && lineage.ParentCandidateID == parent.Repair.ParentCandidateID
	return store.RepairChain{Attempt: 3, Budget: executor.MaxRepairsPerKind}, ok
}
