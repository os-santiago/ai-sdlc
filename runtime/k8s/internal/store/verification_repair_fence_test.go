package store

import (
	"context"
	"errors"
	"testing"
)

// A live verification repair decision not taken yet, or a live forwarded
// repair whose child is not derived and has no stop, is in flight; a decided,
// derived, stopped or expired one is history.
func verificationRepairFenceAt(t *testing.T, db *DB, source []MigrationIdentity, tables []string) {
	t.Helper()
	ctx := context.Background()
	for name, c := range map[string]struct {
		rows     string
		admitted bool
	}{
		"live undecided refusal":    {`INSERT INTO verification_requests VALUES('v','failed','complete',clock_timestamp()+interval '1 hour'); INSERT INTO verification_refusals VALUES('v')`, false},
		"expired undecided refusal": {`INSERT INTO verification_requests VALUES('v','failed','complete',clock_timestamp()-interval '1 second'); INSERT INTO verification_refusals VALUES('v')`, true},
		"terminal decision":         {`INSERT INTO verification_requests VALUES('v','failed','complete',clock_timestamp()+interval '1 hour'); INSERT INTO verification_refusals VALUES('v'); INSERT INTO verification_repair_handoffs VALUES('v','not-authorized')`, true},
		"live forwarded, no child":  {`INSERT INTO verification_requests VALUES('v','failed','complete',clock_timestamp()+interval '1 hour'); INSERT INTO verification_refusals VALUES('v'); INSERT INTO verification_repair_handoffs VALUES('v','forwarded')`, false},
		"forwarded, derived":        {`INSERT INTO verification_requests VALUES('v','failed','complete',clock_timestamp()+interval '1 hour'); INSERT INTO verification_refusals VALUES('v'); INSERT INTO verification_repair_handoffs VALUES('v','forwarded'); INSERT INTO execution_repairs VALUES('v')`, true},
		"forwarded, stopped":        {`INSERT INTO verification_requests VALUES('v','failed','complete',clock_timestamp()+interval '1 hour'); INSERT INTO verification_refusals VALUES('v'); INSERT INTO verification_repair_handoffs VALUES('v','forwarded'); INSERT INTO verification_repair_stops VALUES('v')`, true},
		"expired forwarded":         {`INSERT INTO verification_requests VALUES('v','failed','complete',clock_timestamp()-interval '1 second'); INSERT INTO verification_refusals VALUES('v'); INSERT INTO verification_repair_handoffs VALUES('v','forwarded')`, true},
	} {
		tx, err := db.Pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(`ALTER TABLE public.verification_requests RENAME TO original_requests; CREATE TABLE public.verification_requests(id text, state text, cleanup_state text, expires_at timestamptz);
 ALTER TABLE public.verification_repair_stops RENAME TO original_stops; CREATE TABLE public.verification_repair_stops(verification_id text);
 ALTER TABLE public.verification_repair_handoffs RENAME TO original_handoffs; CREATE TABLE public.verification_repair_handoffs(verification_id text, outcome text);
 ALTER TABLE public.verification_refusals RENAME TO original_refusals; CREATE TABLE public.verification_refusals(verification_id text);
 ALTER TABLE public.execution_repairs RENAME TO original_repairs; CREATE TABLE public.execution_repairs(parent_verification_id text);` + c.rows); err != nil {
			tx.Rollback()
			t.Fatal(name, err)
		}
		f := &UpgradeFence{tx: tx, source: source, tables: tables, configurationHistory: true}
		err = f.inspectHistory(ctx)
		tx.Rollback()
		if (err == nil) != c.admitted || (!c.admitted && !errors.Is(err, ErrUpgradeFenceHistory)) {
			t.Fatal("verification repair", name, err)
		}
	}
}
