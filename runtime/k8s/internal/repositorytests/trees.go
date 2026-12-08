package repositorytests

import (
	"sort"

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
