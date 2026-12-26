package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// These tests cover the dependency disposition journal (migration 0102,
// issue #1732 stage 3) through the provisioned intake and worker roles, so
// they exercise its policies, the column grants and the shape checks.

func dispositionRevision(c byte) string { return strings.Repeat(string(c), 64) }

func (f readinessFixture) requestDisposition(issue int, revision, body, authority string) (Disposition, error) {
	var d Disposition
	err := f.intake.WithTx(context.Background(), func(tx *sql.Tx) error {
		var err error
		d, err = RequestDisposition(context.Background(), tx, DispositionRequest{Repository: f.repository, Issue: issue, ContentRevision: revision,
			BodySHA256: body, BaseRevision: readinessBase('a'), AuthorityRevision: authority})
		return err
	})
	return d, err
}

func (f readinessFixture) dispositionState(issue int) (state, release string) {
	f.t.Helper()
	if err := f.admin.Pool.QueryRow(`SELECT state,release_reason FROM dependency_dispositions WHERE repository=$1 AND issue_number=$2 AND state<>'superseded'`, f.repository, issue).Scan(&state, &release); err != nil {
		f.t.Fatal(err)
	}
	return
}

var dispositionSummary = json.RawMessage(`{"outcome":"not_affected","reason":""}`)

// The worker claims a pending row of its own policy, one at a time per
// repository, under a lease capped at the row's bound and a fresh nonce;
// renews it and records the verdict once. A wrong nonce, an invalid outcome
// or a second decision records nothing.
func TestDispositionJournalClaimRenewDecide(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	authority := dispositionRevision('a')
	if _, err := f.requestDisposition(1, dispositionRevision('1'), dispositionRevision('b'), authority); err != nil {
		t.Fatal(err)
	}
	if _, err := f.requestDisposition(2, dispositionRevision('2'), dispositionRevision('b'), authority); err != nil {
		t.Fatal(err)
	}
	if _, found, err := f.worker.ClaimDisposition(ctx, f.repository, dispositionRevision('f'), 10*time.Minute); err != nil || found {
		t.Fatal("a row of another policy was claimed", found, err)
	}
	claim, found, err := f.worker.ClaimDisposition(ctx, f.repository, authority, 10*time.Minute)
	if err != nil || !found || claim.Issue != 1 || claim.Request != 1 || len(claim.Nonce) != 16 || claim.Until.After(claim.ExpiresAt) || claim.BaseRevision != readinessBase('a') {
		t.Fatal(claim, found, err)
	}
	if _, found, _ := f.worker.ClaimDisposition(ctx, f.repository, authority, 10*time.Minute); found {
		t.Fatal("a second run of the repository was claimed while one runs")
	}
	if renewed, err := f.worker.RenewDisposition(ctx, claim, 2*DispositionBound); err == nil {
		t.Fatal("a lease longer than the bound was renewed", renewed)
	}
	renewed, err := f.worker.RenewDisposition(ctx, claim, DispositionBound)
	if err != nil || renewed.Until.After(claim.ExpiresAt) {
		t.Fatal("renewal not capped at the bound", renewed.Until, claim.ExpiresAt, err)
	}
	wrong := claim
	wrong.Nonce = "ffffffffffffffff"
	outcome := DispositionOutcome{Verdict: VerdictNotAffected, Summary: dispositionSummary, PipelineRun: "ai-sdlc-disposition-" + claim.Nonce}
	if f.worker.DecideDisposition(ctx, wrong, outcome) == nil {
		t.Fatal("a decision under another nonce was recorded")
	}
	for _, bad := range []DispositionOutcome{
		{Verdict: "maybe", Summary: dispositionSummary, PipelineRun: "r"},
		{Verdict: VerdictNotAffected, Reason: "resolution-failed", Summary: dispositionSummary, PipelineRun: "r"},
		{Verdict: VerdictUndetermined, Summary: dispositionSummary, PipelineRun: "r"},
		{Verdict: VerdictAffected, Summary: json.RawMessage(`[1]`), PipelineRun: "r"},
		{Verdict: VerdictAffected, Summary: json.RawMessage(`{"x":"` + strings.Repeat("y", MaxDispositionSummaryBytes) + `"}`), PipelineRun: "r"},
		{Verdict: VerdictAffected, Summary: dispositionSummary, PipelineRun: "Bad_Name"},
	} {
		if f.worker.DecideDisposition(ctx, claim, bad) == nil {
			t.Fatal("an invalid outcome was recorded", bad.Verdict, bad.Reason, string(bad.PipelineRun))
		}
	}
	if err := f.worker.DecideDisposition(ctx, claim, outcome); err != nil {
		t.Fatal(err)
	}
	if state, _ := f.dispositionState(1); state != DispositionDecided {
		t.Fatal("not decided", state)
	}
	if f.worker.DecideDisposition(ctx, claim, outcome) == nil {
		t.Fatal("a row was decided twice")
	}
	// The decided row no longer runs: the next row is claimed.
	if next, found, err := f.worker.ClaimDisposition(ctx, f.repository, authority, 10*time.Minute); err != nil || !found || next.Issue != 2 {
		t.Fatal(next, found, err)
	}
}

// A row too close to its bound is never claimed, a lapsed lease is never
// claimed again and records no verdict, and it no longer blocks the
// repository's next row.
func TestDispositionClaimBoundsAndLapsedLease(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	authority := dispositionRevision('a')
	if _, err := f.requestDisposition(1, dispositionRevision('1'), dispositionRevision('b'), authority); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.Pool.Exec(`UPDATE dependency_dispositions SET expires_at=clock_timestamp()+interval '4 minutes' WHERE repository=$1`, f.repository); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := f.worker.ClaimDisposition(ctx, f.repository, authority, 10*time.Minute); found {
		t.Fatal("a row within MinDispositionRun of its bound was claimed")
	}
	if _, err := f.admin.Pool.Exec(`UPDATE dependency_dispositions SET expires_at=clock_timestamp()+interval '1 hour' WHERE repository=$1`, f.repository); err != nil {
		t.Fatal(err)
	}
	claim, found, err := f.worker.ClaimDisposition(ctx, f.repository, authority, time.Minute)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	if _, err := f.admin.Pool.Exec(`UPDATE dependency_dispositions SET lease_until=clock_timestamp()-interval '1 second' WHERE repository=$1`, f.repository); err != nil {
		t.Fatal(err)
	}
	if f.worker.DecideDisposition(ctx, claim, DispositionOutcome{Verdict: VerdictAffected, Summary: dispositionSummary, PipelineRun: "r"}) == nil {
		t.Fatal("a lapsed lease recorded a verdict")
	}
	if _, err := f.worker.RenewDisposition(ctx, claim, time.Minute); err == nil {
		t.Fatal("a lapsed lease was renewed")
	}
	if _, err := f.requestDisposition(2, dispositionRevision('2'), dispositionRevision('b'), authority); err != nil {
		t.Fatal(err)
	}
	next, found, err := f.worker.ClaimDisposition(ctx, f.repository, authority, time.Minute)
	if err != nil || !found || next.Issue != 2 {
		t.Fatal("the lapsed row was claimed again, or still blocks the repository", next, found, err)
	}
}

// One live row per issue and revision: a second request is refused while
// the row is live; once superseded, the revision is requested again as its
// next request. Supersede leaves terminal rows alone.
func TestDispositionLiveRowPerRevision(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	authority := dispositionRevision('a')
	if _, err := f.requestDisposition(1, dispositionRevision('1'), dispositionRevision('b'), authority); err != nil {
		t.Fatal(err)
	}
	if _, err := f.requestDisposition(1, dispositionRevision('1'), dispositionRevision('b'), authority); err == nil {
		t.Fatal("a second live row of one revision was recorded")
	}
	err := f.intake.WithTx(ctx, func(tx *sql.Tx) error {
		if err := LockDispositionHold(ctx, tx, f.repository, 1); err != nil {
			return err
		}
		n, err := SupersedeDispositions(ctx, tx, f.repository, 1, dispositionRevision('2'), SupersededRevision)
		if err != nil || n != 1 {
			t.Fatal("open row not superseded", n, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	again, err := f.requestDisposition(1, dispositionRevision('1'), dispositionRevision('b'), authority)
	if err != nil || again.Request != 2 || again.State != DispositionPending || !again.ExpiresAt.After(again.RequestedAt) {
		t.Fatal(again, err)
	}
}

// The comment intent is recorded with the terminal row, once per issue,
// body digest, base revision and template: a second not_affected revision
// of the same body on the same base records no second intent.
func TestDispositionSettleRecordsOneIntentPerKey(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	authority := dispositionRevision('a')
	body := dispositionRevision('b')
	for i, revision := range []string{dispositionRevision('1'), dispositionRevision('2')} {
		if _, err := f.requestDisposition(7, revision, body, authority); err != nil {
			t.Fatal(err)
		}
		claim, found, err := f.worker.ClaimDisposition(ctx, f.repository, authority, 10*time.Minute)
		if err != nil || !found {
			t.Fatal(found, err)
		}
		if err := f.worker.DecideDisposition(ctx, claim, DispositionOutcome{Verdict: VerdictNotAffected, Summary: dispositionSummary, PipelineRun: "r"}); err != nil {
			t.Fatal(err)
		}
		var fresh bool
		err = f.intake.WithTx(ctx, func(tx *sql.Tx) error {
			var err error
			fresh, err = SettleNotAffected(ctx, tx, claim.DispositionKey)
			return err
		})
		if err != nil || fresh != (i == 0) {
			t.Fatal("intent", i, fresh, err)
		}
		err = f.intake.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := SettleNotAffected(ctx, tx, claim.DispositionKey)
			return err
		})
		if err == nil {
			t.Fatal("a terminal row was settled twice")
		}
	}
	var intents int
	if err := f.admin.Pool.QueryRow(`SELECT count(*) FROM disposition_feedback WHERE repository=$1 AND issue_number=7`, f.repository).Scan(&intents); err != nil || intents != 1 {
		t.Fatal(intents, err)
	}
}

// Each role writes only its own transitions: the intake never writes a
// verdict, a summary or a decided state; the worker never inserts, never
// releases, never touches a decided or terminal row; nobody deletes.
func TestDispositionRolesWriteOnlyTheirTransitions(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	authority := dispositionRevision('a')
	if _, err := f.requestDisposition(1, dispositionRevision('1'), dispositionRevision('b'), authority); err != nil {
		t.Fatal(err)
	}
	denied := func(db *DB, statement string) {
		t.Helper()
		result, err := db.Pool.ExecContext(ctx, statement, f.repository)
		if err == nil {
			if n, _ := result.RowsAffected(); n == 0 {
				return
			}
			t.Fatal("allowed:", statement)
		}
	}
	for _, s := range []string{
		`UPDATE dependency_dispositions SET verdict='not_affected' WHERE repository=$1`,
		`UPDATE dependency_dispositions SET summary='{}' WHERE repository=$1`,
		`UPDATE dependency_dispositions SET nonce='0123456789abcdef' WHERE repository=$1`,
		`UPDATE dependency_dispositions SET state='decided' WHERE repository=$1`,
		`UPDATE dependency_dispositions SET state='not-affected',finished_at=clock_timestamp() WHERE repository=$1`,
		`DELETE FROM dependency_dispositions WHERE repository=$1`,
		`INSERT INTO dependency_dispositions(repository,issue_number,content_revision,body_sha256,base_revision,authority_revision,expires_at,state)
 VALUES($1,2,'` + dispositionRevision('2') + `','` + dispositionRevision('b') + `','` + readinessBase('a') + `','` + authority + `',clock_timestamp()+interval '1 hour','running')`,
	} {
		denied(f.intake, s)
	}
	for _, s := range []string{
		`INSERT INTO dependency_dispositions(repository,issue_number,content_revision,body_sha256,base_revision,authority_revision,expires_at)
 VALUES($1,3,'` + dispositionRevision('3') + `','` + dispositionRevision('b') + `','` + readinessBase('a') + `','` + authority + `',clock_timestamp()+interval '1 hour')`,
		`UPDATE dependency_dispositions SET release_reason='disabled' WHERE repository=$1`,
		`UPDATE dependency_dispositions SET state='to-generation' WHERE repository=$1`,
		`UPDATE dependency_dispositions SET finished_at=clock_timestamp() WHERE repository=$1`,
		`DELETE FROM dependency_dispositions WHERE repository=$1`,
		`INSERT INTO disposition_feedback(repository,issue_number,body_sha256,base_revision,template,content_revision,request)
 VALUES($1,1,'` + dispositionRevision('b') + `','` + readinessBase('a') + `','not-affected-v1','` + dispositionRevision('1') + `',1)`,
	} {
		denied(f.worker, s)
	}
	claim, found, err := f.worker.ClaimDisposition(ctx, f.repository, authority, 10*time.Minute)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	if err := f.worker.DecideDisposition(ctx, claim, DispositionOutcome{Verdict: VerdictNotAffected, Summary: dispositionSummary, PipelineRun: "r"}); err != nil {
		t.Fatal(err)
	}
	// A decided row is the intake's: the worker cannot move it back.
	denied(f.worker, `UPDATE dependency_dispositions SET state='running',lease_token='00000000-0000-0000-0000-000000000000',lease_until=clock_timestamp()+interval '1 minute' WHERE repository=$1`)
	denied(f.worker, `UPDATE dependency_dispositions SET verdict='affected' WHERE repository=$1`)
	if state, _ := f.dispositionState(1); state != DispositionDecided {
		t.Fatal("a role moved a decided row", state)
	}
}
