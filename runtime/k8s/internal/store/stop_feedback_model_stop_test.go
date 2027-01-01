package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// Issue #1634: a generation stop's comment reads the model call stop
// recorded with the stopped attempt's model-failure exit (0091 and the
// release manager's column grant), never another column of the observation.
// An attempt without one, a stop of another exit, a review stop and a
// release manager role provisioned before the grant read none (the last
// fails, and the comment is then sent without it).
func TestStopFeedbackOutcomeNamesTheModelCallStop(t *testing.T) {
	f := newStopFixture(t)
	ctx := context.Background()
	row := func(item string, stage string) StopFeedback {
		return StopFeedback{Repository: f.repository, IssueNumber: 1, WorkItem: item, Attempt: 1, IntakeGeneration: 1, Stage: stage,
			Stop: "generation-stopped", StoppedAt: time.Now()}
	}
	limited := f.workItem(1, "failed")
	id := f.execution(limited, 1, "uncertain", 0, 10)
	f.seed(fmt.Sprintf(`INSERT INTO execution_failures(request_id,pod_uid,container_id,exit_code,model_stop) VALUES('%s','%s','containerd://%s',27,'provider-rate-limited')`,
		id, NewID(), stopDigest("container", id)))
	if outcome, err := f.sender.ReadStopFeedbackOutcome(ctx, row(limited, StopStageGeneration)); err != nil || outcome != (StopFeedbackOutcome{ModelStop: "provider-rate-limited"}) {
		t.Fatal("rate-limited outcome", outcome, err)
	}
	// Issue #1747: a call the provider never saw (migration 0096).
	unreached := f.workItem(4, "failed")
	unreachedID := f.execution(unreached, 1, "uncertain", 0, 10)
	f.seed(fmt.Sprintf(`INSERT INTO execution_failures(request_id,pod_uid,container_id,exit_code,model_stop) VALUES('%s','%s','containerd://%s',27,'gateway')`,
		unreachedID, NewID(), stopDigest("container", unreachedID)))
	if outcome, err := f.sender.ReadStopFeedbackOutcome(ctx, row(unreached, StopStageGeneration)); err != nil || outcome != (StopFeedbackOutcome{ModelStop: "gateway"}) {
		t.Fatal("gateway outcome", outcome, err)
	}
	// No model stop recorded (an older observation), or another exit: none.
	older := f.workItem(2, "failed")
	f.execution(older, 1, "uncertain", 27, 10)
	other := f.workItem(3, "failed")
	f.execution(other, 1, "uncertain", 124, 10)
	for _, item := range []string{older, other} {
		if outcome, err := f.sender.ReadStopFeedbackOutcome(ctx, row(item, StopStageGeneration)); err != nil || outcome != (StopFeedbackOutcome{}) {
			t.Fatal("outcome without a model stop", item, outcome, err)
		}
	}
	// A review stop reads nothing.
	review := row(limited, StopStageReview)
	review.Stop = ReviewCriterionConflict
	if outcome, err := f.sender.ReadStopFeedbackOutcome(ctx, review); err != nil || outcome != (StopFeedbackOutcome{}) {
		t.Fatal("review outcome", outcome, err)
	}
	// The release manager still reads no other column of the observation.
	if _, err := f.sender.Pool.Exec(`SELECT pod_uid FROM execution_failures LIMIT 1`); err == nil {
		t.Fatal("release manager read a column it is not granted")
	}
	// A role provisioned before the grant: the read fails, never a guess.
	if _, err := f.admin.Pool.Exec(`REVOKE SELECT (model_stop) ON execution_failures FROM aisdlc_release_manager`); err != nil {
		t.Fatal(err)
	}
	if outcome, err := f.sender.ReadStopFeedbackOutcome(ctx, row(limited, StopStageGeneration)); err == nil || outcome != (StopFeedbackOutcome{}) {
		t.Fatal("read without the grant", outcome, err)
	}
}
