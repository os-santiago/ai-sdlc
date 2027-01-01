// Package failuresummary defines the bounded, structured detail of a failed
// candidate test run (docs/operations/verification-failure-summary.md): which
// tests failed and with which bounded failure message, where the compiler
// stopped and with which bounded compiler message, and whether a dependency
// was missing from the offline cache. It holds names, locations, sanitized
// compiler messages and sanitized test failure messages (issue 1019) only,
// never other output.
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
// not make an entry safe to follow. A compiler message is the one prose
// field: it is cut to MaxMessage bytes of a printable ASCII allowlist
// (CleanMessage), dropped when it carries a secret, and can still read like
// an instruction, so consumers render it only as fenced, untrusted data. A
// test failure message (TestFailure) is the same kind of prose, from the
// test report: a few lines of printable ASCII (CleanTestMessage), dropped
// when it carries a secret, rendered only as fenced, untrusted data.
package failuresummary

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/secretscan"
)

// Summary is the structured detail of a failed candidate run.
type Summary struct {
	FailingTests   []string   `json:"failingTests"`
	CompilerErrors []Location `json:"compilerErrors"`
	// FailureMessages explain failing tests: at most one per name of
	// FailingTests, in the same order. Omitted from JSON when empty, so
	// summaries recorded before them encode, decode and compare byte for
	// byte as before.
	FailureMessages     []TestFailure `json:"failureMessages,omitempty"`
	MissingDependencies bool          `json:"missingDependencies"`
	// Truncated reports that an entry or a compiler message was dropped or
	// cut: beyond a count, length or size bound, with a byte outside the
	// allowed charset, or carrying a secret.
	Truncated bool `json:"truncated"`
	// AnalysisFailures is the detail of a "candidate-analysis" refusal
	// (issue #1872): each analysis command that passed on the base and
	// failed on the candidate, with its exit code and the locations its tool
	// reported in files the candidate changed. A summary that has it has no
	// other entry (Valid). Omitted from JSON when empty, so every other
	// summary encodes, decodes and compares byte for byte as before.
	AnalysisFailures []AnalysisFailure `json:"analysisFailures,omitempty"`
}

// AnalysisFailure is one failed analysis command of a "candidate-analysis"
// refusal: Command is its index in the reviewed manifest's
// verification.analysis.commands (never repository text), ExitCode its exit
// code on the candidate, and Findings the locations its tool reported, in
// output order, empty when the tool is not a known one or its output could
// not be read.
type AnalysisFailure struct {
	Command  int               `json:"command"`
	ExitCode int               `json:"exitCode"`
	Findings []AnalysisFinding `json:"findings"`
}

// AnalysisFinding is one location an analysis tool reported: a clean
// relative path, its line and column (0 when the tool gave none) and the
// tool's rule code (empty when the tool prints none, for example go vet).
// Line 0, with column 0 and no code, is a whole-file finding: a formatter
// would reformat the file. It never holds the tool's message.
type AnalysisFinding struct {
	Path   string `json:"path"`
	Line   int    `json:"line"`
	Column int    `json:"column"`
	Code   string `json:"code,omitempty"`
}

// Location is a compiler error's file and position, with its bounded
// message. Path is relative to the repository root when the compiler named a
// file inside the workspace, and the bare file name otherwise. Column is 0
// when the compiler gave none. Message is the compiler's own one-line text
// after CleanMessage, empty when there was none or it was dropped; it is
// omitted from JSON when empty, so summaries recorded before messages
// existed encode, decode and compare byte for byte as before.
type Location struct {
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Column  int    `json:"column"`
	Message string `json:"message,omitempty"`
}

// TestFailure is a failing test's bounded failure message, from its report:
// Test is the FailingTests name it explains, Type the failure's exception
// type (empty when it had none or it was dropped) and Message the failure
// message after CleanTestMessage: the report's message, or without one the
// first lines of the failure body that are not stack frames, followed by the
// test's own first stack frame.
type TestFailure struct {
	Test    string `json:"test"`
	Type    string `json:"type,omitempty"`
	Message string `json:"message"`
}

// Bounds of a Summary.
const (
	MaxFailingTests   = 8
	MaxCompilerErrors = 5
	MaxName           = 200
	MaxSourceLine     = 10_000_000
	MaxSourceColumn   = 100_000
	// MaxMessage bounds one compiler message, in bytes.
	MaxMessage = 160
	// MaxFailureMessages bounds the test failure messages, one per failing
	// test at most; MaxTestMessage bounds one message, in bytes, and
	// MaxTestMessageLines its lines.
	MaxFailureMessages  = MaxFailingTests
	MaxTestMessage      = 600
	MaxTestMessageLines = 6
	// MaxEncodedBytes bounds a summary's encoding/json form (HTML escaping
	// on, the larger form), so a summary always fits the 4096-byte failure
	// record with its envelope and the 4096-byte repair summary. A summary
	// without messages at every other bound encodes to less than 3000
	// bytes, so Fit can always reach it by dropping messages (test failure
	// messages first).
	MaxEncodedBytes = 3072
	// MaxAnalysisFailures bounds the failed analysis commands of a summary:
	// every command of a manifest (project.MaxAnalysisCommands; a test holds
	// them equal). MaxAnalysisFindings bounds the findings of a summary
	// together, and those of one runner result line.
	MaxAnalysisFailures = 4
	MaxAnalysisFindings = 8
	// MaxAnalysisExitCode is the largest exit code a process reports.
	MaxAnalysisExitCode = 255
)

var (
	// name is a fully qualified test name: identifiers, separators and the
	// brackets of parameterized cases. No spaces, quotes or angle brackets,
	// so a name cannot carry prose or markup.
	name = regexp.MustCompile(`^[A-Za-z0-9_.$:/\[\](){},#=+-]{1,200}$`)
	// sourcePath is a clean relative path or file name.
	sourcePath = regexp.MustCompile(`^[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*$`)
	// message is a compiler message: words of printable ASCII separated by
	// single spaces. No control byte, tab, backslash, backtick or '&', and
	// no leading, trailing or repeated space. Quotes and angle brackets are
	// kept because compilers quote symbols and print generic types
	// ("List<String>"); every consumer JSON-quotes the message, which
	// escapes them.
	message = regexp.MustCompile(`^[A-Za-z0-9_.,:;$()\[\]{}'"#=+*/!?@%|^~<>-]+( [A-Za-z0-9_.,:;$()\[\]{}'"#=+*/!?@%|^~<>-]+)*$`)
	// analysisCode is the union of the known tools' rule code patterns
	// (repositorytests checks the tool's own): ruff's "F401" or "PLR0913",
	// golangci-lint's linter name ("errcheck"). Letters and digits only.
	analysisCode = regexp.MustCompile(`^(?:[A-Z]{1,5}[0-9]{1,4}|[a-z][a-z0-9]{1,31})$`)
)

// ValidAnalysisCode reports whether a rule code has a known tool's shape.
func ValidAnalysisCode(s string) bool { return analysisCode.MatchString(s) }

// ValidAnalysisFinding reports whether a finding is a valid location (a
// clean relative path with bounded positions) with a code of a known shape
// or none, or a whole-file finding (line, column and code all empty).
func ValidAnalysisFinding(f AnalysisFinding) bool {
	if f.Line == 0 {
		return f.Column == 0 && f.Code == "" && ValidLocation(Location{Path: f.Path, Line: 1})
	}
	return ValidLocation(Location{Path: f.Path, Line: f.Line, Column: f.Column}) && (f.Code == "" || ValidAnalysisCode(f.Code))
}

// ValidAnalysisFailures checks failed analysis commands: at most
// MaxAnalysisFailures, by strictly increasing command index below
// MaxAnalysisFailures, each with a failing exit code (1-255) and valid,
// unique, non-credential-shaped findings, at most MaxAnalysisFindings
// together.
func ValidAnalysisFailures(failures []AnalysisFailure) bool {
	if len(failures) > MaxAnalysisFailures {
		return false
	}
	findings := 0
	for i, a := range failures {
		if a.Command < 0 || a.Command >= MaxAnalysisFailures || (i > 0 && failures[i-1].Command >= a.Command) ||
			a.ExitCode < 1 || a.ExitCode > MaxAnalysisExitCode || a.Findings == nil {
			return false
		}
		seen := map[AnalysisFinding]bool{}
		for _, f := range a.Findings {
			if !ValidAnalysisFinding(f) || seen[f] || CredentialShaped(f.Path) {
				return false
			}
			seen[f] = true
		}
		findings += len(a.Findings)
	}
	return findings <= MaxAnalysisFindings
}

// HasAnalysis reports whether s is the summary of a "candidate-analysis"
// refusal: it lists failed analysis commands.
func HasAnalysis(s Summary) bool { return len(s.AnalysisFailures) > 0 }

// ValidMessage reports whether a non-empty compiler message has the allowed
// charset and length.
func ValidMessage(s string) bool { return len(s) <= MaxMessage && message.MatchString(s) }

// CleanMessage turns one compiler message as printed into a summary message:
// runs of white space become one space, a message longer than MaxMessage is
// cut there, and a message with any byte outside the charset is dropped. cut
// reports a cut or a drop (the summary is then marked truncated). It never
// checks for secrets: the caller filters the message as printed and as kept.
func CleanMessage(raw string) (kept string, cut bool) {
	kept = strings.Join(strings.Fields(raw), " ")
	if kept == "" {
		return "", false
	}
	if len(kept) > MaxMessage {
		kept, cut = strings.TrimRight(kept[:MaxMessage], " "), true
	}
	if !ValidMessage(kept) {
		return "", true
	}
	return kept, cut
}

// testMessageByte reports whether a byte may appear in a line of a test
// failure message: printable ASCII except backslash and backtick.
func testMessageByte(c byte) bool { return c >= ' ' && c <= '~' && c != '\\' && c != '`' }

// ValidTestMessage reports whether a test failure message has at most
// MaxTestMessageLines non-empty lines joined by "\n", each of single-spaced
// testMessageByte bytes without a leading or trailing space, within
// MaxTestMessage bytes.
func ValidTestMessage(s string) bool {
	if s == "" || len(s) > MaxTestMessage {
		return false
	}
	lines := strings.Split(s, "\n")
	if len(lines) > MaxTestMessageLines {
		return false
	}
	for _, line := range lines {
		if line == "" || line[0] == ' ' || line[len(line)-1] == ' ' || strings.Contains(line, "  ") {
			return false
		}
		for i := 0; i < len(line); i++ {
			if !testMessageByte(line[i]) {
				return false
			}
		}
	}
	return true
}

// CleanTestMessage turns a test failure message as reported (terminal
// escapes already removed) into a summary message, as the Tekton
// maven-build-test summary does: tabs become spaces, other bytes outside
// printable ASCII are removed, backslash and backtick become '?', runs of
// spaces become one, empty lines are dropped, and at most
// MaxTestMessageLines lines and MaxTestMessage bytes are kept. cut reports
// that lines or bytes were dropped or rewritten (the summary is then marked
// truncated); a tab or a run of spaces is not a cut.
// Unlike a compiler message, it is rewritten, not dropped: assertion text
// routinely holds non-ASCII values. It never checks for secrets: the caller
// filters the message as reported and as kept.
func CleanTestMessage(raw string) (kept string, cut bool) {
	var lines []string
	for _, line := range strings.Split(raw, "\n") {
		var b strings.Builder
		for i := 0; i < len(line); i++ {
			switch c := line[i]; {
			case c == '\t':
				b.WriteByte(' ')
			case c == '\\' || c == '`':
				b.WriteByte('?')
				cut = true
			case testMessageByte(c):
				b.WriteByte(c)
			default:
				cut = true
			}
		}
		if clean := strings.Join(strings.Fields(b.String()), " "); clean != "" {
			if len(lines) == MaxTestMessageLines {
				cut = true
				break
			}
			lines = append(lines, clean)
		}
	}
	kept = strings.Join(lines, "\n")
	if len(kept) > MaxTestMessage {
		kept, cut = strings.TrimRight(kept[:MaxTestMessage], " \n"), true
	}
	return kept, cut
}

// HasTestMessages reports whether s carries a test failure message.
func HasTestMessages(s Summary) bool { return len(s.FailureMessages) > 0 }

// HasMessages reports whether any compiler error of s carries a message.
func HasMessages(s Summary) bool {
	for _, l := range s.CompilerErrors {
		if l.Message != "" {
			return true
		}
	}
	return false
}

// encodedSize is the length of s in encoding/json form.
func encodedSize(s Summary) int {
	raw, err := json.Marshal(s)
	if err != nil {
		return MaxEncodedBytes + 1
	}
	return len(raw)
}

// Fit drops test failure messages, then compiler messages, last first, until
// s encodes within MaxEncodedBytes, and marks it truncated when it dropped
// one. It never changes a name or a location, and never changes the caller's
// slices.
func Fit(s Summary) Summary {
	if encodedSize(s) <= MaxEncodedBytes {
		return s
	}
	for len(s.FailureMessages) > 0 && encodedSize(s) > MaxEncodedBytes {
		s.FailureMessages, s.Truncated = s.FailureMessages[:len(s.FailureMessages)-1], true
	}
	if len(s.FailureMessages) == 0 {
		s.FailureMessages = nil
	}
	if encodedSize(s) <= MaxEncodedBytes {
		return s
	}
	s.CompilerErrors = append([]Location(nil), s.CompilerErrors...)
	for i := len(s.CompilerErrors) - 1; i >= 0 && encodedSize(s) > MaxEncodedBytes; i-- {
		if s.CompilerErrors[i].Message != "" {
			s.CompilerErrors[i].Message, s.Truncated = "", true
		}
	}
	return s
}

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
// unique names, unique positions, test failure messages that each explain a
// distinct failing test in FailingTests order, the charsets, no
// credential-shaped entry or message, and the encoded size bound.
func Valid(s Summary) bool {
	if s.AnalysisFailures != nil && (len(s.AnalysisFailures) == 0 || !ValidAnalysisFailures(s.AnalysisFailures) ||
		len(s.FailingTests) != 0 || len(s.CompilerErrors) != 0 || len(s.FailureMessages) != 0 || s.MissingDependencies) {
		// An analysis summary holds nothing else: a candidate-analysis
		// refusal is decided only after every test rule passed.
		return false
	}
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
		position := Position(l)
		if !ValidLocation(l) || seen[position] || CredentialShaped(l.Path) || (l.Message != "" && (!ValidMessage(l.Message) || CredentialShaped(l.Message))) {
			return false
		}
		seen[position] = true
	}
	if len(s.FailureMessages) > MaxFailureMessages {
		return false
	}
	next := 0 // FailingTests index after the last explained name
	for _, m := range s.FailureMessages {
		for next < len(s.FailingTests) && s.FailingTests[next] != m.Test {
			next++
		}
		if next == len(s.FailingTests) || (m.Type != "" && (!ValidName(m.Type) || CredentialShaped(m.Type))) || !ValidTestMessage(m.Message) || CredentialShaped(m.Message) {
			return false
		}
		next++
	}
	return encodedSize(s) <= MaxEncodedBytes
}

// Position is a location without its message: two errors at one position
// are one entry.
func Position(l Location) Location { return Location{Path: l.Path, Line: l.Line, Column: l.Column} }

// Empty is the summary of a refusal that carries no detail: no failing test,
// no compiler error, no missing dependency and nothing dropped. A
// missing-tests refusal (docs/operations/verification-repair.md) records it,
// so its repair's feedback holds nothing derived from the candidate.
func Empty() Summary { return Summary{FailingTests: []string{}, CompilerErrors: []Location{}} }

// IsEmpty reports whether s is exactly Empty.
func IsEmpty(s Summary) bool {
	return s.FailingTests != nil && s.CompilerErrors != nil && len(s.FailingTests) == 0 && len(s.CompilerErrors) == 0 && len(s.FailureMessages) == 0 && !s.MissingDependencies && !s.Truncated &&
		len(s.AnalysisFailures) == 0
}
