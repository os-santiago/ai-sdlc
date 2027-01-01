package repositorytests

import (
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/secretscan"
)

// FailureSummary is the structured, deterministic detail of a failed
// candidate run, for a later repair generation (docs/operations/
// verification-failure-summary.md): which tests failed and with which
// bounded failure message, where the compiler stopped and with which bounded
// compiler message, and whether a dependency was missing from the offline
// cache. It holds names, locations, sanitized compiler messages and
// sanitized test failure messages only, never other output. The shape and its
// validation live in the leaf package failuresummary, so the repair
// derivation and the worker share them.
//
// Trust boundary: test names and paths are repository data (the candidate's
// included). They are bounded, restricted to a strict identifier charset
// (an entry with any other byte is dropped, never rewritten) and validated
// again by ParseRun and by the verifier. A compiler message is cut to
// failuresummary.MaxMessage bytes of a printable ASCII allowlist, dropped
// when it carries a secret, and remains untrusted prose; so is a test failure
// message (testFailure), from the report. The summary is never evidence:
// Decide ignores it.
type FailureSummary = failuresummary.Summary

// SourceLocation is a compiler error's file, position and bounded message
// (failuresummary.Location).
type SourceLocation = failuresummary.Location

// Bounds of a FailureSummary.
const (
	MaxFailingTests   = failuresummary.MaxFailingTests
	MaxCompilerErrors = failuresummary.MaxCompilerErrors
	MaxFailureName    = failuresummary.MaxName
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

// LocateArgument is the runner's optional last argument (after summarize)
// for a run that should carry CompileErrors (when it fails) and Classes
// (when it has a report).
const LocateArgument = "locate"

// Locates reports whether a run carries CompileErrors and Classes: the cross
// run, whose compile failure the compile-failure rule of Decide reads, and
// the candidate run, whose test classes it maps to the compiler's files. It
// is evidence, so every installation passes the argument.
func Locates(run string) bool { return run == RunCross || run == RunCandidate }

var (
	// Compiler error lines: Maven's javac/kotlinc/scalac form, Go's, and
	// TypeScript's. The last group is the message on the same line (tsc's
	// keeps its "TSnnnn:" code); continuation lines are never read.
	mavenCompile = regexp.MustCompile(`^\[ERROR\] (\S+\.(?:java|kt|scala|groovy)):\[([0-9]{1,8})(?:,([0-9]{1,6}))?\](.*)$`)
	goCompile    = regexp.MustCompile(`^(\S+\.go):([0-9]{1,8}):([0-9]{1,6}): (.*)$`)
	tsCompile    = regexp.MustCompile(`^(\S+\.tsx?)\(([0-9]{1,8}),([0-9]{1,6})\): error (TS[0-9]+.*)$`)
	// With locate, a line the patterns above do not name a file from makes
	// CompileErrors incomplete when it looks like a compiler diagnostic: an
	// error marker ("[ERROR]", the word "error", kotlinc's "e: ") together
	// with a source file reference followed by a position (".java:12",
	// ".kt: (12, 5)", ".ts(1,2)", ".scala:[3"). That covers the known forms
	// the patterns miss (white space in the path, javac's and kotlinc's own
	// forms, Maven's kotlin and zinc forms, ts-jest's "file:l:c - error TS")
	// and any similar one, so an error the collector cannot name never passes
	// for one it has named. A test output line that looks the same also
	// makes the list incomplete: the rule then refuses, the safe side.
	errorMarker = regexp.MustCompile(`\[ERROR\]|(?i:\berror\b)|^e: `)
	sourceRef   = regexp.MustCompile(`\.(?:java|kts?|scala|groovy|go|[cm]?[jt]sx?)(?::\s?\(|:\[|:|\()\s*[0-9]`)
	// goNearMiss is Go's form, which has no error marker, with white space
	// in the path.
	goNearMiss = regexp.MustCompile(`^.+\.go:[0-9]+:[0-9]+: `)
	// compilerCap is a compiler saying it stopped listing errors (Go's
	// "too many errors", javac's "only showing the first N errors").
	compilerCap = regexp.MustCompile(`too many errors|only showing the first`)
	// Python test-collection errors (issue #1832): standard traceback File
	// frames, pytest short traceback frames, and SyntaxError/ImportError lines.
	pyFileLine            = regexp.MustCompile(`^(?:E\s+)?\s*File "([^"]+\.py)", line ([0-9]{1,8})\b`)
	pyShortFrame          = regexp.MustCompile(`^(\S+\.py):([0-9]{1,8}):(?:\s|$)`)
	pyUnittestDiscovery   = regexp.MustCompile(`^ImportError:\s*Failed to import test module:\s*`)
	pySyntaxErr           = regexp.MustCompile(`^(?:E\s+)?(?:SyntaxError|IndentationError|TabError):\s*(.*)$`)
	pyImportErr           = regexp.MustCompile(`^(?:E\s+)?(?:ImportError|ModuleNotFoundError):\s*(.*)$`)
	pyOtherErr            = regexp.MustCompile(`^(?:E\s+)?(?:[A-Za-z_][A-Za-z0-9_]*\.)*[A-Z][A-Za-z0-9_]*(?:Error|Exception)(?::.*)?$`)
	pyPytestFailures      = regexp.MustCompile(`^=+ FAILURES =+$`)
	pyPytestFailed        = regexp.MustCompile(`^FAILED\s+\S+::`)
	pyUnittestErrorHeader = regexp.MustCompile(`^(?:ERROR|FAIL):\s+\S+\s+\([^)]+\)(?:\s|$)`)
	pyUnittestVerbosePass = regexp.MustCompile(`\s+\.\.\.\s+ok$`)
)

// MissingDependencyMarkers are the output phrases of an offline resolution
// failure for an artifact absent from the sealed cache: Maven's resolver
// ("... in offline mode and the artifact ... has not been downloaded from it
// before") and the Quarkus bootstrap's, which resolves an extension's
// deployment artifact at build time ("Failed to collect dependencies of
// ...: either its POM could not be resolved from the available Maven
// repositories ...", issue #1082). The CI tool's maven tasks
// (deploy/tekton-ci/ci/task-maven-build-test.yaml and
// task-maven-dependencies.yaml) grep the same fixed strings for their
// missingDependencies, and a test holds them equal, so build_test and
// verification agree on what a missing dependency is.
var MissingDependencyMarkers = []string{
	"has not been downloaded from it before",
	"could not be resolved from the available Maven repositories",
}

// missingDependencyLine reports whether an output line carries one of
// MissingDependencyMarkers.
func missingDependencyLine(text string) bool {
	for _, marker := range MissingDependencyMarkers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// ValidFailureSummary checks a summary's shape: bounded, sorted, unique and
// charset-restricted entries without a credential-shaped part, and non-nil
// lists.
func ValidFailureSummary(s FailureSummary) bool { return failuresummary.Valid(s) }

func validLocation(l SourceLocation) bool { return failuresummary.ValidLocation(l) }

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

// FilterFailureSummary drops every entry SensitiveFailureEntry flags (a test
// name, a compiler error's or an analysis finding's path), and
// every compiler message it flags (keeping the location), and marks the
// summary truncated when it dropped one. The verifier applies it again with
// the manifest's literals before recording, and the orchestrator and the
// worker before a repair reads it.
func FilterFailureSummary(s FailureSummary, literals []string) FailureSummary {
	out := FailureSummary{FailingTests: []string{}, CompilerErrors: []SourceLocation{}, MissingDependencies: s.MissingDependencies, Truncated: s.Truncated}
	kept := map[string]bool{}
	for _, name := range s.FailingTests {
		if SensitiveFailureEntry(name, literals) {
			out.Truncated = true
			continue
		}
		out.FailingTests = append(out.FailingTests, name)
		kept[name] = true
	}
	for _, m := range s.FailureMessages {
		if !kept[m.Test] || SensitiveFailureEntry(m.Message, literals) {
			out.Truncated = true
			continue
		}
		if m.Type != "" && SensitiveFailureEntry(m.Type, literals) {
			m.Type, out.Truncated = "", true
		}
		out.FailureMessages = append(out.FailureMessages, m)
	}
	for _, l := range s.CompilerErrors {
		if SensitiveFailureEntry(l.Path, literals) {
			out.Truncated = true
			continue
		}
		if l.Message != "" && SensitiveFailureEntry(l.Message, literals) {
			l.Message, out.Truncated = "", true
		}
		out.CompilerErrors = append(out.CompilerErrors, l)
	}
	// An analysis summary (issue #1872) keeps every failed command, its
	// index and exit code; only its findings' paths are repository data.
	for _, a := range s.AnalysisFailures {
		kept := failuresummary.AnalysisFailure{Command: a.Command, ExitCode: a.ExitCode, Findings: []failuresummary.AnalysisFinding{}}
		for _, f := range a.Findings {
			if SensitiveFailureEntry(f.Path, literals) {
				out.Truncated = true
				continue
			}
			kept.Findings = append(kept.Findings, f)
		}
		out.AnalysisFailures = append(out.AnalysisFailures, kept)
	}
	return out
}

// failureCollector builds a FailureSummary from the test command's output
// lines, as they stream, and the report's failing cases.
type failureCollector struct {
	workspace string
	// workingDir is the command's directory relative to the workspace
	// (Verification.WorkingDir), where relative compiler paths start.
	workingDir string
	literals   []string
	names      map[string]bool
	// messages holds the first failure message of each failing name.
	messages  map[string]failuresummary.TestFailure
	locations []SourceLocation
	seen      map[SourceLocation]bool // by position (failuresummary.Position)
	missing   bool
	truncated bool
	// missing records a missing-dependency line kept whole, markerCut one
	// cut at the capture bound (its tail, which could hold anything, is
	// gone), and compiler any sign of a compiler error (a named location, a
	// cap, an error line the patterns miss): MissingDependencies reads all
	// three (issue #1092).
	markerCut bool
	compiler  bool
	// files and filesTruncated build CompileErrors, only when locate is set.
	locate         bool
	files          map[string]bool
	filesTruncated bool
	// Python collection error tracking (issue #1832).
	lastPyFile          string
	lastPyLine          int
	lastPyInside        bool
	hasPyFrame          bool
	collectionKind      string
	collectionFiles     map[string]bool
	collectionTruncated bool
}

func newFailureCollector(workspace string, literals []string) *failureCollector {
	return &failureCollector{workspace: workspace, literals: literals, names: map[string]bool{}, messages: map[string]failuresummary.TestFailure{},
		seen: map[SourceLocation]bool{}, files: map[string]bool{}, collectionFiles: map[string]bool{}}
}

// line inspects one output line (terminal escapes already removed). A line
// cut at the capture bound (cut) still names its compiler file, whose
// location comes first, but is kept out of the FailureSummary: its message
// is gone.
func (f *failureCollector) line(text string, cut bool) {
	if missingDependencyLine(text) {
		if !cut {
			f.missing = true
		} else {
			f.markerCut = true
			if f.locate {
				f.filesTruncated = true
			}
		}
	}
	f.pythonCollectionLine(text, cut)
	var m []string
	for _, pattern := range []*regexp.Regexp{mavenCompile, goCompile, tsCompile} {
		if m = pattern.FindStringSubmatch(text); m != nil {
			break
		}
	}
	if f.locate && (compilerCap.MatchString(text) || strings.LastIndex(text, "[ERROR]") > 0) {
		// A cap hides errors; an "[ERROR]" glued after other output can be
		// a real error line the patterns, anchored at the line start, miss.
		f.filesTruncated, f.compiler = true, true
	}
	if m == nil {
		if f.locate && (errorMarker.MatchString(text) && sourceRef.MatchString(text) || goNearMiss.MatchString(text)) {
			f.filesTruncated, f.compiler = true, true
		}
		return
	}
	f.compiler = true
	name, inside := f.relative(m[1])
	if f.locate {
		f.file(name, inside)
	}
	if cut {
		return
	}
	l := SourceLocation{Path: name}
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
		l.Message = f.message(m[4])
		f.locations = append(f.locations, l)
	}
}

// message is the bounded message of a kept compiler error: the workspace
// prefix removed from any path in it, white space collapsed, cut to
// failuresummary.MaxMessage bytes, and dropped when it has a byte outside the
// charset or carries a secret. Secrets are checked on the text as printed
// and as kept, so a cut can neither hide a secret from the check (a long
// encoded run cut below the scanner's threshold) nor keep part of one.
func (f *failureCollector) message(raw string) string {
	raw = strings.ReplaceAll(raw, path.Clean(f.workspace)+"/", "")
	kept, cut := failuresummary.CleanMessage(raw)
	if cut {
		f.truncated = true
	}
	if kept == "" {
		return ""
	}
	if SensitiveFailureEntry(raw, f.literals) || SensitiveFailureEntry(strings.Join(strings.Fields(raw), " "), f.literals) || SensitiveFailureEntry(kept, f.literals) {
		f.truncated = true
		return ""
	}
	return kept
}

// file records one compiler error's file for CompileErrors. A file outside
// the workspace, invalid, credential-shaped or beyond the bound makes the set
// incomplete instead.
func (f *failureCollector) file(name string, inside bool) {
	switch {
	case !inside:
		// Checked before deduplication: a file outside the workspace can
		// share its bare name with a repository file already recorded.
		f.filesTruncated = true
	case f.files[name]:
	case !validLocation(SourceLocation{Path: name, Line: 1}) || SensitiveFailureEntry(name, f.literals) || len(f.files) == MaxCompileErrorFiles:
		f.filesTruncated = true
	default:
		f.files[name] = true
	}
}

// isVenvPath reports whether a workspace-relative path lies inside a Python
// virtual environment or site-packages tree rather than repository source.
func isVenvPath(rel string) bool {
	return strings.HasPrefix(rel, ".venv/") || strings.HasPrefix(rel, "venv/") || strings.Contains(rel, "/site-packages/") || strings.HasPrefix(rel, "site-packages/")
}

// pythonCollectionLine tracks Python traceback frames and SyntaxError /
// ImportError lines for Run.CollectionError (issue #1832) and FailureSummary.
func (f *failureCollector) pythonCollectionLine(text string, cut bool) {
	// Runtime test execution markers mean collection already succeeded (or
	// tests ran alongside errors); mark collection evidence incomplete so a
	// runtime ImportError/SyntaxError never overrides an infrastructure stop.
	if pyPytestFailures.MatchString(text) || pyPytestFailed.MatchString(text) ||
		pyUnittestVerbosePass.MatchString(text) ||
		(pyUnittestErrorHeader.MatchString(text) && !strings.Contains(text, "unittest.loader._FailedTest")) {
		if f.locate {
			f.collectionTruncated = true
		}
		return
	}
	// unittest.loader._FailedTest prints a wrapper ImportError line before
	// the real traceback; ignore the wrapper so the inner SyntaxError or
	// ImportError and its frame are captured cleanly.
	if pyUnittestDiscovery.MatchString(text) {
		return
	}
	if m := pyFileLine.FindStringSubmatch(text); m != nil {
		name, inside := f.relative(m[1])
		if inside && isVenvPath(name) {
			inside = false
		}
		line, _ := strconv.Atoi(m[2])
		f.lastPyFile, f.lastPyLine, f.lastPyInside, f.hasPyFrame = name, line, inside, true
		return
	}
	if m := pyShortFrame.FindStringSubmatch(text); m != nil {
		name, inside := f.relative(m[1])
		if inside && isVenvPath(name) {
			inside = false
		}
		line, _ := strconv.Atoi(m[2])
		f.lastPyFile, f.lastPyLine, f.lastPyInside, f.hasPyFrame = name, line, inside, true
		return
	}
	kind, msg := "", ""
	if m := pySyntaxErr.FindStringSubmatch(text); m != nil {
		kind, msg = CollectionErrorSyntax, m[1]
	} else if m := pyImportErr.FindStringSubmatch(text); m != nil {
		kind, msg = CollectionErrorImport, m[1]
	} else {
		// Any other Python exception closing a traceback means collection had
		// an error outside SyntaxError/ImportError (possibly in an untouched
		// file), so fail closed by marking collection evidence truncated.
		if f.locate && f.hasPyFrame && pyOtherErr.MatchString(text) {
			f.collectionTruncated = true
			f.lastPyFile, f.lastPyLine, f.lastPyInside, f.hasPyFrame = "", 0, false, false
		}
		return
	}
	if f.locate {
		if f.collectionKind == "" {
			f.collectionKind = kind
		} else if f.collectionKind != kind {
			f.collectionTruncated = true
		}
		if cut || !f.hasPyFrame || !f.lastPyInside {
			f.collectionTruncated = true
		} else {
			name := f.lastPyFile
			switch {
			case f.collectionFiles[name]:
			case !validLocation(SourceLocation{Path: name, Line: 1}) || SensitiveFailureEntry(name, f.literals) || len(f.collectionFiles) == MaxCompileErrorFiles:
				f.collectionTruncated = true
			default:
				f.collectionFiles[name] = true
			}
		}
	}
	if !cut && f.hasPyFrame && f.lastPyInside {
		l := SourceLocation{Path: f.lastPyFile, Line: f.lastPyLine}
		switch {
		case f.seen[l]:
		case !validLocation(l) || SensitiveFailureEntry(l.Path, f.literals) || len(f.locations) == MaxCompilerErrors:
			f.truncated = true
		default:
			f.seen[l] = true
			if msg != "" {
				l.Message = f.message(kind + ": " + msg)
			} else {
				l.Message = f.message(kind)
			}
			f.locations = append(f.locations, l)
		}
	}
	f.lastPyFile, f.lastPyLine, f.lastPyInside, f.hasPyFrame = "", 0, false, false
}

// collectionError returns the CollectionError of a failed run, or nil when its
// output named no Python collection error.
func (f *failureCollector) collectionError() *CollectionError {
	if f.collectionKind == "" {
		return nil
	}
	c := &CollectionError{
		Kind:      f.collectionKind,
		Files:     make([]string, 0, len(f.collectionFiles)),
		Truncated: f.collectionTruncated,
	}
	for name := range f.collectionFiles {
		c.Files = append(c.Files, name)
	}
	sort.Strings(c.Files)
	return c
}

// compileErrors returns the CompileErrors of a failed run, or nil when its
// output named no compiler error. A missing dependency makes it incomplete:
// the compiler may not have reached every module.
func (f *failureCollector) compileErrors() *CompileErrors {
	if len(f.files) == 0 && !f.filesTruncated {
		return nil
	}
	c := &CompileErrors{Files: make([]string, 0, len(f.files)), Truncated: f.filesTruncated || f.missing}
	for name := range f.files {
		c.Files = append(c.Files, name)
	}
	sort.Strings(c.Files)
	return c
}

// missingDependencies reports whether a failed run's output named an
// artifact missing from the offline cache (MissingDependencyMarkers) on a
// line the capture kept whole, cut no marker line, and showed no sign of a
// compiler error at all: the condition under which the CI tool's build_test
// runs its base-dependency check (MavenSummary.MissingDependencies without a
// compiler error), made strict about the capture bound. A marker line cut at
// maxCapturedLine bytes lost its tail, so the evidence is incomplete and the
// failure stays a candidate failure (issue #1092). See Run.MissingDependencies
// for its trust boundary.
func (f *failureCollector) missingDependencies() bool {
	return f.missing && !f.markerCut && !f.compiler && len(f.files) == 0
}

// relative names a compiler path: relative to the repository root when it is
// inside the workspace, else only the file name (inside is then false). A
// relative path starts at the command's working directory; one that leaves
// the workspace is returned cleaned (and so invalid) with inside false.
func (f *failureCollector) relative(name string) (string, bool) {
	return relativePath(f.workspace, f.workingDir, name)
}

// relativePath is failureCollector.relative for a workspace and a command
// working directory (also the analysis findings').
func relativePath(workspace, workingDir, name string) (string, bool) {
	name = strings.TrimPrefix(name, "./")
	if path.IsAbs(name) {
		if rest, ok := strings.CutPrefix(path.Clean(name), path.Clean(workspace)+"/"); ok {
			return rest, true
		}
		return path.Base(name), false
	}
	joined := path.Join(workingDir, name)
	if joined == ".." || strings.HasPrefix(joined, "../") {
		return path.Clean(name), false
	}
	return joined, true
}

// failingCase records one failing report case and the first failure message
// of its name.
func (f *failureCollector) failingCase(classname, name string, failure caseFailure) {
	full := name
	if classname != "" {
		full = classname + "." + name
	}
	if !failuresummary.ValidName(full) || SensitiveFailureEntry(full, f.literals) {
		f.truncated = true
		return
	}
	f.names[full] = true
	if _, ok := f.messages[full]; !ok {
		if m, ok := f.testFailure(full, classname, failure); ok {
			f.messages[full] = m
		}
	}
}

// failureText composes a failure's message as reported: the message
// attribute, or without one the first lines of the body that are not stack
// frames, then the test's own first stack frame ("at <class>.<method>(<file>:
// <line>)"), which locates the failing assertion. cut reports body lines
// dropped beyond failuresummary.MaxTestMessageLines.
func failureText(classname string, failure caseFailure) (text string, cut bool) {
	var lines []string
	attribute := strings.TrimSpace(failure.message) != ""
	if attribute {
		lines = append(lines, failure.message)
	}
	frame := ""
	for _, line := range strings.Split(failure.body, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "at "):
			if frame == "" && classname != "" && strings.HasPrefix(trimmed, "at "+classname+".") {
				frame = trimmed
			}
		case strings.HasPrefix(trimmed, "... ") && strings.HasSuffix(trimmed, " more"):
		case !attribute && trimmed != "":
			if len(lines) == failuresummary.MaxTestMessageLines {
				cut = true
				continue
			}
			lines = append(lines, trimmed)
		}
	}
	if frame != "" {
		lines = append(lines, frame)
	}
	return strings.Join(lines, "\n"), cut
}

// neutralizedEscape is a terminal CSI sequence whose escape byte, which XML
// 1.0 does not allow, the report reader replaced with illegalPlaceholder.
var neutralizedEscape = regexp.MustCompile(illegalPlaceholder + `\[[0-?]*[ -/]*[@-~]`)

// testFailure is the bounded failure message of a kept failing name: the
// workspace prefix removed from any path in it, terminal escapes removed,
// cleaned by failuresummary.CleanTestMessage, and dropped when it carries a
// secret, checked on the text as reported and as kept. A type that is not a
// valid name or carries a secret is dropped alone. A cut capture, dropped
// body lines, a cleaning cut or a drop marks the summary truncated.
func (f *failureCollector) testFailure(test, classname string, failure caseFailure) (failuresummary.TestFailure, bool) {
	text, bodyCut := failureText(classname, failure)
	raw := strings.ReplaceAll(text, path.Clean(f.workspace)+"/", "")
	raw = terminalEscape.ReplaceAllString(neutralizedEscape.ReplaceAllString(strings.ReplaceAll(raw, "\r", ""), ""), "")
	kept, cut := failuresummary.CleanTestMessage(raw)
	if cut || bodyCut || failure.cut {
		f.truncated = true
	}
	if kept == "" {
		return failuresummary.TestFailure{}, false
	}
	if SensitiveFailureEntry(raw, f.literals) || SensitiveFailureEntry(kept, f.literals) {
		f.truncated = true
		return failuresummary.TestFailure{}, false
	}
	m := failuresummary.TestFailure{Test: test, Message: kept}
	if kind := strings.TrimSpace(failure.kind); kind != "" {
		if failuresummary.ValidName(kind) && !SensitiveFailureEntry(kind, f.literals) {
			m.Type = kind
		} else {
			f.truncated = true
		}
	}
	return m, true
}

// summary returns the bounded summary: the first MaxFailingTests names in
// byte order with their failure messages and the first MaxCompilerErrors
// locations in output order, with messages dropped from the last (test
// failure messages first) until it fits failuresummary.MaxEncodedBytes.
func (f *failureCollector) summary() *FailureSummary {
	s := &FailureSummary{FailingTests: make([]string, 0, len(f.names)), CompilerErrors: append([]SourceLocation{}, f.locations...), MissingDependencies: f.missing, Truncated: f.truncated}
	for name := range f.names {
		s.FailingTests = append(s.FailingTests, name)
	}
	sort.Strings(s.FailingTests)
	if len(s.FailingTests) > MaxFailingTests {
		s.FailingTests, s.Truncated = s.FailingTests[:MaxFailingTests], true
	}
	for _, name := range s.FailingTests {
		if m, ok := f.messages[name]; ok {
			s.FailureMessages = append(s.FailureMessages, m)
		}
	}
	fitted := failuresummary.Fit(*s)
	return &fitted
}
