package admission

import (
	"os"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/normalizedevent"
)

func issueFromBody(t *testing.T, body string) Issue {
	t.Helper()
	return Issue{Repository: "os-santiago/saferus", Number: 4, Revision: "r1",
		Title: "Show token lifetime in readable units", Body: body,
		AcceptanceCriteria: normalizedevent.ExtractAcceptanceCriteria(body),
		RequestedBy:        "author", AuthorizedBy: "maintainer"}
}

// The issue body that reached an independent request_changes in the live
// installation: it mixes delivery obligations, baseline comparisons and an
// operational section with reviewable software criteria.
func TestUnreviewableIssueIsNotAdmittedAndGetsAReviewableProposal(t *testing.T) {
	raw, err := os.ReadFile("testdata/saferus-issue-4.md")
	if err != nil {
		t.Fatal(err)
	}
	issue := issueFromBody(t, string(raw))
	got := Evaluate(issue, DefaultPolicy())
	if got.Decision != NeedsClarification || got.Risk != "low" {
		t.Fatalf("unreviewable issue admitted: %#v", got)
	}
	findings := ReviewabilityFindings(issue)
	kinds := map[FindingKind]int{}
	for _, f := range findings {
		kinds[f.Kind]++
	}
	if kinds[DeliveryObligation] != 1 || kinds[BaselineComparison] != 2 || kinds[OperationalSection] != 1 {
		t.Fatalf("unexpected findings %#v", findings)
	}

	proposal, unresolved := ProposeRevision(issue)
	if len(unresolved) != 0 {
		t.Fatalf("unresolved findings %#v", unresolved)
	}
	revised := issueFromBody(t, proposal)
	if again := Evaluate(revised, DefaultPolicy()); again.Decision != Accepted {
		t.Fatalf("proposal not admissible: %#v\n%s", again, proposal)
	}
	if len(ReviewabilityFindings(revised)) != 0 {
		t.Fatal("proposal still unreviewable")
	}
	// The software request, recipe and every reviewable criterion survive.
	for _, keep := range []string{
		"Improve the demo's token-lifetime presentation",
		"AI-SDLC validation recipe: saferus-token-lifetime/v1",
		"Format nonnegative safe integer seconds",
		"Cover `1 second`",
		"Preserve `Unavailable`",
		"Update the browser expectation for `#ttl` from `60 seconds` to `1 minute`.",
		"Limit the change to `web/static/ttl.js`, `tests/ttl.test.mjs`, and that single presentation assertion in `tools/verify_browser.py`.",
	} {
		if !strings.Contains(proposal, keep) {
			t.Fatalf("proposal lost %q:\n%s", keep, proposal)
		}
	}
	for _, gone := range []string{"Delivery readiness", "byte-for-byte", "every other file", "provenance", "approvals"} {
		if strings.Contains(proposal, gone) {
			t.Fatalf("proposal kept %q:\n%s", gone, proposal)
		}
	}
	if len(revised.AcceptanceCriteria) != len(issue.AcceptanceCriteria)-1 {
		t.Fatalf("criteria %d -> %d", len(issue.AcceptanceCriteria), len(revised.AcceptanceCriteria))
	}
}

func TestReviewableIssueIsUnchanged(t *testing.T) {
	issue := validIssue()
	if findings := ReviewabilityFindings(issue); len(findings) != 0 {
		t.Fatalf("false positive %#v", findings)
	}
	if body, unresolved := ProposeRevision(issue); body != issue.Body || unresolved != nil {
		t.Fatal("reviewable issue rewritten")
	}
	if got := Evaluate(issue, DefaultPolicy()); got.Decision != Accepted {
		t.Fatalf("reviewable issue not admitted %#v", got)
	}
}

func TestBaselineOnlyCriterionIsReportedNotRewritten(t *testing.T) {
	body := "Refactor the parser for clarity while keeping its public behavior identical for callers.\n\n## Acceptance criteria\n\n- [ ] All other files byte-for-byte\n- [ ] Parser tests cover empty input\n"
	issue := issueFromBody(t, body)
	got := Evaluate(issue, DefaultPolicy())
	if got.Decision != NeedsClarification {
		t.Fatalf("got %#v", got)
	}
	proposal, unresolved := ProposeRevision(issue)
	if len(unresolved) != 1 || unresolved[0].Criterion != 1 || !strings.Contains(proposal, "All other files byte-for-byte") {
		t.Fatalf("baseline-only criterion silently rewritten: %#v\n%s", unresolved, proposal)
	}
}

func TestReviewabilityKeepsStrongerDecisions(t *testing.T) {
	issue := validIssue()
	issue.Body += "\n\n## Acceptance criteria\n\n- [ ] Deploy to production after independent review\n"
	issue.AcceptanceCriteria = append(issue.AcceptanceCriteria, "Deploy to production after independent review")
	issue.AuthorizedBy = ""
	got := Evaluate(issue, DefaultPolicy())
	if got.Decision != NeedsHuman {
		t.Fatalf("reviewability overrode a stronger decision: %#v", got)
	}
	if len(got.Reasons) < 2 {
		t.Fatalf("missing reviewability reason %#v", got)
	}
}

// Review feedback: product features that mention deployment or expiry are
// reviewable, headings without a space are recognized, later reviewable
// clauses survive, and fragments are not declared resolved.
func TestReviewabilityAvoidsFalsePositivesAndLossyRewrites(t *testing.T) {
	product := "Show release information to operators so they can see what is live right now.\n\n## Problem\n\nDisplay the token expiry in minutes.\n\nAI-SDLC validation recipe: example/v1\n\n## Acceptance criteria\n\n- [ ] Display deployment status beside each release.\n- [ ] Display the token expiry in minutes.\n"
	issue := issueFromBody(t, product)
	if findings := ReviewabilityFindings(issue); len(findings) != 0 {
		t.Fatalf("product properties flagged %#v", findings)
	}
	if got := Evaluate(issue, DefaultPolicy()); got.Decision != Accepted {
		t.Fatalf("reviewable product issue blocked %#v", got)
	}

	noSpace := "Improve the status page so a person can read the current state quickly and clearly.\n\n##Acceptance criteria\n\n- [ ] Obtain independent review and deploy to the production environment.\n- [ ] Show the state label.\n"
	issue = issueFromBody(t, noSpace)
	proposal, unresolved := ProposeRevision(issue)
	if len(unresolved) != 0 || strings.Contains(proposal, "independent review") || !strings.Contains(proposal, "Show the state label.") {
		t.Fatalf("heading without space not handled: %#v\n%s", unresolved, proposal)
	}

	later := "Improve the empty list experience so people understand there is nothing to show yet.\n\n## Acceptance criteria\n\n- [ ] Render an empty state; all other files remain unchanged; show an error for invalid input.\n"
	issue = issueFromBody(t, later)
	proposal, unresolved = ProposeRevision(issue)
	if len(unresolved) != 0 || !strings.Contains(proposal, "Render an empty state; show an error for invalid input.") {
		t.Fatalf("later reviewable clause lost: %#v\n%s", unresolved, proposal)
	}

	fragment := "Improve the input handling so every case is treated consistently by the parser module.\n\n## Acceptance criteria\n\n- [ ] For each input; all other files remain unchanged.\n"
	issue = issueFromBody(t, fragment)
	proposal, unresolved = ProposeRevision(issue)
	if len(unresolved) != 1 || !strings.Contains(proposal, "For each input; all other files remain unchanged.") {
		t.Fatalf("fragment declared resolved: %#v\n%s", unresolved, proposal)
	}
	if got := Evaluate(issue, DefaultPolicy()); got.Decision != NeedsClarification {
		t.Fatalf("unresolved baseline criterion admitted %#v", got)
	}
}

// Sign-off notes never pass as criteria (audits of #874): bare
// "## Acceptance" is not an acceptance heading, and under a tolerated heading
// RV3 applies to each criterion and to the section text, so a note split
// across bullets is refused too.
func TestSignOffNotesAreNotCriteria(t *testing.T) {
	issueWith := func(section string) Issue {
		issue := validIssue()
		issue.Body = validIssue().Body + "\n\n" + section
		issue.AcceptanceCriteria = normalizedevent.ExtractAcceptanceCriteria(issue.Body)
		return issue
	}
	codes := func(issue Issue) string { return strings.Join(Evaluate(issue, DefaultPolicy()).Codes, ",") }
	// Bare "## Acceptance": no criteria, whatever the wording. As an ordinary
	// section, its text is also judged by RV3.
	for section, want := range map[string]string{
		"## Acceptance\n- Approval by the platform lead expires Friday\n- Budget authority stays with the PM\n": "acceptance-criteria-missing,operational-section",
		"## Acceptance\n- Approval from the platform lead is required.\n- The change request expires Friday.\n": "acceptance-criteria-missing,operational-section",
		"## Acceptance\n- Signed off by the PO\n": "acceptance-criteria-missing",
	} {
		if got := codes(issueWith(section)); got != want {
			t.Fatalf("%q: codes = %s, want %s", section, got, want)
		}
	}
	// Each criterion with an operational note, under a tolerated heading.
	issue := issueWith("## Acceptance Criteria:\n- Approval by the platform lead expires Friday\n- Budget authority stays with the PM\n")
	findings := ReviewabilityFindings(issue)
	if len(findings) != 2 || findings[0].Kind != OperationalCriterion || findings[0].Criterion != 1 || findings[1].Criterion != 2 || codes(issue) != "criterion-operational-note" {
		t.Fatalf("findings = %#v", findings)
	}
	if _, unresolved := ProposeRevision(issue); len(unresolved) != 2 {
		t.Fatalf("an operational criterion was removed automatically: %#v", unresolved)
	}
	// The same note split across bullets: each holds one term, the section two.
	issue = issueWith("## Criterios de aceptación\n- Approval from the platform lead is required.\n- The change request expires Friday.\n")
	findings = ReviewabilityFindings(issue)
	if len(findings) != 1 || findings[0].Kind != OperationalCriterion || findings[0].Criterion != 0 || codes(issue) != "criterion-operational-note" {
		t.Fatalf("findings = %#v", findings)
	}
	if got := Evaluate(issue, DefaultPolicy()); got.Decision != NeedsClarification {
		t.Fatalf("got %#v", got)
	}
	// Under the documented heading the same words are product behavior, as
	// before tolerant headings.
	issue = issueWith("## Acceptance criteria\n- The approval expiry is shown before the budget deadline.\n")
	if findings := ReviewabilityFindings(issue); len(findings) != 0 {
		t.Fatalf("findings = %#v", findings)
	}
	// A product criterion under a tolerated heading passes.
	if got := Evaluate(issueWith("## Acceptance criterion\n- Search returns the same results\n"), DefaultPolicy()); got.Decision != Accepted {
		t.Fatalf("got %#v", got)
	}
}

// Only the section the criteria come from is exempt from RV3; a second
// acceptance-titled section is judged like any other (finding 2).
func TestOnlyTheCriteriaSectionIsExempt(t *testing.T) {
	body := "Keep the report.\n\n## Acceptance criteria\n- The report lists every item.\n\n## Acceptance\nApproval by the platform lead expires Friday; budget authority stays with the PM.\n"
	issue := Issue{Body: body, AcceptanceCriteria: normalizedevent.ExtractAcceptanceCriteria(body)}
	findings := ReviewabilityFindings(issue)
	if len(findings) != 1 || findings[0].Kind != OperationalSection || findings[0].Section != "Acceptance" {
		t.Fatalf("findings = %#v", findings)
	}
	revised, unresolved := ProposeRevision(issue)
	if len(unresolved) != 0 || !strings.Contains(revised, "## Acceptance criteria\n- The report lists every item.") || strings.Contains(revised, "platform lead") {
		t.Fatalf("revised = %q", revised)
	}
	// The same title twice: only the selected one is kept.
	body = "Keep it.\n\n## Acceptance criteria\n- One.\n\n## Acceptance criteria\nApprovals expire with the budget deadline.\n"
	issue = Issue{Body: body, AcceptanceCriteria: normalizedevent.ExtractAcceptanceCriteria(body)}
	if revised, _ := ProposeRevision(issue); !strings.Contains(revised, "- One.") || strings.Contains(revised, "Approvals expire") {
		t.Fatalf("revised = %q", revised)
	}
}

// #1347: a ### sub-heading inside the criteria section stays inside it — a
// delivery-obligation criterion under it is removed by the proposal, an
// operational-looking group inside the section is not an operational
// section, and its lines are never skipped.
func TestSubHeadingsInsideCriteriaStayInside(t *testing.T) {
	body := "Show the pending list so operators can see what waits for review right now.\n\n## Acceptance criteria\n\n" +
		"### Villains\n- Obtain independent verification\n- `GET /api/villains/{id}` returns `404` for an unknown id\n\n" +
		"### Sign-off\nThe budget approval expires Friday.\n\n" +
		"### Heroes\n- `GET /api/heroes/{id}` returns `404` for an unknown id\n"
	issue := issueFromBody(t, body)
	if len(issue.AcceptanceCriteria) != 3 {
		t.Fatalf("criteria = %#v", issue.AcceptanceCriteria)
	}
	findings := ReviewabilityFindings(issue)
	if len(findings) != 1 || findings[0].Kind != DeliveryObligation || findings[0].Criterion != 1 {
		t.Fatalf("findings = %#v", findings)
	}
	revised, unresolved := ProposeRevision(issue)
	if len(unresolved) != 0 || strings.Contains(revised, "Obtain independent verification") ||
		!strings.Contains(revised, "- `GET /api/villains/{id}` returns `404` for an unknown id") ||
		!strings.Contains(revised, "- `GET /api/heroes/{id}` returns `404` for an unknown id") ||
		!strings.Contains(revised, "The budget approval expires Friday.") {
		t.Fatalf("revised = %q unresolved = %#v", revised, unresolved)
	}
}

// A heading inside a fenced block of a tolerated section neither ends that
// section nor hides its findings from the proposed revision (review of #874).
func TestProposeRevisionIgnoresFencedHeadingsInAToleratedSection(t *testing.T) {
	body := "## Acceptance criterion\n- Show state.\n```sh\n# example\n```\n- Obtain independent verification\n"
	issue := Issue{Body: body, AcceptanceCriteria: normalizedevent.ExtractAcceptanceCriteria(body)}
	if len(issue.AcceptanceCriteria) != 2 {
		t.Fatalf("criteria = %#v", issue.AcceptanceCriteria)
	}
	revised, unresolved := ProposeRevision(issue)
	if len(unresolved) != 0 || strings.Contains(revised, "Obtain independent verification") || !strings.Contains(revised, "- Show state.") || !strings.Contains(revised, "# example") {
		t.Fatalf("revised = %q unresolved = %#v", revised, unresolved)
	}
}
