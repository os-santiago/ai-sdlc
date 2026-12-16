package scopefit

import (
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
	// Split: strong evidence that the issue is more than one change, never
	// when it declares exactly one module. The declared modules and those
	// of in-scope files named in the title and criteria are more than
	// MaxModulesPerChange, or they (or such surfaces) need more files than
	// maxChangedFiles holds (one each and one test).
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
	// moduleLine is a labeled module line ("Module: `rest-heroes`").
	moduleLine = regexp.MustCompile(`(?i)^\s*(?:[-*]\s*)?(?:\*\*|__)?(?:modules?|components?|services?|m[oó]dulos?|componentes?|servicios?)(?:\*\*|__)?\s*:(?:\*\*|__)?\s*(.+)$`)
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
	declared, mentioned := s.declared(issue.Title, body)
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
	return s.judge(declared, mentioned, paths, truncated)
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

// declared are the known modules the issue declares as where the change
// lives: the title's conventional scope, a labeled module line, or the
// issue form's module field. mentioned are the known modules it only
// mentions there: a module name holding "-", "_" or "/" among the title's
// words, or one in a parenthesized aside of a module line or field. A
// mention is weak evidence: it never refuses.
func (s Scope) declared(title, body string) (declared, mentioned []string) {
	add := func(out *[]string, value string, distinctive bool) {
		if m := s.moduleNamed(value, distinctive); m != "" && !slices.Contains(*out, m) {
			*out = append(*out, m)
		}
	}
	values := func(text string) {
		for _, aside := range parenthesized.FindAllString(text, -1) {
			for _, v := range valueSplit.Split(aside, -1) {
				add(&mentioned, strings.Trim(v, ".:/"), false)
			}
		}
		for _, v := range valueSplit.Split(parenthesized.ReplaceAllString(text, " "), -1) {
			add(&declared, strings.Trim(v, ".:/"), false)
		}
	}
	scope := titleScope.FindStringSubmatch(title)
	if scope != nil {
		values(scope[1])
	}
	rest := title
	if scope != nil {
		rest = title[len(scope[0]):]
	}
	for _, m := range titleWord.FindAllStringSubmatch(rest, -1) {
		if m[1] != "" {
			add(&mentioned, strings.Trim(m[1], ".:/"), false)
		} else {
			add(&mentioned, strings.Trim(m[0], ".:/"), true)
		}
	}
	lines := strings.Split(body, "\n")
	fenced := normalizedevent.FencedLines(body)
	inField := false
	for i, line := range lines {
		if fenced[i] {
			continue
		}
		if m := heading.FindStringSubmatch(line); m != nil {
			inField = moduleHeading.MatchString(strings.ToLower(strings.Trim(m[1], "*_: ")))
			continue
		}
		if m := moduleLine.FindStringSubmatch(line); m != nil {
			values(m[1])
		} else if inField {
			values(line)
		}
	}
	mentioned = slices.DeleteFunc(mentioned, func(m string) bool { return slices.Contains(declared, m) })
	return declared, mentioned
}

// moduleNamed is the known module a value names exactly, or by its last
// segment when that is unique among the modules. A distinctive value (a
// bare title word) must hold "-", "_" or "/", so ordinary words never name
// a module.
func (s Scope) moduleNamed(value string, distinctive bool) string {
	if value == "" || value == "." || len(value) > 200 {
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

func (s Scope) judge(declared, mentioned []string, paths []named, truncated bool) Estimate {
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
	var strongPathModules, pathModules, strongSurfaces, allSurfaces []string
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
			if n.strong && (len(declared) != 1 || module == declared[0]) {
				addName(&strongSurfaces, surface)
			}
		}
	}
	// Refusing modules: exactly one declared module means the issue says
	// where it lives, so other modules never refuse; otherwise the declared
	// modules and those of in-scope files named in the title or criteria.
	var refusing []string
	if len(declared) != 1 {
		refusing = slices.Clone(declared)
		for _, m := range strongPathModules {
			addName(&refusing, m)
		}
	}
	limit := s.publication.MaxChangedFiles
	switch {
	case len(refusing) > MaxModulesPerChange,
		len(refusing) > 1 && limit > 0 && len(refusing)+1 > limit:
		e.Split, e.SplitNames = true, bounded(refusing)
	case len(strongSurfaces) > 1 && limit > 0 && len(strongSurfaces)+1 > limit:
		e.Split, e.SplitNames = true, bounded(strongSurfaces)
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
		declaredInScope, unscoped := false, len(declared) > 0
		for _, m := range declared {
			if s.moduleAllowed(m) {
				declaredInScope, unscoped = true, false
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
