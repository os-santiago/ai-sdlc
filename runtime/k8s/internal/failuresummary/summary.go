// Package failuresummary defines the bounded, structured detail of a failed
// candidate test run (docs/operations/verification-failure-summary.md): which
// tests failed, where the compiler stopped, and whether a dependency was
// missing from the offline cache. It holds names and locations only, never
// messages, assertion text or output.
//
// It is a leaf package (it imports only the secret scanner) so that the
// verifier's runner, the orchestrator's repair derivation and the worker's
// repair assignment share one shape and one validation without importing
// each other.
//
// Trust boundary: test names and paths are repository data (the candidate's
// included). They are bounded and restricted to a strict identifier charset;
// an entry with any other byte is dropped by its producer, never rewritten,
// and refused by Valid. The charset narrows what an entry can carry; it does
// not make an entry safe to follow.
package failuresummary

import (
	"regexp"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/secretscan"
)

// Summary is the structured detail of a failed candidate run.
type Summary struct {
	FailingTests        []string   `json:"failingTests"`
	CompilerErrors      []Location `json:"compilerErrors"`
	MissingDependencies bool       `json:"missingDependencies"`
	// Truncated reports that an entry was dropped: beyond a count bound, or
	// with a byte outside the allowed charset or length.
	Truncated bool `json:"truncated"`
}

// Location is a compiler error's file and position, without its message.
// Path is relative to the repository root when the compiler named a file
// inside the workspace, and the bare file name otherwise. Column is 0 when
// the compiler gave none.
type Location struct {
	Path   string `json:"path"`
	Line   int    `json:"line"`
	Column int    `json:"column"`
}

// Bounds of a Summary.
const (
	MaxFailingTests   = 8
	MaxCompilerErrors = 5
	MaxName           = 200
	MaxSourceLine     = 10_000_000
	MaxSourceColumn   = 100_000
)

var (
	// name is a fully qualified test name: identifiers, separators and the
	// brackets of parameterized cases. No spaces, quotes or angle brackets,
	// so a name cannot carry prose or markup.
	name = regexp.MustCompile(`^[A-Za-z0-9_.$:/\[\](){},#=+-]{1,200}$`)
	// sourcePath is a clean relative path or file name.
	sourcePath = regexp.MustCompile(`^[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*$`)
)

// ValidName reports whether a test name has the allowed charset and length.
func ValidName(s string) bool { return name.MatchString(s) }

// ValidLocation reports whether a location is a clean relative path (no "."
// or ".." segment) of the allowed charset and length with bounded positions.
func ValidLocation(l Location) bool {
	if len(l.Path) == 0 || len(l.Path) > MaxName || !sourcePath.MatchString(l.Path) || l.Line < 1 || l.Line > MaxSourceLine || l.Column < 0 || l.Column > MaxSourceColumn {
		return false
	}
	for _, part := range strings.Split(l.Path, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

// CredentialShaped reports whether an entry has any part the secret scanner
// would rewrite (a vendor token, a long encoded run and so on).
func CredentialShaped(entry string) bool { return secretscan.Redact(entry) != entry }

// Valid checks a summary's shape: non-nil lists within their bounds, sorted
// unique names, unique locations, the charset, and no credential-shaped
// entry.
func Valid(s Summary) bool {
	if s.FailingTests == nil || s.CompilerErrors == nil || len(s.FailingTests) > MaxFailingTests || len(s.CompilerErrors) > MaxCompilerErrors {
		return false
	}
	for i, n := range s.FailingTests {
		if !ValidName(n) || (i > 0 && s.FailingTests[i-1] >= n) || CredentialShaped(n) {
			return false
		}
	}
	seen := map[Location]bool{}
	for _, l := range s.CompilerErrors {
		if !ValidLocation(l) || seen[l] || CredentialShaped(l.Path) {
			return false
		}
		seen[l] = true
	}
	return true
}
