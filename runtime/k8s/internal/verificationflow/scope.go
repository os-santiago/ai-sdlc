package verificationflow

import (
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publication"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// NoRunResultSHA256 is the candidate result digest a refusal decided before
// any run records (the digest of empty result lines): no pod ran, so there
// are no result lines to bind.
var NoRunResultSHA256 = workspacebundle.Digest(nil)

// publicationScope refuses a candidate that publication would refuse
// (publication.CheckScope over the publication policy of the manifest the
// authorizing policy binds), before any pod runs. The refusal's reason is
// project.OutOfPublicationScope or project.DeltaTooLarge, and it carries the
// empty failure summary: with verification repair enabled it is repairable
// once with fixed feedback (repair.PublicationScopeRefusals), and nothing
// derived from the candidate is recorded or passed on. A repository with no
// bound manifest, or with a reference recipe, is left to publication, which
// refuses such a candidate anyway. A policy
// that cannot be loaded or no longer authorizes the command stops the run.
func publicationScope(load PolicyLoader, c verification.Command, d candidate.Delta) (*DecisionError, error) {
	p, _, _, e := load()
	if e != nil || p.Revision() != c.AuthorityRevision {
		return nil, ControllerError{"authority"}
	}
	m, ok := project.Bound(c.Repository, p.ProjectSHA256)
	if !ok || len(m.Recipes) > 0 {
		// A reference recipe pins its exact file set already, and its
		// generation is told no scope (execution.publicationOf), so a scope
		// refusal here could never be repaired with the scope its feedback
		// names: publication still refuses such a candidate at once.
		return nil, nil
	}
	reason := publication.ScopeReason(publication.CheckScope(m.Publication, d))
	if reason == "" {
		return nil, nil
	}
	empty := failuresummary.Empty()
	return &DecisionError{Reason: reason, Failure: &empty, CandidateResultSHA256: NoRunResultSHA256}, nil
}
