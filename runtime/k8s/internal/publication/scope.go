package publication

import (
	"errors"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

// ScopeError is a candidate that a manifest's publication policy refuses.
// Reason is project.OutOfPublicationScope or project.DeltaTooLarge; it names
// the class only, never a path or content. It is still ErrPublication.
type ScopeError struct{ Reason string }

func (e ScopeError) Error() string { return ErrPublication.Error() }
func (e ScopeError) Unwrap() error { return ErrPublication }

// ScopeReason returns the reason of a ScopeError in err, or "".
func ScopeReason(err error) string {
	var scope ScopeError
	if errors.As(err, &scope) {
		return scope.Reason
	}
	return ""
}

// CheckScope applies the publication rules the writer enforces (validatePlan)
// to a candidate delta, without the forge or the source tree: every changed
// path must be one p allows (deny and the always-denied automation win), must
// be and stay a regular 0644 file (no mode change in either direction) with
// non-empty UTF-8 text content without a NUL byte, and the
// delta must stay within maxChangedFiles, maxFileBytes (and the writer's own
// per-file bound) and maxChangedBytes. Byte counts are of each changed file's
// whole new content, which is what a publication sends. A path violation is
// reported before a size violation, so the reason does not depend on the
// order of the changes. Reference recipes additionally pin their exact file
// set (verification.Prepare); this check only bounds it. The rules are
// project.Publication.Violations, which the executor's scope check before
// handoff (issue #1296) applies to the same changes.
func CheckScope(p project.Publication, d candidate.Delta) error {
	if reason := p.Violations(candidate.ScopeChanges(d)).Reason(); reason != "" {
		return ScopeError{reason}
	}
	return nil
}
