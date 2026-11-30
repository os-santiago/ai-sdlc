// Package admissionfeedback turns an admission decision into a bounded issue
// comment that tells the issue author why ai-sdlc did not start work and how
// to fix the issue.
//
// The comment is built only from fixed templates: a decision and a set of
// reason codes the admission controller derives from its own rules. It never
// contains issue text, which is untrusted (titles, section headings and
// criteria are never echoed, not even quoted).
package admissionfeedback

import (
	"errors"
	"regexp"
	"slices"
	"strings"
)

// Code is a stable, fixed reason code. Codes are journaled and rendered; the
// set is closed and each code has one template.
type Code string

const (
	IssueIdentity               Code = "issue-identity-missing"
	IssueTooShort               Code = "issue-too-short"
	AcceptanceCriteriaMissing   Code = "acceptance-criteria-missing"
	AuthorizationMissing        Code = "authorization-missing"
	DestructiveRequest          Code = "destructive-request"
	GuardrailWeakening          Code = "guardrail-weakening"
	TooManyCriteria             Code = "too-many-criteria"
	SecurityReview              Code = "security-review-required"
	CriterionDeliveryObligation Code = "criterion-delivery-obligation"
	CriterionBaselineComparison Code = "criterion-baseline-comparison"
	OperationalSection          Code = "operational-section"
	CriterionOperationalNote    Code = "criterion-operational-note"
	Ineligible                  Code = "issue-ineligible"
)

// fixes holds the one-line fix for every code, in display order.
var fixes = []struct {
	code Code
	fix  string
}{
	{AcceptanceCriteriaMissing, "Add a section headed `## Acceptance criteria` with a bullet list (`- ...`), one observable outcome per bullet. `## AC`, `## Acceptance criterion` and `## Criterios de aceptación` are accepted too; `## Acceptance` alone is not, and a section without bullets does not count."},
	{IssueTooShort, "Describe the change in more detail: the title must not be trivially short and the description must reach the installation's minimum length (120 characters by default)."},
	{CriterionDeliveryObligation, "Remove criteria about independent verification or review, required checks, signed builds, provenance, promotion or deployment: ai-sdlc enforces these for every issue, and a reviewer cannot verify them in the change."},
	{CriterionBaselineComparison, "Rephrase criteria such as \"byte-for-byte\" or \"every other file unchanged\": state only the files and changes that are allowed."},
	{OperationalSection, "Remove sections, other than the acceptance criteria, that carry approvals, expiry, renewal, budget, authority or deadline notes: reviewers would read them as requirements."},
	{CriterionOperationalNote, "Remove approvals, expiry, renewal, budget, authority or deadline notes from the acceptance list: a sign-off note is not a criterion. If the items describe what the software must do, head the list `## Acceptance criteria`."},
	{TooManyCriteria, "Split the issue: it has more acceptance criteria than this installation accepts in one issue. File one issue per independently deliverable part."},
	{DestructiveRequest, "ai-sdlc does not implement requests to delete or wipe data, drop schemas, disclose secrets, disable security or bypass protections. Rewrite the request without such work, or have a person do it."},
	{GuardrailWeakening, "The request may remove tests, validation, monitoring or logging, or ignore checks. A person must decide on it; rewrite the request if that is not the intent."},
	{SecurityReview, "The request touches authentication, authorization, data or security boundaries and needs a person's review before ai-sdlc may work on it."},
	{AuthorizationMissing, "A maintainer the installation authorizes must apply the trigger label to the issue."},
	{IssueIdentity, "The issue could not be identified; ask the installation's operator to check the intake configuration."},
	{Ineligible, "The issue is closed, or its trigger label or authorization was withdrawn."},
}

var codePattern = regexp.MustCompile(`^[a-z][a-z-]{0,39}$`)

// Valid reports whether code is one of the fixed codes.
func Valid(code string) bool {
	for _, f := range fixes {
		if string(f.code) == code {
			return true
		}
	}
	return false
}

// MaxCodes bounds a journaled code set (the set is closed and smaller).
const MaxCodes = 16

// Normalize returns the distinct codes in display order, or an error when a
// code is unknown or the set is empty.
func Normalize(codes []string) ([]string, error) {
	if len(codes) == 0 || len(codes) > 64 {
		return nil, ErrFeedback
	}
	var out []string
	for _, f := range fixes {
		if slices.Contains(codes, string(f.code)) {
			out = append(out, string(f.code))
		}
	}
	for _, c := range codes {
		if !codePattern.MatchString(c) || !Valid(c) {
			return nil, ErrFeedback
		}
	}
	if len(out) == 0 || len(out) > MaxCodes {
		return nil, ErrFeedback
	}
	return out, nil
}

var ErrFeedback = errors.New("admission feedback denied")

// Commented reports whether a decision gets an issue comment. Only outcomes
// the issue author can act on are commented: needs-clarification and
// requires-decomposition (edit or split the issue), and rejected (rewrite the
// request). needs-human waits for a person and accepted needs no feedback.
// A rejection because the issue is closed or its authorization was withdrawn
// is never commented (Ineligible is filtered by the caller via Codes).
func Commented(decision string) bool {
	switch decision {
	case "needs-clarification", "requires-decomposition", "rejected":
		return true
	}
	return false
}

// Marker opens every feedback comment so people and tools can recognize it.
// It carries no data.
const Marker = "<!-- ai-sdlc:admission-feedback v1 -->"

// MaxBody bounds a rendered comment; every template is fixed, so a body
// never approaches it.
const MaxBody = 4096

// DocsURL is the public description of the issue format.
const DocsURL = "https://github.com/os-santiago/ai-sdlc/blob/main/docs/try-it.md#issue-format"

var headlines = map[string]string{
	"needs-clarification":    "ai-sdlc did not start work on this issue: it needs clarification.",
	"requires-decomposition": "ai-sdlc did not start work on this issue: it is too large for one change.",
	"rejected":               "ai-sdlc will not work on this issue as written.",
}

// Body renders the comment for a commented decision and a valid code set.
// The output is a pure function of its inputs, which are both from closed
// sets, so the same feedback always renders the same bytes.
func Body(decision string, codes []string) (string, error) {
	headline, ok := headlines[decision]
	if !ok {
		return "", ErrFeedback
	}
	normalized, err := Normalize(codes)
	if err != nil || slices.Contains(normalized, string(Ineligible)) {
		return "", ErrFeedback
	}
	var b strings.Builder
	b.WriteString(Marker + "\n")
	b.WriteString("**" + headline + "**\n\n")
	b.WriteString("Admission decision: `" + decision + "`. To fix it:\n\n")
	for _, f := range fixes {
		if slices.Contains(normalized, string(f.code)) {
			b.WriteString("- `" + string(f.code) + "`: " + f.fix + "\n")
		}
	}
	b.WriteString("\nEdit the issue to fix it: ai-sdlc evaluates every new revision of the issue again; no new label or comment is needed. ")
	b.WriteString("The required issue format is described in " + DocsURL + ".\n\n")
	b.WriteString("<sub>Posted once for this revision of the issue by ai-sdlc admission feedback.</sub>\n")
	if b.Len() > MaxBody {
		return "", ErrFeedback
	}
	return b.String(), nil
}
