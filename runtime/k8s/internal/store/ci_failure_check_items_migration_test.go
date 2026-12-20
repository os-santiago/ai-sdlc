package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
)

// Migration 0085 (issue #964) upgrades a database at the schema before it
// (0084): the candidate's external review declaration check admits the
// CI-failure check item IDs (CHECK_ and 24 lowercase hex digits) besides the
// review thread IDs 0046 admitted, keeps the 10-ID bound, and accepts exactly
// what it accepted before for every other ID. Over generated mutations of
// both ID shapes the check agrees with the Go item ID validator
// (externalreview.ItemsKind) before and after: no false accept or reject
// beyond the intended CHECK_ IDs.
func TestCIFailureCheckItemsMigrationWidensOnlyTheDeclarationCheck(t *testing.T) {
	db, _, source := upgradeFenceFixture(t, 84)
	if source[len(source)-1].Filename != "0084_merge_strandings.sql" {
		t.Fatal("fixture is not the schema before 0085")
	}
	ctx := context.Background()
	check := "CHECK_" + strings.Repeat("0123456789abcdef", 2)[:24]
	ids := []string{"PRRT_fixture1", "PRRT_" + strings.Repeat("a", 96), "PRRT_a-b_c", check}
	for _, base := range []string{"PRRT_fixture1", check} {
		for _, mutate := range []func(string) string{
			strings.ToUpper, strings.ToLower,
			func(s string) string { return " " + s }, func(s string) string { return s + " " },
			func(s string) string { return s + "\n" }, func(s string) string { return "\n" + s },
			func(s string) string { return s + "0" }, func(s string) string { return s[:len(s)-1] },
			func(s string) string { return s + `\` }, func(s string) string { return s + `"` },
			func(s string) string { return strings.Replace(s, "_", "-", 1) }, func(s string) string { return strings.Replace(s, "_", "", 1) },
			func(s string) string { return s[:len(s)-1] + "g" }, func(s string) string { return s[:len(s)-1] + "é" },
			func(s string) string { return s[:len(s)-1] + "\xff" }, func(s string) string { return s + "\t" },
			func(s string) string { return strings.Replace(s, "_", "_ ", 1) }, func(s string) string { return s + s },
		} {
			ids = append(ids, mutate(base))
		}
	}
	ids = append(ids, "CHECK_", "PRRT_", "CHECK_"+strings.Repeat("a", 23), "CHECK_"+strings.Repeat("a", 25), "PRRT_"+strings.Repeat("a", 97), "check_"+strings.Repeat("a", 24))
	accepts := func(value string) bool {
		t.Helper()
		tx, err := db.Pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		// Evaluate the installed check itself, without the candidate's other
		// columns and foreign keys.
		var definition string
		if err = tx.QueryRowContext(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid='public.execution_candidates'::regclass AND conname='execution_candidates_external_review_addressed_check'`).Scan(&definition); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.ExecContext(ctx, `CREATE TEMP TABLE declared (external_review_addressed text, CONSTRAINT execution_candidates_external_review_addressed_check `+definition+`) ON COMMIT DROP`); err != nil {
			t.Fatal(err)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO declared(external_review_addressed) VALUES($1)`, value)
		var pgErr *pgconn.PgError
		if err != nil && (!errors.As(err, &pgErr) || (pgErr.Code != "23514" && pgErr.Code != "22021") || (pgErr.Code == "23514" && pgErr.ConstraintName != "execution_candidates_external_review_addressed_check")) {
			t.Fatal("unexpected refusal", value, err)
		}
		return err == nil
	}
	list := func(n int, id string) string {
		quoted := make([]string, n)
		for i := range quoted {
			quoted[i] = `"` + id + `"`
		}
		return "[" + strings.Join(quoted, ",") + "]"
	}
	before := map[string]bool{}
	for _, id := range ids {
		before[id] = accepts(`["` + id + `"]`)
		if want := externalreview.ItemsKind([]externalreview.Item{{Thread: id}}) == "review"; before[id] != want {
			t.Errorf("before 0085, %q accepted=%v, Go review ID=%v", id, before[id], want)
		}
	}
	if !accepts(`[]`) || !accepts(list(10, "PRRT_a")) || accepts(list(11, "PRRT_a")) || accepts(list(1, check)) {
		t.Fatal("schema before 0085 changed")
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	accepted, refused := 0, 0
	for _, id := range ids {
		after := accepts(`["` + id + `"]`)
		kind := externalreview.ItemsKind([]externalreview.Item{{Thread: id}})
		if after != (kind != "") || (after != before[id] && kind != "check") {
			t.Errorf("after 0085, %q accepted=%v (before %v), Go kind=%q", id, after, before[id], kind)
		}
		if after {
			accepted++
		} else {
			refused++
		}
	}
	t.Logf("%d IDs: %d accepted, %d refused, matching the Go item ID validator", len(ids), accepted, refused)
	if !accepts(`[]`) || !accepts(list(10, check)) || accepts(list(11, check)) || !accepts(`["PRRT_a","`+check+`"]`) ||
		accepts(`["`+check+`",]`) || accepts(`[ "`+check+`"]`) || accepts(`"`+check+`"`) {
		t.Fatal("widened declaration check bound or shape")
	}
	if !accepts(externalreview.EncodeAddressed([]string{check, "PRRT_fixture1"})) || !accepts(externalreview.EncodeAddressed(nil)) {
		t.Fatal("canonical declaration refused")
	}
}
