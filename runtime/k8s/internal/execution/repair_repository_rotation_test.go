package execution_test

import (
	"context"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repairflow"
)

// These tests cover a repair across a repository rotation (issue #1642,
// epic #1639): repository A has an undecided repair when the installation is
// rebound to repository B. Under B's policy the repair readers never select
// A's repair, so it is neither decided nor stopped as stale; the drain counts
// it as pendingRepairs; once the installation serves A again the repair is
// handed off as if no rotation had happened (A→B→A).

// rotatedLoad is repairLoad with the policy rebound to another repository.
func rotatedLoad(f execution.RepairFixtureForTest, role, repository string) repairflow.Loader {
	load := repairLoad(f, role)
	return func(ctx context.Context) (repairflow.Inputs, error) {
		in, e := load(ctx)
		in.Policy.Repository = repository
		return in, e
	}
}

func pendingRepairs(t *testing.T, f execution.RepairFixtureForTest) int {
	t.Helper()
	q, e := f.Admin.InspectRepositoryQuiescence(context.Background(), f.Policy.Repository)
	if e != nil {
		t.Fatal("inspection", e)
	}
	return q.PendingRepairs
}

func TestReviewRepairSurvivesARepositoryRoundTrip(t *testing.T) {
	f := execution.NewRepairFixtureForTest(t, true)
	ctx := context.Background()
	if f.Policy.Repository == otherRepository {
		t.Fatal("fixture policy repository is the other repository")
	}
	if pendingRepairs(t, f) != 1 {
		t.Fatal("the undecided review repair is not counted")
	}
	// Serving B: A's repair is not selected, decided or stopped.
	if sent, e := repairflow.Handoff(ctx, f.Verifier, rotatedLoad(f, "verifier", otherRepository)); e != nil || sent {
		t.Fatal("another repository's review repair was handed off", sent, e)
	}
	var decisions int
	if e := f.Admin.Pool.QueryRow(`SELECT count(*) FROM review_repair_handoffs`).Scan(&decisions); e != nil || decisions != 0 {
		t.Fatal("another repository's review repair was decided", decisions, e)
	}
	if pendingRepairs(t, f) != 1 {
		t.Fatal("the review repair is no longer pending after the rotation")
	}
	// Serving A again: the repair proceeds.
	if sent, e := repairflow.Handoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("the review repair did not resume after the round trip", sent, e)
	}
	if pendingRepairs(t, f) != 0 {
		t.Fatal("a decided review repair is still pending")
	}
	if _, e := f.Verifier.NextRepairFeedback(ctx, "not a repository"); e == nil {
		t.Fatal("an invalid repository was read")
	}
}

func TestVerificationRepairSurvivesARepositoryRoundTrip(t *testing.T) {
	f, refused := execution.NewVerificationRepairFixtureForTest(t, execution.VerificationRepairOptionsForTest{})
	ctx := context.Background()
	if pendingRepairs(t, f) != 1 {
		t.Fatal("the undecided verification refusal is not counted")
	}
	if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, rotatedLoad(f, "verifier", otherRepository)); e != nil || sent {
		t.Fatal("another repository's verification refusal was handed off", sent, e)
	}
	var decisions int
	if e := f.Admin.Pool.QueryRow(`SELECT count(*) FROM verification_repair_handoffs WHERE verification_id=$1`, refused).Scan(&decisions); e != nil || decisions != 0 {
		t.Fatal("another repository's verification refusal was decided", decisions, e)
	}
	if sent, e := repairflow.VerificationHandoff(ctx, f.Verifier, repairLoad(f, "verifier")); e != nil || !sent {
		t.Fatal("the verification repair did not resume after the round trip", sent, e)
	}
	if verificationOutcome(t, f, refused) != "forwarded" || pendingRepairs(t, f) != 0 {
		t.Fatal("the verification repair was not forwarded")
	}
	if _, e := f.Verifier.NextVerificationRefusal(ctx, ""); e == nil {
		t.Fatal("an empty repository was read")
	}
}
