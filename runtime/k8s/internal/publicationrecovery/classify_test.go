package publicationrecovery

import (
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publication"
)

// A settled republish read away from the repaired commit (at its parent or
// at a third commit) is not applied, so it never quarantines publication
// forever; a branch's absence stays unproven and any other different object
// stays a mismatch.
func TestClassifySettledObservations(t *testing.T) {
	for _, c := range []struct{ kind, state, want string }{
		{publication.EffectRepublish, publication.ObservedExact, Completed},
		{publication.EffectRepublish, publication.ObservedAbsent, NotSent},
		{publication.EffectRepublish, publication.ObservedDifferent, NotSent},
		{publication.EffectBranch, publication.ObservedAbsent, Unproven},
		{publication.EffectBranch, publication.ObservedDifferent, Mismatch},
		{publication.EffectTree, publication.ObservedAbsent, NotSent},
		{publication.EffectCommit, publication.ObservedDifferent, Mismatch},
		{publication.EffectPullRequest, publication.ObservedExact, Completed},
		// Issue #1265: the planned pull request on a moved base is known.
		{publication.EffectPullRequest, publication.ObservedBaseMoved, BaseMoved},
		{publication.EffectPullRequest, publication.ObservedDifferent, Mismatch},
		{publication.EffectBranch, publication.ObservedBaseMoved, Unavailable},
		{publication.EffectCommit, publication.ObservedBaseMoved, Unavailable},
		{publication.EffectRepublish, publication.ObservedBaseMoved, Unavailable},
		{publication.EffectRepublish, "unknown", Unavailable},
	} {
		if got := Classify(c.kind, c.state); got != c.want {
			t.Error(c.kind, c.state, got)
		}
	}
}
