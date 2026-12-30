package repositorytests

import (
	"sort"
	"strings"

	delta "github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// Trees are the three source trees of one verification and the candidate
// delta in the form Decide reads. They are built only from the fetched base
// bundle and the stored candidate delta, never from a workspace or a model.
type Trees struct {
	Baseline  workspacebundle.Bundle
	Cross     workspacebundle.Bundle
	Candidate workspacebundle.Bundle
	Changes   []Change
}

// BuildTrees reconstructs the candidate exactly (delta.Apply checks both
// tree digests) and the cross tree: the base revision plus only the added or
// modified files the manifest classifies as tests. Deleted tests are not
// applied to the cross tree; Decide refuses such a candidate anyway.
func BuildTrees(source workspacebundle.Bundle, d delta.Delta, v project.Verification) (Trees, error) {
	return BuildTreesWith(source, d, v, nil)
}

// BuildTreesWith is BuildTrees for an admitted issue that names an advised
// dependency override (project.ParseAdvisedOverride, issue #1531), or none
// (nil, exactly BuildTrees). A modified pom.xml that is not a version update
// is accepted as one (Change.VersionOnly) only when it is the pom.xml the
// override names and its change is exactly that override
// (project.AdvisedOverrideChange); every other path is read as before.
func BuildTreesWith(source workspacebundle.Bundle, d delta.Delta, v project.Verification, override *project.AdvisedOverride) (Trees, error) {
	if v.Validate() != nil {
		return Trees{}, ErrWorkload
	}
	result, err := delta.Apply(source, d)
	if err != nil {
		return Trees{}, ErrWorkload
	}
	files := map[string]workspacebundle.File{}
	for _, f := range source.Files {
		files[f.Path] = f
	}
	changes := make([]Change, 0, len(d.Changes))
	// keyFiles counts, per class key, the candidate files that have it; it
	// is built once, and only when a modified or added test file needs it.
	var keyFiles map[string]int
	var dirKeys map[string]bool
	shared := func(path string) []string {
		if keyFiles == nil {
			// The base tree too: a conftest.py the candidate deleted is
			// still in the cross run's tree.
			keyFiles, dirKeys = classKeyFiles(result), directoryKeys(source, result)
		}
		return withPackageKeys(path, sharedClassKeys(path, keyFiles), dirKeys)
	}
	for _, c := range d.Changes {
		change := Change{Path: c.Path, Deleted: c.After == nil, Added: c.Before == nil}
		if base, ok := files[c.Path]; ok && c.Before != nil && c.After != nil && v.VersionUpdatable(c.Path) {
			// A pom.xml whose change is only a dependency version update
			// is not a harness change (Decide); anything else stays one.
			// delta.Apply checked the base file against c.Before, and files
			// is read before this path's own cross-tree update below.
			change.DependencyVersions, change.VersionOnly = project.DependencyVersionChanges(c.Path, base.Data, c.After.Data)
			// A changed property must not reach another file of the
			// candidate (a module POM inheriting it, a filtered resource).
			if change.VersionOnly && !project.PropertyReferencesIsolated(c.Path, change.DependencyVersions, candidateFiles(result)) {
				change.DependencyVersions, change.VersionOnly = nil, false
			}
			if !change.VersionOnly && override != nil && c.Path == override.Manifest {
				change.DependencyVersions, change.VersionOnly = project.AdvisedOverrideChange(c.Path, base.Data, c.After.Data, *override)
			}
		}
		if c.Before != nil && c.After != nil && v.MatchesTest(c.Path) && !change.VersionOnly {
			if base, ok := files[c.Path]; ok {
				change.RemovesLines = removesLines(base.Data, c.After.Data)
				change.AddsLines = removesLines(c.After.Data, base.Data)
				change.SharedClassKeys = shared(c.Path)
			}
		}
		// An added test file gets its shared keys too, for the
		// collection-failure rule (issue #1870): a module key another file
		// of the candidate tree also has cannot be attributed to it.
		if c.Before == nil && c.After != nil && v.MatchesTest(c.Path) {
			change.SharedClassKeys = shared(c.Path)
		}
		changes = append(changes, change)
		// A version update is not a test file (Decide), so the cross tree
		// keeps the base POM even when testGlobs match it.
		if c.After != nil && v.MatchesTest(c.Path) && !change.VersionOnly {
			f := *c.After
			f.Data = append([]byte{}, f.Data...)
			files[c.Path] = f
		}
	}
	cross := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: source.SourceSHA, Files: make([]workspacebundle.File, 0, len(files))}
	for _, f := range files {
		cross.Files = append(cross.Files, f)
	}
	sort.Slice(cross.Files, func(i, j int) bool { return cross.Files[i].Path < cross.Files[j].Path })
	if cross.Validate() != nil {
		return Trees{}, ErrWorkload
	}
	return Trees{Baseline: source, Cross: cross, Candidate: result, Changes: changes}, nil
}

// classKeyFiles counts, per class key (changedTestClassKeys), the files of
// tree that have it.
func classKeyFiles(tree workspacebundle.Bundle) map[string]int {
	counts := map[string]int{}
	for _, f := range tree.Files {
		keys := map[string]bool{}
		changedTestClassKeys(f.Path, keys)
		for key := range keys {
			counts[key]++
		}
	}
	return counts
}

// directoryKeys returns the class keys of every directory of the trees
// that directly holds a conftest.py: the key of every trailing part of the
// directory path, so "svc/tests/sub/conftest.py" adds the keys of "sub",
// "tests/sub" and "svc/tests/sub" (pytest names paths from its rootdir,
// which may be below the repository root). pytest 9 names an import error
// in a conftest.py after its directory's dotted path, "tests.sub", whose
// key a module file "tests/sub.py" also has (issue #1870 audit). Any other
// directory is no package name: an __init__.py that raises is reported
// under each module it holds, and a data directory next to its module
// (pytest-datadir's tests/test_foo/ beside tests/test_foo.py) is never
// collected.
func directoryKeys(trees ...workspacebundle.Bundle) map[string]bool {
	out := map[string]bool{}
	for _, tree := range trees {
		for _, f := range tree.Files {
			parts := strings.Split(f.Path, "/")
			if len(parts) < 2 || parts[len(parts)-1] != "conftest.py" {
				continue
			}
			dirs := parts[:len(parts)-1]
			for start := range dirs {
				out[classKey(strings.Join(dirs[start:], "/"))] = true
			}
		}
	}
	return out
}

// withPackageKeys adds to the shared keys of a Python source file (".py")
// those of its keys that a conftest.py directory of the trees also has
// (directoryKeys): a collection error named after that directory cannot be
// told apart from one named after the module, so neither is attributed to
// the file. Any other
// file's shared keys are returned unchanged.
func withPackageKeys(file string, shared []string, dirKeys map[string]bool) []string {
	if !strings.HasSuffix(file, ".py") {
		return shared
	}
	keys := map[string]bool{}
	changedTestClassKeys(file, keys)
	seen := map[string]bool{}
	for _, key := range shared {
		seen[key] = true
	}
	for key := range keys {
		if dirKeys[key] && !seen[key] {
			shared = append(shared, key)
		}
	}
	sort.Strings(shared)
	return shared
}

// sharedClassKeys returns, sorted, the class keys of file
// (changedTestClassKeys) that another file of the tree also has, given the
// tree's classKeyFiles (file itself is one of them): a report case with such
// a class may come from either file.
func sharedClassKeys(file string, keyFiles map[string]int) []string {
	keys := map[string]bool{}
	changedTestClassKeys(file, keys)
	var out []string
	for key := range keys {
		if keyFiles[key] > 1 {
			out = append(out, key)
		}
	}
	sort.Strings(out)
	return out
}

// removesLines reports whether after lacks a non-blank line of before,
// counting repeated lines: a line edited in place, or removed, is missing
// from after; a line only moved, or one whose trailing whitespace or line
// ending changed, is not. It reads no language, so it errs towards true (a
// renamed import or a rewritten assertion both count), which only keeps the
// already-satisfied rule from applying (Change.RemovesLines).
func removesLines(before, after []byte) bool {
	counts := map[string]int{}
	for _, line := range strings.Split(string(before), "\n") {
		if line = strings.TrimRight(line, " \t\r"); strings.TrimSpace(line) != "" {
			counts[line]++
		}
	}
	for _, line := range strings.Split(string(after), "\n") {
		line = strings.TrimRight(line, " \t\r")
		if counts[line] > 0 {
			counts[line]--
		}
	}
	for _, n := range counts {
		if n > 0 {
			return true
		}
	}
	return false
}

// candidateFiles is a tree's files in the form the project package reads.
func candidateFiles(tree workspacebundle.Bundle) []project.DependencyFile {
	files := make([]project.DependencyFile, 0, len(tree.Files))
	for _, f := range tree.Files {
		files = append(files, project.DependencyFile{Path: f.Path, Data: f.Data})
	}
	return files
}

// Tree selects the tree a run imports.
func (t Trees) Tree(run string) (workspacebundle.Bundle, bool) {
	switch run {
	case RunBaseline:
		return t.Baseline, true
	case RunCross:
		return t.Cross, true
	case RunCandidate:
		return t.Candidate, true
	}
	return workspacebundle.Bundle{}, false
}
