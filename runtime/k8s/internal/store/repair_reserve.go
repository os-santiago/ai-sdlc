package store

// The repair reserve (#955) keeps part of every work item budget out of the
// first attempt's allocation, so a review or verification repair always has
// room to run. Before it, the first attempt's allocation was the whole budget
// and a repair got only the first attempt's leftover: quarkus issue 21 used 29
// of 32 calls and its repair got 3, which it spent without finishing.
//
// The reserve is derived from the reviewed budget alone, so every component
// computes the same allocation from the same configuration and a replay
// derives the same values. It never raises a bound: the first attempt gets
// budget minus reserve, and a repair gets the budget's remaining capacity
// (the reserve plus whatever the first attempt left unused). The sum of both
// attempts therefore never exceeds the budget.
const (
	// RepairReserveMinCalls is the fewest calls the reserve keeps for a
	// repair when the budget allows it: enough for a few reads, an edit,
	// one CI tool run and the final answer.
	RepairReserveMinCalls = 6
	// repairReserveDivisor sets the reserve's share of a larger budget: a
	// quarter (8 of 32 calls).
	repairReserveDivisor = 4
)

// RepairReserve is the part of a work item budget the first attempt can
// never use. Calls are a quarter of the budget, at least
// RepairReserveMinCalls, and never more than half, so the first attempt keeps
// the larger share. Input and output bytes take the same share of their
// bounds; the output share also covers each reserved call's response limit,
// since every call reserves that many output bytes. The first attempt keeps
// at least one call, one input byte and one response limit of output. A
// budget of one call has no reserve.
func RepairReserve(budget ModelLimits, responseLimit int) ModelLimits {
	if budget.Calls < 2 || budget.InputBytes < 1 || responseLimit < 1 || budget.OutputBytes < int64(responseLimit) {
		return ModelLimits{}
	}
	calls := max(RepairReserveMinCalls, (budget.Calls+repairReserveDivisor-1)/repairReserveDivisor)
	calls = min(calls, budget.Calls/2)
	input := min(budget.InputBytes*int64(calls)/int64(budget.Calls), budget.InputBytes-1)
	output := max(budget.OutputBytes*int64(calls)/int64(budget.Calls), int64(calls)*int64(responseLimit))
	output = min(output, budget.OutputBytes-int64(responseLimit))
	return ModelLimits{Calls: calls, InputBytes: input, OutputBytes: output}
}

// FirstAttemptLimits is the first attempt's allocation: the budget minus
// RepairReserve. The store refuses any other first-attempt allocation.
func FirstAttemptLimits(budget ModelLimits, responseLimit int) ModelLimits {
	r := RepairReserve(budget, responseLimit)
	return ModelLimits{Calls: budget.Calls - r.Calls, InputBytes: budget.InputBytes - r.InputBytes, OutputBytes: budget.OutputBytes - r.OutputBytes}
}
