package verificationflow

import (
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/scopefit"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// moduleConformance refuses a candidate that changes only modules other
// than the one its issue explicitly declares (issue #1353), before any pod
// runs: the issue's title and body give exactly one declared module
// (scopefit.DeclaredModule), the module is a directory of the pinned source
// tree (a directory with its own build file, or for a body declaration the
// nearest one above the declared directory), and no changed path is inside
// it while some changed code is in another module (scopefit.ModuleMismatch).
// Tests (by path or by the manifest's verification test globs),
// documentation and root files never refuse, and an issue without such a declaration is never
// judged. The refusal's reason is project.ModuleMismatch with the empty
// failure summary: with verification repair enabled it is repairable once
// with fixed feedback naming the declared module (repair.FixedFeedbackRefusal),
// and nothing derived from the candidate is recorded or passed on.
//
// Like publicationScope it applies only to a repository with a bound
// manifest and no reference recipe (a recipe pins its exact file set). A
// policy that cannot be loaded or no longer authorizes the command stops the
// run.
func moduleConformance(load PolicyLoader, c verification.Command, title, body string, source workspacebundle.Bundle, d candidate.Delta) (*DecisionError, error) {
	p, _, _, e := load()
	if e != nil || p.Revision() != c.AuthorityRevision {
		return nil, ControllerError{"authority"}
	}
	m, ok := project.Bound(c.Repository, p.ProjectSHA256)
	if !ok || len(m.Recipes) > 0 {
		return nil, nil
	}
	declared, ok := scopefit.DeclaredModule(title, body)
	if !ok {
		return nil, nil
	}
	files := make([]string, len(source.Files))
	for i, f := range source.Files {
		files[i] = f.Path
	}
	changed := make([]string, len(d.Changes))
	for i, change := range d.Changes {
		changed[i] = change.Path
	}
	var isTest func(string) bool
	if m.Verification != nil {
		isTest = m.Verification.MatchesTest
	}
	if !scopefit.ModuleMismatch(declared, files, changed, isTest) {
		return nil, nil
	}
	empty := failuresummary.Empty()
	return &DecisionError{Reason: project.ModuleMismatch, Failure: &empty, CandidateResultSHA256: NoRunResultSHA256}, nil
}
