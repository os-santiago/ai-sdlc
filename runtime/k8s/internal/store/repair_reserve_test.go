package store

import (
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
)

// The reserve is a quarter of the calls, at least six and never more than
// half, with matching byte shares; the first attempt keeps the rest and the
// two always add up to the budget.
func TestRepairReserveSplitsTheBudgetWithoutRaisingIt(t *testing.T) {
	const mib = 1 << 20
	for _, c := range []struct {
		name     string
		budget   ModelLimits
		response int
		reserve  ModelLimits
	}{
		// The upstream installation in #955: 32 calls, 4 MiB in, 8 MiB out.
		// The 64-call cap (#1003): 64 calls, 8 MiB in, 16 MiB out leave the
		// first attempt 48 calls, 6 MiB and 12 MiB.
		{"upstream-64", ModelLimits{64, 8 * mib, 16 * mib}, 262144, ModelLimits{16, 2 * mib, 4 * mib}},
		// The 48-call cap (#968): 48 calls, 6 MiB in, 12 MiB out leave the
		// first attempt 36 calls, 4.5 MiB and 9 MiB.
		{"upstream-48", ModelLimits{48, 6 * mib, 12 * mib}, 262144, ModelLimits{12, 1536 * 1024, 3 * mib}},
		{"upstream-32", ModelLimits{32, 4 * mib, 8 * mib}, 262144, ModelLimits{8, mib, 2 * mib}},
		{"upstream-24", ModelLimits{24, 4 * mib, 6 * mib}, 262144, ModelLimits{6, mib, 1536 * 1024}},
		{"codex-16", ModelLimits{16, 2 * mib, 4 * mib}, 262144, ModelLimits{6, 768 * 1024, 1536 * 1024}},
		{"half-of-eight", ModelLimits{8, 1024, 8 * 32768}, 32768, ModelLimits{4, 512, 4 * 32768}},
		{"small", ModelLimits{4, 512 * 1024, 128 * 1024}, 32 * 1024, ModelLimits{2, 256 * 1024, 64 * 1024}},
		{"output-for-every-reserved-call", ModelLimits{8, 1024, 300}, 50, ModelLimits{4, 512, 200}},
		{"output-keeps-one-first-call", ModelLimits{8, 1024, 100}, 60, ModelLimits{4, 512, 40}},
		{"single-call", ModelLimits{1, 1024, 1024}, 512, ModelLimits{}},
		{"invalid", ModelLimits{8, 1024, 100}, 200, ModelLimits{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := RepairReserve(c.budget, c.response)
			if got != c.reserve {
				t.Fatalf("reserve %+v, want %+v", got, c.reserve)
			}
			first := FirstAttemptLimits(c.budget, c.response, true)
			if FirstAttemptLimits(c.budget, c.response, false) != c.budget {
				t.Fatal("budget without a repair was split")
			}
			if first.Calls+got.Calls != c.budget.Calls || first.InputBytes+got.InputBytes != c.budget.InputBytes || first.OutputBytes+got.OutputBytes != c.budget.OutputBytes {
				t.Fatalf("first %+v and reserve %+v do not add up to %+v", first, got, c.budget)
			}
			if c.reserve != (ModelLimits{}) && (first.Calls < got.Calls || first.InputBytes < 1 || first.OutputBytes < int64(c.response)) {
				t.Fatalf("first attempt %+v lost its share", first)
			}
		})
	}
}

// Every valid budget keeps the store's own first-attempt bounds.
func TestFirstAttemptLimitsStayValid(t *testing.T) {
	for calls := 1; calls <= modelmailbox.MaxRequests; calls++ {
		for _, response := range []int{1, 32768, 262144} {
			budget := ModelLimits{calls, modelmailbox.MaxAllocationInputBytes, modelmailbox.MaxAllocationOutputBytes}
			first, reserve := FirstAttemptLimits(budget, response, true), RepairReserve(budget, response)
			if !validModelLimits(first, budget.Calls, budget.InputBytes, budget.OutputBytes) || first.OutputBytes < int64(response) {
				t.Fatal("invalid first attempt", calls, response, first)
			}
			if calls >= 12 && reserve.Calls < RepairReserveMinCalls {
				t.Fatal("reserve below its floor", calls, reserve)
			}
		}
	}
}
