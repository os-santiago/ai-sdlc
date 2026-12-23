package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// The binding inspection is the maintenance identity's and never runs under
// an exclusive maintenance lock (a migration, fence or disconnect): it is
// refused instead of blocking or reading a half-applied change.
func TestRepositoryBindingInspectionNeedsTheSharedMaintenanceLock(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	digest := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if _, err := db.InspectRepositoryBinding(ctx, "owner/name", digest); err != nil {
		t.Fatal("owner positive control failed", err)
	}
	for _, input := range [][2]string{{"", digest}, {"owner/name", "short"}, {"not a repository", digest}} {
		if _, err := db.InspectRepositoryBinding(ctx, input[0], input[1]); !errors.Is(err, ErrRepositoryBinding) {
			t.Fatal("malformed inspection input accepted", input, err)
		}
	}
	var nilDB *DB
	if _, err := nilDB.InspectRepositoryBinding(ctx, "owner/name", digest); !errors.Is(err, ErrRepositoryBinding) {
		t.Fatal("a nil database was inspected", err)
	}
	conn, err := db.Pool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`SELECT pg_advisory_xact_lock(73421019)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InspectRepositoryBinding(ctx, "owner/name", digest); !errors.Is(err, ErrRepositoryBinding) {
		t.Fatal("an inspection ran under an exclusive maintenance lock", err)
	}
}

// The inspection's transaction is read-only: a write inside it fails.
func TestRepositoryBindingTransactionIsReadOnly(t *testing.T) {
	db := testDB(t)
	err := db.withReadOnlyMaintenanceTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`CREATE TEMP TABLE binding_inspection_probe(x int)`)
		return err
	})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "25006" {
		t.Fatal("a write ran inside the read-only inspection transaction", err)
	}
}

// Only the maintenance identity (superuser or BYPASSRLS on a primary)
// inspects: a filtered role is refused as such, before reading anything.
func TestRepositoryBindingInspectionRejectsAFilteredRole(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	role := "binding_reader_" + strings.ReplaceAll(NewID(), "-", "")
	db.Pool.SetMaxOpenConns(1)
	if _, err := db.Pool.ExecContext(ctx, "CREATE ROLE "+role+" NOSUPERUSER NOBYPASSRLS"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Pool.ExecContext(ctx, "RESET ROLE")
		_, _ = db.Pool.ExecContext(ctx, "DROP OWNED BY "+role)
		_, _ = db.Pool.ExecContext(ctx, "DROP ROLE "+role)
	})
	for _, table := range []string{"merge_strandings", "intake_cursors", "repository_connections"} {
		if _, err := db.Pool.ExecContext(ctx, "GRANT SELECT ON public."+table+" TO "+role); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Pool.ExecContext(ctx, "SET ROLE "+role); err != nil {
		t.Fatal(err)
	}
	digest := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if _, err := db.InspectRepositoryBinding(ctx, "owner/name", digest); !errors.Is(err, ErrRepositoryMaintenanceIdentity) {
		t.Fatal("a filtered role inspected a repository binding", err)
	}
	if _, err := db.Pool.ExecContext(ctx, "RESET ROLE"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InspectRepositoryBinding(ctx, "owner/name", digest); err != nil {
		t.Fatal("owner positive control failed", err)
	}
}
