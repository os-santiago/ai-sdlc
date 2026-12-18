// Package scopefit estimates, before any generation, whether an issue fits
// one change of a repository's publication scope (issue #1338,
// spec/definition-of-ready.md RD5).
//
// The estimate is deterministic and uses only trusted inputs besides the
// issue: the reviewed project manifest's publication allow and deny globs,
// its delta limit (maxChangedFiles), its test globs and its Tekton module
// and npm directories. Admission has no repository tree and makes no forge
// call: the manifest is the policy-bound, digest-checked file every
// component already loads.
//
// It is biased against false refusals. A surface counts only when the issue
// names it explicitly and it maps to a module or path the manifest knows;
// any other name never counts. Refusing needs unambiguous evidence
// (one declaration listing the modules, paths publication can never take);
// mentions, references, modules added across declarations and file paths
// give an advisory at most.
//
// Names reported by an Estimate are the manifest's module directories and
// allow-glob prefixes, never issue text.
package scopefit

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

// MaxModulesPerChange is the most known modules one explicit declaration
// may list before the issue is refused as needing a split.
// Two modules (an API and its client, a module and its sibling) are a
// legitimate single change often enough that only three or more refuse.
const MaxModulesPerChange = 2

// MaxNames bounds the names an Estimate reports.
const MaxNames = 6

// Bounds on what the estimate reads, so its cost is linear and small
// whatever the issue holds.
const (
	maxBodyBytes = 64 * 1024
	maxPaths     = 64
)

// Scope is what admission knows of where a change may land.
type Scope struct {
	publication project.Publication
	tests       project.Verification
	// modules are the known module directories ("." for the repository
	// root), longest first, so the first prefix match is the closest.
	modules []string
	// globs are the allow globs with their literal prefix (the surface).
	globs []glob
	// tops are the first segments of every known path: a path that starts
	// with one is anchored at the repository root.
	tops map[string]bool
	// roots are the directories found right after a module in an allow
	// prefix ("src"): a path that starts with one is module-relative.
	roots map[string]bool
	// outside are the manifest's out-of-scope modules
	// (publication.outOfScopeModules, issue #1353) that no allow glob
	// reaches and that are no known module: only an explicit declaration
	// names one, and a declaration of only these is out of bounds.
	outside []string
}

type glob struct {
	pattern, prefix, module string
	test                    bool
	only                    project.Publication
}

// FromManifest derives the scope of a manifest. It reports false when the
// manifest has no publication allow list (no scope to fit).
func FromManifest(m project.Manifest) (Scope, bool) {
	if len(m.Publication.Allow) == 0 {
		return Scope{}, false
	}
	s := Scope{publication: m.Publication, tests: verificationOf(m), tops: map[string]bool{".github": true},
		roots: map[string]bool{}}
	seen := map[string]bool{}
	addModule := func(dir string) {
		if dir == "" || seen[dir] || documentation(dir) || testPath(dir) {
			return
		}
		seen[dir] = true
		s.modules = append(s.modules, dir)
		if dir != "." {
			s.tops[strings.SplitN(dir, "/", 2)[0]] = true
		}
	}
	for _, pattern := range m.Publication.Allow {
		prefix := literalPrefix(pattern)
		module, root := moduleOf(prefix)
		g := glob{pattern: pattern, prefix: prefix, module: module, only: project.Publication{Allow: []string{pattern}, Deny: m.Publication.Deny}}
		g.test = testPath(prefix) || documentation(prefix)
		s.globs = append(s.globs, g)
		if prefix != "" {
			s.tops[strings.SplitN(prefix, "/", 2)[0]] = true
		}
		if root != "" {
			s.roots[root] = true
		}
		if !g.test {
			addModule(module)
		}
	}
	for _, pattern := range m.Publication.Deny {
		if prefix := literalPrefix(pattern); prefix != "" {
			s.tops[strings.SplitN(prefix, "/", 2)[0]] = true
		}
	}
	if m.Tekton != nil {
		for dir := range m.Tekton.Modules {
			addModule(dir)
		}
		for _, dir := range m.Tekton.NpmDirectories {
			addModule(dir)
		}
	}
	// An out-of-scope module the allow list reaches, a test path (by
	// directory, file name or the verification test globs), or one that holds or
	// is inside a known module (a Tekton module, an npm directory), is no
	// evidence: publication could take part of it. Only an explicit
	// declaration names the others; a path in one stays an unknown path.
	for _, dir := range m.Publication.OutOfScopeModules {
		if dir == "" || slices.Contains(s.outside, dir) || documentation(dir) || testPath(dir) || s.tests.MatchesTest(dir) ||
			s.moduleAllowed(dir) || slices.ContainsFunc(s.modules, func(known string) bool {
			return known == dir || strings.HasPrefix(known, dir+"/") || strings.HasPrefix(dir, known+"/")
		}) {
			continue
		}
		s.outside = append(s.outside, dir)
	}
	// Longest first (then by name), so moduleFor finds the closest module.
	slices.SortFunc(s.modules, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	return s, true
}

func verificationOf(m project.Manifest) project.Verification {
	if m.Verification == nil {
		return project.Verification{}
	}
	return *m.Verification
}

// literalPrefix is the directory part of a glob before its first wildcard
// segment; for a glob without wildcards (a single file), its directory.
func literalPrefix(pattern string) string {
	parts := strings.Split(pattern, "/")
	var out []string
	for i, part := range parts {
		if strings.ContainsAny(part, "*?") || i == len(parts)-1 {
			break
		}
		out = append(out, part)
	}
	return strings.Join(out, "/")
}

// moduleOf is the module directory of an allow prefix: the part before a
// "src" segment (Maven and Gradle layouts), else the whole prefix; "." for
// the repository root. root is the segment that starts the module-relative
// part ("src"), if any.
func moduleOf(prefix string) (module, root string) {
	if prefix == "" {
		return ".", ""
	}
	parts := strings.Split(prefix, "/")
	for i, part := range parts {
		if part == "src" {
			if i == 0 {
				return ".", "src"
			}
			return strings.Join(parts[:i], "/"), "src"
		}
	}
	return prefix, ""
}

var docExtension = regexp.MustCompile(`(?i)\.(md|markdown|adoc|asciidoc|rst|txt)$`)

// documentation reports a documentation path: it accompanies a change and
// never counts as a surface of its own.
func documentation(p string) bool {
	first := strings.ToLower(strings.SplitN(p, "/", 2)[0])
	return first == "docs" || first == "doc" || docExtension.MatchString(p)
}

// testFileName is a conventional test file name, wherever the file lives
// (tests beside the code): Go, Python, Ruby, Elixir and C/C++ "_test"
// files, pytest "test_" files, RSpec "_spec" files, JavaScript/TypeScript
// ".test"/".spec" files and JVM/.NET "Test", "Tests", "TestCase", "IT" and
// "ITCase" classes. It is case-sensitive, and "IT"/"ITCase" must follow a
// lowercase letter or digit, so "Latest.java", "contest.py" and "AUDIT.java"
// are code. Prefix forms ("TestCount", "ITCount") are not matched: names
// such as "TestDataLoader" or "TestUtils" are often production code, and
// under a test source root the directory already marks the file a test.
// Also pytest conftest.py, tests.py and *_tests.py modules and Cypress
// *.cy.* specs. ScalaTest *Spec and PHPUnit *Test names are left to the
// test source root (src/test, tests), like the JVM prefix forms.
var testFileName = regexp.MustCompile(`^(?:test_[^/]+\.py|[^/]+_test\.(?:go|py|rb|exs?|c|cc|cpp)|[^/]+_spec\.rb|` +
	`[^/]+\.(?:test|spec)\.(?:js|jsx|ts|tsx|mjs|cjs|mts|cts)|(?:[^/]+(?:Test|Tests|TestCase)|[^/]*[a-z0-9](?:IT|ITCase))\.(?:java|kt|kts|scala|groovy|cs)|` +
	`conftest\.py|tests\.py|[^/]+_tests\.py|[^/]+\.cy\.(?:js|jsx|ts|tsx|mjs|cjs))$`)

// testPath reports a path in a test directory or a file named as a test
// (testFileName): tests accompany a change and never count as a surface of
// their own.
func testPath(p string) bool {
	if testFileName.MatchString(path.Base(p)) {
		return true
	}
	for _, part := range strings.Split(strings.ToLower(p), "/") {
		switch part {
		case "test", "tests", "__tests__", "testdata", "e2e", "spec", "it":
			return true
		}
	}
	return false
}

// moduleAllowed reports whether some non-test allow glob reaches a module:
// its literal prefix is empty, or it and the module are one inside the
// other, segment by segment with wildcards matched ("**/src/main/java/**",
// "rest-*/src/main/java/**", an npm directory under "src").
func (s Scope) moduleAllowed(module string) bool {
	for _, g := range s.globs {
		if !g.test && (module == "." || globCovers(g.pattern, module)) {
			return true
		}
	}
	return false
}

// globCovers reports whether a glob and a directory are one inside the
// other: their common leading segments match, or the glob reaches "**".
func globCovers(pattern, dir string) bool {
	ps, ds := strings.Split(pattern, "/"), strings.Split(dir, "/")
	for i := 0; i < len(ps) && i < len(ds); i++ {
		if ps[i] == "**" {
			return true
		}
		if ok, err := path.Match(ps[i], ds[i]); err != nil || !ok {
			return false
		}
	}
	return true
}

// denied reports a path publication always refuses: repository automation
// and Git metadata, or a deny glob of the manifest.
func (s Scope) denied(p string) bool {
	if strings.HasPrefix(p, ".github/") || !(project.Publication{Allow: []string{"**"}}).Allows(p) {
		return true
	}
	return len(s.publication.Deny) > 0 && (project.Publication{Allow: s.publication.Deny}).Allows(p)
}

// moduleFor is the closest known module containing a repository path, or "".
func (s Scope) moduleFor(p string) string {
	for _, m := range s.modules {
		if m == "." || p == m || strings.HasPrefix(p, m+"/") {
			return m
		}
	}
	return ""
}

// Known reports whether name is one of the scope's module directories
// (out-of-scope modules included) or allow-glob surfaces: the only names an
// Estimate reports.
func (s Scope) Known(name string) bool {
	if slices.Contains(s.modules, name) || slices.Contains(s.outside, name) {
		return true
	}
	for _, g := range s.globs {
		if !g.test && g.prefix == name && g.prefix != "" {
			return true
		}
	}
	return false
}

// accompanying reports a path that never counts as a surface: a test or a
// documentation file.
func (s Scope) accompanying(p string) bool {
	return testPath(p) || documentation(p) || s.tests.MatchesTest(p)
}

// surface is the allow-glob prefix of the first allow glob that matches an
// allowed path ("" when the matching glob is a test or documentation glob).
func (s Scope) surface(p string) string {
	for _, g := range s.globs {
		if g.only.Allows(p) {
			if g.test {
				return ""
			}
			if g.prefix == "" {
				return g.module
			}
			return g.prefix
		}
	}
	return ""
}
