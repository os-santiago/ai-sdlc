package project

import "slices"

// DefaultDependencyKeyGlobs are the Maven files that define a module's
// dependency set when the manifest declares no verification.dependencies:
// every POM, the Maven configuration directory and the wrapper scripts. They
// are the keyGlobs docs/operations/dependency-cache.md recommends.
var DefaultDependencyKeyGlobs = []string{"**/pom.xml", ".mvn/**", "mvnw", "mvnw.cmd"}

// DependencyKeyGlobs returns the globs of the files that define the
// repository's dependency set: verification.dependencies.keyGlobs when the
// manifest declares it, otherwise DefaultDependencyKeyGlobs. A merge that
// changes a matching file may need artifacts the base-head caches do not
// hold yet (the delivery controller's dependency refresh, epic #1035 step 4).
func (m Manifest) DependencyKeyGlobs() []string {
	if m.Verification != nil && m.Verification.Dependencies != nil && len(m.Verification.Dependencies.KeyGlobs) > 0 {
		return slices.Clone(m.Verification.Dependencies.KeyGlobs)
	}
	return slices.Clone(DefaultDependencyKeyGlobs)
}

// ProtectsPOMs reports whether the manifest's verification guards every
// pom.xml a merge can carry: a candidate's change to one is then a harness
// change, refused or — with Dependencies — limited to a dependency version
// update. The delivery dependency refresh compiles and packages the merged
// POMs outside the sandbox, so it is safe only then
// (docs/operations/delivery-controller.md#dependency-refresh). The union
// needs a member that covers pom.xml at every depth alone (coversEveryPOM),
// and the refresh is safe only together with ProtectsMavenConfig, which
// Manifest.ProtectsPOMs requires too.
func (v Verification) ProtectsPOMs() bool {
	for _, g := range v.HarnessGlobs {
		if coversEveryPOM(g) {
			return true
		}
	}
	if v.Dependencies != nil {
		for _, g := range v.Dependencies.KeyGlobs {
			if coversEveryPOM(g) {
				return true
			}
		}
	}
	return false
}

// pomProbes are the paths a glob must match to cover pom.xml at every
// depth. Matching the root POM leaves the glob one segment matching
// pom.xml plus ** segments, and only a ** spans directories. A nested POM
// is then reached either by a ** before that segment (every depth), or by
// the segment matching the directory name too, which is every directory
// name only when it is made of * and ? alone: no literal character is
// common to pom.xml, mod, a and _, and the one-character names rule out a
// ? that needs two. So a glob such as *o*/** (pom.xml and mod/pom.xml, but
// not src/pom.xml) does not cover every depth.
var pomProbes = []string{"pom.xml", "mod/pom.xml", "a/pom.xml", "_/pom.xml"}

// coversEveryPOM reports whether a glob matches pom.xml at every depth.
func coversEveryPOM(g string) bool {
	for _, probe := range pomProbes {
		if !matchGlob(g, probe) {
			return false
		}
	}
	return true
}

// ProtectsMavenConfig reports whether the manifest's verification guards
// every file the repository root's .mvn directory can hold — the
// extensions.xml, maven.config and jvm.config Maven reads there, and
// anything below. The refresh's Maven sees the root .mvn alone:
// task-maven-dependencies.yaml pins MAVEN_BASEDIR and
// maven.multiModuleProjectDirectory to the checkout root, so a module's
// .mvn is never read. As for the POMs the union needs a member that covers
// .mvn/<anything> alone (coversEveryMavenConfig).
func (v Verification) ProtectsMavenConfig() bool {
	for _, g := range v.HarnessGlobs {
		if coversEveryMavenConfig(g) {
			return true
		}
	}
	if v.Dependencies != nil {
		for _, g := range v.Dependencies.KeyGlobs {
			if coversEveryMavenConfig(g) {
				return true
			}
		}
	}
	return false
}

// mvnProbes are the paths a glob must match to cover .mvn/<anything> at the
// repository root — the pomProbes reasoning in both dimensions at once.
// Matching .mvn/a leaves a glob at most two non-** segments; a, _ and mod
// share no literal character and mix one- and three-character names, so a
// segment matching all of them is made of * and ? alone and matches every
// name; and the nested probes then force a ** (or another all-name segment)
// for depth two, which reaches every deeper path. A glob such as .mvn/* or
// rest-villains/.mvn/** matches some probes but never all.
var mvnProbes = []string{".mvn/a", ".mvn/_", ".mvn/mod", ".mvn/a/x", ".mvn/_/x", ".mvn/mod/x"}

// coversEveryMavenConfig reports whether a glob matches every path the
// repository root's .mvn directory can hold.
func coversEveryMavenConfig(g string) bool {
	for _, probe := range mvnProbes {
		if !matchGlob(g, probe) {
			return false
		}
	}
	return true
}

// ProtectsPOMs reports whether the manifest's verification section guards
// the repository's POMs and the root .mvn directory — every file the
// dependency refresh's Maven can take from a merge; a manifest without one
// protects nothing.
func (m Manifest) ProtectsPOMs() bool {
	return m.Verification != nil && m.Verification.ProtectsPOMs() && m.Verification.ProtectsMavenConfig()
}

// MatchesAnyGlob reports whether a clean path in changed matches one of
// globs, with the manifest glob syntax. Unclean paths match nothing.
func MatchesAnyGlob(globs, changed []string) bool {
	for _, file := range changed {
		if cleanPath(file) != nil {
			continue
		}
		for _, glob := range globs {
			if validGlob(glob) == nil && matchGlob(glob, file) {
				return true
			}
		}
	}
	return false
}
