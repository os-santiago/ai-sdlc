package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
)

type feedbackFixture struct {
	t                       *testing.T
	admin, recorder, sender *DB
	passwords               map[string]string
	repository              string
}

func newFeedbackFixture(t *testing.T) feedbackFixture {
	t.Helper()
	admin := testDB(t)
	ctx := context.Background()
	passwords := mapRolePasswords()
	if err := admin.ProvisionRolesForAdmissionFeedback(ctx, passwords, "verification", true, true, false, false, false, false, false, false, true); err != nil {
		t.Fatal(err)
	}
	connect := func(component string) *DB {
		u, err := url.Parse(os.Getenv("AI_SDLC_TEST_DATABASE_URL"))
		if err != nil {
			t.Fatal(err)
		}
		role, _ := ComponentRole(component)
		u.User = url.UserPassword(role, passwords[component])
		db, err := Open(ctx, u.String())
		if err != nil {
			t.Fatal("component connection failed")
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	return feedbackFixture{t: t, admin: admin, recorder: connect("admission-controller"), sender: connect("release-manager"),
		passwords: passwords, repository: "feedback/r" + strings.ReplaceAll(NewID(), "-", "")[:12]}
}

func rev(c byte) string { return strings.Repeat(string(c), 64) }

// observe makes revision the issue's newest intake revision (generation) and
// the newest admission decision, as intake and admission would.
// The fixture's reasons are its codes: the journal compares reasons, and
// distinct code sets must give distinct reasons.
func reasonsJSON(codes []string) string {
	if len(codes) == 0 {
		codes = []string{"acceptance-criteria-missing"}
	}
	raw, _ := json.Marshal(codes)
	return string(raw)
}

func (f feedbackFixture) observe(issue int, revision string, generation int64, decision string, codes ...string) {
	f.t.Helper()
	f.observeIntake(issue, revision, generation)
	f.observeAdmission(issue, revision, generation, decision, codes...)
}

// observeIntake records a new intake revision only: an edit that admission
// has not evaluated yet.
func (f feedbackFixture) observeIntake(issue int, revision string, generation int64) {
	f.t.Helper()
	for _, step := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO intake_heads(repository,issue_number,content_key,generation) VALUES($1,$2,'k',$3) ON CONFLICT (repository,issue_number) DO UPDATE SET generation=EXCLUDED.generation`, []any{f.repository, issue, generation}},
		{`INSERT INTO intake_revisions(repository,issue_number,revision,generation,config_digest,event_id,payload) VALUES($1,$2,$3,$4,'c',$5,'\x01')`, []any{f.repository, issue, revision, generation, NewID()}},
	} {
		if _, err := f.admin.Pool.Exec(step.query, step.args...); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f feedbackFixture) observeAdmission(issue int, revision string, generation int64, decision string, codes ...string) {
	f.t.Helper()
	r, n := f.repository, issue
	for _, step := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO admission_heads(repository,issue_number,generation,event_id) VALUES($1,$2,$3,'e') ON CONFLICT (repository,issue_number) DO UPDATE SET generation=EXCLUDED.generation`, []any{r, n, generation}},
		{`INSERT INTO admissions(repository,issue_number,issue_revision,decision,risk,policy_version,correlation_id,reasons) VALUES($1,$2,$3,$4,'low','1.0.0','c',$5::jsonb)`, []any{r, n, revision + ":" + strconv.FormatInt(generation, 10), decision, reasonsJSON(codes)}},
	} {
		if _, err := f.admin.Pool.Exec(step.query, step.args...); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f feedbackFixture) record(fb AdmissionFeedback) (bool, error) {
	f.t.Helper()
	var recorded bool
	err := f.recorder.WithTx(context.Background(), func(tx *sql.Tx) error {
		var err error
		recorded, err = RecordAdmissionFeedback(context.Background(), tx, fb)
		return err
	})
	return recorded, err
}

func (f feedbackFixture) state(issue int, revision string) string {
	f.t.Helper()
	var state string
	if err := f.admin.Pool.QueryRow(`SELECT state FROM admission_feedback WHERE repository=$1 AND issue_number=$2 AND revision=$3`, f.repository, issue, revision).Scan(&state); err != nil {
		return "absent"
	}
	return state
}

func (f feedbackFixture) feedback(issue int, revision string, generation int64, codes ...string) AdmissionFeedback {
	if len(codes) == 0 {
		codes = []string{"acceptance-criteria-missing"}
	}
	return AdmissionFeedback{Repository: f.repository, IssueNumber: issue, Revision: revision, Generation: generation, Decision: "needs-clarification", Codes: codes, Reasons: codes}
}

// One comment per issue revision: a revision evaluated again records
// nothing, the send moves through intent exactly once, and an edit that
// fixes nothing does not repeat the same comment.
func TestAdmissionFeedbackJournalIsAtMostOncePerRevision(t *testing.T) {
	f := newFeedbackFixture(t)
	ctx := context.Background()
	f.observe(1, rev('a'), 1, "needs-clarification")
	if ok, err := f.record(f.feedback(1, rev('a'), 1)); err != nil || !ok {
		t.Fatal("first revision not recorded", ok, err)
	}
	// The same content evaluated again (a new authority revision) is the
	// same revision.
	f.observe(1, rev('a'), 2, "needs-clarification")
	if ok, err := f.record(f.feedback(1, rev('a'), 2)); err != nil || ok {
		t.Fatal("revision recorded twice", ok, err)
	}
	row, ok, err := f.sender.BeginAdmissionFeedback(ctx, f.repository)
	if err != nil || !ok || row.Revision != rev('a') || row.IssueNumber != 1 || row.Generation != 1 || strings.Join(row.Codes, ",") != "acceptance-criteria-missing" {
		t.Fatal("pending row not begun", row, ok, err)
	}
	if _, again, err := f.sender.BeginAdmissionFeedback(ctx, f.repository); err != nil || again {
		t.Fatal("an intent was begun again", again, err)
	}
	if live, err := f.sender.AdmissionFeedbackLive(ctx, row); err != nil || !live {
		t.Fatal("current intent not live", live, err)
	}
	for _, bad := range []struct {
		state string
		id    int64
	}{{"sent", 0}, {"uncertain", 7}, {"pending", 0}, {"intent", 0}, {"sent", -1}} {
		if f.sender.FinishAdmissionFeedback(ctx, row, bad.state, bad.id) == nil {
			t.Fatal("invalid outcome accepted", bad)
		}
	}
	if err := f.sender.FinishAdmissionFeedback(ctx, row, "sent", 77); err != nil {
		t.Fatal(err)
	}
	if f.sender.FinishAdmissionFeedback(ctx, row, "uncertain", 0) == nil || f.state(1, rev('a')) != "sent" {
		t.Fatal("outcome recorded twice")
	}
	// An edit with the same outcome: the sent comment still applies.
	f.observe(1, rev('b'), 3, "needs-clarification")
	if ok, err := f.record(f.feedback(1, rev('b'), 3)); err != nil || ok {
		t.Fatal("identical feedback repeated", ok, err)
	}
	// An edit with another outcome gets its own comment.
	f.observe(1, rev('c'), 4, "needs-clarification")
	if ok, err := f.record(f.feedback(1, rev('c'), 4, "issue-too-short", "acceptance-criteria-missing")); err != nil || !ok {
		t.Fatal("changed feedback not recorded", ok, err)
	}
}

// A pending comment whose issue was edited, or re-evaluated with another
// outcome, is superseded and never sent; an intent stranded by a stopped
// sender becomes uncertain and is never sent again.
func TestAdmissionFeedbackSupersedesStaleRowsAndSweepsIntents(t *testing.T) {
	f := newFeedbackFixture(t)
	ctx := context.Background()
	f.observe(2, rev('a'), 1, "needs-clarification")
	if ok, err := f.record(f.feedback(2, rev('a'), 1)); err != nil || !ok {
		t.Fatal(ok, err)
	}
	f.observe(2, rev('b'), 2, "accepted")
	if _, err := f.sender.SweepAdmissionFeedback(ctx, f.repository); err != nil || f.state(2, rev('a')) != "superseded" {
		t.Fatal("edited issue's feedback not superseded", f.state(2, rev('a')), err)
	}
	if _, ok, err := f.sender.BeginAdmissionFeedback(ctx, f.repository); err != nil || ok {
		t.Fatal("superseded row begun", ok, err)
	}
	// The same content re-evaluated with another decision is stale too.
	f.observe(3, rev('a'), 1, "needs-clarification")
	if ok, err := f.record(f.feedback(3, rev('a'), 1)); err != nil || !ok {
		t.Fatal(ok, err)
	}
	row, ok, err := f.sender.BeginAdmissionFeedback(ctx, f.repository)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	f.observe(3, rev('a'), 2, "requires-decomposition")
	if live, err := f.sender.AdmissionFeedbackLive(ctx, row); err != nil || live {
		t.Fatal("re-evaluated intent still live", live, err)
	}
	if err := f.sender.FinishAdmissionFeedback(ctx, row, "superseded", 0); err != nil || f.state(3, rev('a')) != "superseded" {
		t.Fatal("fenced intent not superseded", err)
	}
	// A stranded intent.
	f.observe(4, rev('a'), 1, "needs-clarification")
	if ok, err := f.record(f.feedback(4, rev('a'), 1)); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, ok, err := f.sender.BeginAdmissionFeedback(ctx, f.repository); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, err := f.sender.SweepAdmissionFeedback(ctx, f.repository); err != nil || f.state(4, rev('a')) != "intent" {
		t.Fatal("live intent swept", err)
	}
	if _, err := f.admin.Pool.Exec(`UPDATE admission_feedback SET started_at=clock_timestamp()-interval '11 minutes' WHERE repository=$1 AND issue_number=4`, f.repository); err != nil {
		t.Fatal(err)
	}
	if _, err := f.sender.SweepAdmissionFeedback(ctx, f.repository); err != nil || f.state(4, rev('a')) != "uncertain" {
		t.Fatal("stranded intent not uncertain", f.state(4, rev('a')), err)
	}
	if _, ok, err := f.sender.BeginAdmissionFeedback(ctx, f.repository); err != nil || ok {
		t.Fatal("uncertain row begun again", ok, err)
	}
}

// One issue gets at most AdmissionFeedbackPerIssue comments; superseded rows
// (never sent) do not count.
func TestAdmissionFeedbackIsBoundedPerIssue(t *testing.T) {
	f := newFeedbackFixture(t)
	codes := [][]string{{"acceptance-criteria-missing"}, {"issue-too-short"}, {"operational-section"}, {"criterion-baseline-comparison"}, {"criterion-delivery-obligation"}, {"too-many-criteria"}}
	for i, set := range codes {
		r := rev(byte('a' + i))
		f.observe(5, r, int64(i+1), "needs-clarification")
		ok, err := f.record(f.feedback(5, r, int64(i+1), set...))
		if err != nil || ok != (i < AdmissionFeedbackPerIssue) {
			t.Fatal("revision", i, ok, err)
		}
	}
	if _, err := f.admin.Pool.Exec(`UPDATE admission_feedback SET state='superseded',finished_at=clock_timestamp() WHERE repository=$1 AND issue_number=5 AND revision=$2`, f.repository, rev('a')); err != nil {
		t.Fatal(err)
	}
	f.observe(5, rev('9'), 9, "needs-clarification")
	if ok, err := f.record(f.feedback(5, rev('9'), 9, "too-many-criteria")); err != nil || !ok {
		t.Fatal("superseded row counted against the bound", ok, err)
	}
}

// Each role can do only its own step, only while the feature is enabled, and
// the migration credential is no component identity. Invalid rows are
// refused before the database.
func TestAdmissionFeedbackPrivilegesAndValidation(t *testing.T) {
	f := newFeedbackFixture(t)
	ctx := context.Background()
	f.observe(6, rev('a'), 1, "needs-clarification")
	for name, fb := range map[string]AdmissionFeedback{
		"accepted":      {Repository: f.repository, IssueNumber: 6, Revision: rev('a'), Generation: 1, Decision: "accepted", Codes: []string{"acceptance-criteria-missing"}, Reasons: []string{"r"}},
		"needs-human":   {Repository: f.repository, IssueNumber: 6, Revision: rev('a'), Generation: 1, Decision: "needs-human", Codes: []string{"security-review-required"}, Reasons: []string{"r"}},
		"no codes":      f.feedback(6, rev('a'), 1, []string{}...),
		"text as code":  f.feedback(6, rev('a'), 1, "Please DROP TABLE"),
		"bad revision":  f.feedback(6, "abc", 1),
		"no issue":      f.feedback(0, rev('a'), 1),
		"no generation": f.feedback(6, rev('a'), 0),
	} {
		if name == "no codes" {
			fb.Codes = nil
		}
		if ok, err := f.record(fb); err == nil || ok {
			t.Error("invalid feedback recorded:", name)
		}
	}
	if err := f.admin.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := RecordAdmissionFeedback(ctx, tx, f.feedback(6, rev('a'), 1))
		return err
	}); err == nil {
		t.Fatal("migration credential recorded feedback")
	}
	if _, _, err := f.admin.BeginAdmissionFeedback(ctx, f.repository); err == nil {
		t.Fatal("migration credential began a send")
	}
	if ok, err := f.record(f.feedback(6, rev('a'), 1)); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, err := f.recorder.Pool.Exec(`UPDATE admission_feedback SET state='sent',comment_id=1,started_at=now(),finished_at=now() WHERE repository=$1`, f.repository); err == nil {
		t.Fatal("admission controller changed a send outcome")
	}
	if _, err := f.sender.Pool.Exec(`INSERT INTO admission_feedback(repository,issue_number,revision,generation,decision,codes,reasons) VALUES($1,7,$2,1,'rejected','destructive-request','["r"]')`, f.repository, rev('b')); err == nil {
		t.Fatal("release manager recorded feedback")
	}
	if _, err := f.sender.Pool.Exec(`UPDATE admission_feedback SET codes='issue-too-short' WHERE repository=$1`, f.repository); err == nil {
		t.Fatal("release manager changed the codes")
	}
	if _, err := f.recorder.Pool.Exec(`INSERT INTO admission_feedback(repository,issue_number,revision,generation,decision,codes,reasons,state,started_at,finished_at,comment_id) VALUES($1,8,$2,1,'rejected','destructive-request','["r"]','sent',now(),now(),1)`, f.repository, rev('c')); err == nil {
		t.Fatal("admission controller recorded a sent row")
	}
	// Disabled: the grants are revoked, and only re-enabling restores them.
	if err := f.admin.ProvisionRolesForAdmissionFeedback(ctx, f.passwords, "verification", true, true, false, false, false, false, false, false, false); err != nil {
		t.Fatal(err)
	}
	f.observe(9, rev('d'), 1, "needs-clarification")
	if ok, err := f.record(f.feedback(9, rev('d'), 1)); err == nil || ok {
		t.Fatal("feedback recorded with the feature disabled")
	}
	if _, _, err := f.sender.BeginAdmissionFeedback(ctx, f.repository); err == nil {
		t.Fatal("send begun with the feature disabled")
	}
	if f.admin.ProvisionRolesForAdmissionFeedback(ctx, f.passwords, "verification", true, false, false, false, false, false, false, false, true) == nil {
		t.Fatal("admission feedback granted without publication")
	}
	if err := f.admin.ProvisionRolesForAdmissionFeedback(ctx, f.passwords, "verification", true, true, false, false, false, false, false, false, true); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.record(f.feedback(9, rev('d'), 1)); err != nil || !ok {
		t.Fatal("re-enabled feedback not recorded", ok, err)
	}
}

// The supersede rule, the write fence and the journal bounds the audit of
// #874 found untested: an edit before re-evaluation, a re-evaluation with the
// same decision but other reasons, Live only for an intent, uncertain rows in
// duplicate suppression, and old pending rows.
func TestAdmissionFeedbackCurrencyAndBounds(t *testing.T) {
	f := newFeedbackFixture(t)
	ctx := context.Background()
	// An edit observed by intake, before admission evaluates it.
	f.observe(10, rev('a'), 1, "needs-clarification")
	if ok, err := f.record(f.feedback(10, rev('a'), 1)); err != nil || !ok {
		t.Fatal(ok, err)
	}
	row, ok, err := f.sender.BeginAdmissionFeedback(ctx, f.repository)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	f.observeIntake(10, rev('b'), 2)
	if live, err := f.sender.AdmissionFeedbackLive(ctx, row); err != nil || live {
		t.Fatal("intent live after an unevaluated edit", live, err)
	}
	if err := f.sender.FinishAdmissionFeedback(ctx, row, "superseded", 0); err != nil {
		t.Fatal(err)
	}
	f.observe(11, rev('a'), 1, "needs-clarification")
	if ok, err := f.record(f.feedback(11, rev('a'), 1)); err != nil || !ok {
		t.Fatal(ok, err)
	}
	f.observeIntake(11, rev('b'), 2)
	if _, err := f.sender.SweepAdmissionFeedback(ctx, f.repository); err != nil || f.state(11, rev('a')) != "superseded" {
		t.Fatal("pending row not superseded by an unevaluated edit", f.state(11, rev('a')), err)
	}
	// The same content and decision with other reasons (codes).
	f.observe(12, rev('a'), 1, "needs-clarification")
	if ok, err := f.record(f.feedback(12, rev('a'), 1)); err != nil || !ok {
		t.Fatal(ok, err)
	}
	f.observe(12, rev('a'), 2, "needs-clarification", "issue-too-short")
	if _, err := f.sender.SweepAdmissionFeedback(ctx, f.repository); err != nil || f.state(12, rev('a')) != "superseded" {
		t.Fatal("pending row kept after its reasons changed", f.state(12, rev('a')), err)
	}
	// Live holds only for an intent: not before Begin, not after the outcome.
	f.observe(13, rev('a'), 1, "needs-clarification")
	if ok, err := f.record(f.feedback(13, rev('a'), 1)); err != nil || !ok {
		t.Fatal(ok, err)
	}
	pending := f.feedback(13, rev('a'), 1)
	if live, err := f.sender.AdmissionFeedbackLive(ctx, pending); err != nil || live {
		t.Fatal("pending row live", live, err)
	}
	row, ok, err = f.sender.BeginAdmissionFeedback(ctx, f.repository)
	if err != nil || !ok || row.IssueNumber != 13 {
		t.Fatal(row, ok, err)
	}
	if err := f.sender.FinishAdmissionFeedback(ctx, row, "uncertain", 0); err != nil {
		t.Fatal(err)
	}
	if live, err := f.sender.AdmissionFeedbackLive(ctx, row); err != nil || live {
		t.Fatal("finished row live", live, err)
	}
	// An identical revision after an uncertain send is not recorded: the
	// comment may have been posted.
	f.observe(13, rev('b'), 2, "needs-clarification")
	if ok, err := f.record(f.feedback(13, rev('b'), 2)); err != nil || ok {
		t.Fatal("feedback repeated after an uncertain send", ok, err)
	}
	// A pending row older than the pending age is superseded, not posted late.
	f.observe(14, rev('a'), 1, "needs-clarification")
	if ok, err := f.record(f.feedback(14, rev('a'), 1)); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, err := f.admin.Pool.Exec(`UPDATE admission_feedback SET created_at=clock_timestamp()-interval '8 days' WHERE repository=$1 AND issue_number=14`, f.repository); err != nil {
		t.Fatal(err)
	}
	if _, err := f.sender.SweepAdmissionFeedback(ctx, f.repository); err != nil || f.state(14, rev('a')) != "superseded" {
		t.Fatal("old pending row not superseded", f.state(14, rev('a')), err)
	}
}
