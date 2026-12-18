package scopefit

import (
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/normalizedevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

// Estimate is the change surface an issue names, as the scope knows it.
// Every name is a module directory or an allow-glob prefix of the manifest.
type Estimate struct {
	// Split: one explicit declaration itself lists more than
	// MaxModulesPerChange known modules, or more than one that need more
	// files than maxChangedFiles holds (one each and one test). Nothing else
	// refuses as a split.
	Split bool
	// SplitNames are the modules or surfaces behind Split, sorted, at most
	// MaxNames.
	SplitNames []string
	// SuggestSplit: weaker evidence of more than one surface (two modules
	// declared, mentioned or named by a file, or a user-interface surface
	// and an API or code surface). An advisory: it never refuses.
	SuggestSplit bool
	SuggestNames []string
	// OutOfBounds: no named file is inside the scope, and every declared
	// module is out of scope, or no declared module is in scope and the
	// title or a criterion names a file publication can never take.
	OutOfBounds bool
	// Outside: some named path is outside the scope (advisory).
	Outside bool
}

// Issue is the issue text the estimate reads: untrusted, never echoed.
type Issue struct {
	Title    string
	Body     string
	Criteria []string
}

// named is a repository path the issue names, resolved against the scope.
type named struct {
	path   string
	strong bool // named in the title or a criterion
}

// pathToken is a slash-separated relative path. A token right after "/",
// ":", a backslash or "@" is part of a URL, an absolute path or an endpoint
// ("https://host/x", "//evil.example/x", "/api/heroes") and is skipped.
// pathToken and fileName stay single raw-string declarations valid in Go
// RE2 and Python re: tools/evaluation/test_evalcorpus.py reads them.
var pathToken = regexp.MustCompile(`[A-Za-z0-9_.{}-]+(?:/[A-Za-z0-9_.{}-]+)+/?`)

// fileName: the last segment has an extension, or is a well-known
// extensionless build or tool file.
var fileName = regexp.MustCompile(`^(?:[^./][^/]*\.[A-Za-z0-9]{1,10}|Dockerfile|Containerfile|Makefile|Jenkinsfile|mvnw|gradlew)$`)

// clauseBreak separates the clauses a negation applies to.
var clauseBreak = regexp.MustCompile(`;|[.!?](\s+|$)|,?\s+(but|while|whereas|pero|mientras|mas)\s+`)

// parenthesized is a parenthesized aside in a module line: "(calls
// rest-heroes)". Modules named there are mentions, never declarations.
var parenthesized = regexp.MustCompile(`\([^()]*\)`)

var (
	heading = regexp.MustCompile(`^[ \t]{0,3}#{1,6}[ \t]+(.*?)[ \t#]*$`)
	// excludedSection: paths under these headings are references or
	// exclusions, never the change.
	excludedSection = regexp.MustCompile(`(?i)^[*_\s]*(out[ -]of[ -]scope|not in scope|non[- ]goals?|exclusions?|references?|related( issues| work)?|see also|prior art|background|fuera (de|del) alcance|no incluye|fora do escopo|refer[eê]ncias?|referencias)\b`)
	// negated: a line that excludes a path from the change.
	negated = regexp.MustCompile(`(?i)\b(do not|don't|does not|must not|should not|shall not|need not|no need to|without (changing|modifying|touching|editing)|no changes? (to|in)|not (be )?(changed|modified|touched|edited)|unchanged|untouched|leave .{0,40} as is|out of scope|no (se )?(debe|deben) (cambiar|modificar|tocar)|sin (cambiar|modificar|tocar)|n[aã]o (alterar|modificar|mudar))\b`)
	// moduleLine is an explicit module declaration line ("Module:
	// `rest-heroes`", "Modules: a, b"); labelLine is a looser label
	// ("Services:", "Components:") whose modules are only mentions.
	moduleLine = regexp.MustCompile(`(?i)^\s*(?:[-*]\s*)?(?:\*\*|__)?(?:modules?|m[oó]dulos?)(?:\*\*|__)?\s*:(?:\*\*|__)?\s*(.+)$`)
	labelLine  = regexp.MustCompile(`(?i)^\s*(?:[-*]\s*)?(?:\*\*|__)?(?:components?|services?|componentes?|servicios?)(?:\*\*|__)?\s*:(?:\*\*|__)?\s*(.+)$`)
	// listToken is one token of a declaration list: a comma, or a run of
	// anything else up to white space or a comma.
	listToken = regexp.MustCompile(`,|[^\s,]+`)
	// moduleHeading is the issue form's module field heading.
	moduleHeading = regexp.MustCompile(`(?i)^(module|component|module or component|module/component|affected (module|component|area))$`)
	// titleScope is a conventional commit scope: "fix(rest-heroes): ...".
	titleScope = regexp.MustCompile(`^\s*\w+\(([^)]{1,100})\)!?:`)
	// valueSplit separates the values of a module line or field.
	valueSplit = regexp.MustCompile("[\\s,;`*'\"()\\[\\]]+")
	// titleWord is a word of the title that could be a module path.
	titleWord = regexp.MustCompile("`([^`\n]{1,200})`|[A-Za-z0-9_./-]+")
)

// Estimate reads the issue against the scope.
func (s Scope) Estimate(issue Issue) Estimate {
	body := issue.Body
	// Truncated evidence never refuses as out of bounds: a path inside the
	// scope may be in the part not read.
	truncated := len(body) > maxBodyBytes
	if truncated {
		body = body[:maxBodyBytes]
		for !utf8.ValidString(body) && len(body) > 0 {
			body = body[:len(body)-1]
		}
	}
	declarations, mentioned := s.declarations(issue.Title, body)
	// declared: every module some explicit declaration lists (where the
	// issue says the change lives); largest: the longest single
	// declaration, the only evidence needs-split counts.
	var declared, largest []string
	for _, d := range declarations {
		for _, m := range d {
			addName(&declared, m)
		}
		if len(d) > len(largest) {
			largest = d
		}
	}
	mentioned = slices.DeleteFunc(mentioned, func(m string) bool { return slices.Contains(declared, m) })
	var paths []named
	add := func(text string, strong bool) {
		// A negated clause ("`pom.xml` must not change") is no evidence
		// either way; the rest of the line still is.
		for _, clause := range clauseBreak.Split(text, -1) {
			if negated.MatchString(clause) {
				continue
			}
			for _, p := range tokens(clause) {
				if len(paths) >= maxPaths {
					truncated = true
					return
				}
				paths = append(paths, named{path: p, strong: strong})
			}
		}
	}
	add(issue.Title, true)
	for _, c := range issue.Criteria {
		add(c, true)
	}
	lines := strings.Split(body, "\n")
	fenced := normalizedevent.FencedLines(body)
	excluded := false
	for i, line := range lines {
		if fenced[i] {
			continue
		}
		if m := heading.FindStringSubmatch(line); m != nil {
			excluded = excludedSection.MatchString(m[1])
			continue
		}
		if !excluded {
			add(line, false)
		}
	}
	return s.judge(declared, largest, mentioned, paths, truncated)
}

// tokens are the relative paths a text names.
func tokens(text string) []string {
	var out []string
	for _, loc := range pathToken.FindAllStringIndex(text, -1) {
		if loc[0] > 0 && strings.ContainsRune("/:\\@", rune(text[loc[0]-1])) {
			continue
		}
		p := strings.TrimRight(strings.TrimSuffix(text[loc[0]:loc[1]], "/"), ".")
		if strings.ContainsAny(p, "{}") || project.CleanPath(p) != nil {
			continue
		}
		out = append(out, p)
	}
	return out
}

// declarations are the issue's explicit module declarations, each the
// known modules its leading list names: the title's conventional scope
// ("fix(a,b): ..."), each "Module:"/"Modules:" line, and the first
// non-empty line of the issue form's module field. A leading list stops at
// the first token that is neither a known module nor a separator (",",
// "and", "y", "e", "/", "&"); a token ending in ".", ";" or ":" ends it
// too. Declarations in excluded sections or negated lines never count.
// mentioned are the known modules named anywhere else in those places: the
// title's other words (distinctive names only), the rest of a declaration
// line, "Services:"/"Components:" lines and the field's other lines. A
// mention is weak evidence: it never refuses.
func (s Scope) declarations(title, body string) (declarations [][]string, mentioned []string) {
	mention := func(text string, distinctive bool) {
		for _, v := range valueSplit.Split(text, -1) {
			if m := s.moduleNamed(strings.Trim(v, ".:;/"), distinctive); m != "" {
				addName(&mentioned, m)
			}
		}
	}
	declare := func(text string, _ bool) {
		list, rest, incomplete := s.leadingList(text)
		// An incomplete list ("Modules: frontend, unknown-module") may name
		// in-scope code the manifest does not know: its out-of-scope
		// modules are then no declaration that could refuse.
		if incomplete {
			list = slices.DeleteFunc(list, func(m string) bool { return slices.Contains(s.outside, m) })
		}
		if len(list) > 0 {
			declarations = append(declarations, list)
		}
		mention(rest, false)
	}
	scanDeclarations(title, body, declare, mention)
	return declarations, mentioned
}

// scanDeclarations calls declare with the text of each explicit module
// declaration of an issue (the title's conventional scope, each
// "Module:"/"Modules:" line, the first non-empty line of the issue form's
// module field) and mention with every other text that may name a module
// (the title's other words, distinctive when bare, "Services:"/
// "Components:" lines and the field's other lines). Fenced lines, excluded
// sections and negated lines are skipped. declare's second argument reports
// the title's scope.
func scanDeclarations(title, body string, declare func(string, bool), mention func(string, bool)) {
	rest := title
	if scope := titleScope.FindStringSubmatch(title); scope != nil {
		declare(scope[1], true)
		rest = title[len(scope[0]):]
	}
	for _, m := range titleWord.FindAllStringSubmatch(rest, -1) {
		if m[1] != "" {
			mention(m[1], false)
		} else {
			mention(m[0], true)
		}
	}
	lines := strings.Split(body, "\n")
	fenced := normalizedevent.FencedLines(body)
	inField, fieldAnswered, excluded := false, false, false
	for i, line := range lines {
		if fenced[i] {
			continue
		}
		if m := heading.FindStringSubmatch(line); m != nil {
			title := strings.ToLower(strings.Trim(m[1], "*_: "))
			inField, fieldAnswered = moduleHeading.MatchString(title), false
			excluded = excludedSection.MatchString(m[1])
			continue
		}
		if excluded || negated.MatchString(line) {
			continue
		}
		switch m := moduleLine.FindStringSubmatch(line); {
		case m != nil:
			declare(m[1], false)
		case labelLine.MatchString(line):
			mention(labelLine.FindStringSubmatch(line)[1], false)
		case inField && strings.TrimSpace(line) != "" && !noAnswer.MatchString(line):
			if fieldAnswered {
				mention(line, false)
			} else {
				fieldAnswered = true
				declare(line, false)
			}
		}
	}
}

// noAnswer is an unanswered issue-form field.
var noAnswer = regexp.MustCompile(`(?i)^\s*(_no response_|n/?a|none|-)\s*$`)

// leadingList splits a declaration into the known modules its leading list
// names and the rest of the text. incomplete reports a list that goes on
// past an unknown plain name: one right after a separator, or right before
// one ("frontend, unknown-module, backend"), rather than prose ("frontend
// (the UI)", "frontend needs it").
func (s Scope) leadingList(text string) (list []string, rest string, incomplete bool) {
	locs := listToken.FindAllStringIndex(text, -1)
	afterSeparator := false
	for i, loc := range locs {
		raw := text[loc[0]:loc[1]]
		if listSeparator(raw) {
			afterSeparator = true
			continue
		}
		// As in plainList, a token ending in ".", ";" or ":" inside or
		// outside its quotes ("`a`." and "`a.`") ends the list.
		trimmed := strings.TrimRight(raw, ".;:")
		token := strings.Trim(trimmed, "`*_'\"")
		end := strings.TrimRight(token, ".;:")
		stop := trimmed != raw || end != token
		end = strings.TrimSuffix(end, "/")
		m := s.moduleNamed(end, false)
		if m == "" {
			m = s.outsideNamed(end)
		}
		// Only a bare "/ UI" can be a label. An allow wildcard can
		// hide a real module from moduleNamed's literal prefixes.
		uiLabel := trimmed == "UI" && i > 0 && text[locs[i-1][0]:locs[i-1][1]] == "/" && !s.allowNamesDirectory(end)
		if m == "" && (listFiller(end) || uiLabel) && fillerTail(text, locs[i+1:]) {
			// Only filler words and separators follow ("frontend, and
			// more", "frontend only, nothing else"): the names before them
			// are the whole declaration, so an out-of-scope member still
			// refuses. Anything else after a filler ("frontend and others:
			// packages/web") keeps the incomplete-list rule below.
			return list, text[locs[i][0]:], false
		}
		if m == "" {
			beforeSeparator := !stop && i+1 < len(locs) && listSeparator(text[locs[i+1][0]:locs[i+1][1]])
			incomplete = len(list) > 0 && unknownPath(end) && (afterSeparator || beforeSeparator)
			return list, text[locs[i][0]:], incomplete
		}
		addName(&list, m)
		afterSeparator = false
		if stop {
			if i+1 < len(locs) {
				return list, text[locs[i+1][0]:], false
			}
			return list, "", false
		}
	}
	return list, "", false
}

// allowNamesDirectory checks possible module segments, including nested
// names. A trailing ** below src covers source files in that module.
func (s Scope) allowNamesDirectory(name string) bool {
	for _, g := range s.globs {
		parts := strings.Split(g.pattern, "/")
		for i, part := range parts {
			if part == "**" && (i < len(parts)-1 || !strings.Contains("/"+g.pattern, "/src/")) {
				return true
			}
			if i == len(parts)-1 {
				break
			}
			if ok, err := path.Match(part, name); err == nil && ok {
				return true
			}
		}
	}
	return false
}

// unknownPathName is a clean relative path of plain segments, of any depth.
var unknownPathName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*(?:/[A-Za-z0-9][A-Za-z0-9._-]*)*$`)

// unknownPath reports whether an unknown list token could be a module path
// a manifest holds (a clean relative path of plain segments, any depth, at
// most project.MaxOutOfScopeModuleBytes), so that it continues a list
// ("frontend, packages/web/src/features/search"): wider than
// ValidModuleName, which bounds the names verification and a repair note
// use.
func unknownPath(token string) bool {
	return len(token) <= project.MaxOutOfScopeModuleBytes && unknownPathName.MatchString(token) && project.CleanPath(token) == nil
}

// listSeparator reports a token that separates the names of a declaration
// list.
func listSeparator(token string) bool {
	switch strings.ToLower(token) {
	case ",", "and", "y", "e", "/", "&", "+":
		return true
	}
	return false
}

// fillerTail reports whether every list token in locs is a separator or a
// filler word (listFiller), once quotes and trailing ".;:" are removed.
func fillerTail(text string, locs [][]int) bool {
	for _, loc := range locs {
		raw := text[loc[0]:loc[1]]
		if listSeparator(raw) {
			continue
		}
		if !listFiller(strings.TrimRight(strings.Trim(strings.TrimRight(raw, ".;:"), "`*_'\""), ".;:")) {
			return false
		}
	}
	return true
}

// listFiller reports a word that ends a declaration list without naming a
// module: "frontend, and more", "frontend, etc.", "frontend y otros" (#1399).
// A known or out-of-scope module of the same name still counts as a module.
func listFiller(token string) bool {
	switch strings.ToLower(token) {
	case "more", "others", "other", "etc", "otros", "otras", "co", "nothing", "else", "only":
		return true
	}
	return false
}

// moduleNamed is the known module a value names exactly, or by its last
// segment when that is unique among the modules. A distinctive value (a
// bare title word) must hold "-", "_" or "/", so ordinary words never name
// a module.
func (s Scope) moduleNamed(value string, distinctive bool) string {
	if value == "" || value == "." || len(value) > project.MaxOutOfScopeModuleBytes {
		return ""
	}
	if distinctive && !strings.ContainsAny(value, "-_/") {
		return ""
	}
	if slices.Contains(s.modules, value) {
		return value
	}
	found := ""
	for _, m := range s.modules {
		if m != "." && strings.Contains(m, "/") && m[strings.LastIndex(m, "/")+1:] == value {
			if found != "" {
				return ""
			}
			found = m
		}
	}
	return found
}

// outsideNamed is the out-of-scope module (publication.outOfScopeModules) a
// value names exactly, or by its last segment when that is unique among
// them, or "". Only an explicit declaration names one (leadingList): a
// mention of an out-of-scope module is no evidence.
func (s Scope) outsideNamed(value string) string {
	if value == "" || value == "." || len(value) > project.MaxOutOfScopeModuleBytes {
		return ""
	}
	if slices.Contains(s.outside, value) {
		return value
	}
	found := ""
	for _, m := range s.outside {
		if strings.Contains(m, "/") && m[strings.LastIndex(m, "/")+1:] == value {
			if found != "" {
				return ""
			}
			found = m
		}
	}
	return found
}

// resolve maps a named path onto a repository path the scope can judge:
// anchored at a known module or top-level directory, or module-relative
// ("src/...") when exactly one module is named. Anything else is unknown
// and never counts.
func (s Scope) resolve(p string, single string) (string, bool) {
	first := strings.SplitN(p, "/", 2)[0]
	switch {
	case s.moduleFor(p) != "" && s.moduleFor(p) != "." || s.tops[first]:
		return p, true
	case s.roots[first] && single != "":
		if single == "." {
			return p, true
		}
		return single + "/" + p, true
	}
	return "", false
}

func (s Scope) judge(declared, largest, mentioned []string, paths []named, truncated bool) Estimate {
	single := ""
	if len(declared) == 1 {
		single = declared[0]
	} else if len(declared) == 0 {
		var anchored []string
		for _, n := range paths {
			if m := s.moduleFor(n.path); m != "" && m != "." && !slices.Contains(anchored, m) {
				anchored = append(anchored, m)
			}
		}
		if len(anchored) == 1 {
			single = anchored[0]
		}
	}
	var e Estimate
	// strongPathModules: modules of in-scope files named in the title or a
	// criterion; pathModules: of in-scope files named anywhere.
	var strongPathModules, pathModules, allSurfaces []string
	inside, hardOutside := false, false
	for _, n := range paths {
		p, ok := s.resolve(n.path, single)
		if !ok {
			continue
		}
		module := s.moduleFor(p)
		if !fileName.MatchString(p[strings.LastIndex(p, "/")+1:]) {
			// A directory names a module when it is one: a mention.
			if slices.Contains(s.modules, p) && !slices.Contains(declared, p) {
				addName(&mentioned, p)
			}
			continue
		}
		if !s.publication.Allows(p) {
			e.Outside = true
			// Only a path publication can never take refuses: denied, or
			// in no module the allow list reaches.
			if n.strong && (s.denied(p) || module == "" || !s.moduleAllowed(module)) {
				hardOutside = true
			}
			continue
		}
		inside = true
		if s.accompanying(p) {
			continue
		}
		// With one declared module, other modules' paths named only in the
		// description are references (a sibling to follow).
		if !n.strong && len(declared) == 1 && module != declared[0] {
			continue
		}
		if module != "" {
			addName(&pathModules, module)
			if n.strong {
				addName(&strongPathModules, module)
			}
		}
		if surface := s.surface(p); surface != "" {
			addName(&allSurfaces, surface)
		}
	}
	// needs-split counts only one explicit declaration that itself lists
	// the modules: modules from different sources, file paths and mentions
	// are never added together into a refusal (at most split-suggested).
	limit := s.publication.MaxChangedFiles
	if len(largest) > MaxModulesPerChange || (len(largest) > 1 && limit > 0 && len(largest)+1 > limit) {
		e.Split, e.SplitNames = true, bounded(largest)
	}
	if !e.Split {
		modules := slices.Clone(declared)
		for _, m := range append(append(slices.Clone(mentioned), strongPathModules...), pathModules...) {
			addName(&modules, m)
		}
		switch {
		case len(modules) > 1:
			e.SuggestSplit, e.SuggestNames = true, bounded(modules)
		case distinctKinds(allSurfaces):
			e.SuggestSplit, e.SuggestNames = true, bounded(allSurfaces)
		}
	}
	if !inside && !truncated {
		declaredInScope, unscoped, declaredOutside := false, len(declared) > 0, false
		for _, m := range declared {
			if s.moduleAllowed(m) {
				declaredInScope, unscoped = true, false
			}
			if slices.Contains(s.outside, m) {
				declaredOutside = true
			}
		}
		// A declaration of out-of-scope modules (#1353) refuses only when
		// the issue names no in-scope module in a declaration context
		// either: the rest of a declaration line ("Module: ui (frontend)
		// and rest-villains"), a "Services:"/"Components:" line, the title.
		if unscoped && declaredOutside {
			for _, m := range mentioned {
				if s.moduleAllowed(m) {
					unscoped = false
				}
			}
		}
		e.OutOfBounds = unscoped || (hardOutside && !declaredInScope)
	}
	return e
}

// uiSegment marks a user-interface surface (templates, web UI, static
// assets); any other surface is the API or code side.
var uiSegment = regexp.MustCompile(`(?i)^(templates?|webui|web|ui|static|public|views?|frontend|pages|components|assets|resources/META-INF)$`)

// distinctKinds reports surfaces of more than one kind: a user-interface
// surface and an API or code surface. A contract and its implementation
// (openapi and java) are one kind: one change.
func distinctKinds(surfaces []string) bool {
	ui, other := false, false
	for _, surface := range surfaces {
		isUI := false
		for _, part := range strings.Split(surface, "/") {
			if uiSegment.MatchString(part) {
				isUI = true
			}
		}
		ui, other = ui || isUI, other || !isUI
	}
	return ui && other
}

func addName(names *[]string, name string) {
	if !slices.Contains(*names, name) {
		*names = append(*names, name)
	}
}

func bounded(names []string) []string {
	out := slices.Clone(names)
	slices.Sort(out)
	if len(out) > MaxNames {
		out = out[:MaxNames]
	}
	return out
}
