package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// sentStop records a posted generation-stopped comment for attempt of item
// on issue, stopped minutes ago, in state (sent, uncertain, pending or
// superseded). The fixtures use failed work items: a running one with a
// stopped attempt and no candidate is execution recovery work, which would
// crowd other tests' recovery scans on the shared test database.
func (f stopFixture) sentStop(issue int, item string, attempt int, minutes float64, state string) {
	comment, started, finished := "NULL", minutesAgo(minutes-1), minutesAgo(minutes-1)
	switch state {
	case "sent":
		comment = "4242"
	case "pending":
		started, finished = "NULL", "NULL"
	case "superseded":
		started = "NULL"
	}
	f.seed(fmt.Sprintf(`INSERT INTO stop_feedback(repository,issue_number,work_item_uuid,attempt,intake_generation,stage,stop,stopped_at,state,comment_id,created_at,started_at,finished_at)
 VALUES('%s',%d,'%s',%d,1,'generation','generation-stopped',%s,'%s',%s,%s,%s,%s)`, f.repository, issue, item, attempt, minutesAgo(minutes), state, comment, minutesAgo(minutes), started, finished))
}

// openedPullRequest records candidate's publication as published minutes
// ago, its proof naming pull request number (a raw JSON value).
func (f stopFixture) openedPullRequest(candidate string, minutes float64, number string) {
	id := "publication-" + stopDigest("p", candidate)
	f.seed(fmt.Sprintf(`INSERT INTO publication_requests(id,review_id,verification_id,candidate_id,repository,payload_digest,payload,receipt,expires_at,state,claim_token,claim_until,plan_digest,commit_time,proof,created_at)
 VALUES('%s','review-%s','verification-%s','%s','%s','%s','\x01','\x01',clock_timestamp()+interval '1 hour','published','%s',clock_timestamp()+interval '10 minutes','%s',%s,'\x01',%s)`,
		id, stopDigest("r", candidate), stopDigest("v", candidate), candidate, f.repository, stopDigest(id), NewID(), stopDigest(id, "plan"), minutesAgo(minutes+1), minutesAgo(minutes+1)),
		fmt.Sprintf(`INSERT INTO published_records(publication_id,payload_digest,payload,receipt,proof_digest,proof,effects_digest,effects,authority_expires_at,published_at)
 VALUES('%s','%s','\x01','\x01','%s',convert_to('{"branch":"ai-sdlc/issue-1","pullRequest":%s}','UTF8'),'%s','\x01',clock_timestamp()+interval '1 hour',%s)`,
			id, stopDigest(id), stopDigest(id, "proof"), number, stopDigest(id, "effects"), minutesAgo(minutes)))
}

func (f stopFixture) noteState(issue int, item string) (string, int) {
	var state string
	var pull int
	if f.admin.Pool.QueryRow(`SELECT COALESCE(note_state,''),COALESCE(note_pull_request,0) FROM stop_feedback WHERE repository=$1 AND issue_number=$2 AND work_item_uuid=$3`,
		f.repository, issue, item).Scan(&state, &pull) != nil {
		return "absent", 0
	}
	return state, pull
}

// sendNote begins, fences and finishes the next note as sent, and returns
// it, or false when none is pending.
func (f stopFixture) sendNote(id int64) (StopFeedbackNote, bool) {
	f.t.Helper()
	ctx := context.Background()
	note, ok, err := f.sender.BeginStopFeedbackNote(ctx, f.repository)
	if err != nil {
		f.t.Fatal(err)
	}
	if !ok {
		return note, false
	}
	if live, err := f.sender.StopFeedbackNoteLive(ctx, note); err != nil || !live {
		f.t.Fatal("note fence", live, err)
	}
	if err := f.sender.FinishStopFeedbackNote(ctx, note, "sent", id); err != nil {
		f.t.Fatal(err)
	}
	return note, true
}

// Issue #1744: a posted stop comment is superseded once, by a note naming
// the pull request, when a later attempt of the same work item (an
// automatic retry) or a later lane of the same issue (a manual retry)
// opened one after the stop. Recording again and sending again do nothing.
func TestStopFeedbackNoteSupersedesAPostedStopOnceAfterARetry(t *testing.T) {
	f := newStopFixture(t)
	ctx := context.Background()
	// stop -> automatic retry (attempt 2 of the same work item) -> PR #127.
	auto := f.workItem(1, "failed")
	f.execution(auto, 1, "uncertain", 27, 60)
	f.sentStop(1, auto, 1, 60, "sent")
	f.openedPullRequest(f.execution(auto, 2, "candidate-captured", 0, 30), 20, "127")
	// stop -> manual retry (a relabeled issue's new work item) -> PR #131.
	stopped := f.workItem(2, "failed")
	f.execution(stopped, 1, "uncertain", 0, 90)
	f.sentStop(2, stopped, 1, 90, "uncertain")
	relabeled := f.workItem(2, "failed")
	f.openedPullRequest(f.execution(relabeled, 1, "candidate-captured", 0, 40), 10, "131")

	if n, err := f.sender.RecordStopFeedbackNotes(ctx, f.repository); err != nil || n != 2 {
		t.Fatal("recorded", n, err)
	}
	if state, pull := f.noteState(1, auto); state != "pending" || pull != 127 {
		t.Fatal("automatic retry note", state, pull)
	}
	if state, pull := f.noteState(2, stopped); state != "pending" || pull != 131 {
		t.Fatal("manual retry note", state, pull)
	}
	sent := map[int]StopFeedbackNote{}
	for i := 0; i < 2; i++ {
		note, ok := f.sendNote(int64(900 + i))
		if !ok {
			t.Fatal("note not begun", i)
		}
		sent[note.Stop.IssueNumber] = note
	}
	if sent[1].PullRequest != 127 || sent[1].Stop.WorkItem != auto || sent[1].Stop.Attempt != 1 || sent[1].Stop.Stop != "generation-stopped" ||
		sent[2].PullRequest != 131 || sent[2].Stop.WorkItem != stopped {
		t.Fatalf("notes %+v", sent)
	}
	// Idempotent: nothing is recorded or begun again, and the stop rows are
	// unchanged.
	if n, err := f.sender.RecordStopFeedbackNotes(ctx, f.repository); err != nil || n != 0 {
		t.Fatal("recorded again", n, err)
	}
	if _, ok := f.sendNote(999); ok {
		t.Fatal("note sent twice")
	}
	if state, _ := f.noteState(1, auto); state != "sent" || f.stopState(1, auto) != "sent" || f.stopState(2, stopped) != "uncertain" {
		t.Fatal("states", state, f.stopState(1, auto), f.stopState(2, stopped))
	}
	var comment int64
	if f.admin.Pool.QueryRow(`SELECT note_comment_id FROM stop_feedback WHERE work_item_uuid=$1`, auto).Scan(&comment) != nil || comment < 900 {
		t.Fatal("note comment id", comment)
	}
}

// Only the issue's current posted stop comment is superseded, only by a
// later pull request of the same issue, published after the stop and within
// the history window, whose proof names a well-formed number.
func TestStopFeedbackNoteNeedsALaterPullRequestOfTheIssue(t *testing.T) {
	f := newStopFixture(t)
	ctx := context.Background()
	stop := func(issue int, state string, minutes float64) string {
		item := f.workItem(issue, "failed")
		f.execution(item, 1, "uncertain", 0, minutes)
		f.sentStop(issue, item, 1, minutes, state)
		return item
	}
	// A pull request opened before the stop.
	before := stop(1, "sent", 30)
	f.openedPullRequest(f.execution(f.workItem(1, "failed"), 1, "candidate-captured", 0, 50), 40, "11")
	// Another issue's pull request.
	other := stop(2, "sent", 30)
	f.openedPullRequest(f.execution(f.workItem(3, "failed"), 1, "candidate-captured", 0, 20), 10, "12")
	// A stop comment that was never posted (pending, superseded).
	pending := stop(4, "pending", 30)
	f.openedPullRequest(f.execution(pending, 2, "candidate-captured", 0, 20), 10, "13")
	superseded := stop(5, "superseded", 30)
	f.openedPullRequest(f.execution(superseded, 2, "candidate-captured", 0, 20), 10, "14")
	// A publication older than the history window.
	stale := stop(6, "sent", 26*60)
	f.openedPullRequest(f.execution(stale, 2, "candidate-captured", 0, 25*60+30), 25*60, "15")
	// A proof without a well-formed number.
	for i, number := range []string{`"16"`, `0`, `-3`, `2147483648`, `null`, `1.5`} {
		item := stop(10+i, "sent", 30)
		f.openedPullRequest(f.execution(item, 2, "candidate-captured", 0, 20), 10, number)
	}
	// The stopped attempt's own publication (an attempt never publishes
	// after its stop; the row is fabricated to pin the rule).
	same := stop(8, "sent", 30)
	f.openedPullRequest("execution-"+stopDigest(same, 1), 10, "18")
	// A newer stop row that was never posted does not replace a posted one.
	posted := stop(9, "sent", 60)
	stop(9, "superseded", 30)
	f.openedPullRequest(f.execution(posted, 2, "candidate-captured", 0, 20), 10, "19")
	// An older stop comment of an issue with a newer one: only the newest.
	older := stop(7, "sent", 120)
	newer := stop(7, "sent", 60)
	f.openedPullRequest(f.execution(f.workItem(7, "failed"), 1, "candidate-captured", 0, 20), 10, "17")
	if n, err := f.sender.RecordStopFeedbackNotes(ctx, f.repository); err != nil || n != 2 {
		t.Fatal("recorded", n, err)
	}
	if state, pull := f.noteState(9, posted); state != "pending" || pull != 19 {
		t.Fatal("posted stop under a superseded newer row", state, pull)
	}
	for issue, item := range map[int]string{1: before, 2: other, 4: pending, 5: superseded, 6: stale, 7: older, 8: same} {
		if state, _ := f.noteState(issue, item); state != "" {
			t.Fatal("unexpected note", issue, state)
		}
	}
	if state, pull := f.noteState(7, newer); state != "pending" || pull != 17 {
		t.Fatal("newest stop note", state, pull)
	}
}

// A pending note whose stop comment stopped being the issue's current one (a
// newer lane stopped and posted its own) is never sent: the fence refuses it
// and the sweep supersedes it. A note send left in intent ages to uncertain.
func TestStopFeedbackNoteFenceAndSweep(t *testing.T) {
	f := newStopFixture(t)
	ctx := context.Background()
	item := f.workItem(1, "failed")
	f.execution(item, 1, "uncertain", 0, 60)
	f.sentStop(1, item, 1, 60, "sent")
	f.openedPullRequest(f.execution(item, 2, "candidate-captured", 0, 40), 30, "21")
	if n, err := f.sender.RecordStopFeedbackNotes(ctx, f.repository); err != nil || n != 1 {
		t.Fatal("recorded", n, err)
	}
	note, ok, err := f.sender.BeginStopFeedbackNote(ctx, f.repository)
	if err != nil || !ok {
		t.Fatal("begin", ok, err)
	}
	// A newer lane stops and posts its own stop comment.
	later := f.workItem(1, "failed")
	f.execution(later, 1, "uncertain", 0, 5)
	f.sentStop(1, later, 1, 5, "sent")
	if live, err := f.sender.StopFeedbackNoteLive(ctx, note); err != nil || live {
		t.Fatal("stale note live", live, err)
	}
	if err := f.sender.ReleaseStopFeedbackNote(ctx, note); err != nil {
		t.Fatal(err)
	}
	if n, err := f.sender.SweepStopFeedbackNotes(ctx, f.repository); err != nil || n != 1 {
		t.Fatal("sweep", n, err)
	}
	if state, _ := f.noteState(1, item); state != "superseded" {
		t.Fatal("stale note", state)
	}
	if _, ok, err := f.sender.BeginStopFeedbackNote(ctx, f.repository); err != nil || ok {
		t.Fatal("superseded note begun", ok, err)
	}
	// An intent older than StopFeedbackIntentAge is uncertain, never resent.
	second := f.workItem(2, "failed")
	f.execution(second, 1, "uncertain", 0, 60)
	f.sentStop(2, second, 1, 60, "sent")
	f.openedPullRequest(f.execution(second, 2, "candidate-captured", 0, 40), 30, "22")
	if n, err := f.sender.RecordStopFeedbackNotes(ctx, f.repository); err != nil || n != 1 {
		t.Fatal("recorded second", n, err)
	}
	if _, ok, err := f.sender.BeginStopFeedbackNote(ctx, f.repository); err != nil || !ok {
		t.Fatal("begin second", ok, err)
	}
	f.seed(fmt.Sprintf(`UPDATE stop_feedback SET note_started_at=%s WHERE work_item_uuid='%s'`, minutesAgo(11), second))
	if n, err := f.sender.SweepStopFeedbackNotes(ctx, f.repository); err != nil || n != 1 {
		t.Fatal("intent sweep", n, err)
	}
	if state, _ := f.noteState(2, second); state != "uncertain" {
		t.Fatal("aged intent", state)
	}
	// The release manager cannot rewrite the stop it supersedes.
	if _, err := f.sender.Pool.Exec(`UPDATE stop_feedback SET stop='verification-refused' WHERE work_item_uuid=$1`, item); err == nil {
		t.Fatal("stop rewritten")
	}
}

// The newest publication superseding a stop names its pull request: an
// automatic retry's attempt 2 opened #127, and its attempt 3 then opened
// #140 (audit of #1751).
func TestStopFeedbackNoteNamesTheNewestPullRequest(t *testing.T) {
	f := newStopFixture(t)
	ctx := context.Background()
	item := f.workItem(1, "failed")
	f.execution(item, 1, "uncertain", 27, 90)
	f.sentStop(1, item, 1, 90, "sent")
	f.openedPullRequest(f.execution(item, 2, "candidate-captured", 0, 70), 60, "127")
	f.openedPullRequest(f.execution(item, 3, "candidate-captured", 0, 30), 20, "140")
	if n, err := f.sender.RecordStopFeedbackNotes(ctx, f.repository); err != nil || n != 1 {
		t.Fatal("recorded", n, err)
	}
	if state, pull := f.noteState(1, item); state != "pending" || pull != 140 {
		t.Fatal("newest pull request", state, pull)
	}
}

// The same issue number in another repository is another issue: its pull
// request supersedes no stop of this repository (audit of #1751).
func TestStopFeedbackNoteIgnoresAnotherRepositorysPullRequest(t *testing.T) {
	f := newStopFixture(t)
	ctx := context.Background()
	item := f.workItem(1, "failed")
	f.execution(item, 1, "uncertain", 0, 60)
	f.sentStop(1, item, 1, 60, "sent")
	other := f
	other.repository = f.repository + "-other"
	other.openedPullRequest(other.execution(other.workItem(1, "failed"), 1, "candidate-captured", 0, 30), 20, "33")
	if n, err := f.sender.RecordStopFeedbackNotes(ctx, f.repository); err != nil || n != 0 {
		t.Fatal("recorded", n, err)
	}
	if state, _ := f.noteState(1, item); state != "" {
		t.Fatal("note from another repository", state)
	}
}

// A note recorded for a stop comment that a newer posted stop comment then
// replaced is never begun, even before the sweep runs (audit of #1751).
func TestStopFeedbackNoteBeginSkipsAReplacedStop(t *testing.T) {
	f := newStopFixture(t)
	ctx := context.Background()
	item := f.workItem(1, "failed")
	f.execution(item, 1, "uncertain", 0, 60)
	f.sentStop(1, item, 1, 60, "sent")
	f.openedPullRequest(f.execution(item, 2, "candidate-captured", 0, 40), 30, "21")
	if n, err := f.sender.RecordStopFeedbackNotes(ctx, f.repository); err != nil || n != 1 {
		t.Fatal("recorded", n, err)
	}
	// The newer stop comment may have been posted (uncertain).
	later := f.workItem(1, "failed")
	f.execution(later, 1, "uncertain", 0, 5)
	f.sentStop(1, later, 1, 5, "uncertain")
	if note, ok, err := f.sender.BeginStopFeedbackNote(ctx, f.repository); err != nil || ok {
		t.Fatal("replaced note begun", note, ok, err)
	}
}

// A newer stop comment still to be sent defers a note instead of
// superseding it: when that comment is superseded unsent, the older posted
// stop comment gets its note (audit of #1751).
func TestStopFeedbackNoteWaitsForANewerUnsentStop(t *testing.T) {
	f := newStopFixture(t)
	ctx := context.Background()
	// Before recording: a pending newer stop defers the record.
	first := f.workItem(1, "failed")
	f.execution(first, 1, "uncertain", 0, 90)
	f.sentStop(1, first, 1, 90, "sent")
	newer := f.workItem(1, "failed")
	f.execution(newer, 1, "uncertain", 0, 50)
	f.sentStop(1, newer, 1, 50, "pending")
	f.openedPullRequest(f.execution(f.workItem(1, "failed"), 1, "candidate-captured", 0, 20), 10, "51")
	if n, err := f.sender.RecordStopFeedbackNotes(ctx, f.repository); err != nil || n != 0 {
		t.Fatal("recorded under a pending newer stop", n, err)
	}
	f.seed(fmt.Sprintf(`UPDATE stop_feedback SET state='superseded',finished_at=clock_timestamp() WHERE work_item_uuid='%s'`, newer))
	if n, err := f.sender.RecordStopFeedbackNotes(ctx, f.repository); err != nil || n != 1 {
		t.Fatal("recorded once the newer stop was superseded", n, err)
	}
	// After recording: a pending newer stop defers the send and the sweep
	// keeps the note; once that stop is superseded unsent, the note is sent.
	second := f.workItem(2, "failed")
	f.execution(second, 1, "uncertain", 0, 90)
	f.sentStop(2, second, 1, 90, "uncertain")
	f.openedPullRequest(f.execution(second, 2, "candidate-captured", 0, 40), 30, "52")
	if n, err := f.sender.RecordStopFeedbackNotes(ctx, f.repository); err != nil || n != 1 {
		t.Fatal("recorded second", n, err)
	}
	pending := f.workItem(2, "failed")
	f.execution(pending, 1, "uncertain", 0, 5)
	f.sentStop(2, pending, 1, 5, "pending")
	if _, err := f.sender.SweepStopFeedbackNotes(ctx, f.repository); err != nil {
		t.Fatal(err)
	}
	if state, _ := f.noteState(2, second); state != "pending" {
		t.Fatal("deferred note superseded", state)
	}
	// Only the first issue's note can be begun now.
	if note, ok := f.sendNote(700); !ok || note.Stop.IssueNumber != 1 || note.PullRequest != 51 {
		t.Fatal("first note", note, ok)
	}
	if _, ok := f.sendNote(701); ok {
		t.Fatal("note sent under a pending newer stop")
	}
	f.seed(fmt.Sprintf(`UPDATE stop_feedback SET state='superseded',finished_at=clock_timestamp() WHERE work_item_uuid='%s'`, pending))
	if note, ok := f.sendNote(702); !ok || note.Stop.WorkItem != second || note.PullRequest != 52 {
		t.Fatal("deferred note", note, ok)
	}
}

// The candidate scan is bounded: a stop older than StopFeedbackNoteStopAge
// gets no note, and a proof that is not JSON or not UTF-8 names no pull
// request without failing the step (audit of #1751).
func TestStopFeedbackNoteBoundsAndToleratesProofs(t *testing.T) {
	f := newStopFixture(t)
	ctx := context.Background()
	old := f.workItem(1, "failed")
	f.execution(old, 1, "uncertain", 0, 8*24*60)
	f.sentStop(1, old, 1, 8*24*60, "sent")
	f.openedPullRequest(f.execution(old, 2, "candidate-captured", 0, 30), 20, "61")
	bad := map[int]string{}
	for i, proof := range []string{`\xfffe00`, `\x7b`, `\x5b5d`} {
		item := f.workItem(10+i, "failed")
		f.execution(item, 1, "uncertain", 0, 60)
		f.sentStop(10+i, item, 1, 60, "sent")
		candidate := f.execution(item, 2, "candidate-captured", 0, 30)
		f.openedPullRequest(candidate, 20, "62")
		f.seed(fmt.Sprintf(`UPDATE published_records SET proof='%s' WHERE publication_id='publication-%s'`, proof, stopDigest("p", candidate)))
		bad[10+i] = item
	}
	good := f.workItem(2, "failed")
	f.execution(good, 1, "uncertain", 0, 60)
	f.sentStop(2, good, 1, 60, "sent")
	f.openedPullRequest(f.execution(good, 2, "candidate-captured", 0, 30), 20, "63")
	if n, err := f.sender.RecordStopFeedbackNotes(ctx, f.repository); err != nil || n != 1 {
		t.Fatal("recorded", n, err)
	}
	if state, pull := f.noteState(2, good); state != "pending" || pull != 63 {
		t.Fatal("good proof", state, pull)
	}
	if state, _ := f.noteState(1, old); state != "" {
		t.Fatal("note for a stop past the stop age", state)
	}
	for issue, item := range bad {
		if state, _ := f.noteState(issue, item); state != "" {
			t.Fatal("note from a malformed proof", issue, state)
		}
	}
	for proof, want := range map[string]int{`{"pullRequest":7}`: 7, `{"pullRequest":2147483647}`: 2147483647, `{"pullRequest":2147483648}`: 0, `{"pullRequest":"7"}`: 0,
		`{"pullRequest":7.0}`: 0, `{"pullRequest":07}`: 0, `{}`: 0, `{"pullRequest":9999999999}`: 0, "\xff": 0} {
		if got, ok := stopFeedbackNotePullRequest([]byte(proof)); got != want || ok != (want > 0) {
			t.Fatal(proof, got, ok)
		}
	}
}

// A pending note older than StopFeedbackPendingAge is superseded by the
// sweep and never begun, while a younger one of another issue is kept
// (delta audit of #1751).
func TestStopFeedbackNotePendingAgeSupersedes(t *testing.T) {
	f := newStopFixture(t)
	ctx := context.Background()
	items := map[int]string{}
	for issue := 1; issue <= 2; issue++ {
		item := f.workItem(issue, "failed")
		f.execution(item, 1, "uncertain", 0, 60)
		f.sentStop(issue, item, 1, 60, "sent")
		f.openedPullRequest(f.execution(item, 2, "candidate-captured", 0, 40), 30, fmt.Sprint(80+issue))
		items[issue] = item
	}
	if n, err := f.sender.RecordStopFeedbackNotes(ctx, f.repository); err != nil || n != 2 {
		t.Fatal("recorded", n, err)
	}
	f.seed(fmt.Sprintf(`UPDATE stop_feedback SET note_created_at=%s WHERE work_item_uuid='%s'`, minutesAgo(25*60), items[1]))
	if n, err := f.sender.SweepStopFeedbackNotes(ctx, f.repository); err != nil || n != 1 {
		t.Fatal("swept", n, err)
	}
	if state, _ := f.noteState(1, items[1]); state != "superseded" {
		t.Fatal("aged pending note", state)
	}
	if state, _ := f.noteState(2, items[2]); state != "pending" {
		t.Fatal("young pending note", state)
	}
	if note, ok := f.sendNote(800); !ok || note.Stop.WorkItem != items[2] {
		t.Fatal("young note", note, ok)
	}
	if _, ok := f.sendNote(801); ok {
		t.Fatal("aged note sent")
	}
}

// Two posted stop comments of one issue that stopped at the same instant:
// the one with the greater work item is the newest, and only it gets a
// note (delta audit of #1751).
func TestStopFeedbackNoteBreaksAStopTimeTieByWorkItem(t *testing.T) {
	f := newStopFixture(t)
	ctx := context.Background()
	a, b := f.workItem(1, "failed"), f.workItem(1, "failed")
	for _, item := range []string{a, b} {
		f.execution(item, 1, "uncertain", 0, 60)
		f.sentStop(1, item, 1, 60, "sent")
	}
	f.seed(fmt.Sprintf(`UPDATE stop_feedback SET stopped_at=(SELECT stopped_at FROM stop_feedback WHERE work_item_uuid='%s') WHERE work_item_uuid='%s'`, a, b))
	var tied bool
	if f.admin.Pool.QueryRow(`SELECT count(DISTINCT stopped_at)=1 FROM stop_feedback WHERE work_item_uuid IN ($1,$2)`, a, b).Scan(&tied) != nil || !tied {
		t.Fatal("stop times not tied")
	}
	newer, older := b, a
	if a > b {
		newer, older = a, b
	}
	f.openedPullRequest(f.execution(f.workItem(1, "failed"), 1, "candidate-captured", 0, 20), 10, "91")
	if n, err := f.sender.RecordStopFeedbackNotes(ctx, f.repository); err != nil || n != 1 {
		t.Fatal("recorded", n, err)
	}
	if state, pull := f.noteState(1, newer); state != "pending" || pull != 91 {
		t.Fatal("newer of the tie", state, pull)
	}
	if state, _ := f.noteState(1, older); state != "" {
		t.Fatal("older of the tie noted", state)
	}
}

// A pending note past StopFeedbackPendingAge is never begun, even before the
// sweep runs, and one that expires while Begin waits to move it to intent
// (a repository disconnect holds its share lock) stays pending: the update
// re-checks the age (CodeRabbit on #1751).
func TestStopFeedbackNoteBeginRefusesAnExpiredNote(t *testing.T) {
	f := newStopFixture(t)
	ctx := context.Background()
	item := f.workItem(1, "failed")
	f.execution(item, 1, "uncertain", 0, 60)
	f.sentStop(1, item, 1, 60, "sent")
	f.openedPullRequest(f.execution(item, 2, "candidate-captured", 0, 40), 30, "71")
	if n, err := f.sender.RecordStopFeedbackNotes(ctx, f.repository); err != nil || n != 1 {
		t.Fatal("recorded", n, err)
	}
	f.seed(fmt.Sprintf(`UPDATE stop_feedback SET note_created_at=%s WHERE work_item_uuid='%s'`, minutesAgo(25*60), item))
	if note, ok, err := f.sender.BeginStopFeedbackNote(ctx, f.repository); err != nil || ok {
		t.Fatal("expired note begun", note, ok, err)
	}
	// Expiring while blocked: the note is 1.5 s short of the pending age
	// when Begin reads it; a share lock (as a disconnect takes) holds its
	// update until the note is past the age.
	f.seed(fmt.Sprintf(`UPDATE stop_feedback SET note_created_at=clock_timestamp()-interval '%d seconds'+interval '1.5 seconds' WHERE work_item_uuid='%s'`,
		int(StopFeedbackPendingAge/time.Second), item))
	lock, err := f.admin.Pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	if _, err := lock.Exec(`LOCK TABLE stop_feedback IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	type result struct {
		ok  bool
		err error
	}
	done := make(chan result, 1)
	go func() {
		_, ok, err := f.sender.BeginStopFeedbackNote(ctx, f.repository)
		done <- result{ok, err}
	}()
	waiting := false
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline) && !waiting; time.Sleep(20 * time.Millisecond) {
		if f.admin.Pool.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE wait_event_type='Lock' AND query LIKE 'UPDATE stop_feedback f SET note_state=''intent''%')`).Scan(&waiting) != nil {
			t.Fatal("activity")
		}
	}
	if !waiting {
		t.Fatal("Begin did not wait on the share lock")
	}
	time.Sleep(1600 * time.Millisecond)
	if err := lock.Commit(); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.ok {
		t.Fatal("note begun after it expired")
	}
	if state, _ := f.noteState(1, item); state != "pending" {
		t.Fatal("expired note", state)
	}
}
