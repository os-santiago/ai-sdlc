package project

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
)

// Dependencies declares a read-only dependency cache for the offline
// verifier. Tests never get a network. A trusted dependency task (the
// maven-dependencies Tekton Task, run only on the base revision with the
// dependency proxy as its sole reachable host) fills a cache volume, which an
// operator seals into the verifier namespace; every verification pod then
// mounts it read-only at CachePath. The section is optional and omitted when
// absent, so manifests without it keep their canonical form, digest and
// verifier settings.
//
// The cache is keyed by DependencyKey: the image, this section and the
// contents of the files KeyGlobs match in the base tree. A candidate that
// changes one of those files is refused as a harness change, so the code
// that ran with network access was always reviewed base code.
type Dependencies struct {
	// CachePath is where the sealed cache is mounted read-only (for Maven
	// 3.9 the tests use -Dmaven.repo.local.tail=CachePath with a writable
	// local repository under /tmp).
	CachePath string `json:"cachePath"`
	// KeyGlobs match the files that define the dependency set (for Maven:
	// every pom.xml, .mvn/** and the wrapper scripts; for npm: package.json,
	// package-lock.json and .npmrc). They are part of the test harness: a
	// candidate that changes one is refused.
	KeyGlobs []string `json:"keyGlobs"`
	// OverlayPath, optional, is where the candidate run mounts a sealed
	// per-candidate dependency overlay read-only (for Maven 3.9 the tests
	// use -Dmaven.repo.local.tail=CachePath,OverlayPath). A trusted
	// resolution stage, which never runs candidate code, fills it with the
	// releases a dependency version update needs (DependencyOverlayKey).
	// Without a sealed overlay for the candidate, and on the baseline and
	// cross runs, an empty read-only directory is mounted there, so a
	// version missing from the base cache fails offline. Omitted when
	// empty, so manifests without it keep their canonical form and digest.
	OverlayPath string `json:"overlayPath,omitempty"`
}

// Bounds of Dependencies.
const (
	MaxDependencyKeyGlobs            = 32
	DependencyKeyVersion             = "ai-sdlc.dependencies/v1"
	dependencyClaimPrefix            = "deps-"
	maxDependencyCachePathComponents = 16
)

var (
	dependencyClaim = regexp.MustCompile(`^deps-[a-f0-9]{64}$`)
	digestHex       = regexp.MustCompile(`^[a-f0-9]{64}$`)
	// dependencyExcluded are directories the cache may not be mounted at or
	// under: a toolchain root's exclusions (the run's writable volumes,
	// settings, identity, kernel and device filesystems) and the system
	// directories that hold the toolchain's programs, which a mount would
	// hide.
	dependencyExcluded = append(append([]string{}, toolchainExcluded...), "/usr/bin", "/bin", "/sbin", "/usr/sbin", "/lib", "/lib64", "/usr/lib")
)

// ErrReactorSelection refuses a manifest with verification.dependencies whose
// command runs Maven with a reactor selection (-pl/--projects). The
// maven-dependencies Task fills the cache per module, from the module
// directory, so the cache holds only what that module's build resolves. A
// selection makes Maven read the model of every module in the reactor,
// including the import BOMs of modules it never builds; offline, those are
// missing and every run (the baseline too) fails before any test.
var ErrReactorSelection = fmt.Errorf("%w: verification.command or an analysis command selects Maven reactor projects (-pl/--projects or -rf/--resume-from, with one or two dashes), "+
	"but the dependencies cache is filled per module, so offline Maven cannot read the other modules' import BOMs; "+
	"run Maven on each module's POM instead, for example \"mvn -o -f <module>/pom.xml test\", or sh -c with one such command per module",
	ErrManifest)

// mavenPrograms are the Maven launchers a command may name, by base name.
var mavenPrograms = map[string]bool{"mvn": true, "mvnw": true, "mvnd": true, "mvn.cmd": true, "mvnw.cmd": true}

// reactorSelectionError names the option that made a manifest refused by its
// fixed name (-pl, --projects, -rf or --resume-from), never by the word
// itself: an attached value (--projects=<value>) is manifest content, which
// may carry a secret, and the installer prints the refusal (issue #1839).
func reactorSelectionError(word string) error {
	return fmt.Errorf("%w (found %q)", ErrReactorSelection, selectionOption(word))
}

// selectionOption is the fixed name of a reactor selection word
// (reactorSelection): its dashes and option name without any =value.
func selectionOption(word string) string {
	dashes := "-"
	if strings.HasPrefix(word, "--") {
		dashes = "--"
	}
	name, _, _ := strings.Cut(strings.TrimLeft(word, "-"), "=")
	switch name {
	case "pl", "projects", "rf", "resume-from":
		return dashes + name
	}
	return "a reactor selection option"
}

// unreadableCommand names, by a fixed kind, a program the check cannot read.
// With a dependency cache the check fails closed on it: the program might be
// Maven, or be given a selection. It is an ErrReactorSelection (so callers
// pass it through), but its message does not claim a selection was found.
// The word itself is never named: it is manifest content (issue #1839).
type unreadableCommand struct{ kind string }

func (e unreadableCommand) Error() string {
	return fmt.Sprintf("%v: verification.command or an analysis command runs a program the Maven reactor-selection check cannot read "+
		"(found %s; the check cannot read a shell expansion, a command substitution, env -S, xargs or shells nested more than %d deep), "+
		"and with verification.dependencies a program that might run Maven with -pl/--projects or -rf/--resume-from is refused; "+
		"name the program literally, with its arguments as separate words", ErrManifest, e.kind, maxShellDepth)
}

func (e unreadableCommand) Unwrap() error { return ErrReactorSelection }

func unreadableCommandError(word string) error { return unreadableCommand{unreadableKind(word)} }

// unreadableKind classifies an unreadable word into a fixed description. Only
// a program name from the reviewed argumentInjectors or shellPrograms sets is
// named literally.
func unreadableKind(word string) string {
	base := path.Base(word)
	switch {
	case strings.Contains(word, "$(") || strings.Contains(word, "`"):
		return "a command substitution"
	case strings.Contains(word, "$"):
		return "a shell expansion"
	case argumentInjectors[base]:
		return "a program that adds arguments (" + base + ")"
	case shellPrograms[base] || base == "eval":
		return fmt.Sprintf("shells nested more than %d deep (%s)", maxShellDepth, base)
	case strings.HasPrefix(word, "-"):
		return "an env -S (--split-string) option"
	}
	return "an unreadable word"
}

// selectsReactorProjects returns the first reactor selection the verification
// or analysis commands give Maven, or "": an option among the words after a
// Maven launcher, up to the next shell separator (in an argv, a sh -c or eval
// script, also nested); a MAVEN_ARGS=... (or +=) assignment word in any
// command (env MAVEN_ARGS=-pl a mvn ..., export MAVEN_ARGS=...); or the
// manifest's MAVEN_ARGS, which Maven 3.9 prepends to its arguments. The last
// two count only when a command runs Maven. .mvn/maven.config, a dependency
// key file, is checked by the cache installer, which reads the base revision.
//
// unreadable is set instead when a command's program cannot be read (see
// commandProgram): the check then refuses rather than guesses.
//
// Known false negatives: a selection reached through a script or program the
// command calls (a wrapper script, make, find -exec, parallel, sudo, su -c,
// busybox sh, source, an alias or function), a script a shell reads from
// stdin (printf ... | sh, sh <<<..., a here-document), a selection in a
// variable used as an argument (mvn $OPTS, ${IFS} tricks) and a module-local
// .mvn/maven.config are not seen. The check catches the mismatch in the forms
// manifests use; it is not a shell interpreter.
func selectsReactorProjects(v Verification) (option, unreadable string) {
	argvs := [][]string{v.Command}
	if v.Analysis != nil {
		argvs = append(argvs, v.Analysis.Commands...)
	}
	var commands [][]string
	for _, argv := range argvs {
		split, bad := argvCommands(argv, 0)
		if bad != "" {
			return "", bad
		}
		commands = append(commands, split...)
	}
	maven := false
	for _, words := range commands {
		launcher, _, bad := commandProgram(words)
		if bad != "" {
			return "", bad
		}
		if launcher < 0 || !mavenPrograms[path.Base(words[launcher])] {
			continue
		}
		maven = true
		if option := firstSelection(words[launcher+1:]); option != "" {
			return option, ""
		}
	}
	if !maven {
		return "", ""
	}
	for _, words := range commands {
		for _, word := range words {
			if value, ok := mavenArgsAssignment(word); ok {
				if option := firstSelection(strings.Fields(value)); option != "" {
					return option, ""
				}
			}
		}
	}
	return firstSelection(strings.Fields(v.Env["MAVEN_ARGS"])), ""
}

// mavenArgsAssignment returns the value a MAVEN_ARGS=value or
// MAVEN_ARGS+=value word assigns.
func mavenArgsAssignment(word string) (string, bool) {
	if value, ok := strings.CutPrefix(word, "MAVEN_ARGS="); ok {
		return value, true
	}
	return strings.CutPrefix(word, "MAVEN_ARGS+=")
}

// Programs that only start the command after them, with the short options
// of each that take a value, and its long options (GNU getopt_long accepts a
// unique prefix of one); and the shell's reserved words that may start a
// command before its program (if mvn ...; then mvn ...; fi, { mvn ...; },
// ! mvn ..., while/until, for ...; do mvn ...; done).
type wrapperSpec struct {
	shortValued string
	// long maps each long option to its kind: optionFlag, optionValued, or
	// optionSplit (env --split-string, which splits a string into the
	// program and its arguments itself, as -S does).
	long map[string]byte
}

const (
	optionFlag   = 'f'
	optionValued = 'v'
	optionSplit  = 's'
)

var (
	shellPrograms   = map[string]bool{"sh": true, "bash": true, "dash": true, "ash": true, "ksh": true, "zsh": true}
	commandWrappers = map[string]wrapperSpec{
		"env": {"uCa", map[string]byte{"argv0": optionValued, "ignore-environment": optionFlag, "null": optionFlag, "unset": optionValued, "chdir": optionValued,
			"split-string": optionSplit, "block-signal": optionFlag, "default-signal": optionFlag, "ignore-signal": optionFlag,
			"list-signal-handling": optionFlag, "debug": optionFlag, "help": optionFlag, "version": optionFlag}},
		"exec":    {"a", nil},
		"command": {"", nil},
		"time": {"fo", map[string]byte{"format": optionValued, "portability": optionFlag, "output": optionValued, "append": optionFlag,
			"verbose": optionFlag, "quiet": optionFlag, "help": optionFlag, "version": optionFlag}},
		"nice":  {"n", map[string]byte{"adjustment": optionValued, "help": optionFlag, "version": optionFlag}},
		"nohup": {"", map[string]byte{"help": optionFlag, "version": optionFlag}},
		"timeout": {"sk", map[string]byte{"foreground": optionFlag, "kill-after": optionValued, "preserve-status": optionFlag,
			"signal": optionValued, "verbose": optionFlag, "help": optionFlag, "version": optionFlag}},
		"stdbuf": {"ioe", map[string]byte{"input": optionValued, "output": optionValued, "error": optionValued, "help": optionFlag, "version": optionFlag}},
	}
	// Programs that add arguments the check cannot read: xargs appends its
	// input to the command, or substitutes it (-I) anywhere, the program
	// included.
	argumentInjectors = map[string]bool{"xargs": true}
	// The shell's own long invocation options that take a value.
	shellLongValued = map[string]bool{"--rcfile": true, "--init-file": true}
	shellReserved   = map[string]bool{"!": true, "{": true, "}": true, "if": true, "then": true, "elif": true, "else": true, "fi": true,
		"do": true, "done": true, "while": true, "until": true}
	assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\+?=`)
	// A redirection operator with an optional file descriptor, and its
	// target when attached (2>&1, >log, &>/dev/null, <<<x, >|f). >| comes
	// first, or > would take | as its target.
	redirection = regexp.MustCompile(`^[0-9]*(>\||&>>?|>>?&?|<<<|<<-?|<>|<&?)(.*)$`)
)

// wrapperOption reads one option word of a wrapper: whether the next word is
// its value, and whether it is env's -S/--split-string. A short cluster
// (-iu X, -uSHELL, -n10) is read letter by letter, as getopt does: a letter
// that takes a value takes the rest of the word, or the next word when it
// is the last letter. A long option is matched exactly or by a unique
// prefix, as getopt_long does (env --spl is --split-string); one with an
// attached =value takes no next word.
func wrapperOption(wrapper, word string) (valued, split bool) {
	spec := commandWrappers[wrapper]
	if name, ok := strings.CutPrefix(word, "--"); ok {
		name, _, attached := strings.Cut(name, "=")
		kind := longOption(spec.long, name)
		if kind == optionSplit {
			return false, true
		}
		return kind == optionValued && !attached, false
	}
	for i := 1; i < len(word); i++ {
		letter := word[i]
		if wrapper == "env" && letter == 'S' {
			return false, true
		}
		if strings.IndexByte(spec.shortValued, letter) >= 0 {
			return i == len(word)-1, false
		}
	}
	return false, false
}

// longOption returns the kind of the long option name names, exactly or by a
// unique prefix, or 0.
func longOption(options map[string]byte, name string) byte {
	if kind, ok := options[name]; ok || name == "" {
		return kind
	}
	var kind byte
	matches := 0
	for option, k := range options {
		if strings.HasPrefix(option, name) {
			kind, matches = k, matches+1
		}
	}
	if matches != 1 {
		return 0
	}
	return kind
}

// maxShellDepth bounds nested shell and eval scripts. A deeper one is
// unreadable.
const maxShellDepth = 4

// commandProgram returns the index of the program a command runs, or -1, and
// the assignments before it. The program is the command's first word after
// NAME=value assignments, redirections (>log, 2>&1, or > and its target),
// the reserved words that may start a command, and the wrappers (env, exec, command, time, nice, nohup, timeout and stdbuf)
// with their options (and a "--" that ends them), the values of the options
// that take one (wrapperOption) and timeout's duration. So a Maven name that
// is only an argument (printf '%s' mvn -pl) does not count.
//
// unreadable is set instead, to the word, when the program is a shell
// expansion (it contains $ or a backquote: "$MVN" test), env -S splits it
// from a string, or xargs adds arguments from its input: the check cannot
// tell whether that program is Maven or what it is given.
func commandProgram(words []string) (int, []string, string) {
	var prefix []string
	wrapper, valued := "", false
	for i, word := range words {
		switch {
		case valued:
			valued = false
		case assignment.MatchString(word):
			prefix = append(prefix, word)
		case redirection.MatchString(word):
			// A redirection before the program (>log mvn ..., 2>&1 mvn ...);
			// without an attached target, the next word is the target.
			valued = redirection.FindStringSubmatch(word)[2] == ""
		case wrapper == "" && len(prefix) == 0 && shellReserved[word]:
		case wrapper != "" && strings.HasPrefix(word, "-"):
			var split bool
			if valued, split = wrapperOption(wrapper, word); split {
				return -1, nil, word
			}
		case wrapper == "timeout":
			wrapper = "timeout-duration"
		case hasWrapper(path.Base(word)):
			wrapper = path.Base(word)
		case strings.ContainsAny(word, "$`") || argumentInjectors[path.Base(word)]:
			return -1, nil, word
		default:
			return i, prefix, ""
		}
	}
	return -1, nil, ""
}

// shellScript returns the index of the script a shell's -c runs, reading the
// shell's invocation options as it does: short clusters (-euo pipefail, -ec,
// -c -e), where each o or O takes the next word, and long options, up to
// "--", "-" or the first other word. That word is the script when a cluster
// held c, and otherwise a script file (whose arguments are its own): ok is
// false then, or without such a word.
func shellScript(argv []string, program int) (int, bool) {
	c := false
	for i := program + 1; i < len(argv); i++ {
		word := argv[i]
		switch {
		case word == "--" || word == "-":
			return i + 1, c && i+1 < len(argv)
		case strings.HasPrefix(word, "--"):
			if shellLongValued[word] {
				i++
			}
		case len(word) > 1 && (word[0] == '-' || word[0] == '+'):
			for _, letter := range word[1:] {
				switch letter {
				case 'c':
					c = c || word[0] == '-'
				case 'o', 'O':
					i++
				}
			}
		default:
			return i, c
		}
	}
	return 0, false
}

func hasWrapper(name string) bool {
	_, ok := commandWrappers[name]
	return ok
}

// argvCommands splits an argv into the commands it runs, at most
// maxShellDepth scripts deep. Its words are taken as they are, except the
// script a shell runs (sh -c '<script>', also with combined flags such as
// -ec, and after a "--"; -c counts only among the shell's own invocation
// options, not after a script file) or eval runs (its arguments joined by spaces):
// shellCommands splits it, and each of its commands is split again, so a
// nested sh -c or eval is read too. A shell's arguments after the script
// start another command. unreadable names the first program that cannot be
// read (commandProgram, or a script nested too deep).
func argvCommands(argv []string, depth int) (commands [][]string, unreadable string) {
	program, _, bad := commandProgram(argv)
	if bad != "" {
		return nil, bad
	}
	if program < 0 {
		return [][]string{argv}, ""
	}
	var own, rest []string
	script := ""
	switch name := path.Base(argv[program]); {
	case shellPrograms[name]:
		at, ok := shellScript(argv, program)
		if !ok {
			return [][]string{argv}, ""
		}
		own, script, rest = argv[:at], argv[at], argv[at+1:]
	case name == "eval":
		own, script = argv[:program+1], strings.Join(argv[program+1:], " ")
	default:
		return [][]string{argv}, ""
	}
	if depth == maxShellDepth {
		return nil, argv[program]
	}
	commands = [][]string{own}
	for _, words := range shellCommands(script) {
		split, bad := argvCommands(words, depth+1)
		if bad != "" {
			return nil, bad
		}
		commands = append(commands, split...)
	}
	if len(rest) > 0 {
		split, bad := argvCommands(rest, depth)
		if bad != "" {
			return nil, bad
		}
		commands = append(commands, split...)
	}
	return commands, ""
}

// shellCommands splits a shell script into its commands' words, as the shell
// does for these purposes: unquoted whitespace separates words, unquoted
// operators (; & | ( ), a backquote and newline) end a command, but the & or
// | of a redirection (2>&1, &>f, >|f) stays in its word, a # that starts a
// word starts a comment to the end of the line, single quotes keep everything,
// double quotes keep everything but a backslash escape, and a backslash
// outside single quotes escapes the next character. Quotes are removed and
// adjacent parts concatenate (--pro'jects'=a is --projects=a). A command
// substitution ($( or a backquote, outside single quotes) or an unquoted
// $'...' or $"..." adds a last command, ["$("], ["`"], ["$'"] or ["$\""],
// that commandProgram reports unreadable.
func shellCommands(script string) [][]string {
	var commands [][]string
	var current []string
	var word strings.Builder
	inWord := false
	endWord := func() {
		if inWord {
			current = append(current, word.String())
			word.Reset()
			inWord = false
		}
	}
	endCommand := func() {
		endWord()
		if len(current) > 0 {
			commands, current = append(commands, current), nil
		}
	}
	quote := byte(0)
	substitution := "" // the first $( or backquote outside single quotes
	substitute := func(i int) {
		if substitution != "" {
			return
		}
		if script[i] == '`' {
			substitution = "`"
		} else if script[i] == '$' && i+1 < len(script) && script[i+1] == '(' {
			substitution = "$("
		}
	}
	// redirected reports whether c continues a redirection operator of the
	// current unquoted word: the & or | of 2>&1, >&2, <&0 and >|f, or the &
	// that starts &>f.
	redirected := func(i int) bool {
		previous := byte(0)
		if inWord && i > 0 {
			previous = script[i-1]
		}
		switch script[i] {
		case '&':
			return previous == '>' || previous == '<' || (i+1 < len(script) && script[i+1] == '>')
		case '|':
			return previous == '>'
		}
		return false
	}
	for i := 0; i < len(script); i++ {
		c := script[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			} else {
				word.WriteByte(c)
			}
		case quote == '"':
			switch {
			case c == '"':
				quote = 0
			case c == '\\' && i+1 < len(script):
				i++
				word.WriteByte(script[i])
			default:
				substitute(i)
				word.WriteByte(c)
			}
		case c == '\'' || c == '"':
			quote, inWord = c, true
		case c == '\\':
			if i+1 < len(script) {
				i++
				if script[i] != '\n' {
					word.WriteByte(script[i])
					inWord = true
				}
			}
		case c == ' ' || c == '\t':
			endWord()
		case c == '#' && !inWord:
			// A comment runs to the end of the line.
			for i+1 < len(script) && script[i+1] != '\n' {
				i++
			}
		case c == '`':
			substitute(i)
			endCommand()
		case redirected(i):
			word.WriteByte(c)
			inWord = true
		case strings.IndexByte(";&|()\n\r", c) >= 0:
			endCommand()
		default:
			substitute(i)
			// ANSI-C ($'...') and locale ($"...") quoting rewrite their
			// text (escapes, translations), so the check cannot read it.
			if c == '$' && i+1 < len(script) && (script[i+1] == '\'' || script[i+1] == '"') && substitution == "" {
				substitution = script[i : i+2]
			}
			word.WriteByte(c)
			inWord = true
		}
	}
	endCommand()
	if substitution != "" {
		// A command substitution's output may be the program or its
		// arguments, which the check cannot read: it stands as a command of
		// its own that commandProgram reports unreadable.
		commands = append(commands, []string{substitution})
	}
	return commands
}

// firstSelection returns the first of words that is one of Maven's reactor
// selection options, or "".
func firstSelection(words []string) string {
	for _, word := range words {
		if reactorSelection(word) {
			return word
		}
	}
	return ""
}

// reactorSelection reports whether word is one of Maven's reactor selection
// options by its exact name, with one or two dashes (Maven's parser takes
// either for any option) and an optional =value (a following value is a
// separate word): pl or projects, and rf or resume-from (resuming also builds
// the whole reactor model).
func reactorSelection(word string) bool {
	name, ok := strings.CutPrefix(word, "-")
	if !ok {
		return false
	}
	name = strings.TrimPrefix(name, "-")
	name, _, _ = strings.Cut(name, "=")
	switch name {
	case "pl", "projects", "rf", "resume-from":
		return true
	}
	return false
}

func (d Dependencies) validate() error {
	if err := validCachePath(d.CachePath); err != nil {
		return asField("verification.dependencies.cachePath", err)
	}
	if len(d.KeyGlobs) == 0 || len(d.KeyGlobs) > MaxDependencyKeyGlobs {
		return sizeErr("verification.dependencies.keyGlobs", len(d.KeyGlobs), 1, MaxDependencyKeyGlobs)
	}
	if d.OverlayPath != "" {
		if err := validCachePath(d.OverlayPath); err != nil {
			return asField("verification.dependencies.overlayPath", err)
		}
		if d.OverlayPath == d.CachePath || strings.HasPrefix(d.OverlayPath, d.CachePath+"/") || strings.HasPrefix(d.CachePath, d.OverlayPath+"/") {
			return invalid("verification.dependencies.overlayPath", "is, contains or lies under cachePath")
		}
	}
	seen := map[string]bool{}
	for i, g := range d.KeyGlobs {
		field := fmt.Sprintf("verification.dependencies.keyGlobs[%d]", i)
		if err := validGlob(g); err != nil {
			return asField(field, err)
		}
		if seen[g] {
			return invalid(field, "repeats an earlier pattern")
		}
		seen[g] = true
	}
	return nil
}

// validCachePath accepts an absolute, clean path of at most 16 components in
// the conservative character set, outside the excluded directories.
func validCachePath(p string) error {
	if err := ValidateToolchainRoot(p); err != nil {
		return err
	}
	if strings.Count(p, "/") > maxDependencyCachePathComponents {
		return invalid("path", "has more than %d components", maxDependencyCachePathComponents)
	}
	for _, excluded := range dependencyExcluded {
		// The cache may not hide an excluded directory either: /usr would
		// shadow /usr/bin and /usr/lib.
		if p == excluded || strings.HasPrefix(p, excluded+"/") || strings.HasPrefix(excluded, p+"/") {
			return invalid("path", "is, contains or lies under %s", excluded)
		}
	}
	return nil
}

// MatchesDependencies reports whether a path defines the dependency set.
func (v Verification) MatchesDependencies(file string) bool {
	if v.Dependencies == nil || cleanPath(file) != nil {
		return false
	}
	for _, g := range v.Dependencies.KeyGlobs {
		if matchGlob(g, file) {
			return true
		}
	}
	return false
}

// DependencyFile is one file of a source tree, as DependencyKey reads it.
type DependencyFile struct {
	Path string
	Data []byte
}

// DependencyKey identifies a dependency cache. It is the sha256 of a text
// document that a shell or Python can reproduce:
//
//	ai-sdlc.dependencies/v1\n
//	image <verification image>\n
//	settings <sha256 of the canonical dependencies section>\n
//	<sha256 of the file>  <path>\n   (one line per KeyGlobs file, sorted by path)
//
// Paths must be clean and unique. ok is false without a dependencies section.
func (v Verification) DependencyKey(files []DependencyFile) (string, bool) {
	if v.Dependencies == nil || v.Validate() != nil {
		return "", false
	}
	var settings bytes.Buffer
	encoder := json.NewEncoder(&settings)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(v.Dependencies) != nil {
		return "", false
	}
	matched := []DependencyFile{}
	seen := map[string]bool{}
	for _, f := range files {
		if cleanPath(f.Path) != nil || seen[f.Path] {
			return "", false
		}
		seen[f.Path] = true
		if v.MatchesDependencies(f.Path) {
			matched = append(matched, f)
		}
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].Path < matched[j].Path })
	var document strings.Builder
	document.WriteString(DependencyKeyVersion + "\nimage " + v.Image + "\nsettings " + hexDigest(bytes.TrimSuffix(settings.Bytes(), []byte("\n"))) + "\n")
	for _, f := range matched {
		document.WriteString(hexDigest(f.Data) + "  " + f.Path + "\n")
	}
	return hexDigest([]byte(document.String())), true
}

// DependencyClaimName is the name of the sealed cache volume claim for a key
// in the verifier namespace, or "" for an invalid key.
func DependencyClaimName(key string) string {
	if !digestHex.MatchString(key) {
		return ""
	}
	return dependencyClaimPrefix + key
}

// ValidDependencyClaimName reports whether name is a DependencyClaimName.
func ValidDependencyClaimName(name string) bool { return dependencyClaim.MatchString(name) }

// DependencyOverlayVersion names the overlay key document.
const DependencyOverlayVersion = "ai-sdlc.dependency-overlay/v1"

var dependencyOverlayClaim = regexp.MustCompile(`^deps-overlay-[a-f0-9]{64}$`)

// DependencyOverlayKey identifies a candidate's dependency overlay: the
// releases its dependency version update needs on top of the base cache. It
// is the sha256 of
//
//	ai-sdlc.dependency-overlay/v1\n
//	base <DependencyKey of the base tree>\n
//	candidate <DependencyKey of the candidate tree>\n
//
// so an overlay serves exactly one base cache and one candidate key-file
// set. ok is false for an invalid key or equal keys (a candidate that
// changes no key file needs no overlay).
func DependencyOverlayKey(base, candidate string) (string, bool) {
	if !digestHex.MatchString(base) || !digestHex.MatchString(candidate) || base == candidate {
		return "", false
	}
	return hexDigest([]byte(DependencyOverlayVersion + "\nbase " + base + "\ncandidate " + candidate + "\n")), true
}

// DependencyOverlayClaimName is the name of the sealed overlay claim for an
// overlay key in the verifier namespace, or "" for an invalid key.
func DependencyOverlayClaimName(key string) string {
	if !digestHex.MatchString(key) {
		return ""
	}
	return "deps-overlay-" + key
}

// ValidDependencyOverlayClaimName reports whether name is a
// DependencyOverlayClaimName.
func ValidDependencyOverlayClaimName(name string) bool {
	return dependencyOverlayClaim.MatchString(name)
}

func hexDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
