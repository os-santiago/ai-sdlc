package store

import (
	"context"
	"fmt"
	"testing"
)

// More stranded publications than one observation reports (issue #1508
// audit): every one is reported exactly once, over several observations,
// oldest first; a reported row is reported again only when its reason
// changes. A temporary table shadows the journal table, so the report
// statement runs on its own.
func TestStrandingReportsDrainABacklogExactlyOnce(t *testing.T) {
	db := rotationDB(t)
	ctx := context.Background()
	tx, e := db.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	if _, e := tx.ExecContext(ctx, `CREATE TEMP TABLE merge_strandings(publication_id text PRIMARY KEY, repository text, issue_number integer, pull_request integer,
 branch text, reason text, reported_reason text, state text, first_observed_at timestamptz) ON COMMIT DROP`); e != nil {
		t.Fatal(e)
	}
	total := maxStrandingReports + 1
	for i := 0; i < total; i++ {
		if _, e := tx.ExecContext(ctx, `INSERT INTO merge_strandings VALUES($1,'os-santiago/homedir',$2,$2,'ai-sdlc/issue-1-'||repeat('b',32),'review-configuration',NULL,'stranded',now()-make_interval(secs=>$3))`,
			fmt.Sprintf("publication-%064x", i+1), i+1, total-i); e != nil {
			t.Fatal(e)
		}
	}
	// One row in intent is never reported by an observation.
	if _, e := tx.ExecContext(ctx, `INSERT INTO merge_strandings VALUES('publication-`+fmt.Sprintf("%064x", 999)+`','os-santiago/homedir',9,9,'b','recipe',NULL,'intent',now()-interval '1 day')`); e != nil {
		t.Fatal(e)
	}
	// A row of another repository (issue #1641) is never reported under
	// this repository, however old.
	if _, e := tx.ExecContext(ctx, `INSERT INTO merge_strandings VALUES('publication-`+fmt.Sprintf("%064x", 998)+`','os-santiago/other',8,8,'ai-sdlc/issue-8-'||repeat('b',32),'authority',NULL,'stranded',now()-interval '2 days')`); e != nil {
		t.Fatal(e)
	}
	seen := map[string]int{}
	first, e := reportStrandings(ctx, tx, "os-santiago/homedir", maxStrandingReports)
	if e != nil || len(first) != maxStrandingReports {
		t.Fatal("first observation", len(first), e)
	}
	for _, s := range first {
		seen[s.PublicationID]++
	}
	// The oldest rows go first: the newest row is the one left over.
	if seen[fmt.Sprintf("publication-%064x", total)] != 0 {
		t.Fatal("the newest stranding was reported before an older one")
	}
	second, e := reportStrandings(ctx, tx, "os-santiago/homedir", maxStrandingReports)
	if e != nil || len(second) != 1 || second[0].PublicationID != fmt.Sprintf("publication-%064x", total) {
		t.Fatal("the remaining stranding was not reported by the next observation", second, e)
	}
	seen[second[0].PublicationID]++
	if third, e := reportStrandings(ctx, tx, "os-santiago/homedir", maxStrandingReports); e != nil || len(third) != 0 {
		t.Fatal("a reported stranding was reported again", third, e)
	}
	if len(seen) != total {
		t.Fatal("strandings reported", len(seen), "of", total)
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatal("reported more than once", id, n)
		}
	}
	// A changed reason is reported once more.
	if _, e := tx.ExecContext(ctx, `UPDATE merge_strandings SET reason='execution-profile' WHERE publication_id=$1`, fmt.Sprintf("publication-%064x", 3)); e != nil {
		t.Fatal(e)
	}
	if again, e := reportStrandings(ctx, tx, "os-santiago/homedir", maxStrandingReports); e != nil || len(again) != 1 || again[0].Reason != "execution-profile" {
		t.Fatal("a changed reason was not reported once", again, e)
	}
}
