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

// reactorSelectionError names the option that made a manifest refused.
func reactorSelectionError(option string) error {
	return fmt.Errorf("%w (found %q)", ErrReactorSelection, option)
}

// unreadableCommand names a program the check cannot read. With a dependency
// cache the check fails closed on it: the program might be Maven, or be given
// a selection. It is an ErrReactorSelection (so callers pass it through), but
// its message does not claim a selection was found.
type unreadableCommand struct{ word string }

func (e unreadableCommand) Error() string {
	return fmt.Sprintf("%v: verification.command or an analysis command runs a program the Maven reactor-selection check cannot read "+
		"(found %q: a shell expansion, a command substitution, env -S, xargs or shells nested more than %d deep), "+
		"and with verification.dependencies a program that might run Maven with -pl/--projects or -rf/--resume-from is refused; "+
		"name the program literally, with its arguments as separate words", ErrManifest, e.word, maxShellDepth)
}

func (e unreadableCommand) Unwrap() error { return ErrReactorSelection }

func unreadableCommandError(word string) error { return unreadableCommand{word} }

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
// command calls (a wrapper script, make, find -exec, an alias or function), a
// short option with its value attached (-plrest-villains) and a module-local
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

// Programs that only start the command after them, with the options of each
// that take a separate value; and the shell's reserved words that may start
// a command before its program (if mvn ...; then mvn ...; fi, { mvn ...; },
// ! mvn ..., while/until, for ...; do mvn ...; done).
var (
	shellPrograms   = map[string]bool{"sh": true, "bash": true, "dash": true, "ash": true, "ksh": true, "zsh": true}
	commandWrappers = map[string]map[string]bool{
		"env":     {"-u": true, "--unset": true, "-C": true, "--chdir": true},
		"exec":    {"-a": true},
		"command": {},
		"time":    {"-f": true, "--format": true, "-o": true, "--output": true},
		"nice":    {"-n": true, "--adjustment": true},
		"nohup":   {},
		"timeout": {"-s": true, "--signal": true, "-k": true, "--kill-after": true},
		"stdbuf":  {"-i": true, "--input": true, "-o": true, "--output": true, "-e": true, "--error": true},
	}
	// Programs that add arguments the check cannot read: xargs appends its
	// input to the command, or substitutes it (-I) anywhere, the program
	// included.
	argumentInjectors = map[string]bool{"xargs": true}
	// The shell's own invocation options that take a value.
	shellValued   = map[string]bool{"-o": true, "+o": true, "-O": true, "+O": true, "--rcfile": true, "--init-file": true}
	shellReserved = map[string]bool{"!": true, "{": true, "}": true, "if": true, "then": true, "elif": true, "else": true, "fi": true,
		"do": true, "done": true, "while": true, "until": true}
	assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\+?=`)
	shellCFlag = regexp.MustCompile(`^-[A-Za-z]*c[A-Za-z]*$`)
	// env --split-string splits a string into the program and its arguments
	// itself (as -S does, also in a cluster: see wrapperOption).
	envSplitString = regexp.MustCompile(`^--split-string(=|$)`)
)

// wrapperOption reads one option word of a wrapper: whether the next word is
// its value, and whether it is env's -S/--split-string. A short cluster
// (-iu X, -uSHELL, -n10) is read letter by letter, as getopt does: a letter
// that takes a value takes the rest of the word, or the next word when it
// is the last letter.
func wrapperOption(wrapper, word string) (valued, split bool) {
	if strings.HasPrefix(word, "--") {
		if wrapper == "env" && envSplitString.MatchString(word) {
			return false, true
		}
		return commandWrappers[wrapper][word], false
	}
	for i := 1; i < len(word); i++ {
		letter := word[i]
		if wrapper == "env" && letter == 'S' {
			return false, true
		}
		if commandWrappers[wrapper]["-"+string(letter)] {
			return i == len(word)-1, false
		}
	}
	return false, false
}

// maxShellDepth bounds nested shell and eval scripts. A deeper one is
// unreadable.
const maxShellDepth = 4

// commandProgram returns the index of the program a command runs, or -1, and
// the assignments before it. The program is the command's first word after
// NAME=value assignments, the reserved words that may start a command, and
// the wrappers (env, exec, command, time, nice, nohup, timeout and stdbuf)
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
		case wrapper == "" && len(prefix) == 0 && shellReserved[word]:
		case wrapper != "" && strings.HasPrefix(word, "-"):
			var split bool
			if valued, split = wrapperOption(wrapper, word); split {
				return -1, nil, word
			}
		case wrapper == "timeout":
			wrapper = "timeout-duration"
		case commandWrappers[path.Base(word)] != nil:
			wrapper = path.Base(word)
		case strings.ContainsAny(word, "$`") || argumentInjectors[path.Base(word)]:
			return -1, nil, word
		default:
			return i, prefix, ""
		}
	}
	return -1, nil, ""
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
		// Only the shell's invocation options can hold -c: they end at "--",
		// "-" or the first other word (a script file, whose arguments are
		// its own).
		flag := program + 1
		for ; flag < len(argv) && !shellCFlag.MatchString(argv[flag]); flag++ {
			word := argv[flag]
			if word == "--" || word == "-" || !(strings.HasPrefix(word, "-") || strings.HasPrefix(word, "+")) {
				return [][]string{argv}, ""
			}
			if shellValued[word] {
				flag++
			}
		}
		at := flag + 1
		if at < len(argv) && argv[at] == "--" {
			at++
		}
		if at >= len(argv) {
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
// operators (; & | ( ) and newline) end a command, an unquoted backquote ends
// one and stands as a command of its own, a # that starts a word starts a
// comment to the end of the line, single quotes keep everything,
// double quotes keep everything but a backslash escape, and a backslash
// outside single quotes escapes the next character. Quotes are removed and
// adjacent parts concatenate (--pro'jects'=a is --projects=a).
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
			// A command substitution: its output may be the program, which
			// the check cannot read, so it stands as a command of its own
			// that commandProgram reports unreadable.
			endCommand()
			commands = append(commands, []string{"`"})
		case strings.IndexByte(";&|()\n\r", c) >= 0:
			endCommand()
		default:
			word.WriteByte(c)
			inWord = true
		}
	}
	endCommand()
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
	if validCachePath(d.CachePath) != nil || len(d.KeyGlobs) == 0 || len(d.KeyGlobs) > MaxDependencyKeyGlobs {
		return ErrManifest
	}
	seen := map[string]bool{}
	for _, g := range d.KeyGlobs {
		if validGlob(g) != nil || seen[g] {
			return ErrManifest
		}
		seen[g] = true
	}
	return nil
}

// validCachePath accepts an absolute, clean path of at most 16 components in
// the conservative character set, outside the excluded directories.
func validCachePath(p string) error {
	if ValidateToolchainRoot(p) != nil || strings.Count(p, "/") > maxDependencyCachePathComponents {
		return ErrManifest
	}
	for _, excluded := range dependencyExcluded {
		// The cache may not hide an excluded directory either: /usr would
		// shadow /usr/bin and /usr/lib.
		if p == excluded || strings.HasPrefix(p, excluded+"/") || strings.HasPrefix(excluded, p+"/") {
			return ErrManifest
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

func hexDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
