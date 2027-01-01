package store

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewresult"
)

// The review findings record (migration 0086, issue #1504) admits exactly
// the closed category and severity sets the controller parses, and the
// criterion and ordinal bounds it records.
func TestReviewFindingsSchemaMatchesTheClosedSets(t *testing.T) {
	raw, err := migrationsFS.ReadFile("migrations/0086_review_findings.sql")
	if err != nil {
		t.Fatal(err)
	}
	sql := string(raw)
	values := func(column string) []string {
		m := regexp.MustCompile(column + ` text NOT NULL CHECK \(` + column + ` IN \(([^)]*)\)\)`).FindStringSubmatch(sql)
		if m == nil {
			t.Fatal("no check for", column)
		}
		var out []string
		for _, v := range strings.Split(m[1], ",") {
			out = append(out, strings.Trim(strings.TrimSpace(v), "'"))
		}
		return out
	}
	if got := values("category"); !slices.Equal(got, reviewresult.FindingCategories) {
		t.Fatal("categories", got)
	}
	if got := values("severity"); !slices.Equal(got, reviewresult.FindingSeverities) {
		t.Fatal("severities", got)
	}
	if !strings.Contains(sql, "CHECK (ordinal BETWEEN 1 AND 8)") || reviewresult.MaxFindings != 8 ||
		!strings.Contains(sql, "CHECK (criterion BETWEEN 0 AND 99)") || reviewresult.MaxFindingCriterion != 99 {
		t.Fatal("bounds differ")
	}
	if stopFeedbackStops[ReviewChangesRequestedStop] != StopStageReview || !strings.Contains(sql, "'"+ReviewChangesRequestedStop+"'") {
		t.Fatal("review-changes-requested stop")
	}
}
