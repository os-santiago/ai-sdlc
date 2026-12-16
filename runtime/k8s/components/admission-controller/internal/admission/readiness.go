package admission

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/admissionfeedback"
)

// Readiness rules (spec/definition-of-ready.md RD1-RD4, issue #1340) judge
// whether an issue gives the generator and the verifier a precise target:
// criteria that name something observable, a module or endpoint to work in,
// and no criteria in tension. They are deterministic and deliberately
// conservative: a false refusal costs an adopter far more than a late stop,
// so only two findings refuse (no criterion names anything observable;
// criteria that contradict each other by a narrow rule) and the rest are
// advisories that never change the decision.
//
// A finding's reason names criteria only by their 1-based position, never by
// their text, and its code (internal/admissionfeedback) renders a fixed
// template.

// ReadinessFinding is one readiness result. A blocking finding decides
// needs-clarification; an advisory one is reported with the decision and in
// the feedback comment when one is posted, and changes nothing else.
type ReadinessFinding struct {
	Code     admissionfeedback.Code `json:"code"`
	Blocking bool                   `json:"blocking"`
	Reason   string                 `json:"reason"`
}

// DoR: "1-8 criteria ... >8 probably not atomic". An installation that sets
// triggers.acceptance_criteria.max refuses above it (too-many-criteria); one
// that leaves it unbounded gets this advisory instead, so its opt-in ceiling
// is never imposed by a release.
const advisedMaximumCriteria = 8

// Observable evidence in one criterion: a code span, a quoted literal, a
// number (status code, limit, count), an HTTP method, an endpoint or file
// path, a code identifier, or a word from the observable lexicon below.
var observablePatterns = compileAll(
	"`[^`\n]+`",
	`"[^"\n]+"|“[^”\n]+”|(^|[\s(\[])'[^'\n]+'`,
	`\d`,
	`\b(GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS)\b`,
)

// concretePatterns name a concrete thing (file, endpoint, identifier); they
// count both as an observable and as a named module or component.
var concretePatterns = compileAll(
	"`[^`\n]+`",
	`(^|[\s(])/[A-Za-z0-9_{}.:-]+`,
	`\b[\w.-]+/[\w.-]+/[\w.{}-]+`,
	`\b[\w-]+(\.[\w-]+)*\.(go|py|java|kt|kts|scala|groovy|ts|tsx|js|jsx|mjs|cjs|json|ya?ml|toml|xml|html?|css|scss|md|sql|sh|properties|gradle|txt|csv|proto|rs|rb|php|cs|swift|c|h|cpp|hpp|vue|svelte|ini|cfg|conf|lock|tf|dockerfile)\b`,
	`\b[a-z][a-z0-9]*[A-Z][A-Za-z0-9]*\b`,
	`\b[a-z][a-z0-9]*_[a-z0-9_]+\b`,
	`\b[A-Z][a-z0-9]+[A-Z][A-Za-z0-9]*\b`,
	`\b[A-Za-z_]\w+\.[A-Za-z_]\w+`,
	`\b\w+\(\)`,
)

// The observable lexicon: kinds of evidence a test or a reviewer can check
// (status, field, file, message, command, endpoint, UI element, test) and
// the verbs that state an outcome. Generic nouns ("code", "value", "data")
// are absent on purpose: "the code works correctly" names nothing.
var observableLexicon = regexp.MustCompile(`(?i)\b(` +
	`status|headers?|fields?|columns?|rows?|records?|propert(y|ies)|attributes?|parameters?|params?|arguments?|flags?|options?|variables?|` +
	`responses?|requests?|payloads?|json|yaml|xml|csv|html|endpoints?|routes?|urls?|uris?|apis?|query|queries|` +
	`files?|director(y|ies)|folders?|paths?|logs?|logged|messages?|errors?|warnings?|exceptions?|outputs?|stdout|stderr|exit|commands?|cli|` +
	`tests?|tested|assert(s|ion|ions)?|buttons?|links?|labels?|tooltips?|placeholders?|checkbox(es)?|dropdowns?|menus?|modals?|dialogs?|tabs?|` +
	`pages?|screens?|banners?|icons?|images?|tables?|inputs?|textbox(es)?|headings?|titles?|metrics?|counters?|events?|alerts?|notifications?|emails?|` +
	`returns?|returned|responds?|displays?|displayed|shows?|shown|renders?|rendered|prints?|printed|emits?|emitted|writes?|written|` +
	`raises?|raised|throws?|thrown|rejects?|rejected|accepts?|accepted|refuses?|refused|fails?|failed|succeeds?|exits?|contains?|equals?|matches|` +
	`reports?|reported|records?|recorded|stores?|stored|saves?|saved|creates?|created|updates?|updated|deletes?|deleted|sends?|sent|receives?|received|` +
	`invokes?|invoked|calls?|called|exists?|appears?|visible|hidden|enabled|disabled|allowed|denied|blocked|valid|invalid|warns?|warned|` +
	`docs?|documentation|examples?|database|namespaces?|schemas?|migrations?|tokens?|credentials?|permissions?|digests?|tags?|releases?|issues?|fixtures?|checks?|` +
	`includes?|mentions?|explains?|states|detects?|detected|stops?|stopped|produces?|produced|` +
	`config|configuration|settings?|artifacts?|counts?|totals?|thresholds?|comments?|pull requests?|commits?|merged?|branch(es)?|outcomes?|results?|stages?|jobs?|` +
	`null|nil|empty|true|false|timeouts?|characters?|bytes?|seconds?|milliseconds?|minutes?|percent|items?|entries|documented|readme` +
	`)\b`)

// A named module or component: a labeled line ("Module: rest-heroes"), a
// conventional title scope ("fix(rest-heroes): ..."), or one of these nouns
// in the description (headings excluded, so an empty issue-form field titled
// "Module or component" does not count).
var (
	moduleLabel  = regexp.MustCompile(`(?im)^\s*(?:[-*]\s*)?(?:\*\*|__)?(modules?|components?|services?|packages?|files?|endpoints?|class(es)?|pages?|screens?)(?:\*\*|__)?\s*:\s*\S`)
	titleScope   = regexp.MustCompile(`^\s*\w+\(([^)\s][^)]*)\)!?:`)
	moduleNoun   = regexp.MustCompile(`(?i)\b(modules?|components?|services?|packages?|class(es)?|endpoints?|pages?|screens?|controllers?|resources?|handlers?|librar(y|ies)|plugins?|commands?|templates?|views?|forms?|tables?|cli|api|functions?|methods?|helpers?|widgets?|schemas?|migrations?|workflows?)\b`)
	headingLine  = regexp.MustCompile(`(?m)^[ \t]{0,3}#{1,6}[ \t].*$`)
	noResponse   = regexp.MustCompile(`(?i)^\s*(_no response_|n/?a|none|-)?\s*$`)
	moduleHeader = regexp.MustCompile(`(?i)^(module|component|module or component|module/component|affected (module|component|area))$`)
)

// numberToken and outcomeLead are read by tools/evaluation/test_evalcorpus.py
// (keep each a single raw-string declaration). \x60 is a backtick, so
// "returns `400`" leads to its number as "returns 400" does.
var numberToken = regexp.MustCompile(`\d+`)

var outcomeLead = regexp.MustCompile(`(?i)(\b(returns?|responds?( with)?|status( code)?( of| is)?|http)|\b(at most|at least|no more than|no less than|up to|maximum( of)?|minimum( of)?|max|min|limit(ed)? to|exceeds?|exceeding|longer than|shorter than|more than|fewer than|less than|greater than|over|under|above|below)|<=|>=|<|>|≤|≥)[\s\x60]*$`)

// Contradictions. Two criteria contradict when, number for number, they are
// the same statement except for one outcome: a status code after "returns"
// (or "responds with", "status") or a limit after a bound ("at most",
// "longer than", ...). Or when both give the same field (code spans) one
// bound of the same kind and unit with different numbers, and neither
// carries a condition that could tell their inputs apart.
var (
	boundClaim    = regexp.MustCompile(`(?i)\b(at most|no more than|up to|maximum of|maximum|max|not exceed(?:ing)?|limited to|at least|no less than|minimum of|minimum|min|longer than|more than|greater than|exceeds?|exceeding|shorter than|fewer than|less than)\s+(\d+)(?:\s*-?\s*([a-z]+))?`)
	conditional   = regexp.MustCompile(`(?i)\b(if|when|whenever|unless|while|except|only|for|per|after|before|during|once)\b`)
	codeSpan      = regexp.MustCompile("`([^`\n]+)`")
	numericOnly   = regexp.MustCompile(`^\s*\d+\s*$`)
	spaceRun      = regexp.MustCompile(`\s+`)
	boundFamilies = map[string]string{
		"at most": "max", "no more than": "max", "up to": "max", "maximum of": "max", "maximum": "max", "max": "max",
		"not exceed": "max", "not exceeding": "max", "limited to": "max",
		"at least": "min", "no less than": "min", "minimum of": "min", "minimum": "min", "min": "min",
		"longer than": "over", "more than": "over", "greater than": "over", "exceeds": "over", "exceed": "over", "exceeding": "over",
		"shorter than": "under", "fewer than": "under", "less than": "under",
	}
)

// ReadinessFindings returns the readiness findings of an issue, blocking
// first, in rule order. Without criteria only the module rule runs:
// acceptance-criteria-missing already explains the rest.
func ReadinessFindings(issue Issue, policy Policy) []ReadinessFinding {
	var findings []ReadinessFinding
	criteria := issue.AcceptanceCriteria
	if len(criteria) > 0 {
		var unobservable []int
		for i, criterion := range criteria {
			if !observable(criterion) {
				unobservable = append(unobservable, i+1)
			}
		}
		if len(unobservable) == len(criteria) {
			findings = append(findings, ReadinessFinding{Code: admissionfeedback.CriteriaNotObservable, Blocking: true,
				Reason: "No acceptance criterion names anything observable (a status code, field, file, message, command, endpoint, UI element or test)."})
		}
		if pairs := contradictions(criteria); len(pairs) > 0 {
			findings = append(findings, ReadinessFinding{Code: admissionfeedback.CriteriaContradictory, Blocking: true,
				Reason: fmt.Sprintf("Acceptance criteria %s give the same field or input different status codes or limits.", joinPairs(pairs))})
		}
		if len(unobservable) > 0 && len(unobservable) < len(criteria) {
			findings = append(findings, ReadinessFinding{Code: admissionfeedback.CriterionNotObservable,
				Reason: fmt.Sprintf("Acceptance criteria %s name nothing observable.", joinInts(unobservable))})
		}
		if policy.MaximumAcceptanceCriteria == 0 && len(criteria) > advisedMaximumCriteria {
			findings = append(findings, ReadinessFinding{Code: admissionfeedback.CriteriaCountHigh,
				Reason: fmt.Sprintf("The issue has %d acceptance criteria; more than %d usually means more than one change.", len(criteria), advisedMaximumCriteria)})
		}
	}
	if !namesModule(issue) {
		findings = append(findings, ReadinessFinding{Code: admissionfeedback.ModuleNotNamed,
			Reason: "The issue names no module, component, file or endpoint."})
	}
	return findings
}

func observable(criterion string) bool {
	return matchesAny(observablePatterns, criterion) || matchesAny(concretePatterns, criterion) || observableLexicon.MatchString(criterion)
}

// namesModule reports whether the issue names where the change lives.
func namesModule(issue Issue) bool {
	if titleScope.MatchString(issue.Title) || matchesAny(concretePatterns, issue.Title) {
		return true
	}
	body := issue.Body
	if moduleLabel.MatchString(body) || formModuleAnswered(body) {
		return true
	}
	prose := headingLine.ReplaceAllString(body, "")
	return matchesAny(concretePatterns, prose) || moduleNoun.MatchString(prose)
}

// formModuleAnswered reports whether a section headed like the issue form's
// "Module or component" field has an answer.
func formModuleAnswered(body string) bool {
	for _, s := range sections(body) {
		title := strings.ToLower(strings.Trim(strings.TrimSpace(s.title), "*_: "))
		if moduleHeader.MatchString(title) && !noResponse.MatchString(s.text) {
			return true
		}
	}
	return false
}

type claim struct {
	subject, family, unit string
	value                 string
}

func contradictions(criteria []string) [][2]int {
	var pairs [][2]int
	normalized := make([]string, len(criteria))
	claims := make([][]claim, len(criteria))
	for i, c := range criteria {
		normalized[i] = strings.TrimRight(strings.ToLower(spaceRun.ReplaceAllString(strings.TrimSpace(c), " ")), ".;: ")
		claims[i] = boundClaims(c)
	}
	for i := range criteria {
		for j := i + 1; j < len(criteria); j++ {
			if sameStatementOtherOutcome(normalized[i], normalized[j]) || conflictingBounds(claims[i], claims[j]) {
				pairs = append(pairs, [2]int{i + 1, j + 1})
			}
		}
	}
	return pairs
}

// sameStatementOtherOutcome holds when a and b are identical once numbers
// are masked and differ in exactly one number that follows an outcome lead.
func sameStatementOtherOutcome(a, b string) bool {
	if numberToken.ReplaceAllString(a, "#") != numberToken.ReplaceAllString(b, "#") {
		return false
	}
	ia, ib := numberToken.FindAllStringIndex(a, -1), numberToken.FindAllStringIndex(b, -1)
	differing := -1
	for k := range ia {
		if a[ia[k][0]:ia[k][1]] != b[ib[k][0]:ib[k][1]] {
			if differing >= 0 {
				return false
			}
			differing = k
		}
	}
	if differing < 0 {
		return false
	}
	// Leading zeros ("0400" vs "400") are not a different outcome.
	va, _ := strconv.Atoi(a[ia[differing][0]:ia[differing][1]])
	vb, _ := strconv.Atoi(b[ib[differing][0]:ib[differing][1]])
	return va != vb && outcomeLead.MatchString(a[:ia[differing][0]])
}

// boundClaims returns the criterion's bounds when it names a field and
// carries no condition; nil otherwise.
func boundClaims(criterion string) []claim {
	if conditional.MatchString(criterion) {
		return nil
	}
	var fields []string
	for _, m := range codeSpan.FindAllStringSubmatch(criterion, -1) {
		if !numericOnly.MatchString(m[1]) {
			fields = append(fields, strings.ToLower(strings.TrimSpace(m[1])))
		}
	}
	if len(fields) == 0 {
		return nil
	}
	slices.Sort(fields)
	fields = slices.Compact(fields)
	subject := strings.Join(fields, "\x00")
	var out []claim
	for _, m := range boundClaim.FindAllStringSubmatch(criterion, -1) {
		family := boundFamilies[strings.ToLower(spaceRun.ReplaceAllString(m[1], " "))]
		value := strings.TrimLeft(m[2], "0")
		out = append(out, claim{subject: subject, family: family, unit: strings.TrimSuffix(strings.ToLower(m[3]), "s"), value: value})
	}
	return out
}

// conflictingBounds holds when both criteria give the same field set exactly
// one bound of a family, with the same unit and different numbers.
func conflictingBounds(a, b []claim) bool {
	for _, family := range []string{"max", "min", "over", "under"} {
		ca, cb := onlyClaim(a, family), onlyClaim(b, family)
		if ca != nil && cb != nil && ca.subject == cb.subject && ca.unit == cb.unit && ca.value != cb.value {
			return true
		}
	}
	return false
}

func onlyClaim(claims []claim, family string) *claim {
	var found *claim
	for i := range claims {
		if claims[i].family == family {
			if found != nil {
				return nil
			}
			found = &claims[i]
		}
	}
	return found
}

func joinInts(values []int) string {
	const shown = 8
	parts := make([]string, 0, shown+1)
	for i, v := range values {
		if i == shown {
			parts = append(parts, "others")
			break
		}
		parts = append(parts, strconv.Itoa(v))
	}
	return joinWords(parts)
}

func joinPairs(pairs [][2]int) string {
	const shown = 4
	parts := make([]string, 0, shown)
	for i, p := range pairs {
		if i == shown {
			parts = append(parts, "others")
			break
		}
		parts = append(parts, fmt.Sprintf("%d and %d", p[0], p[1]))
	}
	return strings.Join(parts, "; ")
}

func joinWords(parts []string) string {
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return parts[0]
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}
