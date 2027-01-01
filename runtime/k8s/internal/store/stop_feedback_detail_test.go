package store

import (
	"context"
	"fmt"
	"testing"
)

// Issue #1371 (0079): the release manager reads a refused verification's
// stop record (decision, review and evidence) with its candidate, and the
// journal admits the already-satisfied-unconfirmed stop at verification
// only. A refusal without a stop record reads empty values.
func TestStopFeedbackCandidatesCarryTheAlreadySatisfiedDetail(t *testing.T) {
	f := newStopFixture(t)
	refused := func(issue int) (string, string) {
		f.issue(issue, 2, true)
		item := f.workItem(issue, "running")
		candidate := f.execution(item, 1, "candidate-captured", 0, 50)
		verification := f.verification(candidate, "comparison-failed", 40)
		f.expire(candidate)
		return item, verification
	}
	unconfirmed, unconfirmedVerification := refused(1)
	f.seed(fmt.Sprintf(`INSERT INTO verification_stops(verification_id,decision,review,evidence) VALUES('%s','no-failing-test','disagreed','new-tests')`, unconfirmedVerification))
	regression, regressionVerification := refused(2)
	f.seed(fmt.Sprintf(`INSERT INTO verification_stops(verification_id,decision) VALUES('%s','regression')`, regressionVerification))
	unrecorded, _ := refused(3)

	cs := f.candidates()
	for name, c := range map[string]struct {
		item                       string
		decision, review, evidence string
	}{
		"#103 shape":     {unconfirmed, "no-failing-test", "disagreed", "new-tests"},
		"regression":     {regression, "regression", "", ""},
		"no stop record": {unrecorded, "", "", ""},
	} {
		got, ok := candidateFor(cs, c.item)
		if !ok || got.Stage != StopStageVerification || got.VerificationReason != "comparison-failed" ||
			got.VerificationDecision != c.decision || got.Review != c.review || got.Evidence != c.evidence {
			t.Fatalf("%s: %+v %v", name, got, ok)
		}
	}
	got, _ := candidateFor(cs, unconfirmed)
	if recorded, err := f.sender.RecordStopFeedback(context.Background(), asFeedback(got, "already-satisfied-unconfirmed")); err != nil || !recorded {
		t.Fatal("already-satisfied-unconfirmed not recorded", recorded, err)
	}
	if f.stopState(1, unconfirmed) != "pending" {
		t.Fatal("state", f.stopState(1, unconfirmed))
	}
	// The stop belongs to verification: neither the store nor the schema
	// admits it at another stage.
	other := asFeedback(got, "already-satisfied-unconfirmed")
	other.Stage = StopStageGeneration
	if _, err := f.sender.RecordStopFeedback(context.Background(), other); err == nil {
		t.Fatal("already-satisfied-unconfirmed recorded at generation")
	}
	for _, stage := range []string{"generation", "review"} {
		if _, err := f.admin.Pool.Exec(`UPDATE stop_feedback SET stage=$1 WHERE work_item_uuid=$2`, stage, unconfirmed); err == nil {
			t.Fatal("the schema admitted the stop at", stage)
		}
	}
}
