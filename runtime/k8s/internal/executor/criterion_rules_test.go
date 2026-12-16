package executor

import (
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewresult"
)

// The review prompt pins the level substitution rule: an executed test at
// the same or a stronger level covers a criterion, only if verification
// executed it, and a weaker level does not (issue #1022).
func TestReviewPromptPinsLevelSubstitution(t *testing.T) {
	for _, phrase := range []string{
		"A criterion that names a test level is covered by an executed test of the same behaviour at that level or a stronger one.",
		"The levels, weakest first: unit (the code under test with its collaborators mocked or stubbed), integration (real collaborators in the same test run,",
		"and end-to-end (the packaged application driven from outside).",
		"A test at the level the criterion names is judged as any other coverage, by the rule above on executed coverage; this rule does not change that.",
		"A test at a stronger level stands in for the named level only if the task data lists its file among the changed test files that verification executed and passed, and it is not disabled or skipped.",
		`When such a listed stronger-level test covers a criterion, accept it, say so in one line that names the criterion and the test ("level substitution: ..."), and do not request changes for the level alone.`,
		"A weaker level than the one named (mocked where the criterion names real collaborators), an unlisted test standing in for a stronger level, or a test that does not exercise the stated behaviour does not cover the criterion.",
	} {
		if !strings.Contains(flatText(ReviewLevelSubstitutionRule), phrase) {
			t.Fatalf("level substitution rule lacks %q", phrase)
		}
	}
	// The listing restricts only substitution (review of 0541e62c, N1): no
	// sentence makes the list a condition of same-level coverage.
	if strings.Contains(flatText(ReviewLevelSubstitutionRule), "A test counts as executed only if") {
		t.Fatal("the level substitution rule restricts same-level coverage to listed files")
	}
	review := BuildReviewPrompt(assignmentFixture(time.Now()), "reviewed-policy", 8)
	at := strings.Index(review, ReviewLevelSubstitutionRule)
	if strings.Count(review, ReviewLevelSubstitutionRule) != 1 || at < strings.Index(review, ReviewExecutedCoverageRule) || at > strings.Index(review, "<untrusted-review-data>") {
		t.Fatal("review prompt lacks the level substitution rule as trusted text after the coverage rule")
	}
	if strings.Contains(BuildPrompt(assignmentFixture(time.Now()), "reviewed-policy"), ReviewLevelSubstitutionRule) {
		t.Fatal("a generation prompt carries the review's level substitution rule")
	}
}

// The review prompt pins the conflict escalation wording: the fixed marker,
// on its own line right before the verdict line, only with a request for
// changes, and only for criteria no candidate could satisfy (issue #1022).
func TestReviewPromptPinsCriterionConflictEscalation(t *testing.T) {
	for _, phrase := range []string{
		"If two acceptance criteria contradict each other, or one cannot be satisfied as worded under this project's verification",
		"it requires a test level that verification never runs, or a level that cannot observe the behaviour",
		"so that no candidate could satisfy it even with the level substitution above, explain which criteria conflict and why, and write the line CRITERION-CONFLICT on its own, as the line right before the verdict line, with the request changes verdict.",
		"Use it only for criteria no candidate could satisfy, never for a defect this candidate could fix, and never with an approval.",
	} {
		if !strings.Contains(flatText(ReviewCriterionConflictRule), phrase) {
			t.Fatalf("conflict rule lacks %q", phrase)
		}
	}
	if !strings.Contains(ReviewCriterionConflictRule, "\n"+reviewresult.CriterionConflictLine+"\n") {
		t.Fatal("the marker is not on its own line")
	}
	review := BuildReviewPrompt(assignmentFixture(time.Now()), "reviewed-policy", 8)
	at := strings.Index(review, ReviewCriterionConflictRule)
	if strings.Count(review, ReviewCriterionConflictRule) != 1 || at < strings.Index(review, ReviewLevelSubstitutionRule) || at > strings.Index(review, "<untrusted-review-data>") {
		t.Fatal("review prompt lacks the conflict rule as trusted text after the substitution rule")
	}
	// The rules never write a verdict marker of their own: the answer rules
	// allow "verdict:" only on the answer's last line.
	for _, rule := range []string{ReviewLevelSubstitutionRule, ReviewCriterionConflictRule} {
		if strings.Contains(strings.ToLower(rule), "verdict:") {
			t.Fatal("a rule quotes a verdict marker")
		}
	}
}
