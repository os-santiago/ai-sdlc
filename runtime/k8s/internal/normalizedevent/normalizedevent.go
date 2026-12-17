// Package normalizedevent decodes spec/normalized-event.schema.json payloads
// and projects a work_item entity into the admission
// component's Issue type.
//
// This is the k8s/OpenShift control plane's intake boundary: it consumes the
// same canonical event consumed by the control plane, so a repository's
// trigger surface (GitHub webhook, GitLab, forge-neutral future adapters)
// does not depend on a delivery-system-specific event shape.
package normalizedevent

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// Entity mirrors the schema's "entity" object for the work_item kind.
type Entity struct {
	Kind        string   `json:"kind"`
	ID          string   `json:"id"`
	Number      *int     `json:"number"`
	Title       string   `json:"title"`
	Description *string  `json:"description"`
	State       string   `json:"state"`
	Labels      []string `json:"labels"`
}

// Actor mirrors the schema's "actor" object.
type Actor struct {
	ID    string  `json:"id"`
	Type  string  `json:"type"`
	Login *string `json:"login"`
}

// Repository mirrors the schema's "repository" object.
type Repository struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Event is the subset of spec/normalized-event.schema.json this package
// decodes. Unknown fields are ignored per the contract's forward-compat
// rule ("Consumers must ignore unknown JSON properties.").
type Event struct {
	Version    string      `json:"version"`
	Entity     Entity      `json:"entity"`
	Transition string      `json:"transition"`
	Actor      Actor       `json:"actor"`
	Repository *Repository `json:"repository"`
}

// Decode parses a normalized-event JSON payload.
func Decode(raw []byte) (Event, error) {
	var event Event
	if err := json.Unmarshal(raw, &event); err != nil {
		return Event{}, fmt.Errorf("decode normalized event: %w", err)
	}
	if event.Entity.Kind != "work_item" {
		return Event{}, fmt.Errorf("normalized event entity.kind %q is not work_item", event.Entity.Kind)
	}
	return event, nil
}

// canonicalHeading is the documented acceptance heading exactly as earlier
// releases matched it (spec/definition-of-ready.md R2). It is kept unchanged,
// including its quirks (no space needed after '#', no code-fence awareness),
// so every issue those releases admitted keeps exactly the same criteria:
// in-flight work compares its recorded criteria with a fresh extraction
// (internal/execution readiness).
var canonicalHeading = regexp.MustCompile(`(?im)^#{1,6}\s*(acceptance criteria|ac)\s*$`)
var bulletLine = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])\s*(?:\[[ xX]\]\s*)?(.+?)\s*$`)
var nextHeading = regexp.MustCompile(`(?m)^#{1,6}\s`)

// toleratedHeading is a heading line of the tolerated tier: a space after
// the '#' run is required, like the section terminator.
var toleratedHeading = regexp.MustCompile(`^#{1,6}[ \t]+(.*?)[ \t#]*$`)
var fenceOpen = regexp.MustCompile("^[ ]{0,3}(`{3,}|~{3,})(.*)$")

// FencedLines reports, per line of body, whether it is a fenced code block
// delimiter or inside one (CommonMark: a block closes only with the same
// character, at least as long as its opening, with nothing but spaces after
// it; a backtick fence's info string has no backtick). An unclosed block runs
// to the end of the body.
func FencedLines(body string) []bool {
	lines := strings.Split(body, "\n")
	fenced := make([]bool, len(lines))
	open := ""
	for i, raw := range lines {
		line := strings.TrimRight(raw, "\r")
		m := fenceOpen.FindStringSubmatch(line)
		switch {
		case open == "" && m != nil && !(m[1][0] == '`' && strings.Contains(m[2], "`")):
			open = m[1]
			fenced[i] = true
		case open != "":
			fenced[i] = true
			if m != nil && m[1][0] == open[0] && len(m[1]) >= len(open) && strings.TrimSpace(m[2]) == "" {
				open = ""
			}
		}
	}
	return fenced
}

// acceptanceTitles are the normalized section titles that introduce the
// acceptance criteria. "Acceptance criteria" and "AC" are the documented
// form (spec/definition-of-ready.md R2); the rest are unambiguous
// equivalents people write by hand. Only the heading is tolerant: the section
// must still hold at least one bullet or numbered criterion, and a section
// under a tolerated heading gets the stricter reviewability check (see
// AcceptanceSection.Tolerated).
//
// Bare "Acceptance" is deliberately absent. Issue
// os-santiago/quarkus-super-heroes#14 used it, but it also heads sign-off
// notes ("Approval from the platform lead is required." / "Signed off by the
// PO"), which no term list can tell apart from criteria. Such an issue is
// decided needs-clarification, and admission feedback tells its author to
// use "## Acceptance criteria".
var acceptanceTitles = map[string]bool{
	"acceptance criteria":     true,
	"acceptance criterion":    true,
	"ac":                      true,
	"criterios de aceptación": true,
	"criterios de aceptacion": true,
	"criterio de aceptación":  true,
	"criterio de aceptacion":  true,
}

// AcceptanceHeading reports whether a heading title introduces the
// acceptance criteria. It ignores case, surrounding emphasis (** or __),
// a trailing colon and repeated spaces, so "Acceptance Criteria:" and
// "**Acceptance**" match; any other word, such as "Acceptance tests" or
// "Notes on acceptance", does not.
func AcceptanceHeading(title string) bool {
	// A colon may sit outside the emphasis ("**Acceptance**:") or inside it
	// ("**Acceptance:**"); it is removed on both sides.
	t := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(title), ":"))
	for _, mark := range []string{"**", "__"} {
		if len(t) > 2*len(mark) && strings.HasPrefix(t, mark) && strings.HasSuffix(t, mark) {
			t = strings.TrimSpace(t[len(mark) : len(t)-len(mark)])
		}
	}
	t = strings.TrimSpace(strings.TrimSuffix(t, ":"))
	t = strings.Join(strings.Fields(strings.ToLower(t)), " ")
	return acceptanceTitles[t]
}

// headingLevel is the number of '#' that open a heading line.
func headingLevel(line string) int {
	level := 0
	for level < len(line) && line[level] == '#' {
		level++
	}
	return level
}

// sameOrHigherHeading is the offset in text of the first heading at the
// section heading's level or higher (as many or fewer '#'). A deeper heading
// (a ### group inside a ## section) belongs to the section and does not end
// it. -1 when the section runs to the end of the text.
func sameOrHigherHeading(text string, level int) int {
	offset := 0
	for {
		loc := nextHeading.FindStringIndex(text[offset:])
		if loc == nil {
			return -1
		}
		if headingLevel(text[offset+loc[0]:]) <= level {
			return offset + loc[0]
		}
		offset += loc[1]
	}
}

// AcceptanceSection is the one section an issue's criteria come from.
type AcceptanceSection struct {
	// Criteria are its bullet lines; nil when there is no section or it has
	// no bullet.
	Criteria []string
	// Line is the 0-based line of its heading, or -1 when none was selected.
	Line int
	// Tolerated is true when the criteria come from a tolerated heading
	// rather than the documented "## Acceptance criteria" or "## AC".
	Tolerated bool
	// Text is the tolerated section's text after its heading, up to the next
	// heading outside a fence (empty for the documented heading).
	Text string
}

// FindAcceptance selects the acceptance section of an issue body in two
// tiers:
//
//  1. The documented heading, with exactly the earlier rule: the first line
//     canonicalHeading matches. When it yields at least one criterion, that
//     is the result, so an issue earlier releases admitted keeps the same
//     criteria and section.
//  2. Otherwise the first heading, outside fenced code blocks and with a
//     space after '#', whose title AcceptanceHeading accepts but that is not
//     the documented form (for example "## Acceptance Criteria:" or
//     "## Criterios de aceptación"). Its bullets outside fenced code blocks, up to the next
//     heading of the same or a higher level outside a fence, are the
//     criteria.
//
// In both tiers the section ends at the next heading of the same or a higher
// level only: a deeper sub-heading (### groups inside a ## section) belongs
// to the section, so the bullets under it are criteria too (#1347).
//
// When neither tier yields a criterion, the result has no criteria and Line
// -1: no section supplies criteria.
func FindAcceptance(body string) AcceptanceSection {
	if loc := canonicalHeading.FindStringIndex(body); loc != nil {
		rest := body[loc[1]:]
		if end := sameOrHigherHeading(rest, headingLevel(body[loc[0]:])); end >= 0 {
			rest = rest[:end]
		}
		var criteria []string
		for _, line := range strings.Split(rest, "\n") {
			if match := bulletLine.FindStringSubmatch(line); match != nil {
				if criterion := strings.TrimSpace(match[1]); criterion != "" {
					criteria = append(criteria, criterion)
				}
			}
		}
		if len(criteria) > 0 {
			return AcceptanceSection{Criteria: criteria, Line: strings.Count(body[:loc[0]], "\n")}
		}
	}
	lines := strings.Split(body, "\n")
	fenced := FencedLines(body)
	start := -1
	for i, raw := range lines {
		line := strings.TrimRight(raw, "\r")
		if fenced[i] {
			continue
		}
		if m := toleratedHeading.FindStringSubmatch(line); m != nil && AcceptanceHeading(m[1]) && !canonicalHeading.MatchString(line) {
			start = i
			break
		}
	}
	if start < 0 {
		return AcceptanceSection{Line: -1}
	}
	var criteria []string
	level := headingLevel(lines[start])
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		line := strings.TrimRight(lines[i], "\r")
		if fenced[i] {
			continue
		}
		if nextHeading.MatchString(line) && headingLevel(line) <= level {
			end = i
			break
		}
		if match := bulletLine.FindStringSubmatch(line); match != nil {
			if criterion := strings.TrimSpace(match[1]); criterion != "" {
				criteria = append(criteria, criterion)
			}
		}
	}
	if len(criteria) == 0 {
		return AcceptanceSection{Line: -1}
	}
	return AcceptanceSection{Criteria: criteria, Line: start, Tolerated: true, Text: strings.Join(lines[start+1:end], "\n")}
}

// ExtractAcceptanceCriteria returns the criteria of FindAcceptance, per
// spec/definition-of-ready.md rules R2/R3. Returns nil when the issue has no
// acceptance section with a bullet (callers MUST treat that as DoR failure,
// not an empty-but-ok list — spec/definition-of-ready.md: "The agent MUST
// NOT silently implement a best-guess interpretation.").
func ExtractAcceptanceCriteria(body string) []string { return FindAcceptance(body).Criteria }

// IssueView is the normalized-event projection consumed by the admission
// component. It intentionally mirrors admission.Issue's field names so
// callers can convert with a one-line struct literal — this package does not
// import the admission package to keep the dependency direction
// intake-shaped-event -> component, never the reverse.
type IssueView struct {
	Repository         string
	Number             int
	Revision           string
	Title              string
	Body               string
	AcceptanceCriteria []string
	RequestedBy        string
	AuthorizedBy       string
}

// ToIssueView projects a decoded work_item event into an IssueView.
// authorizedBy is resolved by the caller against triggers.authorized_labelers
// (contract package) before this call — the normalized event only carries
// the raw actor, not an authorization verdict.
func ToIssueView(event Event, authorizedBy string) (IssueView, error) {
	if event.Entity.Kind != "work_item" {
		return IssueView{}, fmt.Errorf("entity.kind %q is not work_item", event.Entity.Kind)
	}
	if event.Repository == nil {
		return IssueView{}, fmt.Errorf("work_item event is missing repository")
	}
	if event.Entity.Number == nil {
		return IssueView{}, fmt.Errorf("work_item event is missing entity.number")
	}

	body := ""
	if event.Entity.Description != nil {
		body = *event.Entity.Description
	}
	requestedBy := event.Actor.ID
	if event.Actor.Login != nil && *event.Actor.Login != "" {
		requestedBy = *event.Actor.Login
	}

	return IssueView{
		Repository:         event.Repository.Name,
		Number:             *event.Entity.Number,
		Revision:           event.Entity.ID,
		Title:              event.Entity.Title,
		Body:               body,
		AcceptanceCriteria: ExtractAcceptanceCriteria(body),
		RequestedBy:        requestedBy,
		AuthorizedBy:       authorizedBy,
	}, nil
}
