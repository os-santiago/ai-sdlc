package store

import (
	"context"
	"testing"
)

// Migration 0063 (#1049) upgrades a database at schema 0062 that holds
// delivery runs and effects: it keeps every row byte-identical and admits
// the soak effect kind, its diagnostics and the rollback causes they answer,
// which the schema before refused; any other value is still refused.
func TestDeliveryProductionSoakMigrationKeepsInstalledRows(t *testing.T) {
	// Omit 0063 and the later 0064 and 0065.
	db, _, source := upgradeFixture(t, 3)
	if source[len(source)-1].Filename != "0062_delivery_dependency_refresh.sql" {
		t.Fatal("fixture is not the schema before 0063")
	}
	ctx := context.Background()
	const run = "delivery-" + "1049000000000000000000000000000000000000000000000000000000000000"
	// The rows reference no merged record: the probes test only this
	// table's checks (session_replication_role disables the foreign key
	// triggers of the owned disposable fixture, never of an operational
	// database).
	transaction := func(commit bool, statements ...string) error {
		tx, err := db.Pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err = tx.ExecContext(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			t.Fatal(err)
		}
		for _, s := range statements {
			if _, err = tx.ExecContext(ctx, s); err != nil {
				return err
			}
		}
		if commit {
			return tx.Commit()
		}
		return nil
	}
	if err := transaction(true, `INSERT INTO delivery_runs(id,merge_id,module,repository,issue_number,source_sha,merge_record_sha256,merged_at,state,stage,reason,cause,finished_at)
 VALUES('`+run+`','merge-'||repeat('a',64),'rest-villains','example/service',1,repeat('a',40),repeat('b',64),clock_timestamp(),'failed','production-verify','rolled-back','smoke-failed',clock_timestamp())`,
		`INSERT INTO delivery_effects(run_id,kind,token,outcome,diagnostic,completed_at) VALUES('`+run+`','smoke','1049aaaa-0000-4000-8000-000000000001','failed','smoke-failed',clock_timestamp())`); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		var s string
		if err := db.Pool.QueryRowContext(ctx, `SELECT (SELECT json_agg(r ORDER BY id)::text FROM delivery_runs r)||(SELECT json_agg(e ORDER BY token)::text FROM delivery_effects e)`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	soak := func(diagnostic, token string) string {
		return `INSERT INTO delivery_effects(run_id,kind,token,outcome,diagnostic,completed_at) VALUES('` + run + `','soak','` + token + `','failed','` + diagnostic + `',clock_timestamp())`
	}
	cause := func(c string) string {
		return `UPDATE delivery_runs SET cause='` + c + `' WHERE id='` + run + `'`
	}
	const untrigger = `ALTER TABLE delivery_runs DISABLE TRIGGER delivery_run_transition`
	intent := `INSERT INTO delivery_effects(run_id,kind,token) VALUES('` + run + `','soak','1049aaaa-0000-4000-8000-000000000002')`
	diagnostics := []string{"soak-smoke-failed", "soak-restart", "soak-unready"}
	if transaction(false, intent) == nil {
		t.Fatal("the schema before 0063 admitted a soak effect")
	}
	for _, d := range diagnostics {
		if transaction(false, `ALTER TABLE delivery_effects DROP CONSTRAINT delivery_effects_kind_check`, soak(d, "1049aaaa-0000-4000-8000-000000000003")) == nil ||
			transaction(false, untrigger, cause(d)) == nil {
			t.Fatal("the schema before 0063 admitted a soak value", d)
		}
	}
	before := snapshot()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if snapshot() != before {
		t.Fatal("the migration changed installed rows")
	}
	if err := transaction(false, intent); err != nil {
		t.Fatal("a soak intent was refused", err)
	}
	for _, d := range diagnostics {
		if err := transaction(false, soak(d, "1049aaaa-0000-4000-8000-000000000003")); err != nil {
			t.Fatal("a soak diagnostic was refused", d, err)
		}
		if err := transaction(false, untrigger, cause(d)); err != nil {
			t.Fatal("a soak cause was refused", d, err)
		}
	}
	for _, bad := range [][]string{
		{`INSERT INTO delivery_effects(run_id,kind,token) VALUES('` + run + `','soak-window','1049aaaa-0000-4000-8000-000000000004')`},
		{soak("soak-failed", "1049aaaa-0000-4000-8000-000000000005")},
		{untrigger, cause("soak-failed")},
		// A soak cause still needs a rollback reason.
		{untrigger, `UPDATE delivery_runs SET reason='build-failed',cause='soak-restart' WHERE id='` + run + `'`},
	} {
		if transaction(false, bad...) == nil {
			t.Fatal("an unknown value was admitted", bad)
		}
	}
}
