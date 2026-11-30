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

// selectsReactorProjects reports whether the verification or analysis
// commands run Maven with a reactor selection: a -pl/--projects option in
// their arguments, in a shell script they pass (sh -c '... mvn -pl a ...'),
// in a MAVEN_ARGS=... assignment they make (env MAVEN_ARGS=-pl a mvn ...), or
// in the manifest's MAVEN_ARGS, which Maven 3.9 prepends to its arguments.
// Known false negatives: a selection reached through indirection (a shell
// variable, eval, a script or wrapper the command calls, an alias) and a
// module-local .mvn/maven.config are not seen. The check catches the
// mismatch in the forms manifests use; it is not a shell interpreter.
// It is deliberately conservative: a command that names a Maven launcher
// anywhere and a selection option anywhere is refused (even "echo mvn -pl"),
// because the per-module form is always available and a missed selection
// only shows up as a verifier that always fails. .mvn/maven.config, a
// dependency key file, is checked by the cache installer, which reads the
// base revision.
func selectsReactorProjects(v Verification) bool {
	maven, selection := false, false
	scan := func(text string) {
		for _, token := range shellWords(text) {
			maven = maven || mavenPrograms[path.Base(token)]
			selection = selection || reactorSelection(token)
		}
	}
	commands := [][]string{v.Command}
	if v.Analysis != nil {
		commands = append(commands, v.Analysis.Commands...)
	}
	for _, command := range commands {
		for _, arg := range command {
			scan(arg)
		}
	}
	if maven {
		scan(v.Env["MAVEN_ARGS"])
	}
	return maven && selection
}

// shellWords splits text on whitespace and shell operators, and removes
// quotes and backslashes without splitting on them, so the shell's
// concatenation (--pro'jects'=a is --projects=a) is kept. A quoted argument
// with spaces is split, which only makes the check more conservative.
func shellWords(text string) []string {
	text = strings.NewReplacer("'", "", "\"", "", "\\", "").Replace(text)
	return strings.FieldsFunc(text, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '\r' || strings.ContainsRune(";&|()<>`", r)
	})
}

// reactorSelection reports whether token is one of Maven's reactor selection
// options, with or without an attached value, or a MAVEN_ARGS assignment that
// starts with one: pl or projects, and rf or resume-from (resuming also
// builds the whole reactor model). Maven's option parser takes one or two
// leading dashes for any option, so -pl, --pl, -projects and --projects all
// count.
func reactorSelection(token string) bool {
	token = strings.TrimPrefix(token, "MAVEN_ARGS=")
	if !strings.HasPrefix(token, "-") {
		return false
	}
	name := strings.TrimPrefix(strings.TrimPrefix(token, "-"), "-")
	if strings.HasPrefix(name, "pl") || strings.HasPrefix(name, "rf") {
		return true
	}
	for _, long := range []string{"projects", "resume-from"} {
		if name == long || strings.HasPrefix(name, long+"=") {
			return true
		}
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
