package project

import (
	"path"
	"regexp"
	"slices"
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
// --ignore-glob= option. A script's commands count separately: an exclusion
// holds only when every command of the script that may run the same tests
// carries the same argument, so a later run of the excluded tests (pytest
// --ignore=it; env pytest it) states no exclusion (runsSameTests). Identical
// arguments count once, in command order. It recognizes the selection syntax
// of these runners only; any other command yields none, which keeps every
// prompt and review unchanged.
func TestExclusions(command []string) []TestExclusion {
	invocations := commandInvocations(command)
	var out []TestExclusion
	seen := map[string]bool{}
	for _, words := range invocations {
		program := invocationProgram(words)
		for _, word := range words {
			e, ok := testExclusion(word)
			if !ok || seen[e.Argument] || len(out) == MaxTestExclusions || !everyRunExcludes(invocations, program, e.Kind, word) {
				continue
			}
			seen[e.Argument] = true
			out = append(out, e)
		}
	}
	return out
}

// testRunners are the program base names that run the tests an exclusion of
// a kind names: Maven for a class exclusion, pytest for a path exclusion.
var testRunners = map[string][]string{
	TestClassExclusion: {"mvn", "mvnw", "mvnDebug"},
	TestPathExclusion:  {"pytest", "py.test"},
}

// everyRunExcludes reports whether every invocation that may run the tests
// of an exclusion of kind (runsSameTests) carries the argument word.
func everyRunExcludes(invocations [][]string, program, kind, word string) bool {
	for _, words := range invocations {
		if runsSameTests(words, program, kind) && !slices.Contains(words, word) {
			return false
		}
	}
	return true
}

// runsSameTests reports whether an invocation may run the tests of an
// exclusion of kind carried by a run of program: its own program is that
// program or unknown (an expansion such as "$runner"), any of its words names
// program or a runner of kind (so env pytest and python3 -m pytest count), or
// it is a wrapper (env, exec, xargs, eval, a shell...) with any word the
// shell would expand. A false match only drops an exclusion, never states
// one.
func runsSameTests(words []string, program, kind string) bool {
	own := invocationProgram(words)
	if own == program || own == unresolvedWord {
		return true
	}
	wrapper := slices.Contains(runWrappers, own)
	for _, w := range words {
		base := path.Base(w)
		if base == program || slices.Contains(testRunners[kind], base) || (wrapper && strings.HasSuffix(w, unresolvedWord)) {
			return true
		}
	}
	return false
}

// runWrappers run another program named by their arguments.
var runWrappers = []string{"env", "exec", "command", "builtin", "time", "timeout", "nice", "nohup", "stdbuf", "xargs", "sudo", "eval", "source", ".", "sh", "bash", "dash", "zsh", "ksh"}

// shellKeywords may precede a command's program.
var shellKeywords = []string{"do", "then", "else", "elif", "{", "!", "if", "while", "until"}

// invocationProgram is an invocation's first word that is not a NAME=value
// assignment or a shell keyword: its base name, or unresolvedWord when the
// shell would expand it.
func invocationProgram(words []string) string {
	for _, w := range words {
		if name, _, ok := strings.Cut(w, "="); ok && name != "" && !strings.HasPrefix(name, "-") && name != unresolvedWord {
			continue
		}
		if slices.Contains(shellKeywords, w) {
			continue
		}
		if w == unresolvedWord {
			return w
		}
		return path.Base(w)
	}
	return ""
}

// commandInvocations are the command's runs: the command itself, or, for a
// shell's -c option, the script's commands (scriptCommands).
func commandInvocations(command []string) [][]string {
	for i := 0; i+2 < len(command); i++ {
		if shell := path.Base(command[i]); (shell == "sh" || shell == "bash") && command[i+1] == "-c" {
			return scriptCommands(command[i+2])
		}
	}
	return [][]string{command}
}

// unresolvedWord replaces a script word whose value the shell would expand
// or unescape: it fails safeSelection, so it is never stated as literal.
const unresolvedWord = "\\unresolved"

// shellName is a shell variable name.
var shellName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// scriptCommands splits a script into commands of words: newlines and ;&|()
// separate commands, whitespace separates words, single and double quotes
// are removed, an unquoted backslash keeps the next character in the word,
// and an unquoted # that starts a word starts a comment up to the end of the
// line. A word with a $, backquote or backslash outside single
// quotes (an expansion or escape) becomes unresolvedWord. This is enough to
// find the selection arguments a reviewed script passes; it is not a shell
// parser, and a word it splits wrongly simply matches no selection syntax.
func scriptCommands(script string) [][]string {
	var commands [][]string
	var words []string
	var word strings.Builder
	var quote rune
	started, unresolved, comment, escaped := false, false, false, false
	flushWord := func() {
		if started {
			if unresolved {
				// An assignment keeps its name, so it is still skipped as
				// one (v=$? is no program).
				if name, _, ok := strings.Cut(word.String(), "="); ok && shellName.MatchString(name) {
					words = append(words, name+"="+unresolvedWord)
				} else {
					words = append(words, unresolvedWord)
				}
			} else {
				words = append(words, word.String())
			}
		}
		word.Reset()
		started, unresolved = false, false
	}
	flushCommand := func() {
		flushWord()
		if len(words) > 0 {
			commands = append(commands, words)
		}
		words = nil
	}
	for _, r := range script {
		switch {
		case escaped:
			// The escaped character belongs to the word, whatever it is.
			escaped = false
			word.WriteRune(r)
		case comment:
			if r == '\n' {
				comment = false
				flushCommand()
			}
		case quote == '"' && r == '\\':
			// Inside double quotes a backslash escapes the next character
			// (a quote, for example), which stays in the word.
			escaped, unresolved = true, true
		case quote != 0 && r == quote:
			quote = 0
		case quote != 0:
			if quote == '"' && strings.ContainsRune("$`\\", r) {
				unresolved = true
			}
			word.WriteRune(r)
		case r == '\'' || r == '"':
			quote, started = r, true
		case r == '\\' && quote == 0:
			escaped, unresolved, started = true, true, true
		case r == '#' && !started:
			comment = true
		case r == ' ' || r == '\t':
			flushWord()
		case strings.ContainsRune("\n;&|()", r):
			flushCommand()
		default:
			if strings.ContainsRune("$`\\", r) {
				unresolved = true
			}
			word.WriteRune(r)
			started = true
		}
	}
	flushCommand()
	return commands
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
// file; a qualified pattern (com.example.FooIT) matches the class's package
// directories too. A path pattern matches the file's path relative to workingDir: an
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
			// A qualified name (com.example.FooIT) names the class's
			// package directories: match it against as many trailing path
			// elements.
			qualified := strings.Split(p, ".")
			elements := strings.Split(strings.TrimSuffix(rel, ext), "/")
			if len(qualified) > len(elements) {
				continue
			}
			if ok, _ := path.Match(strings.Join(qualified, "/"), strings.Join(elements[len(elements)-len(qualified):], "/")); ok {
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
