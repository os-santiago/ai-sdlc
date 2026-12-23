package store

import (
	"context"
	"errors"
	"testing"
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
