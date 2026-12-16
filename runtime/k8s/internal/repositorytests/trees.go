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
		}
		if c.Before != nil && c.After != nil && v.MatchesTest(c.Path) && !change.VersionOnly {
			if base, ok := files[c.Path]; ok {
				change.RemovesLines = removesLines(base.Data, c.After.Data)
				change.AddsLines = removesLines(c.After.Data, base.Data)
				change.SharedClassKeys = sharedClassKeys(c.Path, result)
			}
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

// sharedClassKeys returns, sorted, the class keys of file
// (changedTestClassKeys) that another file of tree also has: a report case
// with such a class may come from either file.
func sharedClassKeys(file string, tree workspacebundle.Bundle) []string {
	keys := map[string]bool{}
	changedTestClassKeys(file, keys)
	if len(keys) == 0 {
		return nil
	}
	shared := map[string]bool{}
	for _, f := range tree.Files {
		if f.Path == file {
			continue
		}
		other := map[string]bool{}
		changedTestClassKeys(f.Path, other)
		for key := range other {
			if keys[key] {
				shared[key] = true
			}
		}
	}
	out := make([]string, 0, len(shared))
	for key := range shared {
		out = append(out, key)
	}
	sort.Strings(out)
	if len(out) == 0 {
		return nil
	}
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
