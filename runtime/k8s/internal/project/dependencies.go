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

// selectsReactorProjects returns the first reactor selection the verification
// or analysis commands give Maven, or "": an option among the words after a
// Maven launcher, up to the next shell separator (in an argv or a sh -c
// script); a MAVEN_ARGS=... assignment before the launcher in the same
// command (env MAVEN_ARGS=-pl a mvn ...); or, when a command runs Maven, the
// manifest's MAVEN_ARGS, which Maven 3.9 prepends to its arguments.
// .mvn/maven.config, a dependency key file, is checked by the cache
// installer, which reads the base revision.
//
// Known false negatives: a selection reached through indirection (a shell
// variable, eval, a script or wrapper the command calls, an alias), a short
// option with its value attached (-plrest-villains) and a module-local
// .mvn/maven.config are not seen. The check catches the mismatch in the forms
// manifests use; it is not a shell interpreter.
func selectsReactorProjects(v Verification) string {
	commands := [][]string{v.Command}
	if v.Analysis != nil {
		commands = append(commands, v.Analysis.Commands...)
	}
	maven := false
	for _, argv := range commands {
		for _, words := range shellCommands(argv) {
			launcher := -1
			for i, word := range words {
				if mavenPrograms[path.Base(word)] {
					launcher = i
					break
				}
			}
			if launcher < 0 {
				continue
			}
			maven = true
			if option := firstSelection(words[launcher+1:]); option != "" {
				return option
			}
			// An assignment's value may have been split by quoting:
			// every word from MAVEN_ARGS= up to the launcher counts.
			for i, word := range words[:launcher] {
				if value, ok := strings.CutPrefix(word, "MAVEN_ARGS="); ok {
					if option := firstSelection(append([]string{value}, words[i+1:launcher]...)); option != "" {
						return option
					}
				}
			}
		}
	}
	if maven {
		return firstSelection(strings.Fields(v.Env["MAVEN_ARGS"]))
	}
	return ""
}

// shellSeparator is a word that ends one shell command.
const shellSeparator = "\x00"

// shellCommands splits an argv into the commands it runs: each argument is
// split on whitespace, and on shell operators (; & | ( ) newline and
// backquote), which end a command; quotes and backslashes are removed without
// splitting, so the shell's concatenation (--pro'jects'=a is --projects=a) is
// kept. A quoted argument with spaces is split, which only makes the check
// more conservative.
func shellCommands(argv []string) [][]string {
	var commands [][]string
	var current []string
	for _, arg := range argv {
		arg = strings.NewReplacer("'", "", "\"", "", "\\", "").Replace(arg)
		for _, r := range ";&|()`\n\r" {
			arg = strings.ReplaceAll(arg, string(r), " "+shellSeparator+" ")
		}
		for _, word := range strings.Fields(arg) {
			if word == shellSeparator {
				if len(current) > 0 {
					commands, current = append(commands, current), nil
				}
				continue
			}
			current = append(current, word)
		}
	}
	if len(current) > 0 {
		commands = append(commands, current)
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
