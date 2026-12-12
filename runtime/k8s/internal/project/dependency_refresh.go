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
// (docs/operations/delivery-controller.md#dependency-refresh). A glob
// covers pom.xml at every depth only when it matches both the root POM and
// a nested one (only a ** segment spans directories, so matching the two
// probes is matching every depth), and the union needs a member that does
// it alone.
func (v Verification) ProtectsPOMs() bool {
	for _, g := range v.HarnessGlobs {
		if matchGlob(g, "pom.xml") && matchGlob(g, "mod/pom.xml") {
			return true
		}
	}
	if v.Dependencies != nil {
		for _, g := range v.Dependencies.KeyGlobs {
			if matchGlob(g, "pom.xml") && matchGlob(g, "mod/pom.xml") {
				return true
			}
		}
	}
	return false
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
