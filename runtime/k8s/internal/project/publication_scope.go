package project

import (
	"bytes"
	"unicode/utf8"
)

// The publication scope rules of a candidate (issue #982), in one place:
// publication.CheckScope applies them to a candidate delta for verification
// and publication, and the executor's scope check before handoff (issue
// #1296) applies them to the workspace's changes. Both build the same
// ScopeChange list, so both count changed files and bytes alike.

// ScopeChange is one changed path of a candidate as the publication rules
// see it: the base file's mode (Before, false for a new path) and, unless
// the path was deleted (Deleted), the new file's mode and whole content.
type ScopeChange struct {
	Path       string
	Before     bool
	BeforeMode uint32
	Deleted    bool
	Mode       uint32
	Data       []byte
}

// Why a changed path is outside the publication scope (ScopePath.Why).
const (
	// ScopeNotAllowed: no allow pattern matches the path, or a deny
	// pattern or the always-denied automation does.
	ScopeNotAllowed = "not-allowed"
	// ScopeDeleted: the path was deleted.
	ScopeDeleted = "deleted"
	// ScopeModeChanged: the file is not, or was not, a regular 0644 file.
	ScopeModeChanged = "mode"
	// ScopeContent: empty, not UTF-8 text, or holding a NUL byte.
	ScopeContent = "content"
)

// ScopePath is a changed path outside the scope, with the first rule it
// breaks.
type ScopePath struct {
	Path string
	Why  string
}

// ScopeViolations is every way a candidate's changes break a publication
// scope. The zero value of each field means no violation of its kind.
type ScopeViolations struct {
	// Empty: the candidate changes nothing (publication refuses it as
	// out of scope).
	Empty bool
	// OutOfScope are the changed paths outside the scope, in change order.
	OutOfScope []ScopePath
	// ChangedFiles counts every changed path; it is over the limit when
	// greater than MaxChangedFiles.
	ChangedFiles    int
	MaxChangedFiles int
	// Oversized are the changed files larger than MaxFileBytes, the
	// smaller of the manifest's maxFileBytes and the writer's own bound.
	Oversized    []string
	MaxFileBytes int
	// ChangedBytes is the sum of each changed file's whole new content; it
	// is over the limit when greater than MaxChangedBytes.
	ChangedBytes    int
	MaxChangedBytes int
}

// TooManyFiles reports more changed files than the scope allows.
func (v ScopeViolations) TooManyFiles() bool { return v.ChangedFiles > v.MaxChangedFiles }

// TooManyBytes reports more changed bytes than the scope allows.
func (v ScopeViolations) TooManyBytes() bool { return v.ChangedBytes > v.MaxChangedBytes }

// Reason is the reason class publication refuses the candidate with: a
// path violation (OutOfPublicationScope) wins over a size violation
// (DeltaTooLarge); "" when the candidate is inside the scope.
func (v ScopeViolations) Reason() string {
	switch {
	case v.Empty || len(v.OutOfScope) > 0:
		return OutOfPublicationScope
	case v.TooManyFiles() || len(v.Oversized) > 0 || v.TooManyBytes():
		return DeltaTooLarge
	}
	return ""
}

// Violations applies the publication rules to a candidate's changes: every
// changed path must be one p allows (deny and the always-denied automation
// win), must be and stay a regular 0644 file with non-empty UTF-8 text
// content without a NUL byte, and the changes must stay within
// maxChangedFiles, maxFileBytes (and the writer's own per-file bound,
// MaxPublishedFileBytes) and maxChangedBytes. Byte counts are of each changed
// file's whole new content, which is what a publication sends.
func (p Publication) Violations(changes []ScopeChange) ScopeViolations {
	v := ScopeViolations{Empty: len(changes) == 0, ChangedFiles: len(changes), MaxChangedFiles: p.MaxChangedFiles,
		MaxFileBytes: min(p.MaxFileBytes, MaxPublishedFileBytes), MaxChangedBytes: p.MaxChangedBytes}
	for _, c := range changes {
		why := ""
		switch {
		case !p.Allows(c.Path):
			why = ScopeNotAllowed
		case c.Deleted:
			why = ScopeDeleted
		case c.Mode != 0644 || (c.Before && c.BeforeMode != 0644):
			why = ScopeModeChanged
		case len(c.Data) == 0 || !utf8.Valid(c.Data) || bytes.IndexByte(c.Data, 0) >= 0:
			why = ScopeContent
		}
		if why != "" {
			v.OutOfScope = append(v.OutOfScope, ScopePath{c.Path, why})
		}
		if c.Deleted {
			continue
		}
		v.ChangedBytes += len(c.Data)
		if len(c.Data) > v.MaxFileBytes {
			v.Oversized = append(v.Oversized, c.Path)
		}
	}
	return v
}
