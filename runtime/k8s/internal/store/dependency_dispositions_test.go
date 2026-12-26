package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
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
	f.seedDisposition(1, `expires_at=clock_timestamp()+interval '4 minutes'`)
	if _, found, _ := f.worker.ClaimDisposition(ctx, f.repository, authority, 10*time.Minute); found {
		t.Fatal("a row within MinDispositionRun of its bound was claimed")
	}
	f.seedDisposition(1, `expires_at=clock_timestamp()+interval '1 hour'`)
	claim, found, err := f.worker.ClaimDisposition(ctx, f.repository, authority, time.Minute)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	f.seedDisposition(1, `lease_until=clock_timestamp()-interval '1 second'`)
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

// Two workers claiming at once take one row between them: the
// per-repository advisory lock serializes the claims, so the second sees
// the first's running row and claims nothing (LOW-3 of the #1796 audit).
func TestDispositionTwoClaimersTakeOneRow(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	authority := dispositionRevision('a')
	for round := 0; round < 10; round++ {
		for _, issue := range []int{100 + 2*round, 101 + 2*round} {
			if _, err := f.requestDisposition(issue, dispositionRevision('1'), dispositionRevision('b'), authority); err != nil {
				t.Fatal(err)
			}
		}
		start := make(chan struct{})
		type result struct {
			claim DispositionClaim
			found bool
			err   error
		}
		results := make(chan result, 2)
		for i := 0; i < 2; i++ {
			go func() {
				<-start
				claim, found, err := f.worker.ClaimDisposition(ctx, f.repository, authority, 10*time.Minute)
				results <- result{claim, found, err}
			}()
		}
		close(start)
		var claims []DispositionClaim
		for i := 0; i < 2; i++ {
			r := <-results
			if r.err != nil {
				t.Fatal(r.err)
			}
			if r.found {
				claims = append(claims, r.claim)
			}
		}
		var running int
		if err := f.admin.Pool.QueryRow(`SELECT count(*) FROM dependency_dispositions WHERE repository=$1 AND state='running'`, f.repository).Scan(&running); err != nil {
			t.Fatal(err)
		}
		if len(claims) != 1 || running != 1 {
			t.Fatalf("round %d: %d claims, %d running rows", round, len(claims), running)
		}
		if err := f.worker.DecideDisposition(ctx, claims[0], DispositionOutcome{Verdict: VerdictAffected, Summary: dispositionSummary, PipelineRun: "r"}); err != nil {
			t.Fatal(err)
		}
	}
}

// The guards of migrations 0102 and 0103 are ordinary enabled triggers, and
// their functions are not executable by PUBLIC.
func TestDispositionTriggersAreInstalled(t *testing.T) {
	f := newReadinessFixture(t)
	var transition, intent int
	var public bool
	if err := f.admin.Pool.QueryRow(`SELECT
 (SELECT count(*) FROM pg_trigger WHERE tgrelid='public.dependency_dispositions'::regclass AND NOT tgisinternal AND tgenabled='O' AND tgname='dependency_disposition_transition'),
 (SELECT count(*) FROM pg_trigger WHERE tgrelid='public.disposition_feedback'::regclass AND NOT tgisinternal AND tgenabled='O' AND tgname='disposition_feedback_intent'),
 has_function_privilege('public', 'public.dependency_disposition_transition()', 'EXECUTE') OR has_function_privilege('public', 'public.disposition_feedback_intent()', 'EXECUTE')`).Scan(&transition, &intent, &public); err != nil {
		t.Fatal(err)
	}
	if transition != 1 || intent != 1 || public {
		t.Fatal("disposition guards missing, disabled or PUBLIC", transition, intent, public)
	}
	// Each guard function runs as its caller with a pinned search_path: a
	// SECURITY DEFINER function would run as its owner (a non-superuser
	// maintenance owner then breaks every intent insert), and an unpinned
	// path resolves names through the caller's (#1806 LOW-a). None is
	// executable by PUBLIC, 0103's history guard included (#1807 LOW).
	for _, function := range []string{"dependency_disposition_transition", "disposition_feedback_intent", "dependency_disposition_history"} {
		var definer, public bool
		var config string
		if err := f.admin.Pool.QueryRow(`SELECT prosecdef, coalesce(array_to_string(proconfig, '|'), ''), has_function_privilege('public', oid, 'EXECUTE') FROM pg_proc WHERE oid=('public.'||$1||'()')::regprocedure`, function).Scan(&definer, &config, &public); err != nil {
			t.Fatal(function, err)
		}
		if definer || config != "search_path=pg_catalog, public, pg_temp" || public {
			t.Fatal("a guard function runs as its owner, resolves names freely or is PUBLIC", function, definer, config, public)
		}
	}
	var history int
	if err := f.admin.Pool.QueryRow(`SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal AND tgenabled='O' AND tgname IN
 ('dependency_disposition_no_delete','dependency_disposition_no_truncate','disposition_feedback_no_delete','disposition_feedback_no_truncate')`).Scan(&history); err != nil || history != 4 {
		t.Fatal("history guards missing or disabled", history, err)
	}
}

// Disposition history is never deleted: the owner's DELETE and TRUNCATE of
// either table are refused (0103), while emptying through the guards, the
// test fixtures' path, still works (#1806 LOW-c).
func TestDispositionHistoryIsNeverDeleted(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	authority := dispositionRevision('a')
	if _, err := f.requestDisposition(1, dispositionRevision('1'), dispositionRevision('b'), authority); err != nil {
		t.Fatal(err)
	}
	f.seedDisposition(1, dispositionSettled)
	if err := f.intake.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO disposition_feedback(repository,issue_number,body_sha256,base_revision,template,content_revision,request) VALUES($1,1,$2,$3,'not-affected-v1',$4,1)`,
			f.repository, dispositionRevision('b'), readinessBase('a'), dispositionRevision('1'))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// The row trigger fires before the feedback foreign key is checked, so
	// each refusal is the guard's.
	for _, table := range []string{"disposition_feedback", "dependency_dispositions"} {
		if _, err := f.admin.Pool.ExecContext(ctx, `DELETE FROM `+table+` WHERE repository=$1`, f.repository); err == nil || !strings.Contains(err.Error(), "dependency disposition history is never deleted") {
			t.Fatal("deleted", table, err)
		}
	}
	for _, table := range []string{"disposition_feedback", "dependency_dispositions"} {
		if _, err := f.admin.Pool.ExecContext(ctx, `TRUNCATE `+table+` CASCADE`); err == nil || !strings.Contains(err.Error(), "dependency disposition history is never deleted") {
			t.Fatal("truncated", table, err)
		}
	}
	var rows, intents int
	if err := f.admin.Pool.QueryRow(`SELECT (SELECT count(*) FROM dependency_dispositions WHERE repository=$1), (SELECT count(*) FROM disposition_feedback WHERE repository=$1)`, f.repository).Scan(&rows, &intents); err != nil || rows != 1 || intents != 1 {
		t.Fatal("history changed", rows, intents, err)
	}
}

// Dispositions states written straight into a row (owner, triggers off) as
// the starting point of a transition case.
const (
	dispositionClaimed = `nonce='0123456789abcdef',started_at=clock_timestamp()-interval '1 minute'`
	dispositionRunning = `state='running',` + dispositionClaimed + `,lease_token='00000000-0000-0000-0000-000000000000',lease_until=LEAST(expires_at,clock_timestamp()+interval '10 minutes')`
	dispositionLapsed  = `state='running',` + dispositionClaimed + `,lease_token='00000000-0000-0000-0000-000000000000',lease_until=clock_timestamp()-interval '1 second'`
	dispositionDecided = `state='decided',` + dispositionClaimed + `,verdict='%s',decided_at=clock_timestamp(),pipeline_run='r'`
	dispositionSettled = `state='not-affected',` + dispositionClaimed + `,verdict='not_affected',decided_at=clock_timestamp(),pipeline_run='r',finished_at=clock_timestamp()`
)

// Every transition, through the role that would write it. Each negative
// passes every layer but the one it names, so it fails for that layer's
// reason alone: row security (the USING filter hides the row, or WITH
// CHECK refuses the new row), a column grant, or the transition trigger
// (a component's write the policies and grants allow, or an owner's write
// the trigger alone guards). An identical-row write is admitted by the
// trigger, which is what isolates the policies.
func TestDispositionTransitionsLayerByLayer(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	authority := dispositionRevision('a')
	const (
		ok      = "ok"
		hidden  = "hidden"
		policy  = "row-level security"
		grant   = "permission denied"
		trigger = "trigger: "
	)
	var issue int
	cases := []struct {
		name, from string
		db         *DB
		statement  string
		want       string
	}{
		// Row security.
		{"worker cannot see a decided row", fmt.Sprintf(dispositionDecided, "affected"), f.worker, `SET state=state`, hidden},
		{"worker cannot see a terminal row", `state='to-generation',release_reason='disabled',finished_at=clock_timestamp()`, f.worker, `SET state=state`, hidden},
		{"worker never leaves a row pending", "", f.worker, `SET state=state`, policy},
		{"intake never writes a decided row", fmt.Sprintf(dispositionDecided, "affected"), f.intake, `SET state=state`, policy},
		{"intake observes a terminal row as a no-op", `state='to-generation',release_reason='disabled',finished_at=clock_timestamp()`, f.intake, `SET state=state`, ok},
		// Column grants.
		{"intake never writes a verdict", "", f.intake, `SET verdict=''`, grant},
		{"intake never writes a nonce", "", f.intake, `SET nonce=NULL`, grant},
		{"worker never writes a finish", dispositionRunning, f.worker, `SET finished_at=NULL`, grant},
		{"worker never writes a release", dispositionRunning, f.worker, `SET release_reason=''`, grant},
		// The transition trigger, for component writes.
		{"worker claims under a live lease", "", f.worker, `SET state='running',` + dispositionClaimed + `,lease_token='00000000-0000-0000-0000-000000000000',lease_until=LEAST(expires_at,clock_timestamp()+interval '5 minutes')`, ok},
		{"worker never claims under a lapsed lease", "", f.worker, `SET state='running',` + dispositionClaimed + `,lease_token='00000000-0000-0000-0000-000000000000',lease_until=clock_timestamp()-interval '1 second'`, trigger + "a dependency disposition claim needs a fresh nonce and a live lease"},
		{"worker renews a live lease", dispositionRunning, f.worker, `SET lease_until=LEAST(expires_at,clock_timestamp()+interval '20 minutes')`, ok},
		{"worker never renews a lapsed lease", dispositionLapsed, f.worker, `SET lease_until=LEAST(expires_at,clock_timestamp()+interval '20 minutes')`, trigger + "a dependency disposition lease is renewed only while it is live"},
		{"worker never renews under another token", dispositionRunning, f.worker, `SET lease_token='11111111-1111-1111-1111-111111111111'`, trigger + "a dependency disposition lease is renewed only while it is live"},
		{"intake never renews a lease", dispositionRunning, f.intake, `SET lease_until=LEAST(expires_at,clock_timestamp()+interval '20 minutes')`, trigger + "a dependency disposition lease is renewed only while it is live"},
		{"worker never claims twice", dispositionRunning, f.worker, `SET nonce='fedcba9876543210'`, trigger + "a dependency disposition is claimed once"},
		{"worker decides under a live lease", dispositionRunning, f.worker, `SET state='decided',verdict='affected',decided_at=clock_timestamp(),lease_token=NULL,lease_until=NULL,pipeline_run='r'`, ok},
		{"worker never decides under a lapsed lease", dispositionLapsed, f.worker, `SET state='decided',verdict='affected',decided_at=clock_timestamp(),lease_token=NULL,lease_until=NULL,pipeline_run='r'`, trigger + "a dependency disposition is decided only under its live lease"},
		{"intake observes a running row", dispositionRunning, f.intake, `SET observed_at=clock_timestamp()`, ok},
		{"intake moves a pending row's base", "", f.intake, `SET base_revision='` + readinessBase('c') + `'`, ok},
		{"intake never moves a running row's base", dispositionRunning, f.intake, `SET base_revision='` + readinessBase('c') + `'`, trigger + "only a pending dependency disposition follows the base revision"},
		{"intake releases a running row", dispositionRunning, f.intake, `SET state='to-generation',release_reason='disabled',lease_token=NULL,lease_until=NULL,finished_at=clock_timestamp()`, ok},
		{"intake settles a not_affected verdict", fmt.Sprintf(dispositionDecided, "not_affected"), f.intake, `SET state='not-affected',finished_at=clock_timestamp()`, ok},
		{"intake never returns a decided row to pending", fmt.Sprintf(dispositionDecided, "affected"), f.intake, `SET state='pending'`, trigger + "dependency disposition transition decided -> pending refused"},
		{"intake never changes a not-affected row", dispositionSettled, f.intake, `SET state='superseded',release_reason='not-renewed'`, trigger + "a terminal dependency disposition never changes"},
		{"intake never reopens a released row", `state='to-generation',release_reason='disabled',finished_at=clock_timestamp()`, f.intake, `SET state='pending',release_reason='',finished_at=NULL`, trigger + "a terminal dependency disposition never changes"},
		// The transition trigger alone, for the owner.
		{"owner never moves a bound", "", f.admin, `SET expires_at=expires_at+interval '1 minute'`, trigger + "a dependency disposition keeps its identity"},
		{"owner never changes a verdict", fmt.Sprintf(dispositionDecided, "affected"), f.admin, `SET verdict='undetermined',reason='x'`, trigger + "a dependency disposition verdict never changes"},
		{"owner never changes a decided summary", fmt.Sprintf(dispositionDecided, "affected"), f.admin, `SET summary='{"outcome":"rewritten"}'`, trigger + "a dependency disposition verdict never changes"},
		{"owner never moves a row to another policy", fmt.Sprintf(dispositionDecided, "affected"), f.admin, `SET authority_revision='` + dispositionRevision('e') + `'`, trigger + "a dependency disposition keeps its identity"},
		// The summary CHECK (0103): evidence stands only with a verdict. Row
		// security, the worker's grants and the observe shortcut all admit it.
		{"worker never writes a summary without a verdict", dispositionRunning, f.worker, `SET summary='{"outcome":"x"}'`, "dependency_dispositions_summary_needs_verdict"},
		{"worker never names a run without a verdict", dispositionLapsed, f.worker, `SET pipeline_run='r'`, "dependency_dispositions_summary_needs_verdict"},
		{"worker writes the summary with the verdict", dispositionRunning, f.worker, `SET state='decided',verdict='affected',decided_at=clock_timestamp(),lease_token=NULL,lease_until=NULL,pipeline_run='r',summary='{"outcome":"affected"}'`, ok},
	}
	for _, c := range cases {
		issue++
		if _, err := f.requestDisposition(issue, dispositionRevision('1'), dispositionRevision('b'), authority); err != nil {
			t.Fatal(c.name, err)
		}
		if c.from != "" {
			f.seedDisposition(issue, c.from)
		}
		result, err := c.db.Pool.ExecContext(ctx, `UPDATE dependency_dispositions `+c.statement+` WHERE repository=$1 AND issue_number=$2`, f.repository, issue)
		got := ok
		switch {
		case err != nil:
			got = err.Error()
		default:
			if n, _ := result.RowsAffected(); n == 0 {
				got = hidden
			}
		}
		want := strings.TrimPrefix(c.want, trigger)
		if c.want == ok || c.want == hidden {
			if got != c.want {
				t.Errorf("%s: got %q, want %s", c.name, got, c.want)
			}
		} else if !strings.Contains(got, want) {
			t.Errorf("%s: got %q, want %q", c.name, got, want)
		}
	}

	// The comment intent's trigger: an intent the policy and grant allow,
	// with a valid row reference, names a row that is not a not-affected row
	// of its body and base.
	intent := func(issue int, base string) error {
		return f.intake.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO disposition_feedback(repository,issue_number,body_sha256,base_revision,template,content_revision,request) VALUES($1,$2,$3,$4,'not-affected-v1',$5,1)`,
				f.repository, issue, dispositionRevision('b'), base, dispositionRevision('1'))
			return err
		})
	}
	for _, c := range []struct {
		name, from, base string
		ok               bool
	}{
		{"a decided row", fmt.Sprintf(dispositionDecided, "not_affected"), readinessBase('a'), false},
		{"another base", dispositionSettled, readinessBase('c'), false},
		{"the settled row", dispositionSettled, readinessBase('a'), true},
	} {
		issue++
		if _, err := f.requestDisposition(issue, dispositionRevision('1'), dispositionRevision('b'), authority); err != nil {
			t.Fatal(c.name, err)
		}
		f.seedDisposition(issue, c.from)
		err := intent(issue, c.base)
		if c.ok != (err == nil) || (err != nil && !strings.Contains(err.Error(), "a disposition feedback intent names a not-affected disposition of the same body and base")) {
			t.Errorf("intent for %s: %v", c.name, err)
		}
	}
}

// seedDisposition writes a state straight into an issue's row as the
// owner with triggers off: the starting point of a transition case.
func (f readinessFixture) seedDisposition(issue int, set string) {
	f.t.Helper()
	tx, err := f.admin.Pool.Begin()
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`SET LOCAL session_replication_role = replica`); err == nil {
		if _, err = tx.Exec(`UPDATE dependency_dispositions SET `+set+` WHERE repository=$1 AND issue_number=$2`, f.repository, issue); err == nil {
			err = tx.Commit()
		}
	}
	if err != nil {
		f.t.Fatal(err)
	}
}

// ObserveDisposition observes a pending or running row only: it refuses a
// decided one before writing, so the caller's transaction stays usable (the
// intake's WITH CHECK would refuse the write and abort it) (#1806 LOW-d).
func TestDispositionObserveRefusesADecidedRowWithoutWriting(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	row, err := f.requestDisposition(1, dispositionRevision('1'), dispositionRevision('b'), dispositionRevision('a'))
	if err != nil {
		t.Fatal(err)
	}
	f.seedDisposition(1, fmt.Sprintf(dispositionDecided, "affected"))
	err = f.intake.WithTx(ctx, func(tx *sql.Tx) error {
		if err := ObserveDisposition(ctx, tx, row.DispositionKey, DispositionDecided, readinessBase('a')); err != ErrDisposition {
			t.Fatal("a decided row was observed", err)
		}
		_, found, _, err := LockDisposition(ctx, tx, f.repository, 1, dispositionRevision('1'))
		if err != nil || !found {
			t.Fatal("the refusal aborted the transaction", found, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Migration 0104: an open row is released to generation as unauthorized
// (the intake's definite refusal), and the reason is admitted only for a
// to-generation row, never a superseded one.
func TestDispositionUnauthorizedRelease(t *testing.T) {
	f := newReadinessFixture(t)
	ctx := context.Background()
	d, err := f.requestDisposition(1, dispositionRevision('a'), dispositionRevision('f'), dispositionRevision('e'))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.intake.WithTx(ctx, func(tx *sql.Tx) error {
		return ReleaseDisposition(ctx, tx, d.DispositionKey, DispositionPending, ReleaseUnauthorized)
	}); err != nil {
		t.Fatal(err)
	}
	if state, release := f.dispositionState(1); state != DispositionToGeneration || release != ReleaseUnauthorized {
		t.Fatal("unauthorized release not recorded", state, release)
	}
	if _, err := f.requestDisposition(2, dispositionRevision('b'), dispositionRevision('f'), dispositionRevision('e')); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.Pool.Exec(`UPDATE dependency_dispositions SET state='superseded',release_reason='unauthorized',finished_at=clock_timestamp() WHERE repository=$1 AND issue_number=2`, f.repository); err == nil {
		t.Fatal("a superseded row took the unauthorized reason")
	}
	// The re-added to-generation check refuses, by value, every reason
	// outside its list (#1811 audit LOW-4, S3): the superseded reasons.
	for _, reason := range []string{SupersededRevision, SupersededAdmission, SupersededNotRenewed} {
		_, err := f.admin.Pool.Exec(`UPDATE dependency_dispositions SET state='to-generation',release_reason=$2,finished_at=clock_timestamp() WHERE repository=$1 AND issue_number=2`, f.repository, reason)
		if err == nil || !strings.Contains(err.Error(), "dependency_dispositions_to_generation_reason") {
			t.Fatal("the to-generation check admitted", reason, err)
		}
	}
	if state, release := f.dispositionState(2); state != DispositionPending || release != "" {
		t.Fatal("a refused release changed the row", state, release)
	}
}
