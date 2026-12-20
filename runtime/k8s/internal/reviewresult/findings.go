package reviewresult

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// FindingLine is the fixed form of one enumerated finding a reviewer writes
// in a request for changes (issue #1504): the acceptance criterion it fails
// (1 for the first criterion, 0 when it fails none), a category and a
// severity, each from a closed set. The controller records only these
// enumerated values (store.ReviewFindings), so the flow console can show
// what the review found without the reviewer's free text, which stays
// private to the verifier.
const FindingLine = "FINDING criterion=<n> category=<category> severity=<severity>"

// FindingCategories and FindingSeverities are the closed sets of a finding,
// in the order the flow console lists them. The schema (migration 0085)
// keeps the same values and a test holds them equal.
var (
	FindingCategories = []string{"criterion-unmet", "missing-test", "test-not-executed", "regression", "scope", "security", "defect", "other"}
	FindingSeverities = []string{"blocking", "major", "minor"}
)

// MaxFindings bounds the findings recorded for one review, and
// MaxFindingCriterion the criterion index a finding may name.
const (
	MaxFindings         = 8
	MaxFindingCriterion = 99
)

// Finding is one enumerated finding of a request for changes. Criterion is
// 0 when the finding names no acceptance criterion of the issue.
type Finding struct {
	Criterion int
	Category  string
	Severity  string
}

var findingPattern = regexp.MustCompile(`^FINDING criterion=(0|[1-9][0-9]?) category=([a-z-]{1,32}) severity=([a-z]{1,16})$`)

// Findings returns the enumerated findings of a request for changes, in the
// order the reviewer wrote them, at most MaxFindings and without
// duplicates. criteria is the number of acceptance criteria the review was
// given: a finding naming a criterion beyond it is kept as naming none (0).
//
// Only a whole line in exactly the FindingLine form counts, after trimming
// surrounding whitespace: anything else, a category or severity outside the
// closed sets, a line inside a code fence, and every line of an approval or
// of WithheldFeedback (which carries none of the reviewer's text) is
// ignored. A missing or malformed finding never changes the verdict or the
// review's outcome; it is only absent from the operator's view.
func Findings(r Result, criteria int) []Finding {
	if r.Verdict != "request_changes" || r.FinalMessage == WithheldFeedback {
		return nil
	}
	var out []Finding
	fenced := false
	for _, line := range strings.Split(r.FinalMessage, "\n") {
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		m := findingPattern.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil || !slices.Contains(FindingCategories, m[2]) || !slices.Contains(FindingSeverities, m[3]) {
			continue
		}
		criterion, _ := strconv.Atoi(m[1])
		if criterion > criteria || criterion > MaxFindingCriterion {
			criterion = 0
		}
		f := Finding{Criterion: criterion, Category: m[2], Severity: m[3]}
		if slices.Contains(out, f) {
			continue
		}
		out = append(out, f)
		if len(out) == MaxFindings {
			break
		}
	}
	return out
}

// Valid reports whether f holds only values from the closed sets.
func (f Finding) Valid() bool {
	return f.Criterion >= 0 && f.Criterion <= MaxFindingCriterion && slices.Contains(FindingCategories, f.Category) && slices.Contains(FindingSeverities, f.Severity)
}
