package store

import (
	"context"
	"strings"
	"testing"
)

// Migration 0061 (#1013) upgrades a database at schema 0060 that holds
// publication effects: it keeps every row byte-identical, and where the
// primary key refused a second row of a request's kind, the partial unique
// index admits one only next to a known-unsent row and still refuses two
// rows of a kind that are not known unsent.
func TestPublicationLookupRetryMigrationKeepsInstalledRows(t *testing.T) {
	// Omit 0061 and the later 0062 to 0070.
	db, _, source := upgradeFixture(t, 10)
	if source[len(source)-1].Filename != "0060_model_call_cap_64.sql" {
		t.Fatal("fixture is not the schema before 0061")
	}
	ctx := context.Background()
	const request = "publication-" + "1013000000000000000000000000000000000000000000000000000000000000"
	effect := func(kind, token, notSent string) string {
		return `INSERT INTO publication_effects(request_id,kind,token,request_digest,not_sent_at) VALUES('` + request + `','` + kind + `','` + token + `',repeat('a',64),` + notSent + `)`
	}
	// The rows reference no request: the probes test only this table's keys
	// (session_replication_role disables the foreign key triggers of the
	// owned disposable fixture, never of an operational database).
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
	installed := []string{
		effect("tree", "0b7d5c1e-1013-4d1a-9c51-000000000001", "NULL"),
		effect("commit", "0b7d5c1e-1013-4d1a-9c51-000000000002", "clock_timestamp()"),
	}
	tx, err := db.Pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, `SET LOCAL session_replication_role = replica; `+strings.Join(installed, "; ")); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		var s string
		if err := db.Pool.QueryRowContext(ctx, `SELECT json_agg(e ORDER BY token)::text FROM publication_effects e`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	retry := effect("commit", "0b7d5c1e-1013-4d1a-9c51-000000000003", "NULL")
	second := effect("tree", "0b7d5c1e-1013-4d1a-9c51-000000000004", "NULL")
	// A known-unsent row may carry its absence record; any other row without
	// completion may not, and a completed row needs its receipt.
	absence := `UPDATE publication_effects SET receipt='{}'::bytea,receipt_digest=repeat('b',64) WHERE token='0b7d5c1e-1013-4d1a-9c51-000000000002'`
	pending := `UPDATE publication_effects SET receipt='{}'::bytea,receipt_digest=repeat('b',64) WHERE token='0b7d5c1e-1013-4d1a-9c51-000000000001'`
	bare := `UPDATE publication_effects SET completed_at=clock_timestamp() WHERE token='0b7d5c1e-1013-4d1a-9c51-000000000001'`
	if probe(retry) == nil || probe(second) == nil || probe(absence) == nil {
		t.Fatal("the schema before 0061 admitted a second row of a kind or a receipt on an unsent row")
	}
	before := snapshot()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if snapshot() != before {
		t.Fatal("the migration changed installed rows")
	}
	// The retry of the known-unsent commit is admitted once; a second live
	// row of the tree, or of the retried commit, is refused.
	if err := probe(retry); err != nil {
		t.Fatal("the retry of a known-unsent effect was refused", err)
	}
	if probe(second) == nil || probe(retry, effect("commit", "0b7d5c1e-1013-4d1a-9c51-000000000005", "NULL")) == nil {
		t.Fatal("two rows of a kind that are not known unsent were admitted")
	}
	if err := probe(absence); err != nil {
		t.Fatal("an absence record on a known-unsent row was refused", err)
	}
	if probe(pending) == nil || probe(bare) == nil {
		t.Fatal("a receipt without completion or a completion without a receipt was admitted")
	}
	var primary bool
	var index string
	if err := db.Pool.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_constraint WHERE conname='publication_effects_pkey'),pg_get_indexdef('public.publication_effects_attempt'::regclass)`).Scan(&primary, &index); err != nil {
		t.Fatal(err)
	}
	if primary || !strings.Contains(index, "UNIQUE") || !strings.Contains(index, "(request_id, kind)") || !strings.Contains(index, "WHERE (not_sent_at IS NULL)") {
		t.Fatal("publication effect keys", primary, index)
	}
}
