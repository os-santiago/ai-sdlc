package normalizedevent

import (
	"regexp"
	"strings"
	"testing"
)

const sampleWorkItemJSON = `{
  "version": "1.0.0",
  "entity": {
    "kind": "work_item",
    "id": "revision-42",
    "number": 1573,
    "title": "fix: improve community search performance",
    "description": "## Problem\nSearch is slow.\n\n## Acceptance criteria\n- [ ] Search returns the same results\n- [ ] Latency is covered by a regression test\n\n## Context\nSee files.",
    "state": "open",
    "labels": ["ready-to-implement", "priority:P2"]
  },
  "transition": "labeled",
  "actor": {"id": "12345", "type": "user", "login": "maintainer"},
  "repository": {"id": "999", "name": "os-santiago/homedir"}
}`

func TestDecodeAcceptsWorkItem(t *testing.T) {
	event, err := Decode([]byte(sampleWorkItemJSON))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if event.Entity.Title != "fix: improve community search performance" {
		t.Fatalf("unexpected title: %q", event.Entity.Title)
	}
}

func TestDecodeRejectsNonWorkItem(t *testing.T) {
	_, err := Decode([]byte(`{"version":"1.0.0","entity":{"kind":"change_request","id":"1","title":"t","state":"open"},"transition":"opened","actor":{"id":"1","type":"bot"}}`))
	if err == nil {
		t.Fatal("expected error for non work_item entity kind")
	}
}

func TestExtractAcceptanceCriteriaFindsChecklist(t *testing.T) {
	body := "## Problem\nSearch is slow.\n\n## Acceptance criteria\n- [ ] Search returns the same results\n- [ ] Latency is covered by a regression test\n\n## Context\nSee files."
	got := ExtractAcceptanceCriteria(body)
	want := []string{"Search returns the same results", "Latency is covered by a regression test"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestExtractAcceptanceCriteriaMissingSectionReturnsNil(t *testing.T) {
	got := ExtractAcceptanceCriteria("## Problem\nNo AC section here.")
	if got != nil {
		t.Fatalf("expected nil, got %v", got)
	}
}

func TestToIssueViewProjectsFields(t *testing.T) {
	event, err := Decode([]byte(sampleWorkItemJSON))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	view, err := ToIssueView(event, "maintainer")
	if err != nil {
		t.Fatalf("ToIssueView: %v", err)
	}
	if view.Repository != "os-santiago/homedir" || view.Number != 1573 {
		t.Fatalf("got %+v", view)
	}
	if len(view.AcceptanceCriteria) != 2 {
		t.Fatalf("acceptance criteria = %v", view.AcceptanceCriteria)
	}
	if view.AuthorizedBy != "maintainer" {
		t.Fatalf("authorizedBy = %q", view.AuthorizedBy)
	}
}

func TestToIssueViewRejectsMissingRepository(t *testing.T) {
	event := Event{Entity: Entity{Kind: "work_item", Number: intPtr(1)}}
	if _, err := ToIssueView(event, ""); err == nil {
		t.Fatal("expected error for missing repository")
	}
}

func intPtr(v int) *int { return &v }

// Hand-written issues use heading variants. The heading is tolerant; the
// explicit list of criteria is still required.
func TestExtractAcceptanceCriteriaToleratesHeadingVariants(t *testing.T) {
	for _, heading := range []string{
		"## Acceptance criteria", "## AC", "## Acceptance Criteria:", "### acceptance  criteria",
		"## **Acceptance criteria**", "## **Acceptance criterion**:", "## **Acceptance criteria:**", "## Acceptance criterion ##", "## Criterios de aceptación", "## Criterios de Aceptacion:",
		"## CRITERIOS DE ACEPTACIÓN", "# Acceptance criterion",
	} {
		body := "Report odd numbers.\n\n" + heading + "\r\n- `is_odd(n)` reports whether n is odd.\n2. Tests cover 0.\n\n" +
			heading[:strings.IndexByte(heading, ' ')] + " Notes\n- not a criterion\n"
		got := ExtractAcceptanceCriteria(body)
		if len(got) != 2 || got[0] != "`is_odd(n)` reports whether n is odd." || got[1] != "Tests cover 0." {
			t.Fatalf("%q: criteria = %#v", heading, got)
		}
	}
}

func TestExtractAcceptanceCriteriaKeepsTheGate(t *testing.T) {
	for name, body := range map[string]string{
		"other heading":        "## Acceptance tests\n- one\n",
		"bare acceptance":      "## Acceptance\n- Approval from the platform lead is required.\n",
		"bold bare acceptance": "## **Acceptance**:\n- one\n",
		"heading in prose":     "## Notes on acceptance\n- one\n",
		"plain text label":     "Acceptance criteria:\n- one\n",
		"bold label":           "**Acceptance criteria**\n- one\n",
		"no list":              "## Acceptance criterion\nIt should work well.\n",
		"list after section":   "## Acceptance criterion\nIt should work.\n## Details\n- one\n",
		"empty bullets":        "## Acceptance criteria\n- \n* \n",
		"seven hashes":         "####### Acceptance criterion\n- one\n",
		"no space after hash":  "##Acceptance criterion\n- one\n",
		"fenced heading":       "```markdown\n## Acceptance criterion\n- one\n```\n",
		"only the word title":  "## Acceptance criteria and notes\n- one\n",
	} {
		if got := ExtractAcceptanceCriteria(body); got != nil {
			t.Fatalf("%s: criteria = %#v, want none", name, got)
		}
	}
}

// #1347: deeper sub-headings inside the criteria section belong to it; the
// section ends at a heading of the same or a higher level only.
func TestExtractAcceptanceCriteriaReadsSubHeadings(t *testing.T) {
	body := "## Problem\nx\n\n## Acceptance criteria\n\n### Villains\n" +
		"- `GET /api/villains/{id}` returns `404` for an unknown id\n\n### Heroes\n" +
		"- `GET /api/heroes/{id}` returns `404` for an unknown id\n\n## Notes\n- not a criterion\n"
	want := "`GET /api/villains/{id}` returns `404` for an unknown id|" +
		"`GET /api/heroes/{id}` returns `404` for an unknown id"
	if got := ExtractAcceptanceCriteria(body); strings.Join(got, "|") != want {
		t.Fatalf("criteria = %#v", got)
	}
	// The tolerated tier follows the same rule.
	got := FindAcceptance("## Acceptance criterion\n### Group\n- one\n#### Deeper\n- two\n## Next\n- three\n")
	if strings.Join(got.Criteria, "|") != "one|two" || !got.Tolerated {
		t.Fatalf("got %#v", got)
	}
	// A level-1 section ends only at another level-1 heading.
	got = FindAcceptance("# Acceptance criteria\n- one\n## Sub\n- two\n# End\n- three\n")
	if strings.Join(got.Criteria, "|") != "one|two" {
		t.Fatalf("got %#v", got)
	}
}

// #1347 comment: '+' is a bullet marker, like '-' and '*' (CommonMark).
func TestExtractAcceptanceCriteriaReadsPlusBullets(t *testing.T) {
	got := ExtractAcceptanceCriteria("## Acceptance criteria\n" +
		"+ `GET /api/heroes/{id}` returns `404` for an unknown id\n+ [ ] `POST /api/heroes` returns `201`\n")
	want := "`GET /api/heroes/{id}` returns `404` for an unknown id|`POST /api/heroes` returns `201`"
	if strings.Join(got, "|") != want {
		t.Fatalf("criteria = %#v", got)
	}
}

func TestAcceptanceHeading(t *testing.T) {
	for title, want := range map[string]bool{
		"Acceptance criteria": true, "acceptance": false, "**Acceptance**:": false, "AC": true, "Acceptance Criteria:": true,
		"__Acceptance criterion__": true, "Criterios de aceptación": true, "criterio de aceptacion": true,
		"Acceptance tests": false, "Accept": false, "": false, "Acceptance criteria (draft)": false, "ACK": false,
	} {
		if got := AcceptanceHeading(title); got != want {
			t.Fatalf("AcceptanceHeading(%q) = %v, want %v", title, got, want)
		}
	}
}

// mainExtract is the extraction of the release before tolerant headings,
// copied verbatim: every issue it admitted must keep the same criteria.
func mainExtract(body string) []string {
	loc := regexp.MustCompile(`(?im)^#{1,6}\s*(acceptance criteria|ac)\s*$`).FindStringIndex(body)
	if loc == nil {
		return nil
	}
	rest := body[loc[1]:]
	if end := regexp.MustCompile(`(?m)^#{1,6}\s`).FindStringIndex(rest); end != nil {
		rest = rest[:end[0]]
	}
	var criteria []string
	for _, line := range strings.Split(rest, "\n") {
		if match := regexp.MustCompile(`^\s*(?:[-*]|\d+[.)])\s*(?:\[[ xX]\]\s*)?(.+?)\s*$`).FindStringSubmatch(line); match != nil {
			if criterion := strings.TrimSpace(match[1]); criterion != "" {
				criteria = append(criteria, criterion)
			}
		}
	}
	return criteria
}

// An issue the earlier release admitted keeps exactly the same criteria and
// section, whatever tolerated headings it also has.
func TestFindAcceptanceKeepsTheEarlierResultForAdmittedIssues(t *testing.T) {
	for name, body := range map[string]string{
		"prose acceptance then canonical list": "## Acceptance\nSigned off by the lead.\n\n## Acceptance criteria\n- one\n- two\n",
		"canonical list then acceptance list":  "## Acceptance criteria\n- one\n\n## Acceptance\n- approval expires Friday\n",
		"acceptance list then canonical list":  "## Acceptance\n- other\n\n## Acceptance criteria\n- one\n",
		"no space canonical":                   "Body\n##Acceptance criteria\n- one\n",
		"fenced canonical quirk":               "```\n## AC\n- fenced\n```\n",
		"bash comment ends section":            "## AC\n- one\n```\n# install\n```\n- two\n",
		"crlf":                                 "## Acceptance criteria\r\n- one\r\n",
	} {
		want := mainExtract(body)
		if want == nil {
			t.Fatalf("%s: fixture not admitted by the earlier rule", name)
		}
		got := FindAcceptance(body)
		if strings.Join(got.Criteria, "|") != strings.Join(want, "|") || got.Tolerated {
			t.Fatalf("%s: got %#v, want %#v", name, got, want)
		}
	}
	if got := FindAcceptance("## Acceptance\nSigned off.\n\n## Acceptance criteria\n- one\n"); got.Line != 3 {
		t.Fatalf("canonical section line = %d", got.Line)
	}
}

// The tolerated tier ignores fenced code: a heading or bullet inside a fence
// neither starts, ends nor adds to the section.
func TestFindAcceptanceToleratedTierIsFenceAware(t *testing.T) {
	body := "Intro\n```md\n## Acceptance criterion\n- fake\n```\n## Acceptance criterion\n- real one\n```sh\n# comment\n- not a criterion\n```\n- real two\n## Notes\n- after\n"
	got := FindAcceptance(body)
	if strings.Join(got.Criteria, "|") != "real one|real two" || got.Line != 5 || !got.Tolerated {
		t.Fatalf("got %#v", got)
	}
	// A canonical heading without bullets falls through to a tolerated one.
	got = FindAcceptance("## Acceptance criteria\nTBD\n## Acceptance criterion\n- one\n")
	if strings.Join(got.Criteria, "|") != "one" || got.Line != 2 || !got.Tolerated {
		t.Fatalf("got %#v", got)
	}
	if got := FindAcceptance("## Acceptance criterion\nprose only\n"); got.Line != -1 || got.Criteria != nil {
		t.Fatalf("got %#v", got)
	}
}

// Fences close only with the same character, at least as long, and nothing
// after it (review of #874).
func TestFencedLinesFollowsCommonMarkClosing(t *testing.T) {
	for name, body := range map[string]string{
		"tilde fence holding a backtick fence": "~~~markdown\n```\n## Acceptance criterion\n- example\n```\n~~~\n",
		"longer opening fence":                 "````\n```\n## Acceptance criterion\n- example\n````\n",
		"close with info string is content":    "```\n```sh\n## Acceptance criterion\n- example\n```\n",
		"unclosed fence":                       "```\n## Acceptance criterion\n- example\n",
	} {
		if got := FindAcceptance(body); got.Criteria != nil {
			t.Fatalf("%s: fenced list used as criteria: %#v", name, got)
		}
	}
	got := FencedLines("a\n~~~\n```\nb\n~~~~\nc")
	want := []bool{false, true, true, true, true, false}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("FencedLines = %v, want %v", got, want)
		}
	}
	if got := FindAcceptance("```\n## x\n```\n## Acceptance criterion\n- real\n"); strings.Join(got.Criteria, "|") != "real" {
		t.Fatalf("got %#v", got)
	}
}
