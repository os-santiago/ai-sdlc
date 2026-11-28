package externalreview

import (
	"errors"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

// ManifestScope adapts a reviewed project manifest to Scope. A manifest
// without verification has no harness globs, so only the dependency files
// the manifest names count as harness.
type ManifestScope struct{ Manifest project.Manifest }

func (m ManifestScope) Allows(path string) bool { return m.Manifest.Publication.Allows(path) }
func (m ManifestScope) Harness(path string) bool {
	return m.Manifest.Verification != nil && m.Manifest.Verification.MatchesHarness(path)
}

// MaxDeltaFiles bounds the files one repaired delta may change.
const MaxDeltaFiles = 64

var (
	ErrOutsideScope = errors.New("external repair changes a file outside the publication scope")
	ErrHarness      = errors.New("external repair changes the test harness")
	ErrDelta        = errors.New("external repair delta refused")
)

// CheckDelta enforces, in code and independent of any prompt, the files a
// repaired candidate may change relative to the published head: every path
// must be one the publication allows (deny rules and repository automation
// such as .github/** win) and none may be part of the test harness or the
// dependency set. An empty or oversized delta is refused. It names only the
// class of the refusal, never the path.
func CheckDelta(s Scope, changed []string) error {
	if s == nil || len(changed) == 0 || len(changed) > MaxDeltaFiles {
		return ErrDelta
	}
	seen := map[string]bool{}
	for _, path := range changed {
		if seen[path] {
			return ErrDelta
		}
		seen[path] = true
		if !s.Allows(path) {
			return ErrOutsideScope
		}
		if s.Harness(path) {
			return ErrHarness
		}
	}
	return nil
}
