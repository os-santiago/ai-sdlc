package admission

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/normalizedevent"
)

// The independent reviewer reads only the issue text, its acceptance criteria
// and the read-only candidate tree (no Git history, no baseline, no commands)
// and must request changes on missing context or uncertainty. An issue whose
// criteria cannot be judged from that view is therefore not ready: admitting
// it predetermines a rejection. These deterministic Definition-of-Ready rules
// keep admission and review on the same contract.

// FindingKind classifies why a criterion or section is not reviewable.
type FindingKind string

const (
	// DeliveryObligation is enforced by AI-SDLC components and policy
	// (verification, review, checks, build, provenance, deployment), not a
	// property of the candidate.
	DeliveryObligation FindingKind = "delivery-obligation"
	// BaselineComparison needs the original source, which reviewers do not get.
	BaselineComparison FindingKind = "baseline-comparison"
	// OperationalSection carries authority or operations notes a reviewer
	// would read as requirements.
	OperationalSection FindingKind = "operational-section"
	// OperationalCriterion is an operational or authority note in the
	// acceptance section under a tolerated heading: one criterion (Criterion
	// set), or the section as a whole when the note is split across criteria
	// (Criterion 0).
	OperationalCriterion FindingKind = "operational-criterion"
)

type Finding struct {
	Kind      FindingKind `json:"kind"`
	Criterion int         `json:"criterion,omitempty"` // 1-based; 0 for sections
	Section   string      `json:"section,omitempty"`
	Reason    string      `json:"reason"`
}

// Process phrasing only: product features such as "deployment status" or
// "token expiry" are reviewable properties and must not match.
var deliveryObligation = regexp.MustCompile(`(?i)(\b(obtain|pass(ing)?|require[sd]?)\b[^.;]{0,40}\bindependent (behavior )?(verification|review)\b|\bpassing required checks\b|\bsigned (build|provenance)\b|\bbuild/provenance\b|\bprovenance (verification|components?)\b|\b(promot(e|ion)|deploy(ed|ment)?)\b[^.;]{0,60}\b(to|into|through)\b[^.;]{0,40}\b(environment|production|cluster|components?)\b|\brecord the deployed\b)`)

// Clauses that need a before/after comparison of the source.
var baselineComparison = regexp.MustCompile(`(?i)(byte-for-byte|every other (line|file)|all other (lines|files)|otherwise unchanged)`)

var operationalTerm = regexp.MustCompile(`(?i)\b(approvals?|expir(es|y|ation)|renew(al|s)?|budgets?|authority|deadline)\b`)

var recipeMarker = regexp.MustCompile(`(?i)AI-SDLC validation recipe:`)

// Mirrors normalizedevent: headings need no space after '#'.
var heading = regexp.MustCompile(`(?m)^#{1,6}[ \t]*(\S.*?)[ \t]*$`)

// A section is operational only when it carries at least two distinct
// operations terms and never when it holds the validation recipe marker.
func operational(text string) bool {
	if recipeMarker.MatchString(text) {
		return false
	}
	seen := map[string]bool{}
	for _, m := range operationalTerm.FindAllString(text, -1) {
		seen[strings.ToLower(strings.TrimRight(m, "s"))[:4]] = true
	}
	return len(seen) >= 2
}

// ReviewabilityFindings returns every criterion or section that the read-only
// independent reviewer cannot judge from the candidate.
//
// RV3 applies to every section except the one the criteria come from
// (normalizedevent.FindAcceptance), identified by its heading line, not its
// title: any other section, including a second "## Acceptance criteria", is
// judged like the rest of the issue. This is stricter than earlier releases,
// which exempted every acceptance-titled section.
//
// When the criteria come from a tolerated heading rather than the documented
// "## Acceptance criteria" or "## AC", RV3 also applies to that section's
// text and to each criterion, so a note split across bullets ("Approval from
// the platform lead is required." / "The change request expires Friday.") is
// refused too. Under the documented heading the author declared the list as
// requirements, and a criterion such as "The approval expiry is shown before
// the budget deadline" is product behavior, so it is not checked (and every
// issue earlier releases admitted keeps its outcome).
func ReviewabilityFindings(issue Issue) []Finding {
	var findings []Finding
	selected := normalizedevent.FindAcceptance(issue.Body)
	for i, criterion := range issue.AcceptanceCriteria {
		switch {
		case deliveryObligation.MatchString(criterion):
			findings = append(findings, Finding{Kind: DeliveryObligation, Criterion: i + 1, Reason: fmt.Sprintf(
				"Acceptance criterion %d is a delivery obligation enforced by AI-SDLC policy, not a property a reviewer can verify in the candidate; remove it from the criteria.", i+1)})
		case baselineComparison.MatchString(criterion):
			findings = append(findings, Finding{Kind: BaselineComparison, Criterion: i + 1, Reason: fmt.Sprintf(
				"Acceptance criterion %d requires comparing with the original source, which the read-only reviewer does not receive; state only the files and changes allowed.", i+1)})
		case selected.Tolerated && operational(criterion):
			findings = append(findings, Finding{Kind: OperationalCriterion, Criterion: i + 1, Reason: fmt.Sprintf(
				"Acceptance criterion %d is an operational or authority note, not a property a reviewer can verify; remove it, or head the list \"## Acceptance criteria\" if it describes product behavior.", i+1)})
		}
	}
	if selected.Tolerated && operational(selected.Text) && !hasKind(findings, OperationalCriterion) {
		findings = append(findings, Finding{Kind: OperationalCriterion, Reason: "The acceptance section contains operational or authority notes, not properties a reviewer can verify; remove them, or head the list \"## Acceptance criteria\" if they describe product behavior."})
	}
	// A sub-heading inside the criteria section is part of it (#1347): it is
	// never judged as its own operational section.
	lines := strings.Split(issue.Body, "\n")
	var fenced []bool
	if selected.Tolerated {
		fenced = normalizedevent.FencedLines(issue.Body)
	}
	end := acceptanceEnd(lines, selected, fenced)
	for _, section := range sections(issue.Body) {
		if section.line != selected.Line && !(section.line > selected.Line && section.line < end) && operational(section.text) {
			findings = append(findings, Finding{Kind: OperationalSection, Section: section.title, Reason: fmt.Sprintf(
				"Section %q contains operational or authority notes that reviewers would treat as requirements; remove it from the issue.", section.title)})
		}
	}
	return findings
}

func hasKind(findings []Finding, kind FindingKind) bool {
	for _, f := range findings {
		if f.Kind == kind {
			return true
		}
	}
	return false
}

// ProposeRevision returns a reviewable issue body: delivery obligations and
// operational sections are removed, and baseline-comparison clauses are cut
// from their criterion when a self-contained statement remains. The software
// request and every other line are preserved. It never grants authority: the
// proposal is only a suggestion until the issue author revises the issue.
func ProposeRevision(issue Issue) (string, []Finding) {
	findings := ReviewabilityFindings(issue)
	if len(findings) == 0 {
		return issue.Body, nil
	}
	drop := map[string]bool{}
	rewrite := map[string]string{}
	var unresolved []Finding
	for _, f := range findings {
		switch f.Kind {
		case DeliveryObligation:
			drop[issue.AcceptanceCriteria[f.Criterion-1]] = true
		case BaselineComparison:
			original := issue.AcceptanceCriteria[f.Criterion-1]
			if trimmed, ok := withoutBaselineClause(original); ok {
				rewrite[original] = trimmed
			} else {
				unresolved = append(unresolved, f)
			}
		case OperationalCriterion:
			// It may be product behavior under a sign-off heading: only the
			// author can tell, so it is never removed automatically.
			unresolved = append(unresolved, f)
		}
	}
	// Operational sections are identified by heading line, not title, so a
	// second section with the criteria section's title is never confused
	// with it.
	selected := normalizedevent.FindAcceptance(issue.Body)
	lines := strings.Split(issue.Body, "\n")
	// Criteria from a tolerated heading were found ignoring fenced code, so a
	// heading inside a fence (for example a shell comment) neither ends that
	// section nor starts another here.
	var fenced []bool
	if selected.Tolerated {
		fenced = normalizedevent.FencedLines(issue.Body)
	}
	// A sub-heading inside the criteria section is part of it (#1347): it
	// neither ends the acceptance processing below nor can be skipped.
	end := acceptanceEnd(lines, selected, fenced)
	inside := func(index int) bool { return index > selected.Line && index < end }
	skip := map[int]bool{}
	for _, section := range sections(issue.Body) {
		if section.line != selected.Line && !inside(section.line) && operational(section.text) {
			skip[section.line] = true
		}
	}
	var out []string
	skipping := false
	inAcceptance := false
	for index, line := range lines {
		if m := heading.FindStringSubmatch(line); m != nil && strings.HasPrefix(strings.TrimSpace(line), "#") && (fenced == nil || !fenced[index]) && !inside(index) {
			inAcceptance = index == selected.Line
			skipping = skip[index]
		}
		if skipping {
			continue
		}
		if inAcceptance {
			if criterion, prefix, ok := criterionLine(line); ok {
				if drop[criterion] {
					continue
				}
				if replacement, ok := rewrite[criterion]; ok {
					line = prefix + replacement
				}
			}
		}
		out = append(out, line)
	}
	return strings.TrimRight(strings.Join(out, "\n"), "\n") + "\n", unresolved
}

var imperative = regexp.MustCompile(`(?i)^(add|cover|display|ensure|format|keep|limit|preserve|record|remove|render|replace|return|show|support|update|use|validate)\b`)

// withoutBaselineClause removes only the clauses that need a baseline and keeps
// every other clause. It resolves the finding only when the remainder starts
// with an imperative statement; otherwise the author must rephrase it.
func withoutBaselineClause(criterion string) (string, bool) {
	for _, separator := range []string{"; ", ", "} {
		parts := strings.Split(criterion, separator)
		var kept []string
		for _, part := range parts {
			if !baselineComparison.MatchString(part) {
				kept = append(kept, strings.TrimRight(part, " ,;."))
			}
		}
		if len(kept) == 0 || len(kept) == len(parts) {
			continue
		}
		text := strings.Join(kept, separator)
		if baselineComparison.MatchString(text) || !imperative.MatchString(strings.TrimSpace(text)) {
			return "", false
		}
		return text + ".", true
	}
	return "", false
}

// acceptanceEnd returns the line where the selected acceptance section ends:
// the first later heading of the same or a higher level, with the space
// after the '#' run normalizedevent's terminator requires; deeper headings
// stay inside (#1347). fenced is FencedLines(body) for a tolerated section,
// which ignores headings in code blocks, and nil for the documented heading,
// which is not fence-aware. -1 without a selected section.
func acceptanceEnd(lines []string, selected normalizedevent.AcceptanceSection, fenced []bool) int {
	if selected.Line < 0 {
		return -1
	}
	level := headingDepth(lines[selected.Line])
	for i := selected.Line + 1; i < len(lines); i++ {
		if fenced != nil && fenced[i] {
			continue
		}
		line := strings.TrimRight(lines[i], "\r")
		if depth := headingDepth(line); depth >= 1 && depth <= level && depth < len(line) &&
			(line[depth] == ' ' || line[depth] == '\t') {
			return i
		}
	}
	return len(lines)
}

type section struct {
	title, text string
	line        int // 0-based line of the heading
}

func sections(body string) []section {
	var result []section
	indexes := heading.FindAllStringSubmatchIndex(body, -1)
	for i, m := range indexes {
		end := len(body)
		if i+1 < len(indexes) {
			end = indexes[i+1][0]
		}
		result = append(result, section{title: strings.TrimSpace(body[m[2]:m[3]]), text: body[m[1]:end], line: strings.Count(body[:m[0]], "\n")})
	}
	return result
}

// Mirrors normalizedevent's acceptance bullet grammar exactly.
var criterionBullet = regexp.MustCompile(`^(\s*(?:[-*+]|\d+[.)])\s*(?:\[[ xX]\]\s*)?)(.+?)\s*$`)

func criterionLine(line string) (criterion, prefix string, ok bool) {
	m := criterionBullet.FindStringSubmatch(line)
	if m == nil {
		return "", "", false
	}
	return m[2], m[1], true
}
