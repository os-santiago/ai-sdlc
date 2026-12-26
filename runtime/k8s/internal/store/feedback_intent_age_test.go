package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// Issue #1756: repository quiescence stops counting a feedback intent at its
// intent age, so no write fence may pass, and no release may return to
// pending, an intent that quiescence could already have stopped counting.
// Each fence and release admits an intent only while it is younger than its
// intent age less FeedbackSendWindow (feedbackSendable). These tests age a
// begun intent's start on the database clock and check each fence and each
// release on both sides of that bound and past the intent age itself.

// sendBoundCases are the intent starts relative to the send bound of a
// journal whose intent age is age: inside it by a minute (sendable), just
// past it (the bound reached by the time the statement runs), 30 seconds
// before the intent age, within the send window (quiescence still counts it,
// but a forge write begun now could outlast the count), and past the intent
// age (no longer counted by quiescence).
func sendBoundCases(age time.Duration) (inside, justPast, inWindow, pastAge string) {
	return ago(age - FeedbackSendWindow - time.Minute), ago(age - FeedbackSendWindow), ago(age - 30*time.Second), ago(age + time.Minute)
}

func TestStopFeedbackFenceAndReleaseRespectTheSendBound(t *testing.T) {
	f := newStopFixture(t)
	ctx := context.Background()
	f.issue(30, 1, true)
	item := f.workItem(30, "running")
	f.execution(item, 1, "uncertain", 10, 10)
	c, ok := candidateFor(f.candidates(), item)
	if !ok {
		t.Fatal("candidate missing")
	}
	if recorded, err := f.sender.RecordStopFeedback(ctx, asFeedback(c, "generation-no-change")); err != nil || !recorded {
		t.Fatal(recorded, err)
	}
	begin := func() StopFeedback {
		t.Helper()
		row, ok, err := f.sender.BeginStopFeedback(ctx, f.repository)
		if err != nil || !ok || row.WorkItem != item {
			t.Fatal("begin", row, ok, err)
		}
		return row
	}
	started := func(at string) {
		t.Helper()
		if _, err := f.admin.Pool.Exec(`UPDATE stop_feedback SET started_at=`+at+` WHERE repository=$1 AND issue_number=30 AND state='intent'`, f.repository); err != nil {
			t.Fatal(err)
		}
	}
	inside, justPast, inWindow, pastAge := sendBoundCases(StopFeedbackIntentAge)
	row := begin()
	started(inside)
	if live, err := f.sender.StopFeedbackLive(ctx, row); err != nil || !live {
		t.Fatal("an intent inside its send bound is not live", live, err)
	}
	if err := f.sender.ReleaseStopFeedback(ctx, row); err != nil || f.stopState(30, item) != "pending" {
		t.Fatal("an intent inside its send bound was not released", err, f.stopState(30, item))
	}
	for name, at := range map[string]string{"just past the send bound": justPast, "within the send window": inWindow, "past the intent age": pastAge} {
		row = begin()
		started(at)
		if live, err := f.sender.StopFeedbackLive(ctx, row); err != nil || live {
			t.Fatal("an intent "+name+" is live", live, err)
		}
		if err := f.sender.ReleaseStopFeedback(ctx, row); err == nil || f.stopState(30, item) != "intent" {
			t.Fatal("an intent "+name+" was released to be sent again", err, f.stopState(30, item))
		}
		if _, again, err := f.sender.BeginStopFeedback(ctx, f.repository); err != nil || again {
			t.Fatal("an intent "+name+" was begun again", again, err)
		}
		// Reset for the next case: back to pending as the owner.
		if _, err := f.admin.Pool.Exec(`UPDATE stop_feedback SET state='pending',started_at=NULL WHERE repository=$1 AND issue_number=30`, f.repository); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStopFeedbackNoteFenceAndReleaseRespectTheSendBound(t *testing.T) {
	f := newStopFixture(t)
	ctx := context.Background()
	item := f.workItem(31, "failed")
	f.execution(item, 1, "uncertain", 0, 60)
	f.sentStop(31, item, 1, 60, "sent")
	f.openedPullRequest(f.execution(item, 2, "candidate-captured", 0, 40), 30, "31")
	if n, err := f.sender.RecordStopFeedbackNotes(ctx, f.repository); err != nil || n != 1 {
		t.Fatal("recorded", n, err)
	}
	begin := func() StopFeedbackNote {
		t.Helper()
		note, ok, err := f.sender.BeginStopFeedbackNote(ctx, f.repository)
		if err != nil || !ok {
			t.Fatal("begin", ok, err)
		}
		return note
	}
	started := func(at string) {
		t.Helper()
		if _, err := f.admin.Pool.Exec(`UPDATE stop_feedback SET note_started_at=`+at+` WHERE repository=$1 AND issue_number=31 AND note_state='intent'`, f.repository); err != nil {
			t.Fatal(err)
		}
	}
	inside, justPast, inWindow, pastAge := sendBoundCases(StopFeedbackIntentAge)
	note := begin()
	started(inside)
	if live, err := f.sender.StopFeedbackNoteLive(ctx, note); err != nil || !live {
		t.Fatal("a note inside its send bound is not live", live, err)
	}
	if err := f.sender.ReleaseStopFeedbackNote(ctx, note); err != nil {
		t.Fatal("a note inside its send bound was not released", err)
	}
	if state, _ := f.noteState(31, item); state != "pending" {
		t.Fatal("released note", state)
	}
	for name, at := range map[string]string{"just past the send bound": justPast, "within the send window": inWindow, "past the intent age": pastAge} {
		note = begin()
		started(at)
		if live, err := f.sender.StopFeedbackNoteLive(ctx, note); err != nil || live {
			t.Fatal("a note "+name+" is live", live, err)
		}
		if err := f.sender.ReleaseStopFeedbackNote(ctx, note); err == nil {
			t.Fatal("a note " + name + " was released to be sent again")
		}
		if state, _ := f.noteState(31, item); state != "intent" {
			t.Fatal("note "+name, state)
		}
		if _, again, err := f.sender.BeginStopFeedbackNote(ctx, f.repository); err != nil || again {
			t.Fatal("a note "+name+" was begun again", again, err)
		}
		if _, err := f.admin.Pool.Exec(`UPDATE stop_feedback SET note_state='pending',note_started_at=NULL WHERE repository=$1 AND issue_number=31`, f.repository); err != nil {
			t.Fatal(err)
		}
	}
}

// The admission sender has no release: a fence it cannot evaluate supersedes
// the send. Its fence alone keeps the bound.
func TestAdmissionFeedbackFenceRespectsTheSendBound(t *testing.T) {
	f := newFeedbackFixture(t)
	ctx := context.Background()
	inside, justPast, inWindow, pastAge := sendBoundCases(AdmissionFeedbackIntentAge)
	for i, c := range []struct {
		name, at string
		live     bool
	}{{"inside the send bound", inside, true}, {"just past the send bound", justPast, false}, {"within the send window", inWindow, false}, {"past the intent age", pastAge, false}} {
		issue := 40 + i
		f.observe(issue, rev('a'), 1, "needs-clarification")
		if ok, err := f.record(f.feedback(issue, rev('a'), 1)); err != nil || !ok {
			t.Fatal(ok, err)
		}
		row, ok, err := f.sender.BeginAdmissionFeedback(ctx, f.repository)
		if err != nil || !ok || row.IssueNumber != issue {
			t.Fatal("begin", row, ok, err)
		}
		if _, err := f.admin.Pool.Exec(`UPDATE admission_feedback SET started_at=`+c.at+` WHERE repository=$1 AND issue_number=$2`, f.repository, issue); err != nil {
			t.Fatal(err)
		}
		if live, err := f.sender.AdmissionFeedbackLive(ctx, row); err != nil || live != c.live {
			t.Fatal("admission fence "+c.name, live, err)
		}
		if err := f.sender.FinishAdmissionFeedback(ctx, row, "superseded", 0); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReadinessFeedbackFenceAndReleaseRespectTheSendBound(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	if _, err := f.admin.Pool.Exec(`INSERT INTO intake_lane_holds(repository,issue_number,blocking_issue,reason,cause,base_revision,held_since,observed_at,checking_since,cause_since)
 VALUES($1,32,NULL,'repository-not-ready',$2,$3,`+minutesAgo(40)+`,clock_timestamp(),NULL,`+minutesAgo(40)+`)`, f.repository, CauseCacheIncomplete, readinessBase('a')); err != nil {
		t.Fatal(err)
	}
	candidates, err := f.sender.ReadinessFeedbackCandidates(ctx, f.repository)
	if err != nil || len(candidates) != 1 {
		t.Fatal("candidates", candidates, err)
	}
	if ok, err := f.sender.RecordReadinessFeedback(ctx, candidates[0]); err != nil || !ok {
		t.Fatal(ok, err)
	}
	state := func() string {
		t.Helper()
		var s string
		if err := f.admin.Pool.QueryRow(`SELECT state FROM readiness_feedback WHERE repository=$1 AND issue_number=32`, f.repository).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	begin := func() ReadinessHold {
		t.Helper()
		h, found, err := f.sender.BeginReadinessFeedback(ctx, f.repository)
		if err != nil || !found || h.IssueNumber != 32 {
			t.Fatal("begin", h, found, err)
		}
		return h
	}
	started := func(at string) {
		t.Helper()
		if _, err := f.admin.Pool.Exec(`UPDATE readiness_feedback SET started_at=`+at+` WHERE repository=$1 AND issue_number=32 AND state='intent'`, f.repository); err != nil {
			t.Fatal(err)
		}
	}
	inside, justPast, inWindow, pastAge := sendBoundCases(ReadinessFeedbackIntentAge)
	h := begin()
	started(inside)
	if live, err := f.sender.ReadinessFeedbackLive(ctx, h); err != nil || !live {
		t.Fatal("an intent inside its send bound is not live", live, err)
	}
	if err := f.sender.ReleaseReadinessFeedback(ctx, h); err != nil || state() != "pending" {
		t.Fatal("an intent inside its send bound was not released", err, state())
	}
	for name, at := range map[string]string{"just past the send bound": justPast, "within the send window": inWindow, "past the intent age": pastAge} {
		h = begin()
		started(at)
		if live, err := f.sender.ReadinessFeedbackLive(ctx, h); err != nil || live {
			t.Fatal("an intent "+name+" is live", live, err)
		}
		if err := f.sender.ReleaseReadinessFeedback(ctx, h); err == nil || state() != "intent" {
			t.Fatal("an intent "+name+" was released to be sent again", err, state())
		}
		if _, found, err := f.sender.BeginReadinessFeedback(ctx, f.repository); err != nil || found {
			t.Fatal("an intent "+name+" was begun again", found, err)
		}
		if _, err := f.admin.Pool.Exec(`UPDATE readiness_feedback SET state='pending',started_at=NULL WHERE repository=$1 AND issue_number=32`, f.repository); err != nil {
			t.Fatal(err)
		}
	}
}

// "Counted by repository quiescence" is the exact complement of "changed by
// the release manager's sweep" for every feedback journal (issues #1756,
// #1761): intents seeded at fixed offsets on both sides of the intent age
// (each at least 30 seconds from it, so the clock cannot carry one across
// between the inspection and the sweep) are either counted or swept to
// uncertain, never both and never neither.
func TestFeedbackQuiescenceIsTheComplementOfTheSweeps(t *testing.T) {
	f := newStopFixture(t)
	ctx := context.Background()
	fresh := []time.Duration{-2 * time.Minute, -30 * time.Second}
	aged := []time.Duration{30 * time.Second, 5 * time.Minute}
	issue := 50
	seed := func(offset time.Duration) {
		for _, s := range []string{
			fmt.Sprintf(`INSERT INTO stop_feedback(repository,issue_number,work_item_uuid,attempt,intake_generation,stage,stop,stopped_at,created_at,state,started_at)
 VALUES('%s',%d,'%s',1,1,'verification','verification-stopped',clock_timestamp()-interval '1 day',clock_timestamp()-interval '1 day','intent',%s)`, f.repository, issue, NewID(), ago(StopFeedbackIntentAge+offset)),
			fmt.Sprintf(`INSERT INTO stop_feedback(repository,issue_number,work_item_uuid,attempt,intake_generation,stage,stop,stopped_at,created_at,state,started_at,finished_at,comment_id,note_state,note_pull_request,note_created_at,note_started_at)
 VALUES('%s',%d,'%s',1,1,'verification','verification-stopped',clock_timestamp()-interval '1 day',clock_timestamp()-interval '1 day','sent',clock_timestamp()-interval '1 day',clock_timestamp()-interval '1 day',5,'intent',9,clock_timestamp()-interval '1 day',%s)`, f.repository, issue+1, NewID(), ago(StopFeedbackIntentAge+offset)),
			fmt.Sprintf(`INSERT INTO admission_feedback(repository,issue_number,revision,generation,decision,codes,reasons,created_at,state,started_at)
 VALUES('%s',%d,'%s',1,'rejected','scope','["scope"]',clock_timestamp()-interval '1 day','intent',%s)`, f.repository, issue, rev('a'), ago(AdmissionFeedbackIntentAge+offset)),
			fmt.Sprintf(`INSERT INTO readiness_feedback(repository,issue_number,held_since,cause,created_at,state,started_at)
 VALUES('%s',%d,clock_timestamp()-interval '1 day','baseline-red',clock_timestamp()-interval '1 day','intent',%s)`, f.repository, issue, ago(ReadinessFeedbackIntentAge+offset)),
		} {
			f.seed(s)
		}
		issue += 2
	}
	for _, d := range fresh {
		seed(d)
	}
	for _, d := range aged {
		seed(d)
	}
	total, wantFresh := 4*(len(fresh)+len(aged)), 4*len(fresh)
	q, err := f.admin.InspectRepositoryQuiescence(ctx, f.repository)
	if err != nil {
		t.Fatal(err)
	}
	for _, sweep := range []func(context.Context, string) (int64, error){f.sender.SweepStopFeedback, f.sender.SweepStopFeedbackNotes, f.sender.SweepAdmissionFeedback, f.sender.SweepReadinessFeedback} {
		if _, err := sweep(ctx, f.repository); err != nil {
			t.Fatal(err)
		}
	}
	var swept, left int
	if err := f.admin.Pool.QueryRow(`SELECT
 (SELECT count(*) FROM stop_feedback WHERE repository=$1 AND (state='uncertain' OR note_state='uncertain'))
 +(SELECT count(*) FROM admission_feedback WHERE repository=$1 AND state='uncertain')
 +(SELECT count(*) FROM readiness_feedback WHERE repository=$1 AND state='uncertain'),
 (SELECT count(*) FROM stop_feedback WHERE repository=$1 AND ((state='intent' AND note_state IS NULL) OR note_state='intent'))
 +(SELECT count(*) FROM admission_feedback WHERE repository=$1 AND state='intent')
 +(SELECT count(*) FROM readiness_feedback WHERE repository=$1 AND state='intent')`, f.repository).Scan(&swept, &left); err != nil {
		t.Fatal(err)
	}
	if q.FeedbackIntents != wantFresh || swept != total-wantFresh || left != wantFresh || q.FeedbackIntents+swept != total {
		t.Fatal("quiescence and the sweeps disagree", q.FeedbackIntents, swept, left, total)
	}
}
