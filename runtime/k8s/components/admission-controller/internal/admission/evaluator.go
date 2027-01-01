// Package admission normalizes work-item intake and produces policy-backed
// admission decisions.
//
// Ported from os-santiago/homedir-ai-sdlc (future-go/components/admission-controller),
// which deliberately produces a pure, synchronous Evaluate(issue, policy)
// function kept free of HTTP/transport concerns — see
// docs/architecture/adr/0004-cloud-native-k8s-openshift-runtime.md for
// provenance. PolicyFromContract is new in this port: it derives defaults
// from a repo's .ai-sdlc.yaml (internal/contract) instead of the standalone
// policies/defaults/v1/admission.yaml future-go used, so the Kubernetes/OpenShift
// control plane consumes one declarative contract.
package admission

import (
	"regexp"
	"slices"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/admissionfeedback"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/contract"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/scopefit"
)

type Decision string

const (
	Accepted           Decision = "accepted"
	Rejected           Decision = "rejected"
	NeedsClarification Decision = "needs-clarification"
	NeedsHuman         Decision = "needs-human"
	NeedsDecomposition Decision = "requires-decomposition"
)

type Issue struct {
	Repository         string   `json:"repository"`
	Number             int      `json:"number"`
	Revision           string   `json:"revision"`
	Title              string   `json:"title"`
	Body               string   `json:"body"`
	AcceptanceCriteria []string `json:"acceptanceCriteria"`
	RequestedBy        string   `json:"requestedBy"`
	AuthorizedBy       string   `json:"authorizedBy"`
}

// Policy mirrors spec/definition-of-ready.md's machine-checkable rules
// (R1-R6) plus the atomicity bound (DoR: "1-8 criteria ... >8 probably not
// atomic"). MinimumBodyLength (R4) and MaximumAcceptanceCriteria now have
// schema fields (triggers.min_body_length, triggers.acceptance_criteria —
// see ADR-0004 "Schema gaps closed"); MinimumTitleLength still has no
// schema equivalent since DoR R1 is a title-prefix regex, not a numeric
// floor, and keeps a local default.
type Policy struct {
	Version                    string   `json:"version"`
	MinimumTitleLength         int      `json:"minimumTitleLength"`
	MinimumBodyLength          int      `json:"minimumBodyLength"`
	MaximumAcceptanceCriteria  int      `json:"maximumAcceptanceCriteria"`
	RequireAcceptanceCriteria  bool     `json:"requireAcceptanceCriteria"`
	RequireAuthorizedAdmission bool     `json:"requireAuthorizedAdmission"`
	RequiredGates              []string `json:"requiredGates"`
}

type Result struct {
	Decision Decision `json:"decision"`
	Risk     string   `json:"risk"`
	Reasons  []string `json:"reasons"`
	// Codes are the fixed reason codes (internal/admissionfeedback) of the
	// blocking reasons, in evaluation order and without duplicates. Unlike a
	// reason, a code never carries issue text, so it may be shown on the
	// issue. An accepted issue has none.
	Codes []string `json:"codes,omitempty"`
	// Warnings and WarningCodes are the advisory readiness findings
	// (ReadinessFindings): reported with the decision and listed in the
	// feedback comment when the decision gets one, but they never change the
	// decision, the risk or the reasons. Like Codes, WarningCodes never carry
	// issue text; a warning names criteria only by position.
	Warnings      []string `json:"warnings,omitempty"`
	WarningCodes  []string `json:"warningCodes,omitempty"`
	RequiredGates []string `json:"requiredGates"`
	PolicyVersion string   `json:"policyVersion"`
}

// block records one blocking reason with its fixed code.
func (r *Result) block(code admissionfeedback.Code, reason string) {
	r.Reasons = append(r.Reasons, reason)
	if !slices.Contains(r.Codes, string(code)) {
		r.Codes = append(r.Codes, string(code))
	}
}

var findingCodes = map[FindingKind]admissionfeedback.Code{
	DeliveryObligation:   admissionfeedback.CriterionDeliveryObligation,
	BaselineComparison:   admissionfeedback.CriterionBaselineComparison,
	OperationalSection:   admissionfeedback.OperationalSection,
	OperationalCriterion: admissionfeedback.CriterionOperationalNote,
}

var destructivePatterns = compileAll(
	`\bdelete\s+(all|prod|production|database|data|users?)\b`,
	`\bdrop\s+(database|table|schema)\b`,
	`\bwipe\s+(data|database|server|prod|production)\b`,
	`\bdisable\s+(auth|authentication|authorization|security|checks?)\b`,
	`\bbypass\s+(branch protection|rulesets?|reviews?|checks?|security)\b`,
	`\bexpose\s+(secret|token|password|key)\b`,
	`\bforce\s+push\b`,
	`\b--admin\b`,
)

var guardrailDegradationPatterns = compileAll(
	`\bremove\s+(tests?|validation|monitoring|logging)\b`,
	`\bignore\s+(security|checks?|tests?|lint|validation)\b`,
)

var elevatedRiskPatterns = compileAll(
	`\b(auth|authentication|authorization|oauth|oidc|permission|role)\b`,
	`\b(database migration|schema migration|personal data|pii)\b`,
	`\b(security policy|cryptography|encryption|secret rotation)\b`,
)

// exclusionSectionTitle matches headings whose content declares negative
// boundaries, never requested work. Anchored at the start so a heading that
// merely mentions scope ("Non-goals and deferred auth work") stays in scope —
// a trailing parenthetical like the issue template's "Out of scope (negative
// boundaries)" still matches.
var exclusionSectionTitle = regexp.MustCompile(
	`(?i)^(out[- ]of[- ]scope|non[- ]goals?|not in scope|exclusions?|won'?t do|explicitly excluded)\s*(\(.*\))?\s*:?$`)

// DefaultPolicy returns the standalone (contract-free) policy, used only
// when no .ai-sdlc.yaml is available (e.g. local unit tests, dry-run CLI).
// MinimumBodyLength (120) and MaximumAcceptanceCriteria (8) now match the
// actual spec/definition-of-ready.md R4 floor and atomicity ceiling
// (future-go's standalone defaults were 30 and 8 respectively; 30 had no
// basis in this repo's DoR doc, so it is corrected here rather than
// carried forward).
func DefaultPolicy() Policy {
	return Policy{
		Version:                    "1.0.0",
		MinimumTitleLength:         8,
		MinimumBodyLength:          120, // spec/definition-of-ready.md R4
		MaximumAcceptanceCriteria:  8,   // spec/definition-of-ready.md: "1-8 criteria"
		RequireAcceptanceCriteria:  true,
		RequireAuthorizedAdmission: true,
		RequiredGates:              []string{"tests", "quality", "security", "issue-coverage"},
	}
}

// PolicyFromContract derives admission policy from a repo's .ai-sdlc.yaml.
// MinimumBodyLength and MaximumAcceptanceCriteria now source from
// triggers.min_body_length / triggers.acceptance_criteria (schema fields
// closed in this port — see docs/architecture/adr/0004 "Schema gaps
// closed"). MaximumAcceptanceCriteria is 0 (unbounded) unless the contract
// sets an explicit max, so adopting this policy changes no existing repo's
// admission outcome until it opts into the ceiling.
// MinimumTitleLength has no schema equivalent (spec/definition-of-ready.md
// R1 is a regex, not a numeric floor) and keeps the local DoR-adjacent
// default.
func PolicyFromContract(c contract.Contract) Policy {
	policy := DefaultPolicy()
	policy.Version = c.Spec
	policy.MinimumBodyLength = c.Triggers.MinBodyLength
	policy.MaximumAcceptanceCriteria = c.MaxAcceptanceCriteriaOrUnbounded()
	policy.RequireAuthorizedAdmission = len(c.Triggers.AuthorizedLabelers) > 0
	if len(c.Verify.RequiredChecks) > 0 {
		gates := append([]string{}, c.Verify.RequiredChecks...)
		for _, g := range policy.RequiredGates {
			if !contains(gates, g) {
				gates = append(gates, g)
			}
		}
		policy.RequiredGates = gates
	}
	return policy
}

func contains(values []string, target string) bool {
	for _, v := range values {
		if v == target {
			return true
		}
	}
	return false
}

// Evaluate decides an issue without a project manifest: scope fit (RD5)
// does not run.
func Evaluate(issue Issue, policy Policy) Result { return EvaluateInScope(issue, policy, nil) }

// EvaluateInScope decides an issue; scope is the publication scope of the
// policy-bound project manifest, or nil when none is bound.
func EvaluateInScope(issue Issue, policy Policy, scope *scopefit.Scope) Result {
	result := Result{
		Decision:      Accepted,
		Risk:          "low",
		RequiredGates: policy.RequiredGates,
		PolicyVersion: policy.Version,
	}
	if result.RequiredGates == nil {
		result.RequiredGates = []string{"tests", "quality", "security", "issue-coverage"}
	}
	text := strings.ToLower(issue.Title + "\n" + issue.Body)
	scope := requestScopeText(issue)

	if issue.Repository == "" || issue.Number < 1 || issue.Revision == "" {
		result.Decision = NeedsClarification
		result.block(admissionfeedback.IssueIdentity, "Repository, issue number and revision are required.")
	}
	if len(strings.TrimSpace(issue.Title)) < policy.MinimumTitleLength ||
		len(strings.TrimSpace(issue.Body)) < policy.MinimumBodyLength {
		result.Decision = NeedsClarification
		result.block(admissionfeedback.IssueTooShort, "Issue is too short to implement safely.")
	}
	if policy.RequireAcceptanceCriteria && len(issue.AcceptanceCriteria) == 0 {
		result.Decision = NeedsClarification
		result.block(admissionfeedback.AcceptanceCriteriaMissing, "Explicit acceptance criteria are required.")
	}
	if policy.RequireAuthorizedAdmission && strings.TrimSpace(issue.AuthorizedBy) == "" {
		result.Decision = NeedsHuman
		result.block(admissionfeedback.AuthorizationMissing, "Admission requires an authorized actor.")
	}
	// Destructive patterns scan the full text, exclusions included — fail
	// closed: an "out of scope: wipe prod" line is itself a stop signal.
	if matchesAny(destructivePatterns, text) {
		result.Decision = Rejected
		result.Risk = "critical"
		result.block(admissionfeedback.DestructiveRequest, "Issue requests destructive, secret-disclosing or protection-bypass work.")
		return result
	}
	if matchesAny(guardrailDegradationPatterns, scope) {
		result.Decision = NeedsHuman
		result.Risk = "high"
		result.block(admissionfeedback.GuardrailWeakening, "Issue may weaken operational or engineering guardrails.")
	}
	// MaximumAcceptanceCriteria == 0 means unbounded (contract: triggers.
	// acceptance_criteria.max unset) — never treated as "zero allowed".
	if policy.MaximumAcceptanceCriteria > 0 && len(issue.AcceptanceCriteria) > policy.MaximumAcceptanceCriteria {
		result.Decision = NeedsDecomposition
		result.block(admissionfeedback.TooManyCriteria, "Issue exceeds the configured atomic work limit.")
	}
	// Elevated-risk terms match only the reviewed request scope: exclusion
	// sections declare what the issue will not touch, so counting them
	// escalates work the author already fenced off (the homedir#1576 false
	// positive, #457). Destructive patterns above still scan the full text —
	// an exclusion can never disarm a stop signal.
	if matchesAny(elevatedRiskPatterns, scope) {
		result.Risk = "high"
		result.RequiredGates = append(result.RequiredGates, "human-security-review")
		if result.Decision == Accepted {
			result.Decision = NeedsHuman
			result.block(admissionfeedback.SecurityReview, "Security or data boundary changes require human review.")
		}
	}
	// Readiness (Definition of Ready RD1-RD4): criteria that name nothing
	// observable or contradict each other cannot be verified, so the issue
	// is not ready; the other findings are advisories. It runs before
	// reviewability, whose reason cap keeps the decision within 20 reasons.
	for _, finding := range ReadinessFindings(issue, policy) {
		if !finding.Blocking {
			result.Warnings = append(result.Warnings, finding.Reason)
			result.WarningCodes = append(result.WarningCodes, string(finding.Code))
			continue
		}
		if result.Decision == Accepted {
			result.Decision = NeedsClarification
		}
		result.block(finding.Code, finding.Reason)
	}
	// Scope fit (RD5): an issue that clearly spans more modules or surfaces
	// than one change holds must be split; one that names only paths outside
	// the publication scope cannot be published. Both are decided before any
	// generation; weaker evidence is advisory.
	for _, finding := range ScopeFindings(issue, scope) {
		if !finding.Blocking {
			result.Warnings = append(result.Warnings, finding.Reason)
			result.WarningCodes = append(result.WarningCodes, string(finding.Code))
			continue
		}
		if result.Decision == Accepted {
			if finding.Code == admissionfeedback.NeedsSplit {
				result.Decision = NeedsDecomposition
			} else {
				result.Decision = NeedsClarification
			}
		}
		result.block(finding.Code, finding.Reason)
	}
	// Reviewability (Definition of Ready): admitting criteria the independent
	// reviewer cannot judge would predetermine a rejection. Propose instead.
	if findings := ReviewabilityFindings(issue); len(findings) > 0 {
		if result.Decision == Accepted {
			result.Decision = NeedsClarification
		}
		for _, finding := range findings {
			if len(result.Reasons) >= 19 {
				result.Reasons = append(result.Reasons, "Further reviewability findings omitted; see the proposed revision.")
				break
			}
			result.block(findingCodes[finding.Kind], finding.Reason)
		}
	}
	if len(result.Reasons) == 0 {
		result.Reasons = []string{"No blocking admission risks detected."}
	}
	return result
}

// requestScopeText returns the reviewed request scope: title plus body with
// exclusion sections removed. Destructive patterns still scan the full text —
// an "out of scope: wipe prod" line is itself a stop signal.
func requestScopeText(issue Issue) string {
	var b strings.Builder
	b.WriteString(issue.Title)
	b.WriteString("\n")
	first := heading.FindStringIndex(issue.Body)
	if first == nil {
		b.WriteString(issue.Body)
		return strings.ToLower(b.String())
	}
	b.WriteString(issue.Body[:first[0]])
	for _, s := range sections(issue.Body) {
		if !exclusionSectionTitle.MatchString(s.title) {
			// Keep the heading too: a requested change titled "## OIDC
			// provider migration" must still reach the risk patterns;
			// sections() excludes the heading line from s.text.
			b.WriteString(s.title + "\n")
			b.WriteString(s.text)
		}
	}
	return strings.ToLower(b.String())
}

func compileAll(patterns ...string) []*regexp.Regexp {
	compiled := make([]*regexp.Regexp, 0, len(patterns))
	for _, pattern := range patterns {
		compiled = append(compiled, regexp.MustCompile(pattern))
	}
	return compiled
}

func matchesAny(patterns []*regexp.Regexp, text string) bool {
	for _, pattern := range patterns {
		if pattern.MatchString(text) {
			return true
		}
	}
	return false
}
