package testsupport

import (
	"context"
	"net/url"
	"os"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// The schema reset drops public: it only runs on a database whose name
// marks it disposable.
func TestResetRequiresADisposableDatabaseName(t *testing.T) {
	for name, want := range map[string]bool{"ai_sdlc_test": true, "TEST_db": true, "fixture-test-1": true, "ai_sdlc": false, "postgres": false, "production": false, "": false} {
		if disposableDatabase(name) != want {
			t.Errorf("%q: %v", name, !want)
		}
	}
}

// Against PostgreSQL: a database whose name lacks the marker is refused
// before anything is dropped.
func TestResetRefusesAnUnmarkedDatabase(t *testing.T) {
	connection := os.Getenv("AI_SDLC_TEST_DATABASE_URL")
	if connection == "" {
		t.Skip("disposable PostgreSQL required")
	}
	ctx := context.Background()
	admin, err := store.Open(ctx, connection)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	const name = "aisdlc_reset_guard_fixture"
	admin.Pool.ExecContext(ctx, `DROP DATABASE IF EXISTS `+name)
	if _, err = admin.Pool.ExecContext(ctx, `CREATE DATABASE `+name); err != nil {
		t.Fatal(err)
	}
	defer admin.Pool.ExecContext(context.Background(), `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`)
	u, err := url.Parse(connection)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	other, err := store.Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err = other.Pool.ExecContext(ctx, `CREATE TABLE schema_migrations(filename text PRIMARY KEY); CREATE TABLE keep_me(x int)`); err != nil {
		t.Fatal(err)
	}
	if _, err = resetChangedMigrations(ctx, other); err == nil {
		t.Fatal("reset an unmarked database")
	}
	var kept bool
	if other.Pool.QueryRowContext(ctx, `SELECT to_regclass('public.keep_me') IS NOT NULL`).Scan(&kept) != nil || !kept {
		t.Fatal("unmarked database changed")
	}
}
