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
