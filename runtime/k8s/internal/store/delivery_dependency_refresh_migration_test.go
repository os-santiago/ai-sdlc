package store

import (
	"context"
	"testing"
)

// Migration 0062 (#1041) upgrades a database at schema 0061 that holds
// delivery runs and effects: it keeps every row byte-identical and admits
// the dependency refresh effect kinds, diagnostics and run reasons, which
// the schema before refused; any other value is still refused.
func TestDeliveryDependencyRefreshMigrationKeepsInstalledRows(t *testing.T) {
	// Omit 0062 and the later 0063 and 0064.
	db, _, source := upgradeFixture(t, 3)
	if source[len(source)-1].Filename != "0061_publication_lookup_retry.sql" {
		t.Fatal("fixture is not the schema before 0062")
	}
	ctx := context.Background()
	const run = "delivery-" + "1041000000000000000000000000000000000000000000000000000000000000"
	// The rows reference no merged record: the probes test only this
	// table's checks (session_replication_role disables the foreign key
	// triggers of the owned disposable fixture, never of an operational
	// database).
	exec := func(statements ...string) error {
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
		return tx.Commit()
	}
	probe := func(statements ...string) error {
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
		return nil
	}
	if err := exec(`INSERT INTO delivery_runs(id,merge_id,module,repository,issue_number,source_sha,merge_record_sha256,merged_at,state,reason,finished_at)
 VALUES('`+run+`','merge-'||repeat('a',64),'rest-villains','example/service',1,repeat('a',40),repeat('b',64),clock_timestamp(),'failed','build-failed',clock_timestamp())`,
		`INSERT INTO delivery_effects(run_id,kind,token,outcome,diagnostic,completed_at) VALUES('`+run+`','pipeline-run','1041aaaa-0000-4000-8000-000000000001','failed','build-failed',clock_timestamp())`); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		var s string
		if err := db.Pool.QueryRowContext(ctx, `SELECT (SELECT json_agg(r ORDER BY id)::text FROM delivery_runs r)||(SELECT json_agg(e ORDER BY token)::text FROM delivery_effects e)`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	refresh := `INSERT INTO delivery_effects(run_id,kind,token) VALUES('` + run + `','dependency-refresh','1041aaaa-0000-4000-8000-000000000002')`
	browser := `INSERT INTO delivery_effects(run_id,kind,token,outcome,diagnostic,completed_at) VALUES('` + run + `','dependency-refresh-browser','1041aaaa-0000-4000-8000-000000000003','failed','dependency-refresh-timeout',clock_timestamp())`
	reason := `UPDATE delivery_runs SET reason='dependency-refresh-failed' WHERE id='` + run + `'`
	if probe(refresh) == nil || probe(browser) == nil || probe(`ALTER TABLE delivery_runs DISABLE TRIGGER delivery_run_transition`, reason) == nil {
		t.Fatal("the schema before 0062 admitted a dependency refresh value")
	}
	before := snapshot()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if snapshot() != before {
		t.Fatal("the migration changed installed rows")
	}
	if err := probe(refresh, browser); err != nil {
		t.Fatal("a dependency refresh effect was refused", err)
	}
	if err := probe(`ALTER TABLE delivery_runs DISABLE TRIGGER delivery_run_transition`, reason); err != nil {
		t.Fatal("the dependency refresh reason was refused", err)
	}
	for _, bad := range []string{
		`INSERT INTO delivery_effects(run_id,kind,token) VALUES('` + run + `','dependency-fill','1041aaaa-0000-4000-8000-000000000004')`,
		`INSERT INTO delivery_effects(run_id,kind,token,outcome,diagnostic,completed_at) VALUES('` + run + `','dependency-refresh','1041aaaa-0000-4000-8000-000000000005','failed','dependency-missing',clock_timestamp())`,
	} {
		if probe(bad) == nil {
			t.Fatal("an unknown value was admitted", bad)
		}
	}
}
