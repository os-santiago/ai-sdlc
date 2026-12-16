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
	for issue := 1; issue <= 9; issue++ {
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
	f.verification(f.execution(refused, 1, "candidate-captured", 0, 50), "comparison-failed", 40)
	settling := f.workItem(7, "running")
	f.verification(f.execution(settling, 1, "candidate-captured", 0, 20), "comparison-failed", 10)
	repaired := f.workItem(8, "running")
	parent := f.execution(repaired, 1, "candidate-captured", 0, 50)
	verification := f.verification(parent, "comparison-failed", 40)
	f.seed(fmt.Sprintf(`INSERT INTO execution_repairs(work_item_uuid,parent_verification_id,parent_candidate_id,parent_allocation_id,child_request_id,child_allocation_id,handoff_digest,child_payload,expires_at)
 VALUES('%s','%s','%s','%s','%s','%s','%s','\x01',clock_timestamp()+interval '1 hour')`, repaired, verification, parent, NewID(), "execution-"+stopDigest(repaired, 2), NewID(), stopDigest("h", repaired)))
	withdrawn := f.workItem(9, "blocked")
	f.execution(withdrawn, 1, "uncertain", 1, 10)

	cs := f.candidates()
	got, ok := candidateFor(cs, noChange)
	if !ok || got.Stage != StopStageGeneration || got.StopReason != "uncertain" || got.ExitCode == nil || *got.ExitCode != 10 || got.RepairKind != "" ||
		got.Attempt != 1 || got.IntakeGeneration != 2 || got.IssueNumber != 1 {
		t.Fatalf("no-change generation: %+v %v", got, ok)
	}
	if v, ok := candidateFor(cs, refused); !ok || v.Stage != StopStageVerification || v.VerificationReason != "comparison-failed" {
		t.Fatalf("refused verification: %+v %v", v, ok)
	}
	for name, item := range map[string]string{"unsettled generation": recent, "older than the history": old, "withdrawn authority": revoked,
		"older attempt": retried, "unsettled verification": settling, "repaired verification": repaired, "withdrawn work item": withdrawn} {
		if _, ok := candidateFor(cs, item); ok {
			t.Error(name, "reported")
		}
	}
	if len(cs) != 2 {
		t.Fatal("candidates", cs)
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
	if n, err := f.sender.SweepStopFeedback(ctx, f.repository); err != nil || n != 1 || f.stopState(21, moved) != "superseded" {
		t.Fatal("sweep", n, err, f.stopState(21, moved))
	}
	if _, ok := candidateFor(f.candidates(), moved); ok {
		t.Fatal("superseded stop reported again")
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
	if _, err := f.sender.Pool.Exec(`DELETE FROM stop_feedback`); err == nil {
		t.Fatal("release manager deleted journal rows")
	}
	if _, err := f.sender.StopFeedbackCandidates(context.Background(), "not a repository"); err == nil {
		t.Fatal("invalid repository accepted")
	}
}
