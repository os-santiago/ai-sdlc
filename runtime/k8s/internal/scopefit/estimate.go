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
	// Split: strong evidence that the issue is more than one change. The
	// modules declared or named in the title and criteria exceed
	// MaxModulesPerChange, or the modules or surfaces named there need more
	// files than maxChangedFiles holds (one per surface and one test).
	Split bool
	// SplitNames are the modules or surfaces behind Split, sorted, at most
	// MaxNames.
	SplitNames []string
	// SuggestSplit: weaker evidence of more than one surface (two modules,
	// or two non-test surfaces, named anywhere in the description). An
	// advisory: it never refuses.
	SuggestSplit bool
	SuggestNames []string
	// OutOfBounds: strong evidence that the change is outside the
	// publication scope. The title or a criterion names a repository path
	// publication would refuse and no named path is inside the scope, or
	// every declared module has no allow glob and no named path is inside
	// the scope.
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
	declared := s.declared(issue.Title, body)
	var paths []named
	add := func(text string, strong bool) {
		if negated.MatchString(text) {
			return
		}
		for _, p := range tokens(text) {
			if len(paths) >= maxPaths {
				truncated = true
				return
			}
			paths = append(paths, named{path: p, strong: strong})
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
	return s.judge(declared, paths, truncated)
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
// lives: a labeled module line, the issue form's module field, the title's
// conventional scope, or a distinctive module name in the title.
func (s Scope) declared(title, body string) []string {
	var out []string
	add := func(value string, distinctive bool) {
		if m := s.moduleNamed(value, distinctive); m != "" && !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	values := func(text string) {
		for _, v := range valueSplit.Split(text, -1) {
			add(strings.Trim(v, ".:/"), false)
		}
	}
	if m := titleScope.FindStringSubmatch(title); m != nil {
		values(m[1])
	}
	for _, m := range titleWord.FindAllStringSubmatch(title, -1) {
		if m[1] != "" {
			add(strings.Trim(m[1], ".:/"), false)
		} else {
			add(strings.Trim(m[0], ".:/"), true)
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
	return out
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

func (s Scope) judge(declared []string, paths []named, truncated bool) Estimate {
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
	strongModules := slices.Clone(declared)
	var weakModules, strongSurfaces, allSurfaces []string
	inside, outsideStrong := false, false
	for _, n := range paths {
		p, ok := s.resolve(n.path, single)
		if !ok {
			continue
		}
		isFile := fileName.MatchString(p[strings.LastIndex(p, "/")+1:])
		if !isFile {
			// A directory names a module when it is one, nothing else.
			if slices.Contains(s.modules, p) {
				addName(&weakModules, p)
				if n.strong {
					addName(&strongModules, p)
				}
			}
			continue
		}
		if !s.publication.Allows(p) {
			e.Outside = true
			outsideStrong = outsideStrong || n.strong
			continue
		}
		inside = true
		if s.accompanying(p) {
			continue
		}
		module := s.moduleFor(p)
		surface := s.surface(p)
		if module != "" {
			addName(&weakModules, module)
			if n.strong {
				addName(&strongModules, module)
			}
		}
		if surface != "" {
			// With one declared module, a surface of another module named
			// only in the description is a reference, like its module.
			if n.strong || len(declared) != 1 || module == declared[0] {
				addName(&allSurfaces, surface)
			}
			if n.strong {
				addName(&strongSurfaces, surface)
			}
		}
	}
	limit := s.publication.MaxChangedFiles
	switch {
	case len(strongModules) > MaxModulesPerChange,
		len(strongModules) > 1 && limit > 0 && len(strongModules)+1 > limit:
		e.Split, e.SplitNames = true, bounded(strongModules)
	case len(strongSurfaces) > 1 && limit > 0 && len(strongSurfaces)+1 > limit:
		e.Split, e.SplitNames = true, bounded(strongSurfaces)
	}
	if !e.Split {
		// With one declared module, paths in other modules are references
		// (a sibling to follow), not surfaces of this change.
		modules := strongModules
		if len(declared) != 1 {
			modules = weakModules
		}
		switch {
		case len(modules) > 1:
			e.SuggestSplit, e.SuggestNames = true, bounded(modules)
		case len(allSurfaces) > 1:
			e.SuggestSplit, e.SuggestNames = true, bounded(allSurfaces)
		}
	}
	if !inside && !truncated {
		unscoped := len(declared) > 0
		for _, m := range declared {
			unscoped = unscoped && !s.allowed[m]
		}
		e.OutOfBounds = outsideStrong || unscoped
	}
	return e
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
