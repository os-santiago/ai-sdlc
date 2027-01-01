package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"time"
)

// stopFixture is a feedback fixture (admission feedback enabled, so the
// release manager holds the stop feedback grants) with helpers that seed the
// stage journals of one repository as the bootstrap owner.
type stopFixture struct{ feedbackFixture }

func newStopFixture(t *testing.T) stopFixture {
	return stopFixture{newFeedbackFixture(t)}
}

func stopDigest(parts ...any) string {
	sum := sha256.Sum256([]byte(fmt.Sprint(parts...)))
	return hex.EncodeToString(sum[:])
}

func minutesAgo(m float64) string {
	return fmt.Sprintf("clock_timestamp()-interval '%d seconds'", int(m*60))
}

// seed runs statements as the owner, skipping foreign keys to aggregates the
// stop check does not read (CHECK constraints still apply).
func (f stopFixture) seed(statements ...string) {
	f.t.Helper()
	tx, err := f.admin.Pool.Begin()
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`SET LOCAL session_replication_role = replica`); err != nil {
		f.t.Fatal(err)
	}
	for _, s := range statements {
		if _, err = tx.Exec(s); err != nil {
			f.t.Fatalf("seed: %v\n%s", err, s)
		}
	}
	if err = tx.Commit(); err != nil {
		f.t.Fatal(err)
	}
}

// issue records an eligible intake revision of issue at generation, planned.
func (f stopFixture) issue(issue int, generation int64, eligible bool) {
	f.seed(
		fmt.Sprintf(`INSERT INTO intake_heads(repository,issue_number,content_key,generation) VALUES('%s',%d,'k',%d)
 ON CONFLICT (repository,issue_number) DO UPDATE SET generation=EXCLUDED.generation`, f.repository, issue, generation),
		fmt.Sprintf(`INSERT INTO intake_revisions(repository,issue_number,revision,generation,config_digest,event_id,payload) VALUES('%s',%d,'%s',%d,'c','%s',convert_to('{"eligible":%t}','UTF8'))`,
			f.repository, issue, stopDigest(f.repository, issue, generation), generation, NewID(), eligible),
		fmt.Sprintf(`INSERT INTO planning_heads(repository,issue_number,generation,event_id,payload) VALUES('%s',%d,%d,'e','\x01')
 ON CONFLICT (repository,issue_number) DO UPDATE SET generation=EXCLUDED.generation`, f.repository, issue, generation))
}

func (f stopFixture) workItem(issue int, status string) string {
	plan, item := NewID(), NewID()
	f.seed(fmt.Sprintf(`INSERT INTO plans(id,repository,correlation_id) VALUES('%s','%s','stop-test')`, plan, f.repository),
		fmt.Sprintf(`INSERT INTO work_items(plan_id,id,uuid,issue_numbers,acceptance_criteria,status) VALUES('%s','issue-%d','%s','[%d]','["criterion"]','%s')`, plan, issue, item, issue, status))
	return item
}

// execution inserts attempt of item, stopped with reason minutes ago, and
// the observed exit code when code > 0. It returns the request id.
func (f stopFixture) execution(item string, attempt int, reason string, code int, minutes float64) string {
	id := "execution-" + stopDigest(item, attempt)
	statements := []string{fmt.Sprintf(`INSERT INTO execution_requests(id,work_item_uuid,attempt,repository,authority_revision,payload_digest,payload,receipt,expires_at,state,stop_reason,created_at,updated_at)
 VALUES('%s','%s',%d,'%s','%s','%s','\x01','\x01',clock_timestamp()+interval '1 hour','stopped','%s',%s,%s)`,
		id, item, attempt, f.repository, stopDigest("authority"), stopDigest(id), reason, minutesAgo(minutes+5), minutesAgo(minutes))}
	if code > 0 {
		statements = append(statements, fmt.Sprintf(`INSERT INTO execution_failures(request_id,pod_uid,container_id,exit_code) VALUES('%s','%s','containerd://%s',%d)`,
			id, NewID(), stopDigest("container", id), code))
	}
	f.seed(statements...)
	return id
}

// verification records candidate's failed verification with reason, minutes
// ago, and returns its id.
func (f stopFixture) verification(candidate, reason string, minutes float64) string {
	id := "verification-" + stopDigest("v", candidate)
	f.seed(fmt.Sprintf(`INSERT INTO verification_requests(id,candidate_id,payload_digest,payload,receipt,expires_at,state,reason,cleanup_state,created_at)
 VALUES('%s','%s','%s','\x01','\x01',clock_timestamp()+interval '1 hour','failed','%s','complete',%s)`, id, candidate, stopDigest(id), reason, minutesAgo(minutes)))
	return id
}

// expire moves request's expiry into the past: the window in which a
// verification repair could still be derived from its lane has closed.
func (f stopFixture) expire(request string) {
	f.seed(fmt.Sprintf(`UPDATE execution_requests SET expires_at=clock_timestamp()-interval '1 second' WHERE id='%s'`, request))
}

// repairOf records child as the verification repair of verification, whose
// candidate is parent.
func (f stopFixture) repairOf(item, verification, parent, child string) {
	f.seed(fmt.Sprintf(`INSERT INTO execution_repairs(work_item_uuid,parent_verification_id,parent_candidate_id,parent_allocation_id,child_request_id,child_allocation_id,handoff_digest,child_payload,expires_at)
 VALUES('%s','%s','%s','%s','%s','%s','%s','\x01',clock_timestamp()+interval '1 hour')`, item, verification, parent, NewID(), child, NewID(), stopDigest("h", item)))
}

// externalChild records child, attempt of item, as an external review
// repair child started from candidate.
func (f stopFixture) externalChild(item, candidate, child string, attempt int) {
	f.seed(fmt.Sprintf(`INSERT INTO external_repair_executions(child_request_id,round_id,work_item_uuid,start_candidate_id,child_allocation_id,attempt,handoff_digest,child_payload,expires_at)
 VALUES('%s','%s','%s','%s','%s',%d,'%s','\x01',clock_timestamp()+interval '1 hour')`, child, NewID(), item, candidate, NewID(), attempt, stopDigest("x", child)))
}

// published records a failed publication of candidate (enough for a lane to
// have reached publication).
func (f stopFixture) published(candidate string) {
	id := "publication-" + stopDigest("p", candidate)
	f.seed(fmt.Sprintf(`INSERT INTO publication_requests(id,review_id,verification_id,candidate_id,repository,payload_digest,payload,receipt,expires_at,state,claim_token,claim_until,plan_digest,commit_time,reason,created_at)
 VALUES('%s','review-%s','verification-%s','%s','%s','%s','\x01','\x01',clock_timestamp()+interval '1 hour','failed','%s',%s,'%s',%s,'uncertain',%s)`,
		id, stopDigest("r", candidate), stopDigest("v", candidate), candidate, f.repository, stopDigest(id), NewID(), minutesAgo(30), stopDigest(id, "plan"), minutesAgo(31), minutesAgo(31)))
}

func (f stopFixture) candidates() []StopCandidate {
	f.t.Helper()
	out, err := f.sender.StopFeedbackCandidates(context.Background(), f.repository)
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f stopFixture) stopState(issue int, item string) string {
	var state string
	if f.admin.Pool.QueryRow(`SELECT state FROM stop_feedback WHERE repository=$1 AND issue_number=$2 AND work_item_uuid=$3`, f.repository, issue, item).Scan(&state) != nil {
		return "absent"
	}
	return state
}

func candidateFor(cs []StopCandidate, item string) (StopCandidate, bool) {
	for _, c := range cs {
		if c.WorkItem == item {
			return c, true
		}
	}
	return StopCandidate{}, false
}

func issueCandidates(cs []StopCandidate, issue int) []StopCandidate {
	var out []StopCandidate
	for _, c := range cs {
		if c.IssueNumber == issue {
			out = append(out, c)
		}
	}
	return out
}

func asFeedback(c StopCandidate, stop string) StopFeedback {
	stage := StopStageGeneration
	if c.Stage == StopStageVerification {
		stage = StopStageVerification
	}
	return StopFeedback{Repository: c.Repository, IssueNumber: c.IssueNumber, WorkItem: c.WorkItem, Attempt: c.Attempt,
		IntakeGeneration: c.IntakeGeneration, Stage: stage, Stop: stop, StoppedAt: c.StoppedAt}
}

// The release manager finds only terminal, settled, current stops of the
// newest attempt (#1327).
func TestStopFeedbackCandidatesAreTerminalSettledAndCurrent(t *testing.T) {
	f := newStopFixture(t)
	for issue := 1; issue <= 14; issue++ {
		f.issue(issue, 2, true)
	}
	noChange := f.workItem(1, "running")
	f.execution(noChange, 1, "uncertain", 10, 10)
	recent := f.workItem(2, "running")
	f.execution(recent, 1, "uncertain", 10, 1)
	old := f.workItem(3, "running")
	f.execution(old, 1, "uncertain", 10, 25*60)
	revoked := f.workItem(4, "running")
	f.execution(revoked, 1, "authority-revoked", 0, 10)
	retried := f.workItem(5, "running")
	f.execution(retried, 1, "uncertain", 10, 20)
	f.execution(retried, 2, "candidate-captured", 0, 10)
	refused := f.workItem(6, "running")
	refusedCandidate := f.execution(refused, 1, "candidate-captured", 0, 50)
	f.verification(refusedCandidate, "comparison-failed", 40)
	f.expire(refusedCandidate)
	settling := f.workItem(7, "running")
	f.verification(f.execution(settling, 1, "candidate-captured", 0, 20), "comparison-failed", 10)
	repaired := f.workItem(8, "running")
	parent := f.execution(repaired, 1, "candidate-captured", 0, 50)
	verification := f.verification(parent, "comparison-failed", 40)
	f.expire(parent)
	f.repairOf(repaired, verification, parent, "execution-"+stopDigest(repaired, 2))
	withdrawn := f.workItem(9, "blocked")
	f.execution(withdrawn, 1, "uncertain", 1, 10)
	// A refusal whose lane could still be repaired (the original request has
	// not expired) is not terminal, however old.
	repairable := f.workItem(10, "running")
	f.verification(f.execution(repairable, 1, "candidate-captured", 0, 50), "comparison-failed", 40)
	// A refused repair child is terminal before the original request
	// expires: a work item has one verification repair at most.
	refusedRepair := f.workItem(11, "running")
	first := f.execution(refusedRepair, 1, "candidate-captured", 0, 90)
	firstVerification := f.verification(first, "comparison-failed", 80)
	f.repairOf(refusedRepair, firstVerification, first, f.execution(refusedRepair, 2, "candidate-captured", 0, 50))
	f.verification("execution-"+stopDigest(refusedRepair, 2), "comparison-failed", 40)
	// External review repair children (attempts 2-5) end at review,
	// publication or merge, never here: a no-change child is not reported,
	// nor is a child's failed verification.
	reviewNoChange := f.workItem(12, "running")
	reviewStart := f.execution(reviewNoChange, 1, "candidate-captured", 0, 60)
	f.externalChild(reviewNoChange, reviewStart, f.execution(reviewNoChange, 2, "uncertain", 10, 10), 2)
	reviewRefused := f.workItem(13, "running")
	reviewRefusedStart := f.execution(reviewRefused, 1, "candidate-captured", 0, 90)
	f.expire(reviewRefusedStart)
	reviewChild := f.execution(reviewRefused, 2, "candidate-captured", 0, 50)
	f.externalChild(reviewRefused, reviewRefusedStart, reviewChild, 2)
	f.verification(reviewChild, "comparison-failed", 40)
	// Nor is any later stop of a lane that reached publication.
	publishedLane := f.workItem(14, "running")
	publishedCandidate := f.execution(publishedLane, 1, "candidate-captured", 0, 90)
	f.expire(publishedCandidate)
	f.published(publishedCandidate)
	later := f.execution(publishedLane, 2, "candidate-captured", 0, 50)
	f.verification(later, "comparison-failed", 40)

	cs := f.candidates()
	got, ok := candidateFor(cs, noChange)
	if !ok || got.Stage != StopStageGeneration || got.StopReason != "uncertain" || got.ExitCode == nil || *got.ExitCode != 10 || got.RepairKind != "" ||
		got.Attempt != 1 || got.IntakeGeneration != 2 || got.IssueNumber != 1 {
		t.Fatalf("no-change generation: %+v %v", got, ok)
	}
	if v, ok := candidateFor(cs, refused); !ok || v.Stage != StopStageVerification || v.VerificationReason != "comparison-failed" {
		t.Fatalf("refused verification: %+v %v", v, ok)
	}
	if v, ok := candidateFor(cs, refusedRepair); !ok || v.Stage != StopStageVerification || v.Attempt != 2 {
		t.Fatalf("refused repair: %+v %v", v, ok)
	}
	for name, item := range map[string]string{"unsettled generation": recent, "older than the history": old, "withdrawn authority": revoked,
		"older attempt": retried, "unsettled verification": settling, "repaired verification": repaired, "withdrawn work item": withdrawn,
		"repairable refusal": repairable, "review repair no-change": reviewNoChange, "review repair verification": reviewRefused,
		"published lane": publishedLane} {
		if _, ok := candidateFor(cs, item); ok {
			t.Error(name, "reported")
		}
	}
	if len(cs) != 3 {
		t.Fatal("candidates", cs)
	}
	// A stale feedback (the issue's intake generation has moved) is not
	// recorded.
	stale := asFeedback(got, "generation-no-change")
	stale.IntakeGeneration++
	if recorded, err := f.sender.RecordStopFeedback(context.Background(), stale); err != nil || recorded {
		t.Fatal("stale feedback recorded", recorded, err)
	}
	// Recorded once; the candidate is gone after it is journaled.
	recorded, err := f.sender.RecordStopFeedback(context.Background(), asFeedback(got, "generation-no-change"))
	if err != nil || !recorded {
		t.Fatal("record", recorded, err)
	}
	if again, err := f.sender.RecordStopFeedback(context.Background(), asFeedback(got, "generation-no-change")); err != nil || again {
		t.Fatal("recorded twice", again, err)
	}
	if _, ok := candidateFor(f.candidates(), noChange); ok {
		t.Fatal("journaled stop reported again")
	}
	// A stop name that does not belong to its stage is refused.
	bad := asFeedback(got, "verification-refused")
	if _, err := f.sender.RecordStopFeedback(context.Background(), bad); err == nil {
		t.Fatal("mismatched stage accepted")
	}
}

// A pending row is sent at most once through intent; an issue that moved on
// supersedes it before the forge call; the per-issue bound holds (#1327).
func TestStopFeedbackJournalSendsOnceAndSupersedes(t *testing.T) {
	f := newStopFixture(t)
	ctx := context.Background()
	f.issue(20, 1, true)
	item := f.workItem(20, "running")
	f.execution(item, 1, "uncertain", 10, 10)
	c, ok := candidateFor(f.candidates(), item)
	if !ok {
		t.Fatal("candidate missing")
	}
	fb := asFeedback(c, "generation-no-change")
	if recorded, err := f.sender.RecordStopFeedback(ctx, fb); err != nil || !recorded {
		t.Fatal(recorded, err)
	}
	row, ok, err := f.sender.BeginStopFeedback(ctx, f.repository)
	if err != nil || !ok || row.Stop != "generation-no-change" || row.WorkItem != item || f.stopState(20, item) != "intent" {
		t.Fatal("begin", row, ok, err)
	}
	if _, again, err := f.sender.BeginStopFeedback(ctx, f.repository); err != nil || again {
		t.Fatal("an intent was returned again", err)
	}
	if live, err := f.sender.StopFeedbackLive(ctx, row); err != nil || !live {
		t.Fatal("fence", live, err)
	}
	if err := f.sender.FinishStopFeedback(ctx, row, "sent", 77); err != nil || f.stopState(20, item) != "sent" {
		t.Fatal("finish", err)
	}
	if err := f.sender.FinishStopFeedback(ctx, row, "sent", 77); err == nil {
		t.Fatal("finished twice")
	}
	if live, err := f.sender.StopFeedbackLive(ctx, row); err != nil || live {
		t.Fatal("a finished row is still live", live, err)
	}

	// A relabel (a new intake revision) supersedes a pending row and closes
	// the fence of an intent.
	f.issue(21, 1, true)
	moved := f.workItem(21, "running")
	f.execution(moved, 1, "uncertain", 1, 10)
	mc, ok := candidateFor(f.candidates(), moved)
	if !ok {
		t.Fatal("candidate missing")
	}
	if recorded, err := f.sender.RecordStopFeedback(ctx, asFeedback(mc, "generation-stopped")); err != nil || !recorded {
		t.Fatal(recorded, err)
	}
	f.issue(21, 2, true)
	if _, begun, err := f.sender.BeginStopFeedback(ctx, f.repository); err != nil || begun {
		t.Fatal("a stale pending row was begun", begun, err)
	}
	if n, err := f.sender.SweepStopFeedback(ctx, f.repository); err != nil || n != 1 || f.stopState(21, moved) != "superseded" {
		t.Fatal("sweep", n, err, f.stopState(21, moved))
	}
	if _, ok := candidateFor(f.candidates(), moved); ok {
		t.Fatal("superseded stop reported again")
	}

	// A stop that outlived StopFeedbackHistory while pending is never begun
	// and is swept; an intent whose stop outlived it is no longer live.
	f.issue(25, 1, true)
	aged := f.workItem(25, "running")
	f.execution(aged, 1, "uncertain", 1, 10)
	ac, ok := candidateFor(f.candidates(), aged)
	if !ok {
		t.Fatal("candidate missing")
	}
	if recorded, err := f.sender.RecordStopFeedback(ctx, asFeedback(ac, "generation-stopped")); err != nil || !recorded {
		t.Fatal(recorded, err)
	}
	f.seed(fmt.Sprintf(`UPDATE stop_feedback SET stopped_at=%s WHERE work_item_uuid='%s'`, minutesAgo(24*60+1), aged))
	if _, begun, err := f.sender.BeginStopFeedback(ctx, f.repository); err != nil || begun {
		t.Fatal("a pending stop older than the history was begun", begun, err)
	}
	if n, err := f.sender.SweepStopFeedback(ctx, f.repository); err != nil || n != 1 || f.stopState(25, aged) != "superseded" {
		t.Fatal("aged sweep", n, err, f.stopState(25, aged))
	}
	f.issue(26, 1, true)
	agedIntent := f.workItem(26, "running")
	f.execution(agedIntent, 1, "uncertain", 1, 10)
	aic, ok := candidateFor(f.candidates(), agedIntent)
	if !ok {
		t.Fatal("candidate missing")
	}
	if recorded, err := f.sender.RecordStopFeedback(ctx, asFeedback(aic, "generation-stopped")); err != nil || !recorded {
		t.Fatal(recorded, err)
	}
	agedRow, ok, err := f.sender.BeginStopFeedback(ctx, f.repository)
	if err != nil || !ok || agedRow.WorkItem != agedIntent {
		t.Fatal("begin", agedRow, ok, err)
	}
	f.seed(fmt.Sprintf(`UPDATE stop_feedback SET stopped_at=%s WHERE work_item_uuid='%s'`, minutesAgo(24*60+1), agedIntent))
	if live, err := f.sender.StopFeedbackLive(ctx, agedRow); err != nil || live {
		t.Fatal("an intent whose stop outlived the history stayed live", live, err)
	}
	// A released intent is pending again and can be begun once more.
	f.seed(fmt.Sprintf(`UPDATE stop_feedback SET stopped_at=%s WHERE work_item_uuid='%s'`, minutesAgo(10), agedIntent))
	if err := f.sender.ReleaseStopFeedback(ctx, agedRow); err != nil || f.stopState(26, agedIntent) != "pending" {
		t.Fatal("release", err, f.stopState(26, agedIntent))
	}
	if err := f.sender.ReleaseStopFeedback(ctx, agedRow); err == nil {
		t.Fatal("released a row that is not an intent")
	}
	if again, ok, err := f.sender.BeginStopFeedback(ctx, f.repository); err != nil || !ok || again.WorkItem != agedIntent {
		t.Fatal("begin after release", again, ok, err)
	}
	if err := f.sender.FinishStopFeedback(ctx, agedRow, "superseded", 0); err != nil {
		t.Fatal(err)
	}

	// The fence of an intent closes once the issue moves on.
	f.issue(24, 1, true)
	fenced := f.workItem(24, "running")
	f.execution(fenced, 1, "uncertain", 1, 10)
	fc, ok := candidateFor(f.candidates(), fenced)
	if !ok {
		t.Fatal("candidate missing")
	}
	if recorded, err := f.sender.RecordStopFeedback(ctx, asFeedback(fc, "generation-stopped")); err != nil || !recorded {
		t.Fatal(recorded, err)
	}
	intent, ok, err := f.sender.BeginStopFeedback(ctx, f.repository)
	if err != nil || !ok || intent.WorkItem != fenced {
		t.Fatal("begin", intent, ok, err)
	}
	if live, err := f.sender.StopFeedbackLive(ctx, intent); err != nil || !live {
		t.Fatal("fence", live, err)
	}
	f.issue(24, 2, true)
	if live, err := f.sender.StopFeedbackLive(ctx, intent); err != nil || live {
		t.Fatal("an intent stayed live after the issue moved on", live, err)
	}

	// An earlier lane of the issue, left running by its own stop, does not
	// hide a later lane's stop (the observed relabel case); a lane planned
	// after the stop makes it not current, and an unplanned or ineligible
	// revision does too.
	f.issue(22, 1, true)
	earlier := f.workItem(22, "running")
	f.execution(earlier, 1, "uncertain", 10, 60)
	f.seed(fmt.Sprintf(`UPDATE work_items SET created_at=%s WHERE uuid='%s'`, minutesAgo(70), earlier))
	first := f.workItem(22, "running")
	f.seed(fmt.Sprintf(`UPDATE work_items SET created_at=%s WHERE uuid='%s'`, minutesAgo(30), first))
	f.execution(first, 1, "uncertain", 1, 10)
	cs := f.candidates()
	if _, ok := candidateFor(cs, first); !ok {
		t.Fatal("stop hidden by an earlier stopped lane of the issue")
	}
	if _, ok := candidateFor(cs, earlier); ok {
		t.Fatal("an earlier lane's stop reported after a later lane started")
	}
	// Another lane planned before the stop whose execution started after it
	// makes the stop not current.
	restarted := f.workItem(22, "running")
	f.seed(fmt.Sprintf(`UPDATE work_items SET created_at=%s WHERE uuid='%s'`, minutesAgo(70), restarted))
	restartedRun := f.execution(restarted, 1, "uncertain", 1, 2)
	if _, ok := candidateFor(f.candidates(), first); ok {
		t.Fatal("stop reported after another lane of the issue started executing")
	}
	f.seed(fmt.Sprintf(`DELETE FROM execution_failures WHERE request_id='%s'`, restartedRun),
		fmt.Sprintf(`DELETE FROM execution_requests WHERE id='%s'`, restartedRun),
		fmt.Sprintf(`DELETE FROM work_items WHERE uuid='%s'`, restarted))
	if _, ok := candidateFor(f.candidates(), first); !ok {
		t.Fatal("candidate missing")
	}
	second := f.workItem(22, "ready")
	if _, ok := candidateFor(f.candidates(), first); ok {
		t.Fatal("stop reported after another lane of the issue was planned")
	}
	f.seed(fmt.Sprintf(`DELETE FROM work_items WHERE uuid='%s'`, second))
	if _, ok := candidateFor(f.candidates(), first); !ok {
		t.Fatal("candidate missing")
	}
	f.seed(fmt.Sprintf(`UPDATE planning_heads SET generation=0 WHERE repository='%s' AND issue_number=22`, f.repository))
	if _, ok := candidateFor(f.candidates(), first); ok {
		t.Fatal("stop reported while a newer revision waits for planning")
	}
	f.issue(22, 3, false)
	if _, ok := candidateFor(f.candidates(), first); ok {
		t.Fatal("stop reported for an ineligible issue")
	}

	// At most StopFeedbackPerIssue rows per issue, superseded rows aside.
	f.issue(23, 1, true)
	var items []string
	for i := 0; i <= StopFeedbackPerIssue; i++ {
		w := f.workItem(23, "failed")
		f.seed(fmt.Sprintf(`UPDATE work_items SET created_at=%s WHERE uuid='%s'`, minutesAgo(30), w))
		f.execution(w, 1, "expired", 0, 10)
		items = append(items, w)
	}
	if n := len(issueCandidates(f.candidates(), 23)); n != len(items) {
		t.Fatal("capped issue candidates before recording", n)
	}
	recordedCount := 0
	for _, w := range items {
		fb := StopFeedback{Repository: f.repository, IssueNumber: 23, WorkItem: w, Attempt: 1, IntakeGeneration: 1, Stage: StopStageGeneration, Stop: "generation-stopped", StoppedAt: time.Now().Add(-10 * time.Minute)}
		if ok, err := f.sender.RecordStopFeedback(ctx, fb); err != nil {
			t.Fatal(err)
		} else if ok {
			recordedCount++
		}
	}
	if recordedCount != StopFeedbackPerIssue {
		t.Fatal("per-issue bound", recordedCount)
	}
	// A capped issue no longer takes a place in the candidate batch.
	if n := len(issueCandidates(f.candidates(), 23)); n != 0 {
		t.Fatal("capped issue still a candidate", n)
	}
}

// Only the release manager may read or write the journal; the admission
// controller holds no grant on it.
func TestStopFeedbackJournalBelongsToTheReleaseManager(t *testing.T) {
	f := newStopFixture(t)
	var n int
	if err := f.recorder.Pool.QueryRow(`SELECT count(*) FROM stop_feedback`).Scan(&n); err == nil {
		t.Fatal("admission controller read the stop journal")
	}
	if _, err := f.recorder.Pool.Exec(`SELECT exit_code FROM execution_failures LIMIT 1`); err == nil {
		t.Fatal("admission controller read execution failures")
	}
	if _, err := f.sender.Pool.Exec(`SELECT pod_uid FROM execution_failures LIMIT 1`); err == nil {
		t.Fatal("release manager read a column it is not granted")
	}
	// The operator-only no-change diagnostic (0076, issue #1331) never
	// reaches the stop feedback writer.
	for _, column := range []string{"no_change_cause", "no_change_counts"} {
		if _, err := f.sender.Pool.Exec(`SELECT ` + column + ` FROM execution_failures LIMIT 1`); err == nil {
			t.Fatal("release manager read the no-change diagnostic", column)
		}
	}
	if _, err := f.sender.Pool.Exec(`DELETE FROM stop_feedback`); err == nil {
		t.Fatal("release manager deleted journal rows")
	}
	if _, err := f.sender.StopFeedbackCandidates(context.Background(), "not a repository"); err == nil {
		t.Fatal("invalid repository accepted")
	}
}
