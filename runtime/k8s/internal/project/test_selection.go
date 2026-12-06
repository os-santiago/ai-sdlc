package project

import (
	"path"
	"strings"
)

// TestExclusion is one argument of a reviewed verification command that keeps
// tests out of verification's run (issue #1001): verification never executes
// the tests it names, so they cannot demonstrate a change. It is derived
// deterministically from verification.command (TestExclusions), never from
// issue or model text, and only informs the generator and review prompts and
// the review's list of changed excluded test files.
type TestExclusion struct {
	// Argument is the command argument as verification's runner receives it
	// (a shell script's word without its quotes), for example
	// -Dtest=!UIResourceTests,!*IT.
	Argument string
	// Kind says what the patterns name: TestClassExclusion or
	// TestPathExclusion.
	Kind string
	// Patterns are the excluded patterns in argument order, for example
	// UIResourceTests and *IT.
	Patterns []string
}

// Kinds of TestExclusion.
const (
	// TestClassExclusion patterns name test classes (a Maven Surefire or
	// Failsafe -Dtest=!PATTERN entry), or single test methods as
	// Class#method.
	TestClassExclusion = "class"
	// TestPathExclusion patterns name test files or directories relative to
	// the working directory (pytest --ignore=PATH or --ignore-glob=GLOB).
	TestPathExclusion = "path"
)

// Bounds of TestExclusions: a command argument naming more, or patterns
// outside the conservative charset, adds no exclusion.
const (
	MaxTestExclusions        = 8
	MaxTestExclusionPatterns = 16
	maxTestExclusionArgBytes = 256
	maxTestPatternBytes      = 128
)

// TestExclusions derives the test exclusions of a verification command: its
// arguments, and the words of a "sh -c" or "bash -c" script, that are a
// Maven -Dtest= selection with !PATTERN entries or a pytest --ignore= or
// --ignore-glob= option. Identical arguments count once, in command order.
// It recognizes the selection syntax of these runners only; any other
// command yields none, which keeps every prompt and review unchanged.
func TestExclusions(command []string) []TestExclusion {
	var out []TestExclusion
	seen := map[string]bool{}
	for _, word := range commandWords(command) {
		e, ok := testExclusion(word)
		if !ok || seen[e.Argument] || len(out) == MaxTestExclusions {
			continue
		}
		seen[e.Argument] = true
		out = append(out, e)
	}
	return out
}

// commandWords are the command's arguments, with the script of a shell's -c
// option split into words: whitespace and ;&|() separate words, and single and
// double quotes are removed. This is enough to find the selection arguments
// a reviewed script passes; it is not a shell parser, and a word it splits
// wrongly simply matches no selection syntax.
func commandWords(command []string) []string {
	words := append([]string(nil), command...)
	for i := 0; i+2 < len(command); i++ {
		if shell := path.Base(command[i]); (shell == "sh" || shell == "bash") && command[i+1] == "-c" {
			words = append(words, scriptWords(command[i+2])...)
			break
		}
	}
	return words
}

func scriptWords(script string) []string {
	var words []string
	var word strings.Builder
	var quote rune
	flush := func() {
		if word.Len() > 0 {
			words = append(words, word.String())
			word.Reset()
		}
	}
	for _, r := range script {
		switch {
		case quote != 0 && r == quote:
			quote = 0
		case quote != 0:
			word.WriteRune(r)
		case r == '\'' || r == '"':
			quote = r
		case strings.ContainsRune(" \t\n;&|()", r):
			flush()
		default:
			word.WriteRune(r)
		}
	}
	flush()
	return words
}

func testExclusion(word string) (TestExclusion, bool) {
	if len(word) > maxTestExclusionArgBytes || !safeSelection(word) {
		return TestExclusion{}, false
	}
	var patterns []string
	kind := TestPathExclusion
	switch {
	case strings.HasPrefix(word, "-Dtest="):
		kind = TestClassExclusion
		for _, entry := range strings.Split(strings.TrimPrefix(word, "-Dtest="), ",") {
			if p, ok := strings.CutPrefix(strings.TrimSpace(entry), "!"); ok && p != "" {
				patterns = append(patterns, p)
			}
		}
	case strings.HasPrefix(word, "--ignore="):
		patterns = []string{strings.TrimSuffix(strings.TrimPrefix(word, "--ignore="), "/")}
	case strings.HasPrefix(word, "--ignore-glob="):
		patterns = []string{strings.TrimPrefix(word, "--ignore-glob=")}
	}
	if len(patterns) == 0 || len(patterns) > MaxTestExclusionPatterns {
		return TestExclusion{}, false
	}
	for _, p := range patterns {
		if p == "" || len(p) > maxTestPatternBytes || strings.ContainsAny(p, "!,=") {
			return TestExclusion{}, false
		}
	}
	return TestExclusion{Argument: word, Kind: kind, Patterns: patterns}, true
}

// safeSelection keeps every derived argument and pattern one literal token
// of a conservative charset (no spaces, quotes, angle brackets or
// backslashes), so a prompt can state it verbatim.
func safeSelection(s string) bool {
	return s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_-.*?$/#!,=:+", r))
	}) < 0
}

// ExcludesFile reports whether verification's run, from workingDir (the
// manifest's verification.workingDir, "" for the repository root), skips
// every test in the repository file file because of e. A class pattern
// matches the file's class name (its base name without a .java, .kt, .groovy
// or .scala extension; a pattern's directories and .java or .class suffix are
// ignored); a Class#method pattern excludes single methods, never a whole
// file. A path pattern matches the file's path relative to workingDir: an
// --ignore path matches that path or a directory above it, an --ignore-glob
// matches the path or its base name.
func (e TestExclusion) ExcludesFile(file, workingDir string) bool {
	rel := file
	if workingDir != "" {
		var ok bool
		if rel, ok = strings.CutPrefix(file, strings.TrimSuffix(workingDir, "/")+"/"); !ok {
			return false
		}
	}
	for _, p := range e.Patterns {
		switch {
		case e.Kind == TestClassExclusion:
			ext := path.Ext(rel)
			if strings.Contains(p, "#") || (ext != ".java" && ext != ".kt" && ext != ".groovy" && ext != ".scala") {
				continue
			}
			p = strings.TrimSuffix(strings.TrimSuffix(path.Base(p), ".java"), ".class")
			if ok, _ := path.Match(p, strings.TrimSuffix(path.Base(rel), ext)); ok {
				return true
			}
		case strings.HasPrefix(e.Argument, "--ignore="):
			if rel == p || strings.HasPrefix(rel, p+"/") {
				return true
			}
		default:
			if ok, _ := path.Match(p, rel); ok {
				return true
			}
			if ok, _ := path.Match(p, path.Base(rel)); ok {
				return true
			}
		}
	}
	return false
}

// ExcludedTestFiles returns the files, in their order, whose tests the
// verification command (from workingDir) never runs, by TestExclusions.
func ExcludedTestFiles(command []string, workingDir string, files []string) []string {
	exclusions := TestExclusions(command)
	var out []string
	for _, file := range files {
		for _, e := range exclusions {
			if e.ExcludesFile(file, workingDir) {
				out = append(out, file)
				break
			}
		}
	}
	return out
}
