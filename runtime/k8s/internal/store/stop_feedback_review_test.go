package store

import (
	"context"
	"fmt"
	"slices"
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
// the release manager reports once it settled: no repair follows it. A
// withdrawn authority (revoked), a request for changes that can still be
// repaired, an unsettled stop, one whose cleanup is not complete and an
// external review repair child's are not reported.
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
	revoked := reviewed(42, "revoked", "complete", 10)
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
	for name, item := range map[string]string{"request changes": changes, "revoked": revoked, "unsettled": unsettled, "cleanup pending": pending, "external child": external} {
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

// reviewRepairOf records child as the review repair of review, whose
// candidate is parent.
func (f stopFixture) reviewRepairOf(item, review, parent, child string) {
	f.seed(fmt.Sprintf(`INSERT INTO execution_repairs(work_item_uuid,parent_review_id,parent_candidate_id,parent_allocation_id,child_request_id,child_allocation_id,handoff_digest,child_payload,expires_at)
 VALUES('%s','%s','%s','%s','%s','%s','%s','\x01',clock_timestamp()+interval '1 hour')`, item, review, parent, NewID(), child, NewID(), stopDigest("rh", item)))
}

// Issue #1504 (otel-example-quarkus#5): a request for changes is a terminal
// review stop once no review repair can follow it: the reviewed candidate
// is itself a repair child (a work item has one repair at most), or the
// original attempt's request expired. A request for changes that can still
// be repaired, one a repair was derived from, an unsettled one, one whose
// cleanup is pending and an external review repair child's are not
// reported. The stop is review-changes-requested, at the review stage only.
func TestStopFeedbackReportsTerminalRequestChangesReviews(t *testing.T) {
	f := newStopFixture(t)
	ctx := context.Background()
	for issue := 50; issue <= 56; issue++ {
		f.issue(issue, 1, true)
	}
	// The demo shape: the verification repair child's review requested
	// changes; the repair was spent on verification.
	spent := f.workItem(50, "running")
	original := f.execution(spent, 1, "candidate-captured", 0, 90)
	refusal := f.verification(original, "comparison-failed", 80)
	child := f.execution(spent, 2, "candidate-captured", 0, 40)
	f.repairOf(spent, refusal, original, child)
	f.review(spent, child, "request-changes", "complete", 10)
	// The original attempt's request expired: no repair can be derived.
	expired := f.workItem(51, "running")
	expiredCandidate := f.execution(expired, 1, "candidate-captured", 0, 30)
	f.review(expired, expiredCandidate, "request-changes", "complete", 10)
	f.expire(expiredCandidate)
	// Still repairable: attempt 1, not expired, no repair yet.
	repairable := f.workItem(52, "running")
	f.review(repairable, f.execution(repairable, 1, "candidate-captured", 0, 30), "request-changes", "complete", 10)
	// A repair was derived from the review (its request then expired).
	repaired := f.workItem(53, "running")
	repairedCandidate := f.execution(repaired, 1, "candidate-captured", 0, 30)
	repairedReview := f.review(repaired, repairedCandidate, "request-changes", "complete", 10)
	f.reviewRepairOf(repaired, repairedReview, repairedCandidate, "execution-"+stopDigest("unstarted", repaired))
	f.expire(repairedCandidate)
	// Unsettled, and cleanup pending, on spent repairs.
	spentChild := func(issue int, cleanup string, minutes float64) string {
		item := f.workItem(issue, "running")
		first := f.execution(item, 1, "candidate-captured", 0, 90)
		second := f.execution(item, 2, "candidate-captured", 0, 40)
		f.repairOf(item, f.verification(first, "comparison-failed", 80), first, second)
		f.review(item, second, "request-changes", cleanup, minutes)
		return item
	}
	unsettled := spentChild(54, "complete", 1)
	pending := spentChild(55, "pending", 10)
	// An external review repair child's review never reports here.
	external := f.workItem(56, "running")
	start := f.execution(external, 1, "candidate-captured", 0, 90)
	externalChild := f.execution(external, 2, "candidate-captured", 0, 40)
	f.externalChild(external, start, externalChild, 2)
	f.review(external, externalChild, "request-changes", "complete", 10)

	cs := f.candidates()
	for name, c := range map[string]struct {
		item    string
		attempt int
	}{"spent repair": {spent, 2}, "expired original": {expired, 1}} {
		got, ok := candidateFor(cs, c.item)
		if !ok || got.Stage != StopStageReview || got.ReviewReason != "request-changes" || got.Attempt != c.attempt || got.VerificationReason != "" || got.StopReason != "" {
			t.Fatalf("%s: %+v %v", name, got, ok)
		}
	}
	for name, item := range map[string]string{"repairable": repairable, "repaired": repaired, "unsettled": unsettled, "cleanup pending": pending, "external child": external} {
		if _, ok := candidateFor(cs, item); ok {
			t.Error(name, "reported")
		}
	}
	got, _ := candidateFor(cs, spent)
	fb := StopFeedback{Repository: got.Repository, IssueNumber: got.IssueNumber, WorkItem: got.WorkItem, Attempt: got.Attempt,
		IntakeGeneration: got.IntakeGeneration, Stage: StopStageReview, Stop: ReviewChangesRequestedStop, StoppedAt: got.StoppedAt}
	for _, stage := range []string{StopStageVerification, StopStageGeneration} {
		wrong := fb
		wrong.Stage = stage
		if _, err := f.sender.RecordStopFeedback(ctx, wrong); err == nil {
			t.Fatal("review-changes-requested recorded at", stage)
		}
	}
	if recorded, err := f.sender.RecordStopFeedback(ctx, fb); err != nil || !recorded {
		t.Fatal("record", recorded, err)
	}
	if recorded, err := f.sender.RecordStopFeedback(ctx, fb); err != nil || recorded {
		t.Fatal("recorded twice", recorded, err)
	}
	row, ok, err := f.sender.BeginStopFeedback(ctx, f.repository)
	if err != nil || !ok || row.Stage != StopStageReview || row.Stop != ReviewChangesRequestedStop || row.WorkItem != spent {
		t.Fatal("begin", row, ok, err)
	}
	if _, ok := candidateFor(f.candidates(), spent); ok {
		t.Fatal("journaled stop reported again")
	}
	// The schema pairs the review stage with its two stops only.
	for _, pair := range [][2]string{{"verification", ReviewChangesRequestedStop}, {"generation", ReviewChangesRequestedStop}, {"review", "verification-refused"}} {
		if _, err := f.admin.Pool.Exec(`INSERT INTO stop_feedback(repository,issue_number,work_item_uuid,attempt,intake_generation,stage,stop,stopped_at)
 VALUES($1,99,$2,1,1,$3,$4,clock_timestamp())`, f.repository, NewID(), pair[0], pair[1]); err == nil {
			t.Fatal("schema admitted", pair)
		}
	}
}

// Issue #1650: a review that stopped without a verdict is a terminal stop
// (one review run per verified candidate) that the release manager reports
// as review-stopped once it settled: uncertain, expired, at its step budget
// or at its model provider (migration 0093), whose model call stop the
// outcome read returns so the comment can name the provider. A withdrawn
// authority, an unsettled stop and one whose cleanup is pending are not
// reported.
func TestStopFeedbackReportsReviewsStoppedWithoutAVerdict(t *testing.T) {
	f := newStopFixture(t)
	ctx := context.Background()
	for issue := 60; issue <= 68; issue++ {
		f.issue(issue, 1, true)
	}
	reviewed := func(issue int, reason, cleanup string, minutes float64) string {
		item := f.workItem(issue, "running")
		candidate := f.execution(item, 1, "candidate-captured", 0, minutes+20)
		f.review(item, candidate, reason, cleanup, minutes)
		return item
	}
	stopped := map[string]string{}
	for i, reason := range ReviewStoppedReasons[:7] {
		stopped[reason] = reviewed(60+i, reason, "complete", 10)
	}
	// The response-policy stops (issue #1856) follow the first seven;
	// TestStopFeedbackReportsResponsePolicyReviewStops covers them.
	if len(ReviewStoppedReasons) != 27 || !slices.Equal(ReviewStoppedReasons[7:], ReviewResponsePolicyReasons) {
		t.Fatal("review stopped reasons", ReviewStoppedReasons)
	}
	unsettled := reviewed(67, "model-provider-rate-limited", "complete", 1)
	pending := reviewed(68, "model-provider", "pending", 10)
	cs := f.candidates()
	for reason, item := range stopped {
		got, ok := candidateFor(cs, item)
		if !ok || got.Stage != StopStageReview || got.ReviewReason != reason {
			t.Fatalf("%s: %+v %v", reason, got, ok)
		}
	}
	for name, item := range map[string]string{"unsettled": unsettled, "cleanup pending": pending} {
		if _, ok := candidateFor(cs, item); ok {
			t.Error(name, "reported")
		}
	}
	got, _ := candidateFor(cs, stopped["model-provider-rate-limited"])
	fb := StopFeedback{Repository: got.Repository, IssueNumber: got.IssueNumber, WorkItem: got.WorkItem, Attempt: got.Attempt,
		IntakeGeneration: got.IntakeGeneration, Stage: StopStageReview, Stop: ReviewStoppedStop, StoppedAt: got.StoppedAt}
	wrong := fb
	wrong.Stage = StopStageGeneration
	if _, err := f.sender.RecordStopFeedback(ctx, wrong); err == nil {
		t.Fatal("review-stopped recorded at generation")
	}
	if recorded, err := f.sender.RecordStopFeedback(ctx, fb); err != nil || !recorded {
		t.Fatal("record", recorded, err)
	}
	if out, err := f.sender.ReadStopFeedbackOutcome(ctx, fb); err != nil || out != (StopFeedbackOutcome{ModelStop: "provider-rate-limited"}) {
		t.Fatal("outcome", out, err)
	}
	// A stop without a model call stop reads no cause.
	other, _ := candidateFor(cs, stopped["uncertain"])
	plain := StopFeedback{Repository: other.Repository, IssueNumber: other.IssueNumber, WorkItem: other.WorkItem, Attempt: other.Attempt,
		IntakeGeneration: other.IntakeGeneration, Stage: StopStageReview, Stop: ReviewStoppedStop, StoppedAt: other.StoppedAt}
	if out, err := f.sender.ReadStopFeedbackOutcome(ctx, plain); err != nil || out != (StopFeedbackOutcome{}) {
		t.Fatal("uncertain outcome", out, err)
	}
	// The schema keeps review-stopped at the review stage only.
	if _, err := f.admin.Pool.Exec(`INSERT INTO stop_feedback(repository,issue_number,work_item_uuid,attempt,intake_generation,stage,stop,stopped_at)
 VALUES($1,99,$2,1,1,'generation','review-stopped',clock_timestamp())`, f.repository, NewID()); err == nil {
		t.Fatal("schema admitted review-stopped at generation")
	}
	// The review reason check admits the model stops and nothing else new.
	for reason, ok := range map[string]bool{"model-provider-rate-limited": true, "model-provider": true, "model-provider-request-too-large": true, "model-deadline": true, "model-other": false, "provider": false} {
		_, err := f.admin.Pool.Exec(`UPDATE review_runs SET reason=$1 WHERE work_item_uuid=$2`, reason, stopped["uncertain"])
		if (err == nil) != ok {
			t.Error("reason", reason, err)
		}
	}
}

// Issue #1856: a review stopped at a model answer the response policy
// refused (response-policy-<rule>, migration 0109) is reported as
// review-stopped once it settled, with no model call stop to name, like
// uncertain. One stopped review takes each reason in turn, so the fixture
// stays two work items (the shared test database's recovery reads are
// bounded batches).
func TestStopFeedbackReportsResponsePolicyReviewStops(t *testing.T) {
	f := newStopFixture(t)
	ctx := context.Background()
	for issue := 60; issue <= 61; issue++ {
		f.issue(issue, 1, true)
	}
	reviewed := func(issue int, reason string, minutes float64) string {
		item := f.workItem(issue, "running")
		candidate := f.execution(item, 1, "candidate-captured", 0, minutes+20)
		f.review(item, candidate, reason, "complete", minutes)
		return item
	}
	item := reviewed(60, ReviewResponsePolicyReasons[0], 10)
	unsettled := reviewed(61, ReviewResponsePolicyReasons[0], 1)
	for _, reason := range ReviewResponsePolicyReasons {
		for _, stopped := range []string{item, unsettled} {
			if _, err := f.admin.Pool.Exec(`UPDATE review_runs SET reason=$1 WHERE work_item_uuid=$2`, reason, stopped); err != nil {
				t.Fatal(reason, err)
			}
		}
		cs := f.candidates()
		got, ok := candidateFor(cs, item)
		if !ok || got.Stage != StopStageReview || got.ReviewReason != reason {
			t.Fatalf("%s: %+v %v", reason, got, ok)
		}
		fb := StopFeedback{Repository: got.Repository, IssueNumber: got.IssueNumber, WorkItem: got.WorkItem, Attempt: got.Attempt,
			IntakeGeneration: got.IntakeGeneration, Stage: StopStageReview, Stop: ReviewStoppedStop, StoppedAt: got.StoppedAt}
		if out, err := f.sender.ReadStopFeedbackOutcome(ctx, fb); err != nil || out != (StopFeedbackOutcome{}) {
			t.Fatal(reason, "outcome", out, err)
		}
		if _, ok := candidateFor(cs, unsettled); ok {
			t.Error(reason, "unsettled stop reported")
		}
	}
}

// Issue #1876: under the per-kind budget a verification repair's candidate
// can still get the review repair, so its request for changes is terminal
// only once the verifier decided that hand-off with a terminal outcome (or
// the candidate expired). A terminal hand-off is reported after the short
// settle without waiting for the expiry; a forwarded or undecided one is
// not reported.
func TestStopFeedbackReportsATerminalReviewHandoffOfAPerKindRepair(t *testing.T) {
	f := newStopFixture(t)
	perKindChild := func(issue int, outcome string) string {
		f.issue(issue, 1, true)
		item := f.workItem(issue, "running")
		first := f.execution(item, 1, "candidate-captured", 0, 90)
		second := f.execution(item, 2, "candidate-captured", 0, 40)
		f.repairOf(item, f.verification(first, "comparison-failed", 80), first, second)
		f.seed(fmt.Sprintf(`UPDATE execution_repairs SET repair_budget=2 WHERE child_request_id='%s'`, second))
		review := f.review(item, second, "request-changes", "complete", 10)
		if outcome != "" {
			payload, digest := "NULL", "NULL"
			if outcome == "forwarded" {
				payload, digest = `'\x01'`, "'"+stopDigest("rforwarded", review)+"'"
			}
			f.seed(fmt.Sprintf(`INSERT INTO review_feedback(review_id,decision,digest) VALUES('%s','\x01','%s')`, review, stopDigest("rf", review)),
				fmt.Sprintf(`INSERT INTO review_repair_handoffs(review_id,work_item_uuid,outcome,payload,payload_digest) VALUES('%s','%s','%s',%s,%s)`,
					review, item, outcome, payload, digest))
		}
		return item
	}
	exhausted := perKindChild(60, "exhausted")
	stale := perKindChild(61, "stale")
	forwarded := perKindChild(62, "forwarded")
	undecided := perKindChild(63, "")
	cs := f.candidates()
	for name, item := range map[string]string{"exhausted": exhausted, "stale": stale} {
		if c, ok := candidateFor(cs, item); !ok || c.Stage != StopStageReview || c.Attempt != 2 || c.ReviewReason != "request-changes" {
			t.Fatalf("%s: %+v %v", name, c, ok)
		}
	}
	for name, item := range map[string]string{"forwarded": forwarded, "undecided": undecided} {
		if _, ok := candidateFor(cs, item); ok {
			t.Fatal(name, "reported while the review repair can still follow")
		}
	}
	// The sender reads only the hand-off's review and outcome.
	for _, q := range []string{`SELECT payload FROM review_repair_handoffs LIMIT 1`, `SELECT payload_digest FROM review_repair_handoffs LIMIT 1`} {
		if _, err := f.sender.Pool.Exec(q); err == nil {
			t.Fatal("release manager read", q)
		}
	}
	if _, err := f.sender.Pool.Exec(`SELECT review_id,outcome FROM review_repair_handoffs LIMIT 1`); err != nil {
		t.Fatal(err)
	}
}

// A second repair's candidate (attempt 3 under the per-kind budget) has
// spent both kinds: a refusal by the kind other than its own lineage's is
// terminal at once, without a hand-off decision or expiry (issue #1876).
func TestStopFeedbackReportsASecondRepairRefusedByTheOtherKind(t *testing.T) {
	f := newStopFixture(t)
	secondRepair := func(issue int) (string, string) {
		f.issue(issue, 1, true)
		item := f.workItem(issue, "running")
		first := f.execution(item, 1, "candidate-captured", 0, 120)
		child := f.execution(item, 2, "candidate-captured", 0, 90)
		second := f.execution(item, 3, "candidate-captured", 0, 40)
		f.repairOf(item, f.verification(first, "comparison-failed", 110), first, child)
		review := f.review(item, child, "request-changes", "complete", 60)
		f.seed(fmt.Sprintf(`UPDATE execution_repairs SET repair_budget=2 WHERE work_item_uuid='%s'`, item),
			fmt.Sprintf(`INSERT INTO execution_repairs(work_item_uuid,parent_review_id,parent_candidate_id,parent_allocation_id,child_request_id,child_allocation_id,handoff_digest,child_payload,expires_at,attempt,repair_budget,parent_repair_child)
 VALUES('%s','%s','%s','%s','%s','%s','%s','\x01',clock_timestamp()+interval '1 hour',3,2,'%s')`, item, review, child, NewID(), second, NewID(), stopDigest("rh", item), child))
		return item, second
	}
	item, second := secondRepair(70)
	f.verification(second, "comparison-failed", 10)
	if c, ok := candidateFor(f.candidates(), item); !ok || c.Stage != StopStageVerification || c.Attempt != 3 {
		t.Fatalf("second repair's verification refusal %+v %v", c, ok)
	}
}
