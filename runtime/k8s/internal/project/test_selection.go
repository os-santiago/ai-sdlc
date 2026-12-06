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
	// TestClassExclusion patterns name test classes (a Maven Surefire
	// -Dtest=!PATTERN entry; Failsafe reads it.test, so a run that reaches
	// the integration-test phase states none), or single test methods as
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
	if setsRunnerOptions(invocations) {
		return nil
	}
	var out []TestExclusion
	seen := map[string]bool{}
	for _, words := range invocations {
		program := invocationProgram(words)
		for _, word := range words {
			e, ok := testExclusion(word)
			if !ok || seen[e.Argument] || len(out) == MaxTestExclusions || !everyRunExcludes(invocations, program, e, word) {
				continue
			}
			seen[e.Argument] = true
			out = append(out, e)
		}
	}
	return out
}

// runnerOptionVariables are environment variables that add options to a
// runner's command line (pytest's PYTEST_ADDOPTS, Maven's MAVEN_ARGS,
// MAVEN_OPTS and MAVEN_CONFIG), so they can override or extend a selection.
var runnerOptionVariables = []string{"PYTEST_ADDOPTS", "MAVEN_ARGS", "MAVEN_OPTS", "MAVEN_CONFIG"}

// setsRunnerOptions reports whether any word of the command or its script
// assigns, appends to or exports a runnerOptionVariables name (NAME=value or
// NAME+=value inline, through env or export, or a bare export NAME).
func setsRunnerOptions(invocations [][]string) bool {
	for _, words := range invocations {
		for _, w := range words {
			name, _, _ := strings.Cut(w, "=")
			if slices.Contains(runnerOptionVariables, strings.TrimSuffix(name, "+")) {
				return true
			}
		}
	}
	return false
}

// VerificationTestExclusions are the test exclusions of a manifest's
// verification (TestExclusions of its command), or none when its env sets a
// runnerOptionVariables name, which could override the selection.
//
// Path exclusions are stated relative to the repository root, so they are
// dropped when verification runs from a workingDir or its script changes
// directory (cd, pushd, popd): the stated path would name another
// directory. Class exclusions do not depend on the directory.
func VerificationTestExclusions(v Verification) []TestExclusion {
	for name := range v.Env {
		if slices.Contains(runnerOptionVariables, name) {
			return nil
		}
	}
	exclusions := TestExclusions(v.Command)
	if v.WorkingDir == "" && !changesDirectory(v.Command) {
		return exclusions
	}
	var out []TestExclusion
	for _, e := range exclusions {
		if e.Kind != TestPathExclusion {
			out = append(out, e)
		}
	}
	return out
}

// changesDirectory reports whether the command's script changes directory.
func changesDirectory(command []string) bool {
	for _, words := range commandInvocations(command) {
		if program := invocationProgram(words); program == "cd" || program == "pushd" || program == "popd" {
			return true
		}
	}
	return false
}

// integrationPhases are Maven lifecycle phases at or past integration-test,
// where Failsafe runs the *IT classes with its own it.test selection.
var integrationPhases = []string{"pre-integration-test", "integration-test", "post-integration-test", "verify", "install", "deploy"}

// reachesFailsafe reports whether a Maven run may run Failsafe: it names a
// phase at or past integration-test or a failsafe goal, and its last skipITs
// property is not true (-DskipITs or -DskipITs=true; Maven keeps a
// property's last value). -DskipTests does not count: since Failsafe 3.6.0
// it no longer skips integration tests.
func reachesFailsafe(words []string) bool {
	reaches, skip := false, false
	for _, w := range words {
		switch {
		case w == "-DskipITs":
			skip = true
		case strings.HasPrefix(w, "-DskipITs="):
			skip = w == "-DskipITs=true"
		case slices.Contains(integrationPhases, w) || strings.Contains(w, "failsafe"):
			reaches = true
		}
	}
	return reaches && !skip
}

// runsKind reports whether a run's program is a runner of kind: Maven for a
// class exclusion, pytest (or python -m pytest) for a path exclusion. A
// selection argument passed to any other program (make, a wrapper, a
// script) states nothing.
func runsKind(words []string, kind string) bool {
	program := invocationProgram(words)
	if slices.Contains(testRunners[kind], program) {
		return true
	}
	if kind != TestPathExclusion || !pythonProgram.MatchString(program) {
		return false
	}
	// Only flag-only interpreter options may precede -m pytest: -c, a
	// script or any other argument selects another mode.
	for i := programIndex(words) + 1; i < len(words); i++ {
		switch w := words[i]; {
		case w == "-m":
			return i+1 < len(words) && words[i+1] == "pytest"
		case !slices.Contains(pythonFlags, w):
			return false
		}
	}
	return false
}

// pythonFlags are Python interpreter options that take no value and do not
// select what runs.
var pythonFlags = []string{"-b", "-bb", "-B", "-d", "-E", "-I", "-O", "-OO", "-P", "-q", "-R", "-s", "-S", "-u", "-v"}

// pythonProgram is a Python interpreter's base name.
var pythonProgram = regexp.MustCompile(`^python(3(\.[0-9]+)?)?$`)

// effectiveIn reports whether the exclusion e, carried by the argument word,
// holds in the run words: the run carries word and has no word the shell
// would expand (which could replace or extend the selection); for a class
// exclusion, word is the run's last -Dtest= (Maven applies the last one) and
// no -D or --define form could set test another way; for a path exclusion,
// no positional argument names a file or directory the exclusion covers
// (pytest runs an explicitly named path).
func effectiveIn(words []string, e TestExclusion, word string) bool {
	if !slices.Contains(words, word) || !runsKind(words, e.Kind) || slices.ContainsFunc(words, func(w string) bool { return strings.HasSuffix(w, unresolvedWord) }) {
		return false
	}
	if e.Kind == TestClassExclusion {
		if reachesFailsafe(words) {
			return false
		}
		last := ""
		for _, w := range words {
			if w == "-D" || strings.HasPrefix(w, "--define") {
				return false
			}
			if strings.HasPrefix(w, "-Dtest=") {
				last = w
			}
		}
		return last == word
	}
	for _, w := range words[1:] {
		if strings.HasPrefix(w, "-") {
			continue
		}
		// A positional path outside the invocation directory (absolute,
		// or leaving it with ..) cannot be compared: drop the exclusion.
		w = path.Clean(w)
		if path.IsAbs(w) || w == ".." || strings.HasPrefix(w, "../") {
			return false
		}
		if e.coversPath(w) {
			return false
		}
	}
	return true
}

// coversPath reports whether a path exclusion covers rel, a clean path
// relative to the invocation directory: an --ignore path covers itself and
// everything under it; an --ignore-glob covers what it matches with pytest's
// fnmatch semantics, anchored at the invocation directory (pytest makes the
// glob absolute against it), where * and ? also match "/", on the path or
// any directory above it.
func (e TestExclusion) coversPath(rel string) bool {
	for _, p := range e.Patterns {
		if strings.HasPrefix(e.Argument, "--ignore=") {
			p = path.Clean(p)
			if rel == p || strings.HasPrefix(rel, p+"/") {
				return true
			}
		} else if fnmatch(path.Clean(p), rel) {
			return true
		} else {
			// pytest does not descend into a directory the glob matches.
			for dir := path.Dir(rel); dir != "." && dir != "/"; dir = path.Dir(dir) {
				if fnmatch(path.Clean(p), dir) {
					return true
				}
			}
		}
	}
	return false
}

// fnmatch is Python's fnmatch.fnmatch on a POSIX path for the charset
// safeSelection admits: * matches any run of characters, "/" included, and
// ? any one character; every other character is literal.
func fnmatch(pattern, name string) bool {
	var re strings.Builder
	re.WriteString("^")
	for _, r := range pattern {
		switch r {
		case '*':
			re.WriteString(".*")
		case '?':
			re.WriteString(".")
		default:
			re.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	re.WriteString("$")
	matched, err := regexp.MatchString(re.String(), name)
	return err == nil && matched
}

// testRunners are the program base names that run the tests an exclusion of
// a kind names: Maven for a class exclusion, pytest for a path exclusion.
var testRunners = map[string][]string{
	TestClassExclusion: {"mvn", "mvnw", "mvnDebug"},
	TestPathExclusion:  {"pytest", "py.test"},
}

// everyRunExcludes reports whether e, carried by the argument word in a run
// of program, holds (effectiveIn) in every invocation that may run its tests
// (runsSameTests).
func everyRunExcludes(invocations [][]string, program string, e TestExclusion, word string) bool {
	for _, words := range invocations {
		if runsSameTests(words, program) && !effectiveIn(words, e, word) {
			return false
		}
	}
	return true
}

// runsSameTests reports whether an invocation may run the tests of an
// exclusion carried by a run of program. It fails closed: every invocation
// counts except one whose program differs from program and is an explicit
// non-runner: a program word without "/" in nonRunners (echo, cd, [, exit
// and similar shell builtins and text utilities), or a sed that cannot run a
// command (safeSed). So python -m unittest, tox, make, ./gradlew, ./build.sh,
// ./test, bin/echo, java -jar, an alias, a wrapper (env, timeout, xargs), an
// expansion ("$runner") or sed with an e command all count, and an exclusion they do not carry is dropped. A
// false match only drops an exclusion, never states one.
func runsSameTests(words []string, program string) bool {
	if invocationProgram(words) == program {
		return true
	}
	i := programIndex(words)
	if i < 0 {
		return false // assignments only: no program runs
	}
	own := words[i]
	switch {
	case strings.Contains(own, "/"):
		// ./test, script/test or bin/echo is the repository's or a
		// path's program, never the shell's builtin or utility.
		return true
	case own == "sed":
		return !safeSed(words[i+1:])
	}
	return !slices.Contains(nonRunners, own)
}

// safeSed reports whether a sed invocation's arguments cannot run a command
// (GNU sed's e command and s///e flag execute text). It is a strict
// allowlist of GNU sed's argument syntax that fails closed on everything
// else, including getopt's abbreviated long options and its reordering:
//
//   - before a literal "--", every word is an option or a literal operand:
//     an expanded word there could become an option, so it refuses;
//   - no option may follow the first operand (with POSIXLY_CORRECT, sed
//     takes it as a file);
//   - the only options are the exact flags -n -s -z -E -r -u -b, "-e WORD",
//     "--expression=WORD" (full spelling) and "--sandbox" (allowed as a
//     harmless flag); anything else (-i, -f, -l N, --expr=, a cluster such as -ne)
//     refuses;
//   - the script is every -e or --expression word, or else the first
//     operand; each must be a literal without the letter e (--sandbox never
//     relaxes this: sed compiles each -e script when getopt reaches it, so
//     --sandbox protects only the scripts after it);
//   - every other operand is a file: before "--" it must be a literal
//     without a glob or brace character ({ } * ? [) and not start with "-";
//     after "--" any word, an expansion such as "$f" included, is a file.
//
// The script reading (scriptCommands) already makes a word with an unquoted
// glob or brace expansion an expanded one.
func safeSed(args []string) bool {
	var scripts []string
	expression, ended := false, false
	var files []string
	for i := 0; i < len(args); i++ {
		w := args[i]
		switch {
		case ended:
			files = append(files, "")
		case w == "--":
			ended = true
		case strings.HasSuffix(w, unresolvedWord):
			return false
		case strings.HasPrefix(w, "-") && len(files) > 0:
			// With POSIXLY_CORRECT, sed stops parsing options at the
			// first operand, so a later option word may be a file.
			return false
		case w == "--sandbox":
		case slices.Contains([]string{"-n", "-s", "-z", "-E", "-r", "-u", "-b"}, w):
		case w == "-e":
			if i+1 >= len(args) || strings.HasSuffix(args[i+1], unresolvedWord) {
				return false
			}
			scripts, expression = append(scripts, args[i+1]), true
			i++
		case strings.HasPrefix(w, "--expression="):
			scripts, expression = append(scripts, strings.TrimPrefix(w, "--expression=")), true
		case strings.HasPrefix(w, "-"):
			return false
		default:
			files = append(files, w)
		}
	}
	if !expression {
		// The first operand is the script, and it must come before "--"
		// as a literal word.
		if len(files) == 0 || files[0] == "" {
			return false
		}
		scripts, files = []string{files[0]}, files[1:]
	}
	for _, f := range files {
		if strings.ContainsAny(f, "{}*?[") {
			return false
		}
	}
	if len(scripts) == 0 {
		return false
	}
	for _, sc := range scripts {
		if strings.ContainsAny(sc, "eE") {
			return false
		}
	}
	return true
}

// nonRunners are shell builtins, keywords and text utilities that never run
// tests or other programs, matched only for a program word without "/"
// (sed is checked separately: safeSed). An assignment-only command ("v=$?")
// runs no program. export is listed: an export of a runnerOptionVariables name drops
// every exclusion (setsRunnerOptions) before this list is consulted.
var nonRunners = []string{"", "[", "test", "exit", "return", "echo", "printf", "true", "false", ":", "cat", "grep", "head", "tail", "tee", "touch", "mkdir", "rm", "cp", "mv", "ls", "cd", "pushd", "popd", "pwd", "wait", "set", "shift", "export", "unset", "for", "in", "done", "fi", "esac", "}"}

// shellKeywords may precede a command's program.
var shellKeywords = []string{"do", "then", "else", "elif", "{", "!", "if", "while", "until"}

// invocationProgram is an invocation's first word that is not a NAME=value
// assignment or a shell keyword (programIndex): its base name, or
// unresolvedWord when the shell would expand it.
func invocationProgram(words []string) string {
	i := programIndex(words)
	if i < 0 {
		return ""
	}
	if words[i] == unresolvedWord {
		return unresolvedWord
	}
	return path.Base(words[i])
}

// programIndex is the index of an invocation's program word, or -1.
func programIndex(words []string) int {
	for i, w := range words {
		if name, _, ok := strings.Cut(w, "="); ok && shellName.MatchString(strings.TrimSuffix(name, "+")) {
			continue // a shell assignment (NAME=value or NAME+=value)
		}
		if slices.Contains(shellKeywords, w) {
			continue
		}
		return i
	}
	return -1
}

// commandInvocations are the command's runs: the command itself, or, for a
// shell's -c option, the script's commands (scriptCommands), plus one
// unknown run when the script has a command substitution.
func commandInvocations(command []string) [][]string {
	for i := 0; i+2 < len(command); i++ {
		if shell := path.Base(command[i]); (shell == "sh" || shell == "bash") && command[i+1] == "-c" {
			commands := scriptCommands(command[i+2])
			if strings.Contains(command[i+2], "$(") || strings.ContainsRune(command[i+2], '`') {
				// A command substitution runs commands this reading does
				// not split out: count it as an unknown run, which drops
				// every exclusion.
				commands = append(commands, []string{unresolvedWord})
			}
			return commands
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
// quotes (an expansion or escape), or with an unquoted glob character
// (* ? [, except the words [ ] [[ ]]) or an unquoted { and }, becomes
// unresolvedWord. This is enough to
// find the selection arguments a reviewed script passes; it is not a shell
// parser, and a word it splits wrongly simply matches no selection syntax.
func scriptCommands(script string) [][]string {
	var commands [][]string
	var words []string
	var word strings.Builder
	var quote rune
	started, unresolved, comment, escaped := false, false, false, false
	glob, open, closed := false, false, false
	flushWord := func() {
		if started && (glob || open && closed) && !slices.Contains([]string{"[", "]", "[[", "]]"}, word.String()) {
			// An unquoted glob or brace expansion: the shell may turn
			// the word into other words (sed 1d *, {-f,x.txt}).
			unresolved = true
		}
		glob, open, closed = false, false, false
		if started {
			if unresolved {
				// An assignment keeps its name, so it is still skipped as
				// one (v=$? is no program).
				if name, _, ok := strings.Cut(word.String(), "="); ok && shellName.MatchString(strings.TrimSuffix(name, "+")) {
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
			glob = glob || strings.ContainsRune("*?[", r)
			open = open || r == '{'
			closed = closed || r == '}'
			word.WriteRune(r)
			started = true
		}
	}
	flushCommand()
	return commands
}

// ParseTestExclusion parses one selection argument as TestExclusions does,
// without the command context that decides whether it holds: an assignment
// carries arguments TestExclusions derived, and its reader needs only their
// kind and patterns.
func ParseTestExclusion(word string) (TestExclusion, bool) { return testExclusion(word) }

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
// directories too. A path pattern matches the file's path relative to
// workingDir (coversPath): an --ignore path matches that path or a directory
// above it, an --ignore-glob matches with pytest's fnmatch semantics anchored
// at workingDir.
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
		default:
			if e.coversPath(rel) {
				return true
			}
		}
	}
	return false
}

// ExcludedTestFiles returns the files, in their order, whose tests the
// manifest's verification (its command from its workingDir) never runs, by
// VerificationTestExclusions.
//
// A script that changes directory (cd, pushd, popd) runs its commands from
// a directory this reading does not track, so it matches no file: the
// exclusions are still stated, but no changed file is named.
func ExcludedTestFiles(v Verification, files []string) []string {
	exclusions := VerificationTestExclusions(v)
	if changesDirectory(v.Command) {
		return nil
	}
	workingDir := v.WorkingDir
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
