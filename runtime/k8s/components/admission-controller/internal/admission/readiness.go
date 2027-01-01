package admission

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/admissionfeedback"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/normalizedevent"
)

// Readiness rules (spec/definition-of-ready.md RD1-RD4, issue #1340) judge
// whether an issue gives the generator and the verifier a precise target.
// They are deterministic and biased towards admitting: at the front of the
// funnel a false refusal costs an adopter far more than a false accept. So
// only two findings refuse, and both are narrow: every criterion is
// recognizably vague, or two criteria are the same statement with a
// different outcome number. The rest are advisories that never change the
// decision.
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

// The pairwise contradiction rule is quadratic, and an issue body can hold
// thousands of bullets: above this many criteria (four times the advised
// maximum) it is skipped, and it stops after maxContradictionPairs pairs
// (the reason shows four).
const (
	maxPairwiseCriteria   = 32
	maxContradictionPairs = 5
)

// The regular expressions below that tools/admission_readiness.py reads
// (vagueCriterion, concreteEvidence, emphasisLine, keepCase, numberToken,
// statusLead, outcomeAfter, outcomeLead, spaceRun) and the two constants
// above must
// stay single raw-string declarations valid in both Go RE2 and Python re
// with re.ASCII; \x60 is a backtick.

// vagueCriterion is the vague class, as a whole-criterion shape: the vague
// phrase IS the predicate. Either the criterion is only a vague phrase
// ("Faster", "Funciona correctamente", "It works correctly"), optionally
// after a generic subject ("The thing is fixed.", "El problema está
// resuelto"), or it is a short subject of at most four words, an optional
// copula or verb, and relative vague phrases joined by "and"/"or": a
// comparison with no baseline or "works correctly" ("Search is faster.",
// "The form is more intuitive.", "The code works correctly.", "La pantalla
// es más rápida y mejor"). An absolute word after a specific subject is a
// claim a reviewer can check ("The login redirect loop is fixed", "Title is
// fixed", "The hero import is stable", "Dark mode looks good"), and a vague
// word anywhere else ("Hero images are cached so repeat visits are faster")
// never makes a criterion vague.
var vagueCriterion = regexp.MustCompile(`(?i)^\s*((\S+\s+){0,4}((is|are|was|were|gets?|got|becomes?|feels?|looks?|seems?|loads?|runs?|should be|se|es|est[aá]|son|est[aá]n|queda|fica|é|s[aã]o|ser|be)\s+)?((much |a lot |way |far )?(faster|quicker|better|smoother|nicer|cleaner|easier|simpler|happier|optimi[sz]ed|enhanced|improved|mejor(es)?|mejorad[oa]s?|melhor(es)?|melhorad[oa]s?)|(much |a lot |way |far )?(more|m[aá]s|mais) (faster|quicker|better|smoother|nicer|cleaner|easier|simpler|happier|optimi[sz]ed|enhanced|improved|mejor(es)?|mejorad[oa]s?|melhor(es)?|melhorad[oa]s?|intuitive|robust|seamless|user[- ]friendly|polished|reliable|stable|r[aá]pid[oa]s?|limpi?[oa]s?|f[aá]cil(es)?|intuitiv[oa]s?|estables?|robust[oa]s?|amigable|amig[aá]vel|(now )?(fixed|resolved|solved|arreglad[oa]|corregid[oa]|resuelt[oa]|corrigid[oa]|resolvid[oa])|good|fine|nice|great)|(works?|working|functions?|funciona(r)?) (correctly|properly|fine|well|as (expected|intended|designed)|correctamente|bien|como se espera|corretamente|bem|como esperado)|should (just )?work)((\s*,\s*|\s+(and|or|y|e|o)\s+)((much |a lot |way |far )?(faster|quicker|better|smoother|nicer|cleaner|easier|simpler|happier|optimi[sz]ed|enhanced|improved|mejor(es)?|mejorad[oa]s?|melhor(es)?|melhorad[oa]s?)|(much |a lot |way |far )?(more|m[aá]s|mais) (faster|quicker|better|smoother|nicer|cleaner|easier|simpler|happier|optimi[sz]ed|enhanced|improved|mejor(es)?|mejorad[oa]s?|melhor(es)?|melhorad[oa]s?|intuitive|robust|seamless|user[- ]friendly|polished|reliable|stable|r[aá]pid[oa]s?|limpi?[oa]s?|f[aá]cil(es)?|intuitiv[oa]s?|estables?|robust[oa]s?|amigable|amig[aá]vel|(now )?(fixed|resolved|solved|arreglad[oa]|corregid[oa]|resuelt[oa]|corrigid[oa]|resolvid[oa])|good|fine|nice|great)|(works?|working|functions?|funciona(r)?) (correctly|properly|fine|well|as (expected|intended|designed)|correctamente|bien|como se espera|corretamente|bem|como esperado)|should (just )?work))*|((it|this|that|the thing|the bug|the issue|the problem|everything|the app|the system|esto|eso|el problema|el error|o problema|isso|tudo)\s+)?((is|are|was|were|gets?|got|becomes?|feels?|looks?|seems?|loads?|runs?|should be|se|es|est[aá]|son|est[aá]n|queda|fica|é|s[aã]o|ser|be)\s+)?((much |a lot |way |far )?((more|m[aá]s|mais) )?(faster|quicker|better|smoother|nicer|cleaner|easier|simpler|happier|optimi[sz]ed|enhanced|improved|mejor(es)?|mejorad[oa]s?|melhor(es)?|melhorad[oa]s?|intuitive|robust|seamless|user[- ]friendly|polished|reliable|stable|r[aá]pid[oa]s?|limpi?[oa]s?|f[aá]cil(es)?|intuitiv[oa]s?|estables?|robust[oa]s?|amigable|amig[aá]vel|(now )?(fixed|resolved|solved|arreglad[oa]|corregid[oa]|resuelt[oa]|corrigid[oa]|resolvid[oa])|good|fine|nice|great)|(works?|working|functions?|funciona(r)?) (correctly|properly|fine|well|as (expected|intended|designed)|correctamente|bien|como se espera|corretamente|bem|como esperado)|should (just )?work)((\s*,\s*|\s+(and|or|y|e|o)\s+)((much |a lot |way |far )?((more|m[aá]s|mais) )?(faster|quicker|better|smoother|nicer|cleaner|easier|simpler|happier|optimi[sz]ed|enhanced|improved|mejor(es)?|mejorad[oa]s?|melhor(es)?|melhorad[oa]s?|intuitive|robust|seamless|user[- ]friendly|polished|reliable|stable|r[aá]pid[oa]s?|limpi?[oa]s?|f[aá]cil(es)?|intuitiv[oa]s?|estables?|robust[oa]s?|amigable|amig[aá]vel|(now )?(fixed|resolved|solved|arreglad[oa]|corregid[oa]|resuelt[oa]|corrigid[oa]|resolvid[oa])|good|fine|nice|great)|(works?|working|functions?|funciona(r)?) (correctly|properly|fine|well|as (expected|intended|designed)|correctamente|bien|como se espera|corretamente|bem|como esperado)|should (just )?work))*)(\s+(with it|for (the )?users?|to use|overall|than before|than today|now|as appropriate|in general|en general))?[\s.!]*$`)

// concreteEvidence names something concrete: a code span, a quoted literal,
// a digit, an HTTP method, an endpoint, directory or file path. A criterion
// with any of these is never in the vague class.
var concreteEvidence = regexp.MustCompile(`\x60[^\x60\n]+\x60|"[^"\n]+"|“[^”\n]+”|(^|[\s(\[])'[^'\n]+'|\d|\b(GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS)\b|(^|[\s(])/[A-Za-z0-9_{}.:-]+|\b[\w.-]+/[\w.-]+/[\w.{}-]+|\b[\w-]+(\.[\w-]+)*\.(go|py|java|kt|kts|scala|groovy|ts|tsx|js|jsx|mjs|cjs|json|ya?ml|toml|xml|html?|css|scss|md|sql|sh|properties|gradle|txt|csv|proto|rs|rb|php|cs|swift|c|h|cpp|hpp|vue|svelte|ini|cfg|conf|lock|tf)\b`)

// keepCase marks the code spans and paths the contradiction rule compares
// case-sensitively; the rest of a criterion is compared lowercased.
var keepCase = regexp.MustCompile(`\x60[^\x60\n]*\x60|/[^\s\x60]*`)

var numberToken = regexp.MustCompile(`\d+`)

// outcomeLead precedes an outcome number: a status code, or a bound the
// criterion states as a property ("at most", "never exceeds", "<="). Input
// side leads ("longer than", "over", "<") are not outcomes: two criteria
// that reject inputs over different thresholds with the same outcome are
// redundant, not contradictory.
// statusLead is the status part of outcomeLead: the number it precedes is
// the outcome itself. After any other (bound) lead, an outcome stated after
// the number ("at least 8 characters is accepted") makes the bound an input
// threshold: two such criteria are redundant, not contradictory.
var statusLead = regexp.MustCompile(`(?i)\b(returns?|responds?( with)?|status( code)?( of| is)?)[\s\x60]*$`)

var outcomeAfter = regexp.MustCompile(`(?i)\b(is|are|gets?|be)\s+(accepted|rejected|refused|allowed|denied|valid|invalid|saved|stored)\b|\b(returns?|responds?|fails?|succeeds?|passes|times? out|timed out)\b`)

var outcomeLead = regexp.MustCompile(`(?i)(\b(returns?|responds?( with)?|status( code)?( of| is)?)|\b(at most|at least|no more than|no less than|up to|maximum( of)?|minimum( of)?|max|min|limit(ed)? to)|(\bnever|\bnot|\bcannot|n't)\s+exceeds?|<=|>=|≤|≥)[\s\x60]*$`)

// concretePatterns name a concrete thing (file, endpoint, identifier) for
// the module rule.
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

// A named module or component: a labeled line ("Module: rest-heroes"), a
// conventional title scope ("fix(rest-heroes): ..."), or one of these nouns
// in the description (headings excluded, so an empty issue-form field titled
// "Module or component" does not count).
var (
	moduleLabel  = regexp.MustCompile(`(?im)^\s*(?:[-*]\s*)?(?:\*\*|__)?(modules?|components?|services?|packages?|files?|endpoints?|class(es)?|pages?|screens?|m[oó]dulos?|componentes?)(?:\*\*|__)?\s*:\s*\S`)
	titleScope   = regexp.MustCompile(`^\s*\w+\(([^)\s][^)]*)\)!?:`)
	moduleNoun   = regexp.MustCompile(`(?i)\b(modules?|components?|services?|packages?|class(es)?|endpoints?|pages?|screens?|controllers?|resources?|handlers?|librar(y|ies)|plugins?|commands?|templates?|views?|forms?|tables?|cli|api|functions?|methods?|helpers?|widgets?|schemas?|migrations?|workflows?|lists?|m[oó]dulos?|componentes?|servicios?|formulario|lista|p[aá]gina|tabla)\b`)
	headingLine  = regexp.MustCompile(`(?m)^[ \t]{0,3}#{1,6}[ \t].*$`)
	noResponse   = regexp.MustCompile(`(?i)^\s*(_no response_|n/?a|none|-)?\s*$`)
	moduleHeader = regexp.MustCompile(`(?i)^(module|component|module or component|module/component|affected (module|component|area))$`)
)

var spaceRun = regexp.MustCompile(`\s+`)

// ReadinessFindings returns the readiness findings of an issue, blocking
// first, in rule order. Without criteria only the module rule runs:
// acceptance-criteria-missing already explains the rest.
func ReadinessFindings(issue Issue, policy Policy) []ReadinessFinding {
	var findings []ReadinessFinding
	criteria := issue.AcceptanceCriteria
	if len(criteria) > 0 {
		contextual := criteriaInContext(issue)
		var vagueOnes []int
		judged := 0
		for i, c := range contextual {
			if !c.judged {
				continue
			}
			judged++
			if vague(c.own) {
				vagueOnes = append(vagueOnes, i+1)
			}
		}
		if judged > 0 && len(vagueOnes) == judged {
			findings = append(findings, ReadinessFinding{Code: admissionfeedback.CriteriaNotObservable, Blocking: true,
				Reason: "Every acceptance criterion is vague (such as \"works correctly\" or \"is faster\") and names nothing a test can check."})
		}
		if pairs := contradictionsInContext(contextual); len(pairs) > 0 {
			findings = append(findings, ReadinessFinding{Code: admissionfeedback.CriteriaContradictory, Blocking: true,
				Reason: fmt.Sprintf("Acceptance criteria %s are the same statement with a different status code or limit.", joinPairs(pairs))})
		}
		if len(vagueOnes) > 0 && len(vagueOnes) < judged {
			findings = append(findings, ReadinessFinding{Code: admissionfeedback.CriterionNotObservable,
				Reason: fmt.Sprintf("Acceptance criteria %s are vague and name nothing a test can check.", joinInts(vagueOnes))})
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

// vague reports whether a criterion is in the vague class: vague phrasing
// and nothing concrete.
func vague(criterion string) bool {
	return !concreteEvidence.MatchString(criterion) && vagueCriterion.MatchString(criterion)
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

// contextualCriterion is a criterion read with the lines it is nested
// under. own is the criterion with its own hard-wrapped lines (judged by the
// vague rule); context is its ancestors' text, and text is both. Two
// criteria contradict only under the same context: a number that differs in
// the context is a different condition, not a different outcome. A
// criterion that only introduces others is not judged: a parent bullet
// ending with ":" that has children, or an emphasis-only line ("**As an
// admin**", which the bullet grammar reads as a "*" bullet).
type contextualCriterion struct {
	own, context, text string
	judged             bool
}

// emphasisLine is a line that is only bold or italic text, optionally
// followed by ":" ("**As an admin**"): a label, never a criterion.
var emphasisLine = regexp.MustCompile(`^[ \t]*(\*{1,2}|_{1,2})[^*_\s][^*_]*(\*{1,2}|_{1,2})[ \t]*:?[ \t]*$`)

// criteriaInContext gives each criterion its ancestors' text as context
// ("For villains: `GET /x` returns `404`"). Ancestors are the bullets it is
// nested under and the nearest preceding label in the section: a non-blank
// line that is not a bullet ("For heroes:", "As an admin"), a deeper
// sub-heading ("### Villains") or an emphasis-only line, at indent -1, so it
// starts a new group. The section ends at a heading of the same or a higher
// level, the same boundary normalizedevent.FindAcceptance uses.
// normalizedevent flattens bullets and drops these roles, so the bullets
// are matched again, in order, under the selected heading. When they cannot
// all be matched (the criteria did not come from this body) each criterion
// stands alone.
func criteriaInContext(issue Issue) []contextualCriterion {
	criteria := issue.AcceptanceCriteria
	flat := make([]contextualCriterion, len(criteria))
	for i, c := range criteria {
		flat[i] = contextualCriterion{own: c, text: c, judged: true}
	}
	selected := normalizedevent.FindAcceptance(issue.Body)
	if selected.Line < 0 || len(criteria) > maxPairwiseCriteria {
		return flat
	}
	type entry struct {
		indent, criterion int // criterion -1: a label line
		lines             []string
		label             bool
	}
	var entries []entry
	matched := 0
	last := -1 // the entry the previous line belongs to; -1 after a blank line
	lines := strings.Split(issue.Body, "\n")
	fenced := normalizedevent.FencedLines(issue.Body)
	level := headingDepth(lines[selected.Line])
scan:
	for k := selected.Line + 1; k < len(lines); k++ {
		line := strings.TrimRight(lines[k], "\r")
		if fenced[k] {
			// A fenced block is an example, neither a label nor a criterion;
			// the labels around it keep their place.
			last = -1
			continue
		}
		trimmed := strings.TrimSpace(line)
		criterion, _, ok := criterionLine(line)
		// A hard-wrapped line continues the entry above it: one more line of a
		// label, or an indented line right after a bullet. It adds context
		// (text), never a criterion (own).
		continues := trimmed != "" && !ok && !heading.MatchString(line) && last >= 0 &&
			(entries[last].label || indentation(line) > entries[last].indent)
		if matched == len(criteria) && !continues {
			break
		}
		switch {
		case trimmed == "":
			last = -1
		case heading.MatchString(line):
			// A heading of the same or a higher level ends the section
			// (normalizedevent's terminator needs a space after the '#'
			// run); a deeper one is a label that gives its group context.
			depth := headingDepth(line)
			spaced := depth < len(line) && (line[depth] == ' ' || line[depth] == '\t')
			switch {
			case spaced && depth <= level:
				break scan
			case spaced && depth <= 6:
				entries = append(entries, entry{indent: -1, criterion: -1,
					lines: []string{heading.FindStringSubmatch(line)[1]}, label: true})
				last = len(entries) - 1
			default:
				last = -1
			}
		case continues:
			entries[last].lines = append(entries[last].lines, trimmed)
		case ok && criterion == criteria[matched] && emphasisLine.MatchString(line):
			entries = append(entries, entry{indent: -1, criterion: matched, lines: []string{strings.Trim(trimmed, "*_ \t")}, label: true})
			matched++
			last = len(entries) - 1
		case ok && criterion == criteria[matched]:
			entries = append(entries, entry{indent: indentation(line), criterion: matched, lines: []string{criterion}})
			matched++
			last = len(entries) - 1
		case ok:
			// A bullet the extraction skipped (for example in a fence).
			last = -1
		default:
			entries = append(entries, entry{indent: -1, criterion: -1, lines: []string{trimmed}, label: true})
			last = len(entries) - 1
		}
	}
	if matched != len(criteria) {
		return flat
	}
	// Each entry's lines are joined once, so wrapped text costs linear time.
	texts := make([]string, len(entries))
	for i, e := range entries {
		texts[i] = strings.Join(e.lines, " ")
	}
	out := make([]contextualCriterion, len(criteria))
	var stack []int
	for i, e := range entries {
		for len(stack) > 0 && entries[stack[len(stack)-1]].indent >= e.indent {
			stack = stack[:len(stack)-1]
		}
		if e.criterion >= 0 {
			parts := make([]string, 0, len(stack))
			for _, a := range stack {
				parts = append(parts, texts[a])
			}
			hasChildren := false
			for _, next := range entries[i+1:] {
				if next.criterion >= 0 {
					hasChildren = next.indent > e.indent
					break
				}
			}
			context := strings.Join(parts, " ")
			out[e.criterion] = contextualCriterion{own: texts[i], context: context, text: strings.TrimSpace(context + " " + texts[i]),
				judged: !e.label && !(hasChildren && strings.HasSuffix(strings.TrimSpace(texts[i]), ":"))}
		}
		stack = append(stack, i)
	}
	return out
}

// headingDepth counts the '#' run opening a heading line, like
// normalizedevent's section-boundary check.
func headingDepth(line string) int {
	depth := 0
	for depth < len(line) && line[depth] == '#' {
		depth++
	}
	return depth
}

func indentation(line string) int {
	width := 0
	for _, r := range line {
		switch r {
		case ' ':
			width++
		case '\t':
			width += 4
		default:
			return width
		}
	}
	return width
}

// contradictionsInContext applies the contradiction rule to the judged
// criteria, each under its context, and reports their original positions.
func contradictionsInContext(contextual []contextualCriterion) [][2]int {
	if len(contextual) > maxPairwiseCriteria {
		return nil
	}
	var contexts, owns []string
	var positions []int
	for i, c := range contextual {
		if c.judged {
			contexts = append(contexts, c.context)
			owns = append(owns, c.own)
			positions = append(positions, i+1)
		}
	}
	pairs := contradictionsUnder(contexts, owns)
	for k, p := range pairs {
		pairs[k] = [2]int{positions[p[0]-1], positions[p[1]-1]}
	}
	return pairs
}

// contradictions applies the contradiction rule to criteria that share one
// context.
func contradictions(criteria []string) [][2]int {
	return contradictionsUnder(make([]string, len(criteria)), criteria)
}

// contradictionsUnder reports the pairs (1-based) that are the same
// statement with another outcome under the same context (identical once
// normalized). Each criterion is normalized and masked once, so the pairwise
// pass only compares strings; it is skipped above maxPairwiseCriteria and
// stops after maxContradictionPairs.
func contradictionsUnder(contexts, criteria []string) [][2]int {
	if len(criteria) > maxPairwiseCriteria {
		return nil
	}
	type prepared struct{ context, text, masked string }
	p := make([]prepared, len(criteria))
	for i, c := range criteria {
		text := normalizeCriterion(c)
		p[i] = prepared{context: normalizeCriterion(contexts[i]), text: text, masked: numberToken.ReplaceAllString(text, "\x00")}
	}
	var pairs [][2]int
	for i := range p {
		for j := i + 1; j < len(p); j++ {
			if p[i].context == p[j].context && p[i].masked == p[j].masked && sameStatementOtherOutcome(p[i].text, p[j].text) {
				pairs = append(pairs, [2]int{i + 1, j + 1})
				if len(pairs) == maxContradictionPairs {
					return pairs
				}
			}
		}
	}
	return pairs
}

// normalizeCriterion collapses whitespace, drops trailing punctuation and
// lowercases everything outside code spans and paths.
func normalizeCriterion(criterion string) string {
	c := strings.TrimRight(strings.Trim(spaceRun.ReplaceAllString(criterion, " "), " "), ".;: ")
	var b strings.Builder
	last := 0
	for _, loc := range keepCase.FindAllStringIndex(c, -1) {
		b.WriteString(strings.ToLower(c[last:loc[0]]))
		b.WriteString(c[loc[0]:loc[1]])
		last = loc[1]
	}
	b.WriteString(strings.ToLower(c[last:]))
	return b.String()
}

// canonicalNumber compares numbers as strings without leading zeros, so no
// value overflows and "0400" equals "400".
func canonicalNumber(n string) string {
	if t := strings.TrimLeft(n, "0"); t != "" {
		return t
	}
	return "0"
}

// sameStatementOtherOutcome holds when a and b (normalized) are identical
// once numbers are masked and differ in exactly one number that follows an
// outcome lead.
func sameStatementOtherOutcome(a, b string) bool {
	if numberToken.ReplaceAllString(a, "\x00") != numberToken.ReplaceAllString(b, "\x00") {
		return false
	}
	ia, ib := numberToken.FindAllStringIndex(a, -1), numberToken.FindAllStringIndex(b, -1)
	if len(ia) != len(ib) {
		return false
	}
	differing := -1
	for k := range ia {
		if canonicalNumber(a[ia[k][0]:ia[k][1]]) != canonicalNumber(b[ib[k][0]:ib[k][1]]) {
			if differing >= 0 {
				return false
			}
			differing = k
		}
	}
	if differing < 0 || !outcomeLead.MatchString(a[:ia[differing][0]]) {
		return false
	}
	return statusLead.MatchString(a[:ia[differing][0]]) || !outcomeAfter.MatchString(a[ia[differing][1]:])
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
