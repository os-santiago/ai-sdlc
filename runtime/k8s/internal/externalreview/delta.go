package externalreview

import (
	"bytes"
	"errors"
	"slices"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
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

// ChangedPaths lists the files whose content differs between two cumulative
// candidate deltas of the same original source: the paths a repaired
// candidate changes relative to the candidate it started from. A path one
// delta changes and the other leaves at its original content counts, as does
// a different mode, content or presence. The order is sorted.
func ChangedPaths(start, result candidate.Delta) ([]string, error) {
	if start.SourceSHA != result.SourceSHA || start.SourceTreeSHA256 != result.SourceTreeSHA256 {
		return nil, ErrDelta
	}
	type side struct {
		changed bool
		file    *workspacebundle.File
	}
	sides := map[string][2]side{}
	for i, d := range []candidate.Delta{start, result} {
		for _, c := range d.Changes {
			s := sides[c.Path]
			if s[i].changed {
				return nil, ErrDelta
			}
			s[i] = side{true, c.After}
			sides[c.Path] = s
		}
	}
	paths := []string{}
	for path, s := range sides {
		a, b := s[0], s[1]
		same := a.changed == b.changed
		if same && a.changed {
			switch {
			case a.file == nil || b.file == nil:
				same = a.file == nil && b.file == nil
			default:
				same = a.file.Mode == b.file.Mode && bytes.Equal(a.file.Data, b.file.Data)
			}
		}
		if !same {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	return paths, nil
}
