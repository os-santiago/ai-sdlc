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
// needs a member that covers pom.xml at every depth alone (coversEveryPOM).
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

// ProtectsPOMs reports whether the manifest's verification section guards
// the repository's POMs; a manifest without one protects nothing.
func (m Manifest) ProtectsPOMs() bool {
	return m.Verification != nil && m.Verification.ProtectsPOMs()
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
