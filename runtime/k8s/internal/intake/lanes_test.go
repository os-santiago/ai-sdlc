package intake

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/forge"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// These tests cover one lane per repository (issue #1267) against a migrated
// disposable PostgreSQL, through the provisioned intake role, so they
// exercise migration 0072's policies, the intake's column grants, the lane
// check and the scan together.

// laneSource serves several labeled issues and a movable main.
type laneSource struct {
	issues map[int]forge.Issue
	main   string
	events map[int]int64
	// The authorship reads (AuthorshipSource): by default the issue's REST
	// author wrote the body, never edited, and the label event is now.
	// authorship edits the facts of an issue; authFail and labelFail fail
	// its reads; reads counts the GraphQL reads.
	authorship map[int]func(*forge.Authorship)
	authFail   map[int]error
	labelFail  map[int]error
	labelType  map[int]string
	reads      int
}

func newLaneSource(numbers ...int) *laneSource {
	s := &laneSource{issues: map[int]forge.Issue{}, main: strings.Repeat("a", 40), events: map[int]int64{},
		authorship: map[int]func(*forge.Authorship){}, authFail: map[int]error{}, labelFail: map[int]error{}, labelType: map[int]string{}}
	for _, n := range numbers {
		s.issues[n] = forge.Issue{ID: int64(1000 + n), Number: n, Title: fmt.Sprintf("feat: lane fixture %d", n), Body: "Fixture body", State: "open",
			User: forge.Actor{ID: 42, Login: "fixture"}, Labels: []forge.Label{{Name: "ready"}}, UpdatedAt: time.Now().UTC()}
	}
	return s
}
func (s *laneSource) Issues(ctx context.Context, since time.Time, page int) ([]forge.Issue, error) {
	numbers := make([]int, 0, len(s.issues))
	for n := range s.issues {
		numbers = append(numbers, n)
	}
	sort.Ints(numbers)
	out := make([]forge.Issue, 0, len(numbers))
	for _, n := range numbers {
		out = append(out, s.issues[n])
	}
	return out, nil
}
func (s *laneSource) Issue(ctx context.Context, n int) (forge.Issue, error) { return s.issues[n], nil }
func (s *laneSource) LabelActor(ctx context.Context, n int, label string) (forge.Actor, int64, error) {
	if event, ok := s.events[n]; ok {
		return forge.Actor{ID: 42, Login: "fixture"}, event, nil
	}
	return forge.Actor{ID: 42, Login: "fixture"}, 9, nil
}
func (s *laneSource) BaseSHA(context.Context, string) (string, error) { return s.main, nil }
func (s *laneSource) LabelEvent(ctx context.Context, n int, id int64, label string, actor int64) (forge.LabelEvent, error) {
	if err := s.labelFail[n]; err != nil {
		return forge.LabelEvent{}, err
	}
	kind := "User"
	if t, ok := s.labelType[n]; ok {
		kind = t
	}
	return forge.LabelEvent{ID: id, Event: "labeled", Actor: forge.Actor{ID: actor, Login: "fixture"}, Label: forge.Label{Name: label}, CreatedAt: time.Now().UTC(), ActorType: kind}, nil
}
func (s *laneSource) Authorship(ctx context.Context, n int) (forge.Authorship, error) {
	s.reads++
	if err := s.authFail[n]; err != nil {
		return forge.Authorship{}, err
	}
	issue := s.issues[n]
	a := forge.Authorship{Number: n, DatabaseID: issue.ID, Body: issue.Body, UpdatedAt: issue.UpdatedAt, Author: &forge.Account{Type: "User", DatabaseID: issue.User.ID}}
	if edit := s.authorship[n]; edit != nil {
		edit(&a)
	}
	return a, nil
}

type laneFixture struct {
	fixture
	lanes *laneSource
}

func laneSetup(t *testing.T, numbers ...int) laneFixture {
	t.Helper()
	f := setup(t)
	truncate := func() error {
		_, err := f.admin.Pool.Exec(`TRUNCATE intake_lane_holds, planning_heads, admissions, plans, work_items, execution_requests, verification_requests, review_runs, external_review_rounds, review_repair_handoffs, verification_repair_handoffs, execution_repairs,
 publication_requests, publication_effects, published_records, merge_requests, merge_effects, delivery_runs CASCADE`)
		return err
	}
	if err := truncate(); err != nil {
		t.Fatal(err)
	}
	// An active lane left by a test would hold the issues of later tests.
	t.Cleanup(func() {
		if err := truncate(); err != nil {
			t.Error(err)
		}
	})
	s := newLaneSource(numbers...)
	f.poller.Source = s
	return laneFixture{fixture: f, lanes: s}
}

func laneDigest(parts ...any) string {
	sum := sha256.Sum256([]byte(fmt.Sprint(parts...)))
	return hex.EncodeToString(sum[:])
}

// seed inserts journal rows as the bootstrap owner. Foreign keys to
// aggregates the lane check does not read are skipped with the session
// replication role; CHECK constraints still apply.
func (f laneFixture) seed(t *testing.T, statements ...string) {
	t.Helper()
	tx, err := f.admin.Pool.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`SET LOCAL session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	for _, s := range statements {
		if _, err = tx.Exec(s); err != nil {
			t.Fatalf("seed: %v\n%s", err, s)
		}
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func ago(minutes float64) string {
	return fmt.Sprintf("clock_timestamp()-interval '%d seconds'", int(minutes*60))
}

// workItem plans issue's work item in repository, last updated minutes ago,
// and returns its UUID.
func (f laneFixture) workItem(t *testing.T, repository string, issue int, status string, minutes float64) string {
	plan, item := store.NewID(), store.NewID()
	f.seed(t,
		fmt.Sprintf(`INSERT INTO plans(id,repository,correlation_id) VALUES('%s','%s','lane-test')`, plan, repository),
		fmt.Sprintf(`INSERT INTO work_items(plan_id,id,uuid,issue_numbers,acceptance_criteria,status,created_at,updated_at) VALUES('%s','issue-%d','%s','[%d]','["criterion"]','%s',%s,%s)`,
			plan, issue, item, issue, status, ago(minutes), ago(minutes)),
		fmt.Sprintf(`INSERT INTO planning_heads(repository,issue_number,generation,event_id,payload) VALUES('%s',%d,1,'e','\x01')
 ON CONFLICT(repository,issue_number) DO UPDATE SET generation=GREATEST(planning_heads.generation,1)`, repository, issue))
	return item
}

// execution inserts attempt 1 of item; state "queued", "claimed" or
// "stopped", last changed minutes ago, and returns its id.
func (f laneFixture) execution(t *testing.T, repository, item, state string, minutes float64) string {
	id := "execution-" + laneDigest(item, 1)
	token, until, reason := "NULL", "NULL", ""
	if state != "queued" {
		token, until = "'"+store.NewID()+"'", ago(minutes)
	}
	if state == "stopped" {
		reason = "candidate-captured"
	}
	f.seed(t, fmt.Sprintf(`INSERT INTO execution_requests(id,work_item_uuid,attempt,repository,authority_revision,payload_digest,payload,receipt,expires_at,state,claim_token,claim_until,stop_reason,created_at,updated_at)
 VALUES('%s','%s',1,'%s','%s','%s','\x01','\x01',clock_timestamp()+interval '1 hour','%s',%s,%s,'%s',%s,%s)`,
		id, item, repository, f.policy.Revision(), laneDigest(id), state, token, until, reason, ago(minutes+1), ago(minutes)))
	return id
}

// verified records candidate's passed verification, minutes ago.
func (f laneFixture) verified(t *testing.T, candidate string, minutes float64) {
	id := "verification-" + laneDigest("v", candidate)
	f.seed(t, fmt.Sprintf(`INSERT INTO verification_requests(id,candidate_id,payload_digest,payload,receipt,expires_at,state,claim_token,claim_until,cleanup_state,proof,created_at)
 VALUES('%s','%s','%s','\x01','\x01',clock_timestamp()+interval '1 hour','passed','%s',%s,'complete','\x01',%s)`,
		id, candidate, laneDigest(id), store.NewID(), ago(minutes), ago(minutes)))
}

// reviewed records candidate's passed verification and its passed review
// with complete cleanup, minutes ago: what the merge loop requires of a
// publication it selects.
func (f laneFixture) reviewed(t *testing.T, item, candidate string, minutes float64) {
	f.verified(t, candidate, minutes)
	id := "review-" + laneDigest("r", candidate)
	f.seed(t, fmt.Sprintf(`INSERT INTO review_runs(id,verification_id,candidate_id,work_item_uuid,behavior_digest,profile_digest,configuration_digest,assignment_digest,expires_at,state,claim_token,claim_until,cleanup_state,proof,created_at)
 VALUES('%s','%s','%s','%s','%s','%s','%s','%s',clock_timestamp()+interval '1 hour','passed','%s',%s,'complete','\x01',%s)`,
		id, "verification-"+laneDigest("v", candidate), candidate, item, laneDigest(id, 1), laneDigest(id, 2), laneDigest(id, 3), laneDigest(id, 4), store.NewID(), ago(minutes), ago(minutes)))
}

// publication inserts a publication of candidate in state ("published" or
// "failed" with reason "uncertain") with one pull request effect, completed
// or not, minutes ago, and returns its id.
func (f laneFixture) publication(t *testing.T, repository, candidate, state string, effectCompleted bool, minutes float64) string {
	id := "publication-" + laneDigest("p", candidate)
	statements := []string{}
	if state == "published" {
		statements = append(statements, fmt.Sprintf(`INSERT INTO publication_requests(id,review_id,verification_id,candidate_id,repository,payload_digest,payload,receipt,expires_at,state,claim_token,claim_until,plan_digest,commit_time,proof,created_at)
 VALUES('%s','review-%s','verification-%s','%s','%s','%s','\x01','\x01',clock_timestamp()+interval '1 hour','published','%s',%s,'%s',%s,'\x01',%s)`,
			id, laneDigest("r", candidate), laneDigest("v", candidate), candidate, repository, laneDigest(id), store.NewID(), ago(minutes), laneDigest(id, "plan"), ago(minutes+1), ago(minutes+1)),
			fmt.Sprintf(`INSERT INTO published_records(publication_id,payload_digest,payload,receipt,proof_digest,proof,effects_digest,effects,authority_expires_at,published_at)
 VALUES('%s','%s','\x01','\x01','%s','\x01','%s','\x01',clock_timestamp()+interval '1 hour',%s)`, id, laneDigest(id, 1), laneDigest(id, 2), laneDigest(id, 3), ago(minutes)))
	} else {
		statements = append(statements, fmt.Sprintf(`INSERT INTO publication_requests(id,review_id,verification_id,candidate_id,repository,payload_digest,payload,receipt,expires_at,state,claim_token,claim_until,plan_digest,commit_time,reason,created_at)
 VALUES('%s','review-%s','verification-%s','%s','%s','%s','\x01','\x01',clock_timestamp()+interval '1 hour','failed','%s',%s,'%s',%s,'uncertain',%s)`,
			id, laneDigest("r", candidate), laneDigest("v", candidate), candidate, repository, laneDigest(id), store.NewID(), ago(minutes), laneDigest(id, "plan"), ago(minutes+1), ago(minutes+1)))
	}
	if effectCompleted {
		statements = append(statements, fmt.Sprintf(`INSERT INTO publication_effects(request_id,kind,token,request_digest,receipt,receipt_digest,created_at,completed_at) VALUES('%s','pull-request','%s','%s','\x01','%s',%s,%s)`,
			id, store.NewID(), laneDigest(id, 4), laneDigest(id, 5), ago(minutes+1), ago(minutes)))
	} else {
		statements = append(statements, fmt.Sprintf(`INSERT INTO publication_effects(request_id,kind,token,request_digest,created_at) VALUES('%s','pull-request','%s','%s',%s)`,
			id, store.NewID(), laneDigest(id, 4), ago(minutes)))
	}
	f.seed(t, statements...)
	return id
}

// merged records publication's merge, merged minutes ago, and returns its id.
func (f laneFixture) merged(t *testing.T, publication string, minutes float64) string {
	id := "merge-" + laneDigest("m", publication)
	f.seed(t, fmt.Sprintf(`INSERT INTO merge_requests(id,publication_id,record_digest,gate_digest,authority_revision,payload_digest,payload,receipt,gate,policy,expires_at,state,claim_token,claim_until,proof,merged_at,created_at)
 VALUES('%s','%s','%s','%s','%s','%s','\x01','\x01','\x01','\x01',clock_timestamp()+interval '1 hour','merged','%s',%s,'\x01',%s,%s)`,
		id, publication, laneDigest(id, 1), laneDigest(id, 2), f.policy.Revision(), laneDigest(id, 3), store.NewID(), ago(minutes), ago(minutes), ago(minutes+1)),
		fmt.Sprintf(`INSERT INTO merge_effects(request_id,token,request_digest,receipt,receipt_digest,created_at,completed_at) VALUES('%s','%s','%s','\x01','%s',%s,%s)`,
			id, store.NewID(), laneDigest(id, 4), laneDigest(id, 5), ago(minutes+1), ago(minutes)))
	return id
}

// delivery records one delivery run of issue's merge; running leaves it
// unfinished.
func (f laneFixture) delivery(t *testing.T, repository string, issue int, merge string, running bool) {
	state, finished := "'succeeded'", "clock_timestamp()"
	if running {
		state, finished = "'claimed'", "NULL"
	}
	token := "NULL"
	if running {
		token = "'" + store.NewID() + "'"
	}
	f.seed(t, fmt.Sprintf(`INSERT INTO delivery_runs(id,merge_id,module,repository,issue_number,source_sha,merge_record_sha256,merged_at,state,stage,claim_token,claim_until,finished_at)
 VALUES('delivery-%s','%s','rest-heroes','%s',%d,'%s','%s',clock_timestamp()-interval '30 minutes',%s,'build',%s,%s,%s)`,
		laneDigest("d", merge, running), merge, repository, issue, strings.Repeat("c", 40), laneDigest("record", merge), state, token, map[bool]string{true: "clock_timestamp()+interval '1 minute'", false: "NULL"}[running], finished))
}

// blocker runs the lane check for issue as the intake role.
func (f laneFixture) blocker(t *testing.T, issue int) int {
	t.Helper()
	var blocker int
	err := f.poller.DB.WithTx(context.Background(), func(tx *sql.Tx) error {
		var err error
		blocker, err = store.RepositoryLaneBlocker(context.Background(), tx, store.LaneQuery{Repository: f.poller.Config.Repository, Issue: issue, AuthorityRevision: f.policy.Revision()})
		return err
	})
	if err != nil {
		t.Fatal("lane check", err)
	}
	return blocker
}

func (f laneFixture) scan(t *testing.T) ScanResult {
	t.Helper()
	f.due(t)
	result, err := f.poller.PollScan(context.Background(), time.Now())
	if err != nil || !result.Scanned {
		t.Fatal("scan", result, err)
	}
	return result
}

// recorded returns the base SHA of issue's newest intake revision, or ""
// when there is none or it is admission-only (issue #1355): planning never
// dispatches an admission-only revision, so the issue is not recorded for
// work.
func (f laneFixture) recorded(t *testing.T, issue int) string {
	t.Helper()
	var raw []byte
	err := f.admin.Pool.QueryRow(`SELECT r.payload FROM intake_heads h JOIN intake_revisions r ON r.repository=h.repository AND r.issue_number=h.issue_number AND r.generation=h.generation WHERE h.repository=$1 AND h.issue_number=$2`, f.poller.Config.Repository, issue).Scan(&raw)
	if err == sql.ErrNoRows {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	var s Snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	if s.AdmissionOnly {
		return ""
	}
	return s.BaseSHA
}

// admissionOnly returns issue's newest intake revision when it is
// admission-only (issue #1355), and whether it is.
func (f laneFixture) admissionOnly(t *testing.T, issue int) (Snapshot, bool) {
	t.Helper()
	var raw []byte
	err := f.admin.Pool.QueryRow(`SELECT r.payload FROM intake_heads h JOIN intake_revisions r ON r.repository=h.repository AND r.issue_number=h.issue_number AND r.generation=h.generation WHERE h.repository=$1 AND h.issue_number=$2`, f.poller.Config.Repository, issue).Scan(&raw)
	if err == sql.ErrNoRows {
		return Snapshot{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	var s Snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	return s, s.AdmissionOnly
}

// dispatchCounts counts the intake revisions and admission hand-offs that
// planning may dispatch: every one but the admission-only ones.
func (f laneFixture) dispatchCounts(t *testing.T) (int, int) {
	t.Helper()
	var records, events int
	if err := f.admin.Pool.QueryRow(`SELECT (SELECT count(*) FROM intake_revisions WHERE convert_from(payload,'UTF8')::jsonb->>'admissionOnly' IS DISTINCT FROM 'true'),
 (SELECT count(*) FROM authorized_outbox WHERE producer='intake' AND convert_from(payload,'UTF8')::jsonb->>'admissionOnly' IS DISTINCT FROM 'true')`).Scan(&records, &events); err != nil {
		t.Fatal(err)
	}
	return records, events
}

// hold returns issue's active hold blocker, or 0.
func (f laneFixture) hold(t *testing.T, issue int) int {
	t.Helper()
	var blocker int
	err := f.admin.Pool.QueryRow(`SELECT blocking_issue FROM intake_lane_holds WHERE repository=$1 AND issue_number=$2 AND released_at IS NULL`, f.poller.Config.Repository, issue).Scan(&blocker)
	if err == sql.ErrNoRows {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return blocker
}

func TestSecondIssueHeldUntilFirstLaneIsTerminalThenRecordedFromCurrentMain(t *testing.T) {
	f := laneSetup(t, 64, 65)
	repo := f.poller.Config.Repository
	first := f.scan(t)
	if first.Recorded != 1 || len(first.Holds) != 1 || first.Holds[0] != (Hold{Issue: 65, Blocker: 64, Reason: store.LaneHoldReason, Fresh: true}) || first.Held != 1 {
		t.Fatalf("first scan %+v", first)
	}
	if f.recorded(t, 64) != strings.Repeat("a", 40) || f.recorded(t, 65) != "" || f.hold(t, 65) != 64 {
		t.Fatal("the second issue was recorded while the first lane was in admission")
	}
	if records, events := f.dispatchCounts(t); records != 1 || events != 1 {
		t.Fatal("a held issue emitted work", records, events)
	}
	// The held issue is recorded for admission only (issue #1355), once.
	if _, queued := f.admissionOnly(t, 65); !queued || len(first.Queued) != 1 || first.Queued[0] != 65 {
		t.Fatalf("the held issue was not recorded for admission %+v", first)
	}
	// Planned and generating: still held, and the hold is not new.
	item := f.workItem(t, repo, 64, "running", 0)
	candidate := f.execution(t, repo, item, "claimed", -2)
	again := f.scan(t)
	if again.Recorded != 0 || len(again.Holds) != 1 || again.Holds[0].Fresh || again.Holds[0].Blocker != 64 || again.Held != 1 {
		t.Fatalf("scan during generation %+v", again)
	}
	// Published, waiting for the merge gate: the lane can still move main.
	if _, err := f.admin.Pool.Exec(`UPDATE execution_requests SET state='stopped',stop_reason='candidate-captured',claim_until=clock_timestamp()-interval '1 hour',updated_at=clock_timestamp()-interval '1 hour' WHERE id=$1`, candidate); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.Pool.Exec(`UPDATE work_items SET updated_at=clock_timestamp()-interval '1 hour' WHERE uuid=$1`, item); err != nil {
		t.Fatal(err)
	}
	f.reviewed(t, item, candidate, 12)
	publication := f.publication(t, repo, candidate, "published", true, 10)
	if f.blocker(t, 65) != 64 {
		t.Fatal("a published pull request awaiting its merge did not hold the repository")
	}
	// Merged just now: main moved, but a scan that read main before the
	// merge must not record against it, so the settle window still holds.
	merge := f.merged(t, publication, 1)
	if f.blocker(t, 65) != 64 {
		t.Fatal("a merge inside the settle window released the repository")
	}
	// Merged long ago and delivering: held until delivery ends.
	if _, err := f.admin.Pool.Exec(`UPDATE merge_requests SET merged_at=clock_timestamp()-interval '1 hour',created_at=clock_timestamp()-interval '61 minutes',claim_until=clock_timestamp()-interval '1 hour' WHERE id=$1`, merge); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.Pool.Exec(`UPDATE merge_effects SET completed_at=clock_timestamp()-interval '1 hour',created_at=clock_timestamp()-interval '61 minutes' WHERE request_id=$1`, merge); err != nil {
		t.Fatal(err)
	}
	f.delivery(t, repo, 64, merge, true)
	if f.blocker(t, 65) != 64 {
		t.Fatal("a running delivery released the repository")
	}
	if f.scan(t).Recorded != 0 || f.recorded(t, 65) != "" {
		t.Fatal("recorded during delivery")
	}
	// Delivery ended (here stopped, superseded by a newer merge; delivered
	// is terminal the same way): the next scan reads main again and records
	// the issue from it, with no operator action.
	if _, err := f.admin.Pool.Exec(`UPDATE delivery_runs SET state='stopped',reason='superseded',finished_at=clock_timestamp() WHERE issue_number=64`); err != nil {
		t.Fatal(err)
	}
	f.lanes.main = strings.Repeat("b", 40)
	if f.blocker(t, 65) != 0 {
		t.Fatal("a delivered lane still holds the repository")
	}
	admitted := f.scan(t)
	if admitted.Recorded != 1 || len(admitted.Holds) != 0 || admitted.Held != 0 {
		t.Fatalf("admission scan %+v", admitted)
	}
	if f.recorded(t, 65) != strings.Repeat("b", 40) {
		t.Fatal("the held issue was not recorded from the current main")
	}
	var since, released time.Time
	if err := f.admin.Pool.QueryRow(`SELECT held_since,released_at FROM intake_lane_holds WHERE repository=$1 AND issue_number=65`, repo).Scan(&since, &released); err != nil || !released.After(since) {
		t.Fatal("hold not released on admission", err)
	}
	// The recorded issue's own lane now holds the first issue's next
	// revision: the order is per repository, not per issue.
	if f.blocker(t, 64) != 65 {
		t.Fatal("the admitted lane does not hold the repository")
	}
}

func TestOtherRepositoriesAndOwnRevisionsAreNotHeld(t *testing.T) {
	f := laneSetup(t, 70)
	// A busy lane in another repository.
	other := f.workItem(t, "other/project", 71, "running", 0)
	f.execution(t, "other/project", other, "claimed", -2)
	f.delivery(t, "other/project", 72, "merge-"+laneDigest("other"), true)
	if f.blocker(t, 70) != 0 {
		t.Fatal("another repository's lane held this one")
	}
	result := f.scan(t)
	if result.Recorded != 1 || len(result.Holds) != 0 || f.recorded(t, 70) == "" {
		t.Fatalf("scan %+v", result)
	}
	// An issue's own in-flight lane never holds its next revision: the new
	// revision supersedes it, exactly as before.
	item := f.workItem(t, f.poller.Config.Repository, 70, "running", 0)
	f.execution(t, f.poller.Config.Repository, item, "claimed", -2)
	issue := f.lanes.issues[70]
	issue.Body += " updated"
	f.lanes.issues[70] = issue
	if result := f.scan(t); result.Recorded != 1 || len(result.Holds) != 0 {
		t.Fatalf("own revision held %+v", result)
	}
}

func TestQuarantinedLaneHoldsRepositoryUntilResolved(t *testing.T) {
	f := laneSetup(t, 80, 81)
	repo := f.poller.Config.Repository
	// Issue 80's lane ended long ago with an uncertain pull request effect:
	// the forge may hold a pull request nobody has confirmed. Even after
	// its work item was withdrawn, the quarantine holds the repository.
	item := f.workItem(t, repo, 80, "blocked", 60)
	candidate := f.execution(t, repo, item, "stopped", 60)
	publication := f.publication(t, repo, candidate, "failed", false, 60)
	if f.blocker(t, 81) != 80 {
		t.Fatal("a quarantined lane did not hold the repository")
	}
	delete(f.lanes.issues, 80)
	result := f.scan(t)
	if result.Recorded != 0 || len(result.Holds) != 1 || result.Holds[0].Blocker != 80 {
		t.Fatalf("scan with a quarantined lane %+v", result)
	}
	// Reconciliation resolved the effect: the lane is terminal.
	if _, err := f.admin.Pool.Exec(`UPDATE publication_effects SET completed_at=clock_timestamp()-interval '1 hour',receipt='\x01',receipt_digest=$2 WHERE request_id=$1`, publication, laneDigest("resolved")); err != nil {
		t.Fatal(err)
	}
	if f.blocker(t, 81) != 0 {
		t.Fatal("a resolved quarantine still holds the repository")
	}
	if result := f.scan(t); result.Recorded != 1 || f.recorded(t, 81) == "" || f.hold(t, 81) != 0 {
		t.Fatalf("scan after the quarantine resolved %+v", result)
	}
}

func TestStoppedLaneReleasesAfterSettleAndWithdrawnHoldIsReleased(t *testing.T) {
	f := laneSetup(t, 90, 91)
	repo := f.poller.Config.Repository
	// Issue 90's generation stopped a minute ago: the settle window covers
	// the hand-off to the next stage, so the repository is still busy.
	item := f.workItem(t, repo, 90, "running", 1)
	f.execution(t, repo, item, "stopped", 1)
	delete(f.lanes.issues, 90)
	if f.blocker(t, 91) != 90 {
		t.Fatal("a lane inside its settle window released the repository")
	}
	if result := f.scan(t); len(result.Holds) != 1 || result.Held != 1 {
		t.Fatalf("held scan %+v", result)
	}
	// The held issue loses its label: a complete scan releases the hold.
	issue := f.lanes.issues[91]
	issue.Labels = nil
	f.lanes.issues[91] = issue
	if result := f.scan(t); len(result.Holds) != 0 || result.Held != 0 || f.hold(t, 91) != 0 {
		t.Fatalf("withdrawn hold kept %+v", result)
	}
	// Relabeled after the stop settled: recorded at once.
	if _, err := f.admin.Pool.Exec(`UPDATE execution_requests SET updated_at=clock_timestamp()-interval '1 hour',claim_until=clock_timestamp()-interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.Pool.Exec(`UPDATE work_items SET updated_at=clock_timestamp()-interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	issue.Labels = []forge.Label{{Name: "ready"}}
	f.lanes.issues[91] = issue
	if result := f.scan(t); result.Recorded != 1 || len(result.Holds) != 0 {
		t.Fatalf("scan after the lane stopped %+v", result)
	}
}

func TestConcurrentLanesOptionAndUnavailableCheckRecordAsBefore(t *testing.T) {
	f := laneSetup(t, 100, 101)
	f.poller.ConcurrentLanes = true
	if result := f.scan(t); result.Recorded != 2 || len(result.Holds) != 0 {
		t.Fatalf("concurrent lanes %+v", result)
	}
	// Without the lane grants (role provisioning has not run since the
	// upgrade) the check cannot run: intake records as before and says so.
	// (Every fixture provisions the roles again, so the revocation does not
	// outlive this test.)
	g := laneSetup(t, 102, 103)
	if _, err := g.admin.Pool.Exec(`REVOKE SELECT ON delivery_runs FROM aisdlc_intake`); err != nil {
		t.Fatal(err)
	}
	if result := g.scan(t); result.Recorded != 2 || len(result.Holds) != 0 || result.LaneCheckUnavailable != 2 {
		t.Fatalf("unavailable lane check %+v", result)
	}
}

// head returns issue's newest intake revision event and revision.
func (f laneFixture) head(t *testing.T, issue int) (event, revision string, generation int64) {
	t.Helper()
	if err := f.admin.Pool.QueryRow(`SELECT r.event_id,r.revision,h.generation FROM intake_heads h JOIN intake_revisions r ON r.repository=h.repository AND r.issue_number=h.issue_number AND r.generation=h.generation WHERE h.repository=$1 AND h.issue_number=$2`,
		f.poller.Config.Repository, issue).Scan(&event, &revision, &generation); err != nil {
		t.Fatal(err)
	}
	return event, revision, generation
}

func (f laneFixture) exec(t *testing.T, statement string, args ...any) {
	t.Helper()
	if _, err := f.admin.Pool.Exec(statement, args...); err != nil {
		t.Fatal(err)
	}
}

// An eligible revision that planning has not processed holds the
// repository only while admission and planning may still complete: a
// refusal, an exhausted hand-off to admission or from admission to planning,
// or the planning horizon ends it, so a failing orchestrator cannot hold the
// repository forever.
func TestPendingPlanningHoldIsBoundedByRefusalExhaustionAndAge(t *testing.T) {
	cases := []struct {
		name  string
		apply func(f laneFixture, event, revision string, generation int64)
	}{
		{"admission refused", func(f laneFixture, event, revision string, generation int64) {
			f.seed(t, fmt.Sprintf(`INSERT INTO admissions(repository,issue_number,issue_revision,decision,risk,policy_version,correlation_id) VALUES('%s',120,'%s:%d','needs-human','low','1.0.0','%s')`,
				f.poller.Config.Repository, revision, generation, event))
		}},
		{"intake hand-off exhausted", func(f laneFixture, event, revision string, generation int64) {
			f.exec(t, `UPDATE authorized_outbox SET attempts=8,exhausted=true WHERE producer='intake' AND event_id=$1`, event)
		}},
		{"planning hand-off exhausted", func(f laneFixture, event, revision string, generation int64) {
			f.seed(t, fmt.Sprintf(`INSERT INTO admissions(repository,issue_number,issue_revision,decision,risk,policy_version,correlation_id) VALUES('%s',120,'%s:%d','accepted','low','1.0.0','%s')`,
				f.poller.Config.Repository, revision, generation, event),
				fmt.Sprintf(`INSERT INTO authorized_outbox(producer,event_id,target,operation,receipt,payload,attempts,exhausted) VALUES('admission-controller','admission-%s','orchestrator','plan-admission','{}','\x01',8,true)`, event))
		}},
		{"planning horizon passed", func(f laneFixture, event, revision string, generation int64) {
			f.exec(t, `UPDATE intake_revisions SET observed_at=clock_timestamp()-$2::bigint*interval '1 second' WHERE event_id=$1`, event, int64((store.LanePlanningHorizon+time.Minute)/time.Second))
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := laneSetup(t, 120, 121)
			if result := f.scan(t); result.Recorded != 1 || len(result.Holds) != 1 || result.Holds[0].Blocker != 120 {
				t.Fatalf("first scan %+v", result)
			}
			event, revision, generation := f.head(t, 120)
			if c.name != "planning hand-off exhausted" {
				// A planning hand-off still in flight keeps the hold.
				f.seed(t, fmt.Sprintf(`INSERT INTO authorized_outbox(producer,event_id,target,operation,receipt,payload,attempts) VALUES('admission-controller','admission-%s','orchestrator','plan-admission','{}','\x01',3)`, event))
				if f.blocker(t, 121) != 120 {
					t.Fatal("an admission in flight released the repository")
				}
			}
			c.apply(f, event, revision, generation)
			if f.blocker(t, 121) != 0 {
				t.Fatal("the lane still holds the repository")
			}
			if result := f.scan(t); result.Recorded != 1 || f.recorded(t, 121) == "" || f.hold(t, 121) != 0 {
				t.Fatalf("scan after the lane ended %+v", result)
			}
		})
	}
}

// Two intake configurations of one repository share its lane: an issue
// recorded under another configuration holds the repository too.
func TestAnotherConfigurationsLaneHoldsTheRepository(t *testing.T) {
	f := laneSetup(t, 130)
	f.scan(t)
	f.exec(t, `UPDATE intake_revisions SET config_digest=$1 WHERE issue_number=130`, laneDigest("other configuration"))
	if f.blocker(t, 131) != 130 {
		t.Fatal("an issue of another configuration did not hold the repository")
	}
}

// A published pull request holds the repository while the merge loop may
// still select it, and only for LaneMergeWait after the lane's last activity:
// a pull request the merge loop no longer selects (an upgrade changed the
// recipe or profile, or a person closed it) frees the repository then.
// A publication under another authority, an unfinished review cleanup or a
// work item that is no longer running is not awaiting the merge at all.
func TestPublishedPullRequestHoldsOnlyWhileTheMergeLoopMaySelectIt(t *testing.T) {
	f := laneSetup(t)
	repo := f.poller.Config.Repository
	item := f.workItem(t, repo, 140, "running", 60)
	candidate := f.execution(t, repo, item, "stopped", 60)
	f.exec(t, `UPDATE execution_requests SET claim_until=clock_timestamp()-interval '1 hour' WHERE id=$1`, candidate)
	f.reviewed(t, item, candidate, 20)
	f.publication(t, repo, candidate, "published", true, 15)
	if f.blocker(t, 141) != 140 {
		t.Fatal("a published pull request the merge loop may select did not hold the repository")
	}
	for _, c := range []struct{ name, change, undo string }{
		{"authority rotated", `UPDATE execution_requests SET authority_revision='` + laneDigest("old authority") + `' WHERE id='` + candidate + `'`,
			`UPDATE execution_requests SET authority_revision='` + f.policy.Revision() + `' WHERE id='` + candidate + `'`},
		{"work item withdrawn", `UPDATE work_items SET status='blocked' WHERE uuid='` + item + `'`, `UPDATE work_items SET status='running' WHERE uuid='` + item + `'`},
		{"terminal merge stop", `INSERT INTO merge_requests(id,publication_id,record_digest,gate_digest,authority_revision,payload_digest,payload,receipt,gate,policy,expires_at,state,reason,created_at)
 SELECT 'merge-` + laneDigest("stop") + `',publication_id,'` + laneDigest(1) + `','` + laneDigest(2) + `','` + f.policy.Revision() + `','` + laneDigest(3) + `','\x01','\x01','\x01','\x01',clock_timestamp()-interval '10 minutes','failed','required-check-failed',clock_timestamp()-interval '20 minutes' FROM published_records`,
			`DELETE FROM merge_requests`},
	} {
		f.seed(t, c.change)
		if f.blocker(t, 141) != 0 {
			t.Fatalf("%s: a pull request the merge loop never selects held the repository", c.name)
		}
		f.seed(t, c.undo)
		if f.blocker(t, 141) != 140 {
			t.Fatalf("%s: undo did not restore the hold", c.name)
		}
	}
	// The merge gate waits (required checks, a review, an external review
	// round) without writing anything: 45 minutes of silence still holds.
	age := func(seconds int64) {
		f.exec(t, `UPDATE published_records SET published_at=clock_timestamp()-$1::bigint*interval '1 second'`, seconds)
		f.exec(t, `UPDATE publication_requests SET created_at=clock_timestamp()-$1::bigint*interval '1 second',claim_until=clock_timestamp()-$1::bigint*interval '1 second'`, seconds)
		f.exec(t, `UPDATE verification_requests SET created_at=clock_timestamp()-$1::bigint*interval '1 second',claim_until=clock_timestamp()-$1::bigint*interval '1 second'`, seconds)
		f.exec(t, `UPDATE review_runs SET created_at=clock_timestamp()-$1::bigint*interval '1 second',claim_until=clock_timestamp()-$1::bigint*interval '1 second'`, seconds)
		f.exec(t, `UPDATE work_items SET updated_at=clock_timestamp()-$1::bigint*interval '1 second'`, seconds)
		f.exec(t, `UPDATE execution_requests SET updated_at=clock_timestamp()-$1::bigint*interval '1 second'`, seconds)
	}
	age(45 * 60)
	if f.blocker(t, 141) != 140 {
		t.Fatal("a pull request waiting 45 minutes at the merge gate released the repository")
	}
	// Past LaneMergeWait (the merge loop does not select it any more, for
	// example after a recipe change): the repository is free.
	stale := int64((store.LaneMergeWait + time.Minute) / time.Second)
	age(stale)
	if f.blocker(t, 141) != 0 {
		t.Fatal("an idle published pull request held the repository past LaneMergeWait")
	}
	// An external review round still open before its deadline holds it.
	round := "external-repair-" + laneDigest("round")
	f.seed(t, fmt.Sprintf(`INSERT INTO external_review_rounds(id,publication_id,round,lineage,lineage_sha256,items,feedback_sha256,state,deadline_at,created_at)
 SELECT '%s',publication_id,1,'{}','%s','[]','%s','planned',clock_timestamp()+interval '1 hour',clock_timestamp()-interval '%d seconds' FROM published_records`, round, laneDigest(round, 1), laneDigest(round, 2), stale))
	if f.blocker(t, 141) != 140 {
		t.Fatal("an open external review round released the repository")
	}
	f.exec(t, `UPDATE external_review_rounds SET deadline_at=clock_timestamp()-interval '1 second',created_at=clock_timestamp()-interval '2 hours'`)
	if f.blocker(t, 141) != 0 {
		t.Fatal("an external review round past its deadline held the repository")
	}
}

// A failed review or verification whose repair was forwarded or derived,
// but whose repair generation does not exist yet, waits for its next stage:
// busy for up to LaneMaxIdle.
func TestReservedRepairWaitsForItsGeneration(t *testing.T) {
	f := laneSetup(t)
	repo := f.poller.Config.Repository
	item := f.workItem(t, repo, 200, "running", 60)
	candidate := f.execution(t, repo, item, "stopped", 60)
	f.exec(t, `UPDATE execution_requests SET claim_until=clock_timestamp()-interval '1 hour' WHERE id=$1`, candidate)
	f.verified(t, candidate, 60)
	review := "review-" + laneDigest("r", candidate)
	f.seed(t, fmt.Sprintf(`INSERT INTO review_runs(id,verification_id,candidate_id,work_item_uuid,behavior_digest,profile_digest,configuration_digest,assignment_digest,expires_at,state,claim_token,claim_until,reason,cleanup_state,created_at)
 VALUES('%s','%s','%s','%s','%s','%s','%s','%s',clock_timestamp()+interval '1 hour','failed','%s',%s,'request-changes','complete',%s)`,
		review, "verification-"+laneDigest("v", candidate), candidate, item, laneDigest(review, 1), laneDigest(review, 2), laneDigest(review, 3), laneDigest(review, 4), store.NewID(), ago(10), ago(10)))
	if f.blocker(t, 201) != 0 {
		t.Fatal("a failed review without a repair held the repository past the settle window")
	}
	f.seed(t, fmt.Sprintf(`INSERT INTO review_repair_handoffs(review_id,work_item_uuid,outcome,payload,payload_digest,created_at) VALUES('%s','%s','forwarded','\x01','%s',%s)`, review, item, laneDigest(review, 5), ago(10)))
	if f.blocker(t, 201) != 200 {
		t.Fatal("a forwarded review repair without its derivation released the repository")
	}
	child := "execution-" + laneDigest(item, 2)
	f.seed(t, fmt.Sprintf(`INSERT INTO execution_repairs(work_item_uuid,parent_review_id,parent_candidate_id,parent_allocation_id,child_request_id,child_allocation_id,handoff_digest,child_payload,expires_at,created_at)
 VALUES('%s','%s','%s','%s','%s','%s','%s','\x01',clock_timestamp()+interval '1 hour',%s)`, item, review, candidate, store.NewID(), child, store.NewID(), laneDigest(child), ago(8)))
	if f.blocker(t, 201) != 200 {
		t.Fatal("a derived repair whose generation does not exist yet released the repository")
	}
	idle := int64((store.LaneMaxIdle + time.Minute) / time.Second)
	f.exec(t, `UPDATE review_repair_handoffs SET created_at=clock_timestamp()-$1::bigint*interval '1 second'`, idle)
	f.exec(t, `UPDATE execution_repairs SET created_at=clock_timestamp()-$1::bigint*interval '1 second'`, idle)
	f.exec(t, `UPDATE review_runs SET created_at=clock_timestamp()-$1::bigint*interval '1 second',claim_until=clock_timestamp()-$1::bigint*interval '1 second'`, idle)
	if f.blocker(t, 201) != 0 {
		t.Fatal("a reserved repair held the repository past LaneMaxIdle")
	}
	// A forwarded verification repair waits the same way.
	f.seed(t, `DELETE FROM execution_repairs`, `DELETE FROM review_repair_handoffs`,
		fmt.Sprintf(`INSERT INTO verification_repair_handoffs(verification_id,work_item_uuid,outcome,payload,payload_digest,created_at) VALUES('%s','%s','forwarded','\x01','%s',%s)`,
			"verification-"+laneDigest("v", candidate), item, laneDigest(candidate, 6), ago(10)))
	if f.blocker(t, 201) != 200 {
		t.Fatal("a forwarded verification repair without its derivation released the repository")
	}
}

// A delivery run holds the repository while it is queued or working and
// changed within LaneDeliveryMax; a run awaiting an approval, or one that
// stopped changing, does not.
func TestDeliveryHoldsOnlyWhileWorking(t *testing.T) {
	f := laneSetup(t)
	repo := f.poller.Config.Repository
	f.delivery(t, repo, 150, "merge-"+laneDigest("delivery"), true)
	if f.blocker(t, 151) != 150 {
		t.Fatal("a working delivery did not hold the repository")
	}
	// The approval journal is not part of the lane check: its trigger is
	// skipped (seed) and only the run's state is set.
	f.seed(t, `UPDATE delivery_runs SET state='awaiting-approval',stage='deploy',claim_token=NULL,claim_until=NULL WHERE issue_number=150`)
	if f.blocker(t, 151) != 0 {
		t.Fatal("a delivery awaiting an approval held the repository")
	}
	f.seed(t, `UPDATE delivery_runs SET state='queued',claim_token=NULL,claim_until=NULL WHERE issue_number=150`)
	if f.blocker(t, 151) != 150 {
		t.Fatal("a queued delivery did not hold the repository")
	}
	f.seed(t, fmt.Sprintf(`UPDATE delivery_runs SET updated_at=clock_timestamp()-interval '%d seconds',created_at=clock_timestamp()-interval '%d seconds' WHERE issue_number=150`, int64((store.LaneDeliveryMax+time.Minute)/time.Second), int64((store.LaneDeliveryMax+time.Minute)/time.Second)))
	if f.blocker(t, 151) != 0 {
		t.Fatal("a delivery that stopped changing held the repository past LaneDeliveryMax")
	}
}

// A live work item that waits for its next stage request keeps the
// repository busy past the settle window (a slow hand-off is not a stop),
// for at most LaneMaxIdle.
func TestHandOffGapHoldsUntilMaxIdle(t *testing.T) {
	f := laneSetup(t)
	repo := f.poller.Config.Repository
	// Planned, no generation yet (execute-work still being delivered while
	// the worker restarts).
	waiting := f.workItem(t, repo, 160, "ready", 10)
	if f.blocker(t, 161) != 160 {
		t.Fatal("a planned work item waiting for its generation released the repository")
	}
	f.exec(t, `UPDATE work_items SET updated_at=clock_timestamp()-$1::bigint*interval '1 second' WHERE uuid=$2`, int64((store.LaneMaxIdle+time.Minute)/time.Second), waiting)
	if f.blocker(t, 161) != 0 {
		t.Fatal("a work item idle past LaneMaxIdle held the repository")
	}
	// A passed verification waiting 10 minutes for its review (review
	// capacity): busy; a lane that stopped 10 minutes ago is not.
	g := laneSetup(t)
	item := g.workItem(t, repo, 170, "running", 60)
	candidate := g.execution(t, repo, item, "stopped", 60)
	g.verified(t, candidate, 10)
	if g.blocker(t, 171) != 170 {
		t.Fatal("a verification waiting for its review released the repository")
	}
	g.exec(t, `UPDATE verification_requests SET state='failed',reason='rejected',proof=NULL,cleanup_state='complete'`)
	if g.blocker(t, 171) != 0 {
		t.Fatal("a lane that stopped held the repository past the settle window")
	}
}

// A quarantine holds until the operator withdraws the quarantined issue.
func TestQuarantineReleasedByWithdrawingTheIssue(t *testing.T) {
	f := laneSetup(t, 180, 181)
	repo := f.poller.Config.Repository
	f.scan(t)
	item := f.workItem(t, repo, 180, "running", 60)
	candidate := f.execution(t, repo, item, "stopped", 60)
	f.publication(t, repo, candidate, "failed", false, 60)
	if f.blocker(t, 181) != 180 {
		t.Fatal("a quarantined lane did not hold the repository")
	}
	issue := f.lanes.issues[180]
	issue.Labels = nil
	f.lanes.issues[180] = issue
	if result := f.scan(t); result.Recorded != 2 || f.recorded(t, 181) == "" || f.hold(t, 181) != 0 {
		t.Fatalf("scan after withdrawing the quarantined issue %+v", result)
	}
}

// With concurrent lanes on, holds left from before are released and none
// is counted.
func TestConcurrentLanesReleasesExistingHolds(t *testing.T) {
	f := laneSetup(t, 190, 191)
	if result := f.scan(t); result.Held != 1 || f.hold(t, 191) != 190 {
		t.Fatalf("held scan %+v", result)
	}
	f.poller.ConcurrentLanes = true
	if result := f.scan(t); result.Held != 0 || result.Recorded != 1 || f.hold(t, 191) != 0 {
		t.Fatalf("concurrent scan %+v", result)
	}
}

// A fresh merge request on a publication older than LaneHistory still holds
// the repository: downstream activity keeps the work item in view.
func TestFreshMergeOnAnOldPublicationHolds(t *testing.T) {
	f := laneSetup(t)
	repo := f.poller.Config.Repository
	old := int64(30 * 3600)
	item := f.workItem(t, repo, 230, "running", 30*60)
	candidate := f.execution(t, repo, item, "stopped", 30*60)
	f.exec(t, `UPDATE execution_requests SET expires_at=clock_timestamp()-$1::bigint*interval '1 second',claim_until=clock_timestamp()-$1::bigint*interval '1 second' WHERE id=$2`, old, candidate)
	f.reviewed(t, item, candidate, 30*60)
	f.publication(t, repo, candidate, "published", true, 30*60)
	if f.blocker(t, 231) != 0 {
		t.Fatal("an idle publication older than the history window held the repository")
	}
	// The merge loop queues a new attempt on it now.
	f.seed(t, fmt.Sprintf(`INSERT INTO merge_requests(id,publication_id,record_digest,gate_digest,authority_revision,payload_digest,payload,receipt,gate,policy,expires_at,state,created_at)
 SELECT 'merge-%s',publication_id,'%s','%s','%s','%s','\x01','\x01','\x01','\x01',clock_timestamp()+interval '10 minutes','queued',clock_timestamp() FROM published_records`,
		laneDigest("fresh"), laneDigest(1), laneDigest(2), f.policy.Revision(), laneDigest(3)))
	if f.blocker(t, 231) != 230 {
		t.Fatal("a fresh merge request on an old publication released the repository")
	}
}

// The relay marks a hand-off exhausted when it reserves the last attempt,
// before sending it: while that attempt holds its lease the lane is still
// pending, for the intake's own hand-off and for admission's.
func TestLastAttemptInFlightIsNotExhausted(t *testing.T) {
	f := laneSetup(t, 240, 241)
	if result := f.scan(t); len(result.Holds) != 1 || result.Holds[0].Blocker != 240 {
		t.Fatalf("first scan %+v", result)
	}
	event, revision, generation := f.head(t, 240)
	f.exec(t, `UPDATE authorized_outbox SET attempts=8,exhausted=true,lease_token=$2,lease_until=clock_timestamp()+interval '30 seconds' WHERE producer='intake' AND event_id=$1`, event, store.NewID())
	if f.blocker(t, 241) != 240 {
		t.Fatal("the intake hand-off's last attempt in flight released the repository")
	}
	f.exec(t, `UPDATE authorized_outbox SET lease_token=NULL,lease_until=NULL WHERE producer='intake' AND event_id=$1`, event)
	if f.blocker(t, 241) != 0 {
		t.Fatal("an exhausted intake hand-off held the repository")
	}
	// Admission accepted it; its last planning attempt is in flight.
	f.exec(t, `UPDATE authorized_outbox SET attempts=1,exhausted=false,published_at=clock_timestamp() WHERE producer='intake' AND event_id=$1`, event)
	f.seed(t, fmt.Sprintf(`INSERT INTO admissions(repository,issue_number,issue_revision,decision,risk,policy_version,correlation_id) VALUES('%s',240,'%s:%d','accepted','low','1.0.0','%s')`,
		f.poller.Config.Repository, revision, generation, event),
		fmt.Sprintf(`INSERT INTO authorized_outbox(producer,event_id,target,operation,receipt,payload,attempts,exhausted,lease_token,lease_until) VALUES('admission-controller','admission-%s','orchestrator','plan-admission','{}','\x01',8,true,'%s',clock_timestamp()+interval '30 seconds')`, event, store.NewID()))
	if f.blocker(t, 241) != 240 {
		t.Fatal("the planning hand-off's last attempt in flight released the repository")
	}
	f.exec(t, `UPDATE authorized_outbox SET lease_token=NULL,lease_until=NULL WHERE producer='admission-controller'`)
	if f.blocker(t, 241) != 0 {
		t.Fatal("an exhausted planning hand-off held the repository")
	}
}

// A revision of an issue whose own lane is active is never held, even when
// another issue's lane is active too (both started with concurrent lanes
// on, or before the upgrade). An issue without a lane of its own still
// waits.
func TestOwnLaneRevisionIsNeverHeldByAnotherLane(t *testing.T) {
	f := laneSetup(t, 250, 251)
	f.poller.ConcurrentLanes = true
	if result := f.scan(t); result.Recorded != 2 {
		t.Fatalf("concurrent scan %+v", result)
	}
	f.poller.ConcurrentLanes = false
	issue := f.lanes.issues[250]
	issue.Body += " edited"
	f.lanes.issues[250] = issue
	f.lanes.issues[252] = forge.Issue{ID: 1252, Number: 252, Title: "feat: lane fixture 252", Body: "Fixture body", State: "open",
		User: forge.Actor{ID: 42, Login: "fixture"}, Labels: []forge.Label{{Name: "ready"}}, UpdatedAt: time.Now().UTC()}
	result := f.scan(t)
	if result.Recorded != 1 || len(result.Holds) != 1 || result.Holds[0].Issue != 252 || result.Holds[0].Blocker != 250 {
		t.Fatalf("scan with two active lanes %+v", result)
	}
	if _, _, generation := f.head(t, 250); generation != 2 {
		t.Fatal("the own-lane revision was not recorded", generation)
	}
}

// A hold release that cannot be written is reported, not counted as no
// holds, with one lane per repository on and with concurrent lanes.
func TestFailedHoldReleaseIsReported(t *testing.T) {
	f := laneSetup(t, 260, 261)
	if result := f.scan(t); result.Held != 1 || result.HoldReleaseFailed {
		t.Fatalf("held scan %+v", result)
	}
	// The held issue loses its label, but the release cannot be written.
	issue := f.lanes.issues[261]
	issue.Labels = nil
	f.lanes.issues[261] = issue
	f.exec(t, `REVOKE UPDATE ON intake_lane_holds FROM aisdlc_intake`)
	if result := f.scan(t); !result.HoldReleaseFailed || f.hold(t, 261) != 260 {
		t.Fatalf("failed release not reported %+v", result)
	}
	f.poller.ConcurrentLanes = true
	if result := f.scan(t); !result.HoldReleaseFailed {
		t.Fatalf("failed concurrent release not reported %+v", result)
	}
	f.exec(t, `GRANT UPDATE(blocking_issue,held_since,observed_at,released_at) ON intake_lane_holds TO aisdlc_intake`)
	if result := f.scan(t); result.HoldReleaseFailed || f.hold(t, 261) != 0 {
		t.Fatalf("release after the grant %+v", result)
	}
}

// A recorded withdrawal ends the awaiting-merge condition at once: the merge
// loop selects only the issue's current intake generation, so the
// withdrawn issue's published pull request is never merged, even before
// planning blocks its work item.
func TestRecordedWithdrawalEndsAwaitingMerge(t *testing.T) {
	f := laneSetup(t, 270, 271)
	repo := f.poller.Config.Repository
	f.scan(t)
	item := f.workItem(t, repo, 270, "running", 60)
	candidate := f.execution(t, repo, item, "stopped", 60)
	f.exec(t, `UPDATE execution_requests SET claim_until=clock_timestamp()-interval '1 hour' WHERE id=$1`, candidate)
	f.reviewed(t, item, candidate, 20)
	f.publication(t, repo, candidate, "published", true, 15)
	if f.blocker(t, 271) != 270 {
		t.Fatal("a published pull request awaiting its merge did not hold the repository")
	}
	issue := f.lanes.issues[270]
	issue.Labels = nil
	f.lanes.issues[270] = issue
	// The scan records 270's withdrawal first (creation order), then 271.
	if result := f.scan(t); result.Recorded != 2 || f.recorded(t, 271) == "" || f.hold(t, 271) != 0 {
		t.Fatalf("scan after the withdrawal %+v", result)
	}
}

// Issue #1286: the trigger label removed and added again between two scans
// is a new labeled event on an unchanged, labeled issue. It is a new
// authorization, recorded (or held behind another issue's active lane)
// exactly as after a re-label with a scan in between; repeating the scan
// with the same event records nothing more.
func TestQuickRelabelBetweenScansIsANewAuthorization(t *testing.T) {
	for _, slow := range []bool{false, true} {
		for _, busy := range []bool{false, true} {
			name := map[bool]string{false: "quick", true: "slow"}[slow] + map[bool]string{false: "-free", true: "-busy"}[busy]
			t.Run(name, func(t *testing.T) {
				f := laneSetup(t, 280)
				repo := f.poller.Config.Repository
				if result := f.scan(t); result.Recorded != 1 {
					t.Fatalf("first scan %+v", result)
				}
				_, _, generation := f.head(t, 280)
				// 280's generation stopped and failed an hour ago.
				item := f.workItem(t, repo, 280, "failed", 60)
				f.execution(t, repo, item, "stopped", 60)
				f.exec(t, `UPDATE execution_requests SET claim_until=clock_timestamp()-interval '1 hour'`)
				if busy {
					// Another issue's generation is queued: its lane is active.
					other := f.workItem(t, repo, 281, "running", 0)
					f.execution(t, repo, other, "queued", 0)
				}
				issue := f.lanes.issues[280]
				if slow {
					issue.Labels = nil
					f.lanes.issues[280] = issue
					f.lanes.events[280] = 10
					if result := f.scan(t); result.Recorded != 1 {
						t.Fatalf("withdrawal scan %+v", result)
					}
					issue.Labels = []forge.Label{{Name: "ready"}}
					f.lanes.issues[280] = issue
				} else {
					generation-- // no withdrawal recorded in between
				}
				f.lanes.events[280] = 11
				for range 2 {
					result := f.scan(t)
					_, _, now := f.head(t, 280)
					if busy {
						if result.Recorded != 0 || len(result.Holds) != 1 || result.Holds[0].Issue != 280 || result.Holds[0].Blocker != 281 || f.hold(t, 280) != 281 {
							t.Fatalf("re-label not held %+v", result)
						}
						continue
					}
					if now != generation+2 || f.hold(t, 280) != 0 {
						t.Fatalf("re-label not recorded once %+v: generation %d", result, now)
					}
				}
			})
		}
	}
}
