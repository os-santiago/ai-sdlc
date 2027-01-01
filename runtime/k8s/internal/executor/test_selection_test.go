package executor

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// The quarkus-super-heroes manifest's verification command excludes
// UIResourceTests and every *IT class (issue #1001).
const quarkusExclusion = "-Dtest=!UIResourceTests,!*IT"

func flatText(s string) string { return strings.Join(strings.Fields(s), " ") }

// Every generation prompt maps acceptance criteria only to tests that
// verification executes, and every review prompt counts only those as
// coverage, with or without a stated test selection (issue #1001).
func TestPromptsCountOnlyExecutedTestsAsCoverage(t *testing.T) {
	for _, phrase := range []string{
		"Map a criterion only to a test that verification executes",
		"a test that verification's test selection excludes (stated below when the verification command excludes tests) never runs there and covers nothing, unless the issue explicitly asks for that test.",
	} {
		if !strings.Contains(flatText(AcceptanceCoverageCheck), phrase) {
			t.Fatalf("coverage check lacks %q", phrase)
		}
	}
	if flatText(ReviewExecutedCoverageRule) != "A test is acceptance coverage only if verification executes it: a criterion covered only by tests that verification's test selection excludes is not covered (request changes), unless the issue explicitly assigns that criterion to such a test; then it counts as covered, and your answer says that this coverage is unverified." {
		t.Fatalf("review rule changed: %q", ReviewExecutedCoverageRule)
	}
	a := assignmentFixture(time.Now())
	review := BuildReviewPrompt(a, "reviewed-policy", 8)
	if strings.Count(review, ReviewExecutedCoverageRule) != 1 || strings.Index(review, ReviewExecutedCoverageRule) > strings.Index(review, "<untrusted-review-data>") {
		t.Fatal("review prompt lacks the executed coverage rule as trusted text")
	}
	if strings.Contains(review, "Verification's test selection") || strings.Contains(BuildPrompt(a, "reviewed-policy"), "Verification's test selection") {
		t.Fatal("an assignment without exclusions states a test selection")
	}
}

// An assignment with the manifest's test exclusions states them, as trusted
// text before the policy and the data, in the generation prompt (with the
// rule for new tests) and in the review prompt (with the rule for coverage
// and changes to excluded classes).
func TestPromptsStateTheVerificationTestSelection(t *testing.T) {
	a := assignmentFixture(time.Now())
	a.Workspace = WorkspaceOfflineTests
	a.TestExclusions = []string{quarkusExclusion, "--ignore-glob=tests/e2e_*.py"}
	statement := `Verification's test selection: the repository's reviewed verification command
keeps the tests these arguments name out of its run, so verification never
executes them:
- -Dtest=!UIResourceTests,!*IT excludes the test classes (or Class#method tests) matching: UIResourceTests *IT
- --ignore-glob=tests/e2e_*.py excludes the test files and directories matching, relative to the repository root: tests/e2e_*.py
`
	for _, phrase := range []string{
		"Put every new test that covers an acceptance criterion in a test class or file that verification executes, never in an excluded one.",
		"Do not add tests to an excluded test class or file, and do not change one in a way that changes the data or state its other tests rely on (rows it inserts, counts it asserts, its test order)",
		"the project's own CI, which may run those tests, fails on it.",
		"The only exception is an issue that explicitly asks for a change to an excluded test: then make that change, keep the other tests' data and order intact, and say in your answer that verification did not run it.",
	} {
		if !strings.Contains(flatText(TestSelectionGeneratorRule), phrase) {
			t.Fatalf("generator rule lacks %q", phrase)
		}
	}
	for _, phrase := range []string{
		"A criterion covered only by tests in an excluded test class or file is not covered: request changes.",
		"The only exception is a criterion that the issue explicitly assigns to an excluded test: it counts as covered there (judge the rest as usual), and your answer says that this coverage is unverified.",
		"A change to an excluded test class or file is unverified: request changes when it could break the project's own CI",
		"a test added to an ordered or shared-state integration test class whose other tests count or reuse the rows it creates",
		"The task data lists the changed files this selection excludes",
	} {
		if !strings.Contains(flatText(TestSelectionReviewRule), phrase) {
			t.Fatalf("review rule lacks %q", phrase)
		}
	}
	generation := BuildPrompt(a, "reviewed-policy")
	if !strings.Contains(generation, statement+TestSelectionGeneratorRule) || strings.Index(generation, statement) > strings.Index(generation, "<untrusted-issue-data>") {
		t.Fatalf("generation prompt lacks the trusted test selection:\n%s", generation)
	}
	review := BuildReviewPrompt(a, "reviewed-policy", 8)
	if !strings.Contains(review, statement+strings.TrimSuffix(TestSelectionReviewRule, "\n")+"\n\nThe controller rejects") || strings.Index(review, statement) > strings.Index(review, "<reviewed-adev-policy>") {
		t.Fatalf("review prompt lacks the trusted test selection:\n%s", review)
	}
}

// ParseAssignment admits only test exclusions that project.TestExclusions
// derives, one per argument, and an omitted field keeps the original bytes.
func TestAssignmentTestExclusionsAreDerivedArguments(t *testing.T) {
	now := time.Now()
	plain, _ := json.Marshal(assignmentFixture(now))
	if strings.Contains(string(plain), "testExclusions") {
		t.Fatal("an assignment without exclusions changed its bytes")
	}
	parse := func(args []string) error {
		a := assignmentFixture(now)
		a.TestExclusions = args
		raw, _ := json.Marshal(a)
		_, err := ParseAssignment(raw, workspacebundle.Digest(raw), now)
		return err
	}
	if err := parse([]string{quarkusExclusion, "--ignore=tests/integration"}); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]string{
		"no exclusion":    {"-Dtest=FooTest"},
		"other argument":  {"-DskipTests"},
		"duplicate":       {quarkusExclusion, quarkusExclusion},
		"unsafe":          {"-Dtest=!<x>"},
		"spaces":          {"-Dtest=!A IT"},
		"shell script":    {"sh", "-c", "mvn '-Dtest=!*IT'"},
		"too many":        {"--ignore=a", "--ignore=b", "--ignore=c", "--ignore=d", "--ignore=e", "--ignore=f", "--ignore=g", "--ignore=h", "--ignore=i"},
		"empty -Dtest":    {"-Dtest=!"},
		"empty --ignore=": {"--ignore="},
	} {
		if parse(args) == nil {
			t.Error(name, "admitted")
		}
	}
}

// The review prompt carries, as trusted text before the data, the rule that
// a compressed read is not evidence of absence: search for the name or read
// the changed region first (issue #1026).
func TestReviewPromptSearchesBeforeConcludingAbsence(t *testing.T) {
	for _, phrase := range []string{
		"for a file the candidate changed it starts with the candidate's changed hunks.",
		"Before concluding that a test, method or behaviour is absent, search for its name with search_text, or read the changed region with read_file offset and limit:",
		`"not visible in compressed output" is not evidence of absence while reads remain.`,
		"the test methods the candidate added or modified.",
	} {
		if !strings.Contains(flatText(ReviewAbsenceRule), phrase) {
			t.Fatalf("absence rule lacks %q", phrase)
		}
	}
	review := BuildReviewPrompt(assignmentFixture(time.Now()), "reviewed-policy", 8)
	at := strings.Index(review, ReviewAbsenceRule)
	if strings.Count(review, ReviewAbsenceRule) != 1 || at > strings.Index(review, "<untrusted-review-data>") || at < strings.Index(review, ReviewExecutedCoverageRule) {
		t.Fatal("review prompt lacks the absence rule as trusted text after the coverage rule")
	}
	if strings.Contains(BuildPrompt(assignmentFixture(time.Now()), "reviewed-policy"), ReviewAbsenceRule) {
		t.Fatal("a generation prompt carries the review's absence rule")
	}
}
