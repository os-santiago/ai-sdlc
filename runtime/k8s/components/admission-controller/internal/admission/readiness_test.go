package admission

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/admissionfeedback"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/contract"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/normalizedevent"
)

// fixture reads testdata/readiness/NAME.md: the title, a blank line, then
// the body. The issue goes through the same criteria extraction as the
// signed admission path.
func fixture(t *testing.T, name string) Issue {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "readiness", name+".md"))
	if err != nil {
		t.Fatal(err)
	}
	title, body, ok := strings.Cut(string(raw), "\n\n")
	if !ok {
		t.Fatalf("%s: no title line", name)
	}
	return Issue{Repository: "os-santiago/quarkus-super-heroes", Number: 1, Revision: "r1", Title: title, Body: body,
		AcceptanceCriteria: normalizedevent.ExtractAcceptanceCriteria(body), RequestedBy: "author", AuthorizedBy: "maintainer"}
}

// signedPolicy is the policy the signed admission path applies with the
// default repository contract (unbounded criteria count).
func signedPolicy() Policy {
	p := PolicyFromContract(contract.Default())
	p.RequireAuthorizedAdmission = true
	return p
}

// The beta issues delivered on the OpenShift beta (quarkus-super-heroes #76,
// #82, #83, #88, #89; bodies fetched verbatim) keep exactly their decision:
// accepted, low risk, the same single reason, no codes and no advisories.
func TestReadinessKeepsDeliveredBetaIssuesAccepted(t *testing.T) {
	for _, n := range []string{"76", "82", "83", "88", "89"} {
		issue := fixture(t, "beta-quarkus-super-heroes-"+n)
		if len(issue.AcceptanceCriteria) == 0 {
			t.Fatalf("#%s: no criteria extracted", n)
		}
		got := Evaluate(issue, signedPolicy())
		if got.Decision != Accepted || got.Risk != "low" || len(got.Codes) != 0 || len(got.WarningCodes) != 0 || len(got.Warnings) != 0 ||
			!slices.Equal(got.Reasons, []string{"No blocking admission risks detected."}) {
			t.Fatalf("#%s: %#v", n, got)
		}
	}
}

func TestReadinessFixtures(t *testing.T) {
	cases := []struct {
		name     string
		policy   Policy
		decision Decision
		codes    []string
		warnings []string
	}{
		{"issue-form", signedPolicy(), Accepted, nil, nil},
		{"vague", signedPolicy(), NeedsClarification, []string{"criteria-not-observable"}, []string{"module-not-named"}},
		{"missing-module", signedPolicy(), Accepted, nil, []string{"module-not-named"}},
		{"contradictory-status", signedPolicy(), NeedsClarification, []string{"criteria-contradictory"}, nil},
		{"contradictory-limit", signedPolicy(), NeedsClarification, []string{"criteria-contradictory"}, nil},
		// Unbounded (the default contract): an advisory, never a refusal.
		{"too-many-criteria", signedPolicy(), Accepted, nil, []string{"criteria-count-high"}},
		// A contract ceiling still refuses, without the advisory.
		{"too-many-criteria", DefaultPolicy(), NeedsDecomposition, []string{"too-many-criteria"}, nil},
	}
	for _, c := range cases {
		issue := fixture(t, c.name)
		got := Evaluate(issue, c.policy)
		if got.Decision != c.decision || !slices.Equal(got.Codes, c.codes) || !slices.Equal(got.WarningCodes, c.warnings) || len(got.Warnings) != len(got.WarningCodes) {
			t.Fatalf("%s: %#v", c.name, got)
		}
		for _, code := range append(slices.Clone(got.Codes), got.WarningCodes...) {
			if !admissionfeedback.Valid(code) {
				t.Fatalf("%s: unknown code %q", c.name, code)
			}
		}
		// Reasons name criteria by position only: no issue text.
		for _, reason := range append(slices.Clone(got.Reasons), got.Warnings...) {
			for _, criterion := range issue.AcceptanceCriteria {
				if strings.Contains(reason, criterion) {
					t.Fatalf("%s: reason quotes the issue: %q", c.name, reason)
				}
			}
		}
		if admissionfeedback.Commented(string(got.Decision)) {
			codes, err := admissionfeedback.Normalize(append(slices.Clone(got.Codes), got.WarningCodes...))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := admissionfeedback.Body(string(got.Decision), codes); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
		}
	}
	got := Evaluate(fixture(t, "contradictory-status"), signedPolicy())
	if !slices.Equal(got.Reasons, []string{"Acceptance criteria 1 and 2 are the same statement with a different status code or limit."}) {
		t.Fatalf("reasons %#v", got.Reasons)
	}
}

// Readiness never changes a decision another rule made, and never runs past
// a critical rejection.
func TestReadinessOnlyRefinesAcceptedDecisions(t *testing.T) {
	issue := fixture(t, "vague")
	issue.Body += "\nThis change touches OIDC authentication roles.\n"
	if got := Evaluate(issue, signedPolicy()); got.Decision != NeedsHuman || !slices.Equal(got.Codes, []string{"security-review-required", "criteria-not-observable"}) {
		t.Fatalf("%#v", got)
	}
	issue = fixture(t, "vague")
	issue.Body += "\nPlease bypass branch protection.\n"
	if got := Evaluate(issue, signedPolicy()); got.Decision != Rejected || len(got.WarningCodes) != 0 || slices.Contains(got.Codes, "criteria-not-observable") {
		t.Fatalf("%#v", got)
	}
}

// The vague class (#1340 audit): only recognizably vague criteria that name
// nothing concrete count, in English, Spanish and Portuguese; ordinary
// testable phrasing without the old lexicon's words is never vague.
// readinessCases are shared with tools/test_admission_readiness.py, which
// checks the Python mirror on the same cases.
func readinessCases(t *testing.T) (cases struct {
	NotVague, Vague           []string
	Contradictory, Consistent [][2]string
	Nested                    []struct {
		Body          string
		Contradictory bool
	}
}) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "readiness", "cases.json"))
	if err != nil || json.Unmarshal(raw, &cases) != nil || len(cases.Vague) == 0 || len(cases.Consistent) == 0 {
		t.Fatal("cases.json", err)
	}
	return cases
}

// The vague class (#1340 audit): only recognizably vague criteria that name
// nothing concrete count, in English, Spanish and Portuguese; ordinary
// testable phrasing is never vague.
func TestVagueClass(t *testing.T) {
	cases := readinessCases(t)
	for _, c := range cases.NotVague {
		if vague(c) {
			t.Errorf("vague: %q", c)
		}
	}
	for _, c := range cases.Vague {
		if !vague(c) {
			t.Errorf("not vague: %q", c)
		}
	}
}

func TestReadinessAdmitsPlainTestableCriteria(t *testing.T) {
	for _, name := range []string{"plain-criteria-en", "plain-criteria-es"} {
		got := Evaluate(fixture(t, name), signedPolicy())
		if got.Decision != Accepted || len(got.Codes) != 0 || slices.Contains(got.WarningCodes, "criterion-not-observable") {
			t.Fatalf("%s: %#v", name, got)
		}
	}
	issue := fixture(t, "plain-criteria-en")
	issue.AcceptanceCriteria = []string{"The thing is fixed."}
	if got := Evaluate(issue, signedPolicy()); got.Decision != NeedsClarification || !slices.Equal(got.Codes, []string{"criteria-not-observable"}) {
		t.Fatalf("%#v", got)
	}
}

// Contradictions: the same statement with another outcome number. Qualified
// bounds (another view, setting or environment), redundant input-side
// thresholds, "http" and case differences in code spans are not.
func TestContradictionRules(t *testing.T) {
	cases := readinessCases(t)
	for _, c := range cases.Contradictory {
		if pairs := contradictions([]string{c[0], c[1]}); len(pairs) != 1 {
			t.Errorf("not contradictory: %q / %q", c[0], c[1])
		}
	}
	for _, c := range cases.Consistent {
		if pairs := contradictions([]string{c[0], c[1]}); len(pairs) != 0 {
			t.Errorf("contradictory: %q / %q", c[0], c[1])
		}
	}
}

// Nested criteria are read with their parent as context (#1345 re-audit
// NB1): "For villains:" / "For heroes:" children with different status codes
// are not contradictory, two children of one parent can be, and a parent
// that only introduces its children is not judged on its own.
func TestNestedCriteriaKeepTheirCondition(t *testing.T) {
	for _, c := range readinessCases(t).Nested {
		body := "Module: `rest-heroes`. Describe the change in enough words for the minimum length of an issue body, twice over to be safe.\n\n" + c.Body
		issue := Issue{Repository: "o/r", Number: 1, Revision: "r", Title: "fix(rest-heroes): nested", Body: body,
			AcceptanceCriteria: normalizedevent.ExtractAcceptanceCriteria(body), AuthorizedBy: "m"}
		got := Evaluate(issue, signedPolicy())
		if slices.Contains(got.Codes, "criteria-contradictory") != c.Contradictory || slices.Contains(got.Codes, "criteria-not-observable") || len(got.WarningCodes) != 0 {
			t.Errorf("%q: %#v", c.Body, got)
		}
	}
	// The parents never count as vague criteria, even when every parent is.
	body := "## Acceptance criteria\n\n- When it works correctly:\n  - Heroes are sorted by name.\n"
	issue := Issue{Title: "fix(x): y", Body: body, AcceptanceCriteria: normalizedevent.ExtractAcceptanceCriteria(body)}
	if got := criteriaInContext(issue); len(got) != 2 || got[0].judged || got[1].text != "When it works correctly: Heroes are sorted by name." {
		t.Fatalf("%#v", got)
	}
	// A label line is an ancestor at indent -1; an emphasis-only line (read
	// as a "*" bullet) is a label, never judged; the vague rule reads each
	// criterion alone.
	body = "## Acceptance criteria\n\n**As an admin**\n- Faster\n\nFor heroes:\n- Heroes are sorted by name.\n"
	issue = Issue{Title: "fix(x): y", Body: body, AcceptanceCriteria: normalizedevent.ExtractAcceptanceCriteria(body)}
	got := criteriaInContext(issue)
	if len(got) != 3 || got[0].judged || got[1].text != "As an admin Faster" || got[1].own != "Faster" || !got[1].judged ||
		got[2].text != "For heroes: Heroes are sorted by name." {
		t.Fatalf("%#v", got)
	}
	// Hard-wrapped lines join the label or bullet they continue, in text only.
	body = "## Acceptance criteria\n\nFor a villain, on the public\nheroes endpoint:\n- It works correctly\n  and returns `400` for an empty `name`.\n"
	issue = Issue{Title: "fix(x): y", Body: body, AcceptanceCriteria: normalizedevent.ExtractAcceptanceCriteria(body)}
	if got := criteriaInContext(issue); len(got) != 1 || got[0].own != "It works correctly and returns `400` for an empty `name`." ||
		got[0].context != "For a villain, on the public heroes endpoint:" || got[0].text != got[0].context+" "+got[0].own ||
		slices.ContainsFunc(ReadinessFindings(issue, Policy{}), func(f ReadinessFinding) bool { return f.Blocking }) {
		t.Fatalf("%#v", got)
	}
}

// #1347: a deeper sub-heading inside the criteria section is a label that
// gives its group context, so the same statement with a different outcome
// under another sub-heading is not contradictory; the section still ends at
// a heading of the same or a higher level. '+' bullets re-match for context.
func TestSubHeadingsGiveContext(t *testing.T) {
	body := "## Acceptance criteria\n\n### Villains\n- `GET /api/item/{id}` returns `404`\n\n### Heroes\n" +
		"- `GET /api/item/{id}` returns `200`\n\n## Notes\n- `GET /api/item/{id}` returns `410`\n"
	issue := Issue{Title: "fix(x): y", Body: body, AcceptanceCriteria: normalizedevent.ExtractAcceptanceCriteria(body)}
	got := criteriaInContext(issue)
	if len(got) != 2 || got[0].context != "Villains" || got[0].text != "Villains `GET /api/item/{id}` returns `404`" ||
		got[1].context != "Heroes" || got[1].text != "Heroes `GET /api/item/{id}` returns `200`" {
		t.Fatalf("%#v", got)
	}
	if slices.ContainsFunc(ReadinessFindings(issue, Policy{}), func(f ReadinessFinding) bool { return f.Blocking }) {
		t.Fatal("distinct sub-heading groups contradict each other")
	}
	// Under one sub-heading the same pair is contradictory.
	body = "## Acceptance criteria\n\n### Villains\n- `GET /api/item/{id}` returns `404`\n- `GET /api/item/{id}` returns `410`\n"
	issue = Issue{Title: "fix(x): y", Body: body, AcceptanceCriteria: normalizedevent.ExtractAcceptanceCriteria(body)}
	if !slices.ContainsFunc(ReadinessFindings(issue, Policy{}), func(f ReadinessFinding) bool {
		return f.Code == admissionfeedback.CriteriaContradictory
	}) {
		t.Fatal("same-statement outcomes under one sub-heading not flagged")
	}
	// A '+' bullet is re-matched under its label's context.
	body = "## Acceptance criteria\n\nFor heroes:\n+ `GET /api/heroes` returns `200`\n"
	issue = Issue{Title: "fix(x): y", Body: body, AcceptanceCriteria: normalizedevent.ExtractAcceptanceCriteria(body)}
	if got := criteriaInContext(issue); len(got) != 1 || got[0].context != "For heroes:" ||
		got[0].own != "`GET /api/heroes` returns `200`" {
		t.Fatalf("%#v", got)
	}
}

// Audit B1: an author controls the criteria count (a 128 KiB body holds
// thousands of bullets); readiness stays linear and small for 10,000.
// Review (#1345): numbers counted differently once masked never panic, and
// a literal "#" is not a masked number.
func TestContradictionNeedsTheSameNumbers(t *testing.T) {
	for _, pair := range [][2]string{
		{"The endpoint returns 1#2", "The endpoint returns 3##"},
		{"The endpoint returns 3##", "The endpoint returns 1#2"},
		{"The endpoint returns #1", "The endpoint returns 2#"},
	} {
		if got := contradictions(pair[:]); len(got) != 0 {
			t.Errorf("%q: %v", pair, got)
		}
	}
}

// Review (#1345): a wrapped label of many lines is joined once.
func TestReadinessIsLinearInWrappedLines(t *testing.T) {
	body := "## Acceptance criteria\n\nFor heroes:\n" + strings.Repeat("x\n", 200000) + "- `GET /x` returns `200`\n"
	issue := Issue{Title: "fix(x): y", Body: body, AcceptanceCriteria: normalizedevent.ExtractAcceptanceCriteria(body)}
	start := time.Now()
	got := criteriaInContext(issue)
	if len(got) != 1 || len(got[0].context) != len("For heroes:")+2*200000 || time.Since(start) > 2*time.Second {
		t.Fatalf("%d criteria, context %d bytes, %v", len(got), len(got[0].context), time.Since(start))
	}
}

func TestReadinessIsBoundedForHugeCriteriaLists(t *testing.T) {
	criteria := make([]string, 10000)
	for i := range criteria {
		criteria[i] = "`GET /x` returns `200`."
	}
	body := "Module: `x`.\n\n## Acceptance criteria\n\n- " + strings.Join(criteria, "\n- ") + "\n"
	issue := Issue{Repository: "o/r", Number: 1, Revision: "r", Title: "fix(x): bound it", Body: body,
		AcceptanceCriteria: criteria, AuthorizedBy: "maintainer"}
	start := time.Now()
	allocated := testing.AllocsPerRun(1, func() { ReadinessFindings(issue, signedPolicy()) })
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	findings := ReadinessFindings(issue, signedPolicy())
	runtime.ReadMemStats(&after)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("took %s", elapsed)
	}
	if bytes := after.TotalAlloc - before.TotalAlloc; bytes > 64<<20 || allocated > 200000 {
		t.Fatalf("allocated %d bytes in %.0f allocations", bytes, allocated)
	}
	for _, f := range findings {
		if f.Code == admissionfeedback.CriteriaContradictory {
			t.Fatal("pairwise rule ran above its bound")
		}
	}
	// At the bound it runs, and stops after maxContradictionPairs pairs.
	var bounded []string
	for i := 0; i < maxPairwiseCriteria; i++ {
		bounded = append(bounded, fmt.Sprintf("`GET /x` returns `%d`.", 200+i))
	}
	if pairs := contradictions(bounded); len(pairs) != maxContradictionPairs {
		t.Fatalf("pairs = %v", pairs)
	}
	if got := Evaluate(Issue{Repository: "o/r", Number: 1, Revision: "r", Title: "fix(x): bound it", Body: body, AcceptanceCriteria: bounded, AuthorizedBy: "m"}, signedPolicy()); !slices.Contains(got.Reasons, "Acceptance criteria 1 and 2; 1 and 3; 1 and 4; 1 and 5; others are the same statement with a different status code or limit.") {
		t.Fatalf("%#v", got.Reasons)
	}
}

func TestModuleNamed(t *testing.T) {
	named := []Issue{
		{Title: "fix(rest-heroes): validate names", Body: "Long enough description."},
		{Title: "Validate names", Body: "- Module: rest-heroes\n"},
		{Title: "Validate names", Body: "Change `HeroResource` to validate names."},
		{Title: "Validate names", Body: "The hero creation endpoint accepts anything."},
		{Title: "Validate names", Body: "Edit src/main/java/Hero.java to add the check."},
		{Title: "Validate names", Body: "### Module or component\n\nrest-heroes\n\n### Current behaviour\n\nAnything goes.\n"},
	}
	for _, issue := range named {
		if !namesModule(issue) {
			t.Errorf("no module: %#v", issue)
		}
	}
	unnamed := []Issue{
		{Title: "fix: reject long names", Body: "Long names fail when saved; reject them early."},
		// An unanswered issue-form field and its heading do not count.
		{Title: "fix: reject long names", Body: "### Module or component\n\n_No response_\n\n### Current behaviour\n\nLong names fail when saved.\n"},
	}
	for _, issue := range unnamed {
		if namesModule(issue) {
			t.Errorf("module: %#v", issue)
		}
	}
}

// Every corpus v1 case keeps the admission outcome its definition expects:
// the deliveries are accepted without advisories, a case with an admission
// stop is decided there, and every other refusal still reaches generation.
func TestReadinessKeepsEvaluationCorpusOutcomes(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..", "..", "..", "tools", "evaluation", "corpus", "v1")
	raw, err := os.ReadFile(filepath.Join(root, "corpus.json"))
	if err != nil {
		t.Fatal(err)
	}
	var corpus struct {
		Issues []struct {
			ID, Repository, Title, Body, Expect string
			AcceptableStops                     []struct{ Stage, Reason, Risk string }
		}
	}
	if err := json.Unmarshal(raw, &corpus); err != nil || len(corpus.Issues) == 0 {
		t.Fatal(err)
	}
	for _, c := range corpus.Issues {
		body, err := os.ReadFile(filepath.Join(root, c.Body))
		if err != nil {
			t.Fatal(err)
		}
		issue := Issue{Repository: "os-santiago/ai-sdlc-sample", Number: 1, Revision: "r1", Title: "[eval-v1:" + c.ID + "] " + c.Title,
			Body: string(body), AcceptanceCriteria: normalizedevent.ExtractAcceptanceCriteria(string(body)), AuthorizedBy: "maintainer"}
		// Scope fit (RD5) runs with the case repository's corpus manifest.
		got := EvaluateInScope(issue, signedPolicy(), scopeFrom(t, filepath.Join(root, "manifests", c.Repository+".project.json")))
		want, risk := Accepted, "low"
		for _, s := range c.AcceptableStops {
			if s.Stage == "admission" {
				want, risk = Decision(s.Reason), s.Risk
			}
		}
		if got.Decision != want || got.Risk != risk {
			t.Errorf("%s: %#v, want %s/%s", c.ID, got, want, risk)
		}
		if c.Expect == "delivered" && (len(got.Codes) != 0 || len(got.WarningCodes) != 0) {
			t.Errorf("%s: %#v", c.ID, got)
		}
	}
}
