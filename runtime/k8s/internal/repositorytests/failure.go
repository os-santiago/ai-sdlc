package repositorytests

import (
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/secretscan"
)

// FailureSummary is the structured, deterministic detail of a failed
// candidate run, for a later repair generation (docs/operations/
// verification-failure-summary.md): which tests failed, where the compiler
// stopped, and whether a dependency was missing from the offline cache. It
// holds names and locations only, never messages, assertion text or output.
//
// Trust boundary: test names and paths are repository data (the candidate's
// included). They are bounded, restricted to a strict identifier charset
// (an entry with any other byte is dropped, never rewritten) and validated
// again by ParseRun and by the verifier. The summary is never evidence:
// Decide ignores it.
type FailureSummary struct {
	FailingTests        []string         `json:"failingTests"`
	CompilerErrors      []SourceLocation `json:"compilerErrors"`
	MissingDependencies bool             `json:"missingDependencies"`
	// Truncated reports that an entry was dropped: beyond a count bound, or
	// with a byte outside the allowed charset or length.
	Truncated bool `json:"truncated"`
}

// SourceLocation is a compiler error's file and position, without its
// message. Path is relative to the repository root when the compiler named a
// file inside the workspace, and the bare file name otherwise. Column is 0
// when the compiler gave none.
type SourceLocation struct {
	Path   string `json:"path"`
	Line   int    `json:"line"`
	Column int    `json:"column"`
}

// Bounds of a FailureSummary.
const (
	MaxFailingTests   = 8
	MaxCompilerErrors = 5
	MaxFailureName    = 200
	maxSourceLine     = 10_000_000
	maxSourceColumn   = 100_000
)

// SummarizeArgument is the runner's optional last argument (after analyze and
// diagnose) for a candidate run whose failure should carry a FailureSummary.
// Only installations that enable verification failure summaries pass it, so
// every other pod renders exactly as before, and an older verifier, whose
// result parser refuses the new field, never receives one.
const SummarizeArgument = "summarize"

// Summarizes reports whether a run may carry a FailureSummary: only the
// candidate, whose failure is what a repair would address.
func Summarizes(run string) bool { return run == RunCandidate }

var (
	// failureName is a fully qualified test name: identifiers, separators
	// and the brackets of parameterized cases. No spaces, quotes or angle
	// brackets, so a name cannot carry prose or markup.
	failureName = regexp.MustCompile(`^[A-Za-z0-9_.$:/\[\](){},#=+-]{1,200}$`)
	// sourcePath is a clean relative path or file name.
	sourcePath = regexp.MustCompile(`^[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*$`)
	// Compiler error lines: Maven's javac/kotlinc/scalac form, Go's, and
	// TypeScript's.
	mavenCompile = regexp.MustCompile(`^\[ERROR\] (\S+\.(?:java|kt|scala|groovy)):\[([0-9]{1,8})(?:,([0-9]{1,6}))?\]`)
	goCompile    = regexp.MustCompile(`^(\S+\.go):([0-9]{1,8}):([0-9]{1,6}): `)
	tsCompile    = regexp.MustCompile(`^(\S+\.tsx?)\(([0-9]{1,8}),([0-9]{1,6})\): error TS[0-9]+`)
)

// missingDependency is Maven's offline resolution failure for an artifact
// absent from the sealed cache.
const missingDependency = "has not been downloaded from it before"

// ValidFailureSummary checks a summary's shape: bounded, sorted, unique and
// charset-restricted entries without a credential-shaped part, and non-nil
// lists.
func ValidFailureSummary(s FailureSummary) bool {
	if s.FailingTests == nil || s.CompilerErrors == nil || len(s.FailingTests) > MaxFailingTests || len(s.CompilerErrors) > MaxCompilerErrors {
		return false
	}
	for i, name := range s.FailingTests {
		if !failureName.MatchString(name) || (i > 0 && s.FailingTests[i-1] >= name) || SensitiveFailureEntry(name, nil) {
			return false
		}
	}
	seen := map[SourceLocation]bool{}
	for _, l := range s.CompilerErrors {
		if !validLocation(l) || seen[l] || SensitiveFailureEntry(l.Path, nil) {
			return false
		}
		seen[l] = true
	}
	return true
}

func validLocation(l SourceLocation) bool {
	if len(l.Path) == 0 || len(l.Path) > MaxFailureName || !sourcePath.MatchString(l.Path) || l.Line < 1 || l.Line > maxSourceLine || l.Column < 0 || l.Column > maxSourceColumn {
		return false
	}
	for _, part := range strings.Split(l.Path, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

// SensitiveFailureEntry reports whether a summary entry (a test name or a
// path) contains one of literals (SecretLiterals of the manifest's env) or
// has any credential-shaped part secretscan.Redact would rewrite. Such an
// entry is dropped, never rewritten.
func SensitiveFailureEntry(entry string, literals []string) bool {
	for _, literal := range printableLiterals(literals) {
		if strings.Contains(entry, literal) {
			return true
		}
	}
	return secretscan.Redact(entry) != entry
}

// FilterFailureSummary drops every entry SensitiveFailureEntry flags and
// marks the summary truncated when it dropped one. The verifier applies it
// again with the manifest's literals before recording.
func FilterFailureSummary(s FailureSummary, literals []string) FailureSummary {
	out := FailureSummary{FailingTests: []string{}, CompilerErrors: []SourceLocation{}, MissingDependencies: s.MissingDependencies, Truncated: s.Truncated}
	for _, name := range s.FailingTests {
		if SensitiveFailureEntry(name, literals) {
			out.Truncated = true
			continue
		}
		out.FailingTests = append(out.FailingTests, name)
	}
	for _, l := range s.CompilerErrors {
		if SensitiveFailureEntry(l.Path, literals) {
			out.Truncated = true
			continue
		}
		out.CompilerErrors = append(out.CompilerErrors, l)
	}
	return out
}

// failureCollector builds a FailureSummary from the test command's output
// lines, as they stream, and the report's failing cases.
type failureCollector struct {
	workspace string
	literals  []string
	names     map[string]bool
	locations []SourceLocation
	seen      map[SourceLocation]bool
	missing   bool
	truncated bool
}

func newFailureCollector(workspace string, literals []string) *failureCollector {
	return &failureCollector{workspace: workspace, literals: literals, names: map[string]bool{}, seen: map[SourceLocation]bool{}}
}

// line inspects one output line (terminal escapes already removed).
func (f *failureCollector) line(text string) {
	if strings.Contains(text, missingDependency) {
		f.missing = true
	}
	var m []string
	for _, pattern := range []*regexp.Regexp{mavenCompile, goCompile, tsCompile} {
		if m = pattern.FindStringSubmatch(text); m != nil {
			break
		}
	}
	if m == nil {
		return
	}
	l := SourceLocation{Path: f.relative(m[1])}
	l.Line, _ = strconv.Atoi(m[2])
	if m[3] != "" {
		l.Column, _ = strconv.Atoi(m[3])
	}
	switch {
	case f.seen[l]:
	case !validLocation(l) || SensitiveFailureEntry(l.Path, f.literals) || len(f.locations) == MaxCompilerErrors:
		f.truncated = true
	default:
		f.seen[l] = true
		f.locations = append(f.locations, l)
	}
}

// relative names a compiler path: relative to the repository root when it is
// inside the workspace, else only the file name.
func (f *failureCollector) relative(name string) string {
	name = strings.TrimPrefix(name, "./")
	if path.IsAbs(name) {
		if rest, ok := strings.CutPrefix(path.Clean(name), path.Clean(f.workspace)+"/"); ok {
			return rest
		}
		return path.Base(name)
	}
	return path.Clean(name)
}

// failingCase records one failing report case.
func (f *failureCollector) failingCase(classname, name string) {
	full := name
	if classname != "" {
		full = classname + "." + name
	}
	if !failureName.MatchString(full) || SensitiveFailureEntry(full, f.literals) {
		f.truncated = true
		return
	}
	f.names[full] = true
}

// summary returns the bounded summary: the first MaxFailingTests names in
// byte order and the first MaxCompilerErrors locations in output order.
func (f *failureCollector) summary() *FailureSummary {
	s := &FailureSummary{FailingTests: make([]string, 0, len(f.names)), CompilerErrors: append([]SourceLocation{}, f.locations...), MissingDependencies: f.missing, Truncated: f.truncated}
	for name := range f.names {
		s.FailingTests = append(s.FailingTests, name)
	}
	sort.Strings(s.FailingTests)
	if len(s.FailingTests) > MaxFailingTests {
		s.FailingTests, s.Truncated = s.FailingTests[:MaxFailingTests], true
	}
	return s
}
