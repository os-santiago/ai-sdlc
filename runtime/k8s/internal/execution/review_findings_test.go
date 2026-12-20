package execution

import (
	"context"
	"slices"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewresult"
)

const findingsFinal = "FINDING criterion=2 category=missing-test severity=blocking\nFINDING criterion=0 category=regression severity=major\nThe second criterion has no test, and the empty-name path now returns 500.\nVERDICT: request_changes"

func recordedFindings(t *testing.T, f *lifecycleFixture, review string) []reviewresult.Finding {
	t.Helper()
	rows, err := f.Admin.Pool.Query(`SELECT criterion,category,severity FROM review_findings WHERE review_id=$1 ORDER BY ordinal`, review)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []reviewresult.Finding
	for rows.Next() {
		var v reviewresult.Finding
		if err := rows.Scan(&v.Criterion, &v.Category, &v.Severity); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

// Issue #1504: a request for changes records its enumerated findings in
// the rejection's own transaction, readable by the verifier and never by
// the generator; no later transaction can add, change or remove one, and
// the reviewer's text stays only in the private feedback.
func TestReviewFindingsCommitWithTheRejectionOnly(t *testing.T) {
	f, db, r, c, summary := reviewFeedbackFixtureFinal(t, nil, findingsFinal)
	ctx := context.Background()
	findings := reviewresult.Findings(summary, 3)
	if err := db.RejectReviewWithFindings(ctx, c, summary, findings); err != nil {
		t.Fatal("rejection with findings", err)
	}
	want := []reviewresult.Finding{{Criterion: 2, Category: "missing-test", Severity: "blocking"}, {Criterion: 0, Category: "regression", Severity: "major"}}
	if got := recordedFindings(t, f, r.ID); !slices.Equal(got, want) {
		t.Fatalf("recorded %+v", got)
	}
	var state, reason string
	if f.Admin.Pool.QueryRow(`SELECT state,reason FROM review_runs WHERE id=$1`, r.ID).Scan(&state, &reason) != nil || state != "failed" || reason != "request-changes" {
		t.Fatal("rejection not recorded", state, reason)
	}
	var visible int
	if err := db.Pool.QueryRow(`SELECT count(*) FROM review_findings WHERE review_id=$1`, r.ID).Scan(&visible); err != nil || visible != 2 {
		t.Fatal("verifier cannot read its findings", visible, err)
	}
	if err := f.db.Pool.QueryRow(`SELECT count(*) FROM review_findings`).Scan(&visible); err == nil {
		t.Fatal("generator read review findings")
	}
	for _, statement := range []string{
		`INSERT INTO review_findings(review_id,ordinal,criterion,category,severity) VALUES('` + r.ID + `',3,1,'defect','minor')`,
		`UPDATE review_findings SET severity='minor'`,
		`DELETE FROM review_findings`,
	} {
		if _, err := db.Pool.Exec(statement); err == nil {
			t.Fatal("later findings write permitted", statement)
		}
	}
	// A later transaction that updates the run's cleanup metadata (the
	// verifier may) makes it the run row's xmin; it still cannot append a
	// finding to the committed rejection, which has a spare ordinal.
	tx, err := db.Pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var current bool
	if err := tx.QueryRowContext(ctx, `UPDATE review_runs SET cleanup_attempts=cleanup_attempts WHERE id=$1 RETURNING xmin=pg_current_xact_id()::xid`, r.ID).Scan(&current); err != nil || !current {
		_ = tx.Rollback()
		t.Fatal("later run metadata update not applied", current, err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO review_findings(review_id,ordinal,criterion,category,severity) VALUES($1,3,1,'defect','minor')`, r.ID); err == nil {
		_ = tx.Rollback()
		t.Fatal("finding appended after a later run metadata update")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if got := recordedFindings(t, f, r.ID); !slices.Equal(got, want) {
		t.Fatalf("findings changed %+v", got)
	}
}

// A findings insert the database refuses (a verifier whose grants predate
// migration 0086) never blocks the rejection: it is recorded without
// findings, so stop feedback and review repair work exactly as before.
func TestRefusedReviewFindingsNeverBlockTheRejection(t *testing.T) {
	f, db, r, c, _ := reviewFeedbackFixture(t)
	ctx := context.Background()
	summary := reviewresult.Result{Verdict: "request_changes", FinalMessage: "Add a boundary regression test.\nVERDICT: request_changes", Iterations: 2, ReadCalls: 1}
	if _, err := f.Admin.Pool.Exec(`REVOKE INSERT ON review_findings FROM aisdlc_verifier`); err != nil {
		t.Fatal(err)
	}
	if err := db.RejectReviewWithFindings(ctx, c, summary, []reviewresult.Finding{{Criterion: 1, Category: "defect", Severity: "major"}}); err != nil {
		t.Fatal("rejection blocked by refused findings", err)
	}
	if got := recordedFindings(t, f, r.ID); len(got) != 0 {
		t.Fatalf("findings %+v", got)
	}
	if record, err := db.ReadReviewFeedback(ctx, r.ID); err != nil || record.Decision.FinalMessage != summary.FinalMessage {
		t.Fatal("feedback not recorded", err)
	}
}

// droppedFindings reads ai_sdlc_review_findings_dropped_total.
func droppedFindings() float64 {
	v, _ := metrics.Default.Sample("ai_sdlc_review_findings_dropped_total")
	return v
}

// A refused findings insert counts as dropped only once the rejection
// commits: a rejection that rolls back after the refusal (its claim lapsed
// before commit) emits nothing, and a committed one emits exactly once.
func TestDroppedReviewFindingsCountOnlyCommittedRejections(t *testing.T) {
	findings := []reviewresult.Finding{{Criterion: 1, Category: "defect", Severity: "major"}}
	summary := reviewresult.Result{Verdict: "request_changes", FinalMessage: "Add a boundary regression test.\nVERDICT: request_changes", Iterations: 2, ReadCalls: 1}
	ctx := context.Background()

	f, db, r, c, _ := reviewFeedbackFixture(t)
	// The claim lapses when the run is stopped, so the final claim check
	// after the refused findings insert rolls the rejection back.
	for _, statement := range []string{
		`REVOKE INSERT ON review_findings FROM aisdlc_verifier`,
		`CREATE FUNCTION test_lapse_review_claim() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.claim_until := clock_timestamp() - interval '1 second'; RETURN NEW; END $$`,
		`CREATE TRIGGER test_lapse_review_claim BEFORE UPDATE OF state ON review_runs FOR EACH ROW WHEN (NEW.state = 'failed') EXECUTE FUNCTION test_lapse_review_claim()`,
	} {
		if _, err := f.Admin.Pool.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	dropTrigger := func() {
		_, _ = f.Admin.Pool.Exec(`DROP TRIGGER IF EXISTS test_lapse_review_claim ON review_runs`)
		_, _ = f.Admin.Pool.Exec(`DROP FUNCTION IF EXISTS test_lapse_review_claim()`)
	}
	t.Cleanup(dropTrigger)
	before := droppedFindings()
	err := db.RejectReviewWithFindings(ctx, c, summary, findings)
	dropTrigger()
	if err == nil {
		t.Fatal("rejection committed after its claim lapsed")
	}
	var state string
	if f.Admin.Pool.QueryRow(`SELECT state FROM review_runs WHERE id=$1`, r.ID).Scan(&state) != nil || state == "failed" {
		t.Fatal("rolled back rejection recorded", state)
	}
	if got := droppedFindings(); got != before {
		t.Fatalf("rolled back rejection counted dropped findings: %v -> %v", before, got)
	}

	f, db, _, c, _ = reviewFeedbackFixture(t)
	if _, err := f.Admin.Pool.Exec(`REVOKE INSERT ON review_findings FROM aisdlc_verifier`); err != nil {
		t.Fatal(err)
	}
	before = droppedFindings()
	if err := db.RejectReviewWithFindings(ctx, c, summary, findings); err != nil {
		t.Fatal("rejection blocked by refused findings", err)
	}
	if got := droppedFindings(); got != before+1 {
		t.Fatalf("committed rejection counted %v dropped findings, want 1", got-before)
	}
}
