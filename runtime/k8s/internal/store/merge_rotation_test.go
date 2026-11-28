package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// rotationDB opens the disposable test database; the queries below touch no
// table (a CTE named published_records shadows the real one).
func rotationDB(t *testing.T) *sql.DB {
	t.Helper()
	url := os.Getenv("AI_SDLC_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("disposable PostgreSQL required")
	}
	db, e := sql.Open("pgx", url)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// rotationRow i has an ID that does not follow its time (so ordering by ID
// alone differs from publication order), and rows 0 and 1 share a time.
func rotationID(i int) string { return fmt.Sprintf("publication-%064x", (i*7919)%1000003+1) }

func rotationSecond(i int) int {
	if i == 1 {
		return 0
	}
	return i
}

// publicationOrder is the expected order: by time, then ID.
func publicationOrder(n int) []string {
	idx := make([]int, n)
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(a, b int) bool {
		if rotationSecond(idx[a]) != rotationSecond(idx[b]) {
			return rotationSecond(idx[a]) < rotationSecond(idx[b])
		}
		return rotationID(idx[a]) < rotationID(idx[b])
	})
	out := []string{}
	for _, i := range idx {
		out = append(out, rotationID(i))
	}
	return out
}

// selectAfter runs the production order fragment over n publications,
// excluding parked ones, and returns the first.
func selectAfter(t *testing.T, db *sql.DB, n int, after string, parked []string) string {
	t.Helper()
	rows := []string{}
	for i := 0; i < n; i++ {
		rows = append(rows, fmt.Sprintf("('%s', timestamptz '2026-11-28 00:00:00+00' + interval '%d seconds')", rotationID(i), rotationSecond(i)))
	}
	query := `WITH published_records(publication_id, published_at) AS (VALUES ` + strings.Join(rows, ",") + `)
 SELECT f.publication_id FROM published_records f WHERE ` + mergeRotationOrder("$1", "$2") + ` LIMIT 1`
	var id string
	e := db.QueryRowContext(context.Background(), query, after, "{"+strings.Join(parked, ",")+"}").Scan(&id)
	if e == sql.ErrNoRows {
		return ""
	}
	if e != nil {
		t.Fatal(e)
	}
	return id
}

// The cursor continues after the last selected publication in publication
// order (time, then ID), wraps around, ignores an unknown cursor and skips
// parked ones.
func TestMergeRotationOrderContinuesAndWraps(t *testing.T) {
	db := rotationDB(t)
	const n = 6
	order := publicationOrder(n)
	if got := selectAfter(t, db, n, "", nil); got != order[0] {
		t.Fatal("no cursor: oldest first", got)
	}
	for k := 0; k+1 < n; k++ {
		if got := selectAfter(t, db, n, order[k], nil); got != order[k+1] {
			t.Fatalf("after position %d: got %s, want %s", k, got, order[k+1])
		}
	}
	if got := selectAfter(t, db, n, order[n-1], nil); got != order[0] {
		t.Fatal("did not wrap around", got)
	}
	if got := selectAfter(t, db, n, "publication-"+strings.Repeat("f", 64), nil); got != order[0] {
		t.Fatal("unknown cursor not ignored", got)
	}
	if got := selectAfter(t, db, n, order[1], []string{order[2]}); got != order[3] {
		t.Fatal("parked publication selected", got)
	}
	if got := selectAfter(t, db, 2, order[0], publicationOrder(2)); got != "" {
		t.Fatal("all parked still selected", got)
	}
}

// Every one of many waiting publications is selected within one cycle of
// polls, whatever the backlog (the starvation the audit simulated with 300).
func TestMergeRotationReachesEveryPublication(t *testing.T) {
	db := rotationDB(t)
	const n = 300
	seen, after := map[string]bool{}, ""
	for poll := 0; poll < n; poll++ {
		after = selectAfter(t, db, n, after, nil)
		seen[after] = true
	}
	if len(seen) != n {
		t.Fatalf("%d of %d publications selected in %d polls", len(seen), n, n)
	}
}
