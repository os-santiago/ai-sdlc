package store

import (
	"context"
	"fmt"
	"testing"
)

// review records candidate's review, failed with reason minutes ago, and
// returns its id.
func (f stopFixture) review(item, candidate, reason, cleanup string, minutes float64) string {
	id := "review-" + stopDigest("r", candidate)
	f.seed(fmt.Sprintf(`INSERT INTO review_runs(id,verification_id,candidate_id,work_item_uuid,behavior_digest,profile_digest,configuration_digest,assignment_digest,expires_at,state,reason,cleanup_state,created_at)
 VALUES('%s','verification-%s','%s','%s','%s','%s','%s','%s',clock_timestamp()+interval '1 hour','failed','%s','%s',%s)`,
		id, stopDigest("v", candidate), candidate, item, stopDigest("b"), stopDigest("p"), stopDigest("c"), stopDigest("a"), reason, cleanup, minutesAgo(minutes)))
	return id
}

// A review stopped on a criterion conflict (issue #1022) is a terminal stop
// the release manager reports once it settled: no repair follows it. Any
// other review stop, an unsettled one, one whose cleanup is not complete and
// an external review repair child's are not reported.
func TestStopFeedbackReportsCriterionConflictReviews(t *testing.T) {
	f := newStopFixture(t)
	ctx := context.Background()
	for issue := 40; issue <= 45; issue++ {
		f.issue(issue, 1, true)
	}
	reviewed := func(issue int, reason, cleanup string, minutes float64) string {
		item := f.workItem(issue, "running")
		candidate := f.execution(item, 1, "candidate-captured", 0, minutes+20)
		f.review(item, candidate, reason, cleanup, minutes)
		return item
	}
	conflict := reviewed(40, ReviewCriterionConflict, "complete", 10)
	changes := reviewed(41, "request-changes", "complete", 10)
	uncertain := reviewed(42, "uncertain", "complete", 10)
	unsettled := reviewed(43, ReviewCriterionConflict, "complete", 1)
	pending := reviewed(44, ReviewCriterionConflict, "pending", 10)
	// An external review repair child's review never reports here.
	external := f.workItem(45, "running")
	start := f.execution(external, 1, "candidate-captured", 0, 90)
	child := f.execution(external, 2, "candidate-captured", 0, 40)
	f.externalChild(external, start, child, 2)
	f.review(external, child, ReviewCriterionConflict, "complete", 10)

	cs := f.candidates()
	got, ok := candidateFor(cs, conflict)
	if !ok || got.Stage != StopStageReview || got.ReviewReason != ReviewCriterionConflict || got.Attempt != 1 || got.IssueNumber != 40 || got.VerificationReason != "" || got.StopReason != "" {
		t.Fatalf("criterion conflict: %+v %v", got, ok)
	}
	for name, item := range map[string]string{"request changes": changes, "uncertain": uncertain, "unsettled": unsettled, "cleanup pending": pending, "external child": external} {
		if _, ok := candidateFor(cs, item); ok {
			t.Error(name, "reported")
		}
	}
	fb := StopFeedback{Repository: got.Repository, IssueNumber: got.IssueNumber, WorkItem: got.WorkItem, Attempt: got.Attempt,
		IntakeGeneration: got.IntakeGeneration, Stage: StopStageReview, Stop: ReviewCriterionConflict, StoppedAt: got.StoppedAt}
	// The stop belongs to the review stage only.
	wrong := fb
	wrong.Stage = StopStageVerification
	if _, err := f.sender.RecordStopFeedback(ctx, wrong); err == nil {
		t.Fatal("criterion-conflict recorded at verification")
	}
	if recorded, err := f.sender.RecordStopFeedback(ctx, fb); err != nil || !recorded {
		t.Fatal("record", recorded, err)
	}
	row, ok, err := f.sender.BeginStopFeedback(ctx, f.repository)
	if err != nil || !ok || row.Stage != StopStageReview || row.Stop != ReviewCriterionConflict || row.WorkItem != conflict {
		t.Fatal("begin", row, ok, err)
	}
	if _, ok := candidateFor(f.candidates(), conflict); ok {
		t.Fatal("journaled stop reported again")
	}
	// The schema pairs the review stage with the criterion-conflict stop.
	for _, pair := range [][2]string{{"review", "generation-stopped"}, {"verification", "criterion-conflict"}, {"generation", "criterion-conflict"}} {
		_, err := f.admin.Pool.Exec(`INSERT INTO stop_feedback(repository,issue_number,work_item_uuid,attempt,intake_generation,stage,stop,stopped_at)
 VALUES($1,99,$2,1,1,$3,$4,clock_timestamp())`, f.repository, NewID(), pair[0], pair[1])
		if err == nil {
			t.Fatal("schema admitted", pair)
		}
	}
}
