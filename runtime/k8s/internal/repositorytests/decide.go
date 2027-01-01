// Package repositorytests decides behaviour verification from a repository's
// own test suite, run by the sandboxed verifier against three trees:
//
//   - baseline:  the base revision;
//   - cross:     the base revision with only the candidate's test files;
//   - candidate: the candidate revision, run Repeat times.
//
// It is pure: it reads bounded runner results and the candidate delta, never
// the network, the cluster or repository files.
package repositorytests

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

// Recipe names this verification plug-in in commands and manifests.
const Recipe = "repository-tests/v1"

// RulesVersion names the decision rules below; a change to them must change
// it, so commands signed under the old rules no longer verify. The analysis
// rule did not change it: it applies only to manifests with analysis, whose
// new manifest digest the signed authority revision already binds. v2 adds
// the compile-failure rule (see CompileErrors); v3 accepts a dependency
// version update of a pom.xml (see Change.VersionOnly); v4 also accepts a
// property version update of a pom.xml (project.PropertyReferencesIsolated);
// v5 adds the dependency maintenance rule (see DecideWith), which applies
// only when the installation enables it (Policy) and otherwise decides
// exactly as v4; v6 adds the missing-dependency rule (see
// CandidateDependenciesUnavailable), which stops a candidate run that failed
// only because the offline cache lacks an artifact its dependency version
// update needs instead of refusing it as "candidate-failed"; v7 adds the
// already-satisfied rule (see AlreadySatisfied), which names a test-only
// candidate whose new tests already pass on the base code instead of
// refusing it as the repairable "no-failing-test"; v8 narrows the
// missing-dependency rule (issue #1092): a candidate run killed by a signal
// (exit code 128 or above, for example 137 after an OOM kill) or whose
// output capture cut a missing-dependency line no longer qualifies, so it
// stays "candidate-failed"; v9 adds the infrastructure kill rule (issue
// #1303, see VerificationTimeout): a baseline, cross or candidate run the
// runner observed being killed by the verification timeout or the
// out-of-memory killer stops the verification as an infrastructure outcome
// instead of deciding on its partial evidence (a repairable
// "candidate-failed", a "no-failing-test", or a pass checked against a
// partial baseline report); v10 adds the baseline noise rule (issue #1317,
// see Decide): a test that already fails in the baseline report, or an
// existing test the candidate did not change whose result differs between
// the baseline and the cross run, is never fail-to-pass evidence; v11 adds
// Summary.ExecutedTestFiles (issue #1022): the changed test files the
// candidate report shows at least one passing case of, which the independent
// review's level substitution rule lets stand in for a stronger level, and
// Summary.ExecutedTestFilesUnmatched. It changes no outcome, only the
// summary the proof binds; v12 narrows the already-satisfied rule (issue
// #1337): a test-only candidate that deletes or disables a test of the
// baseline report, or removes a line from a test file it modifies
// (Change.RemovesLines), is never already satisfied, since a weakened test
// is no evidence. It stays "no-failing-test", as before decide/v7. v12 also
// accepts, as already-satisfied evidence of its own kind
// (EvidenceModifiedFiles), test files the candidate modified only by adding
// lines whose tests all ran and passed on the base code and on the
// candidate (modifiedEvidence), without a new test identity; v13 accepts an
// advised dependency override (issue #1531, BuildTreesWith): for an issue
// whose marker names it, one BOM import added ahead of every import of the
// named pom.xml, which is never an upgrade for the maintenance rule; v14
// adds the collection-failure rule (issue #1870, see CollectionErrorModules): a
// new test of a changed Python test file whose module could not be
// collected on the base code (a pytest collection error in the cross run)
// counts as failing on the base code; it also refines the infrastructure kill
// rule's precedence (issue #1832): when a baseline or cross run was killed,
// but every candidate repetition completed and failed deterministically at
// test collection with the same SyntaxError or ImportError in the candidate's
// own changed files, decide "candidate-failed" (repairable) instead of
// stopping as infrastructure.
const RulesVersion = "decide/v14"

// AlreadySatisfied is the reason of a refusal that names an outcome rather
// than a defect of the candidate: the candidate changes only test files, and
// its new tests pass on the base code as on the candidate, so the requested
// behaviour appears to exist already (issue #1100). The verifier stops the
// work safely with this decision; it is not repairable (a repair generation
// cannot add behaviour the base already has, and its fixed missing-tests
// feedback would ask for a test that fails where nothing is missing). See
// DecideWith for when it applies. The decision is evidence, not proof that
// the issue is satisfied: trivially true or unrelated tests get it too.
// Since issue #1337 the verifier records it only on the independent
// reviewer's explicit confirmation (issue #1102); otherwise it records
// "no-failing-test" (Summary.AlreadySatisfiedEvidence decides whether that
// keeps a repair), and the operator confirms before closing the issue.
const AlreadySatisfied = project.AlreadySatisfied

// CandidateDependenciesUnavailable is the reason of a decision that neither
// passes nor refuses the candidate: its runs failed only because the offline
// cache (the base cache and its overlay) lacks an artifact the candidate's
// dependency version update needs (issue #1082). It is an infrastructure
// outcome: the verifier stops safely, the candidate is not repairable (a
// repair generation cannot add an artifact to the sealed overlay), and the
// work can be retried once an operator or the trusted resolution stage
// completes the overlay. See Decide for when it applies.
const CandidateDependenciesUnavailable = project.CandidateDependenciesUnavailable

// VerificationTimeout and VerificationOutOfMemory are the reasons of a
// decision that neither passes nor refuses the candidate because a run's
// evidence is incomplete (issue #1303): the runner observed the baseline,
// the cross run or a candidate repetition being killed, by the verification
// timeout (Run.TimedOut) or by the kernel's out-of-memory killer
// (Run.OutOfMemory). They are infrastructure outcomes, like
// CandidateDependenciesUnavailable: the verifier stops safely, records no
// refusal, failure record or repair, and the work can be retried once an
// operator has raised the manifest's timeoutSeconds or memory, or the
// cluster's load has eased. See Decide for when they apply.
const (
	VerificationTimeout     = project.VerificationTimeout
	VerificationOutOfMemory = project.VerificationOutOfMemory
)

// VerificationWindow is the reason of a verification stopped because the
// signed command's window ended while its runs were going (issue #1852). No
// decision reaches it: the verifier names the stop with it. It is an
// infrastructure outcome like VerificationTimeout: no refusal, failure
// record or repair.
const VerificationWindow = project.VerificationWindow

// InfrastructureReason reports whether a non-pass decision reason is an
// infrastructure outcome rather than a refusal of the candidate: the
// verifier then stops safely without recording a refusal.
func InfrastructureReason(reason string) bool {
	return reason == CandidateDependenciesUnavailable || reason == VerificationTimeout || reason == VerificationOutOfMemory ||
		reason == VerificationWindow
}

// DependencyMaintenance is the reason of a decision that passed by the
// dependency maintenance rule (see DecideWith) rather than by a test that
// fails on the base code. It is the only reason a passed decision carries.
const DependencyMaintenance = "dependency-maintenance"

// Policy is the installation's verification policy: operator configuration,
// never read from the repository's manifest, so a repository cannot relax
// its own gate. The zero value is the default policy.
type Policy struct {
	// DependencyMaintenance enables the dependency maintenance rule
	// (installer --verification-dependency-maintenance,
	// docs/architecture/generic-inner-loop.md#dependency-maintenance).
	DependencyMaintenance bool
}

// PassedReason reports whether reason is one a passed decision may carry:
// "" (a test fails on the base code) or DependencyMaintenance.
func PassedReason(reason string) bool {
	return reason == "" || reason == DependencyMaintenance
}

// Bounds of one runner result line (issue #1868).
//
// MaxTests is the most test cases one JUnit report may hold (counted with
// duplicates, see ParseJUnit) and the most Tests and Classes entries one
// result line may carry. It was 512, sized to a 96 KiB line, which refused
// the report of a mid-size repository (about 878 pytest cases) and left no
// verification able to decide.
//
// MaxResultBytes is derived from it, not chosen by hand: every test adds at
// most ResultBytesPerTest to a line, and every other field at its bound
// (Diagnostic, Failure, CompileErrors, Analysis and the fixed fields) fits
// ResultReserveBytes. The encoding and the 64-hex test identity are the
// same as at 512 cases; only the line is longer, so no digest is shortened
// and a controller built before this bound refuses a longer line
// (ErrResult) instead of misreading it. At MaxTests the bound is 1,331,200
// bytes (about 1.27 MiB); podtransport keeps a pod's log of at most
// project.MaxVerificationRepeat lines within the kubelet's default log
// rotation size.
const (
	MaxTests = 8192
	// ResultBytesPerTest is the most one test adds to a result line: its
	// Tests entry `"<64 hex>":"pass",` (74 bytes; every status has four
	// letters) and its Classes entry `"<64 hex>":"<16 hex>",` (86 bytes).
	ResultBytesPerTest = 74 + 86
	// ResultReserveBytes holds every field other than Tests and Classes at
	// its bound, and the two objects' keys and braces. It was 16 KiB until
	// the analysis findings (issue #1872), which add about 2.5 KiB at their
	// bound to a candidate line that may carry every other field too.
	ResultReserveBytes = 20 * 1024
	MaxResultBytes     = MaxTests*ResultBytesPerTest + ResultReserveBytes
)

var (
	ErrResult = errors.New("invalid repository test result")
	testID    = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// Status of one test case in a JUnit report.
const (
	Pass = "pass"
	Fail = "fail"
	Skip = "skip"
)

// Run is one runner result: the test command's exit code and, when the
// manifest declares a JUnit report, each test's status keyed by the sha256
// of its fully qualified name (names are repository data, never logged).
//
// A run of a manifest with analysis also carries, on its first result line
// only, each analysis command's exit code in manifest order. The field is
// omitted otherwise, so results without analysis are unchanged.
//
// A failed run (non-zero exit code) may also carry Diagnostic: a bounded,
// sanitized excerpt of the command's output for operators only (see
// MaxDiagnosticBytes). It is untrusted repository text and never evidence:
// Decide ignores it.
type Run struct {
	ExitCode   int               `json:"exitCode"`
	Tests      map[string]string `json:"tests,omitempty"`
	Analysis   []int             `json:"analysis,omitempty"`
	Diagnostic string            `json:"diagnostic,omitempty"`
	// AnalysisFindings is set only on a first result line whose analysis
	// failed, by a runner given SummarizeArgument: see AnalysisFindings
	// (issue #1872). Never evidence.
	AnalysisFindings *AnalysisFindings `json:"analysisFindings,omitempty"`
	// Failure is set only on a failed run of a runner given
	// SummarizeArgument: see FailureSummary. Never evidence.
	Failure *FailureSummary `json:"failure,omitempty"`
	// CompileErrors is set only on a failed run of a runner given
	// LocateArgument (the cross run) whose output named a compiler error.
	// Unlike Failure it is evidence: see CompileErrors.
	CompileErrors *CompileErrors `json:"compileErrors,omitempty"`
	// CollectionError is set only on a failed run of a runner given
	// LocateArgument whose output named a deterministic test collection
	// error (SyntaxError or ImportError, issue #1832). Like CompileErrors it
	// is evidence: Decide reads only the candidate runs', and only to turn
	// an infrastructure stop from a killed baseline/cross run into a
	// repairable "candidate-failed" refusal when every repetition fails with
	// the same error in the candidate's own changed files. Never passes.
	CollectionError *CollectionError `json:"collectionError,omitempty"`
	// Classes is set only on a run of a runner given LocateArgument whose
	// report has a case with a class: each such case's ClassKey by its test
	// identity. The compile-failure rule reads the candidate's.
	Classes map[string]string `json:"classes,omitempty"`
	// CollectionErrorModules is set only on a failed run of a runner given
	// LocateArgument (the cross run) whose report has a pytest collection
	// error (issue #1870, CollectionFailureMessage): each such case's test
	// identity, a failing test of Tests, keyed to the ClassKey of the
	// module it names. Its identities are never in Classes (the case has
	// no class), so a test adds at most one 16-hex entry to either map and
	// a line still fits MaxResultBytes. Like CompileErrors it is evidence
	// read from untrusted output: see the collection-failure rule in Decide.
	CollectionErrorModules map[string]string `json:"collectionErrorModules,omitempty"`
	// MissingDependencies is set only on a failed run of a runner given
	// LocateArgument whose output named an artifact missing from the
	// offline cache (MissingDependencyMarkers) on a line the capture kept
	// whole, cut no such line, and showed no sign of a compiler error
	// (issues #1082 and #1092). Like CompileErrors it is evidence, read from
	// untrusted output: Decide reads only the candidate runs', and only to
	// tell an infrastructure stop (CandidateDependenciesUnavailable) from a
	// repairable candidate failure. Its documentation explains why a forged
	// line grants no acceptance power.
	MissingDependencies bool `json:"missingDependencies,omitempty"`
	// TimedOut is set only on a run the runner itself killed because it
	// outlived the manifest's timeoutSeconds (its exit code is then 124). A
	// command that exits 124 on its own (for example through the coreutils
	// timeout tool) is not timed out. Decide stops such a verification as
	// VerificationTimeout (issue #1303).
	TimedOut bool `json:"timedOut,omitempty"`
	// OutOfMemory is set only on a failed run (non-zero exit code) during
	// which the kernel's out-of-memory killer killed a process of the tests
	// container: the oom_kill counter of the container's cgroup
	// (memory.events, which counts every OOM kill of the cgroup and its
	// descendants) grew across the run. An exit code alone (137, or 125 for
	// a command killed by a signal) never sets it, since a repository's test
	// can exit or be killed that way by itself. A runner that cannot read
	// the counter before and after the run never sets it, so the run is then
	// decided as before. Decide stops such a verification as
	// VerificationOutOfMemory (issue #1303).
	OutOfMemory bool `json:"outOfMemory,omitempty"`
	// Progress is the last test-runner progress percentage (0..100, e.g.
	// pytest's "[ 49%]") observed before a run timed out (issue #1832).
	// Operator-only diagnostic metadata: Decide ignores it.
	Progress *int `json:"progress,omitempty"`
}

// InfrastructureKill is the infrastructure decision a run's observed kill
// leads to: VerificationOutOfMemory when the out-of-memory killer killed a
// process of a failed run (also when the run then timed out: the kill is the
// more specific cause), VerificationTimeout when the runner's timeout killed
// it, otherwise "".
func (r Run) InfrastructureKill() string {
	switch {
	case r.OutOfMemory && r.ExitCode != 0:
		return VerificationOutOfMemory
	case r.TimedOut && r.ExitCode == 124:
		return VerificationTimeout
	}
	return ""
}

// classKey is a 16-hex digest of a slash-separated class path. Names are
// repository data, so only their digest leaves the runner.
func classKey(slashPath string) string {
	sum := sha256.Sum256([]byte("ai-sdlc.class/v1\x00" + slashPath))
	return hex.EncodeToString(sum[:8])
}

var classKeyPattern = regexp.MustCompile(`^[a-f0-9]{16}$`)

// ClassKey maps a JUnit classname to the key of the source file a class per
// file language (Java, Kotlin, Scala, Groovy) keeps it in: the outer class
// (before the first '$') with '.' read as '/', so "a.b.CTest$Inner" has the
// key of "a/b/CTest". It is "" for an empty class.
func ClassKey(classname string) string {
	outer, _, _ := strings.Cut(classname, "$")
	if outer == "" {
		return ""
	}
	return classKey(strings.ReplaceAll(outer, ".", "/"))
}

// fileClassKeys returns the keys a test class in the source file path may
// have: every trailing part of the path without its extension, so
// "m/src/test/java/a/b/CTest.java" yields the keys of "CTest", "b/CTest",
// "a/b/CTest", "java/a/b/CTest" and so on. The class's package then picks
// the right one, whatever the module and source root.
func fileClassKeys(file string, keys map[string]bool) {
	if dot := strings.LastIndexByte(file, '.'); dot > strings.LastIndexByte(file, '/') {
		file = file[:dot]
	}
	parts := strings.Split(file, "/")
	for i := range parts {
		keys[classKey(strings.Join(parts[i:], "/"))] = true
	}
}

// Test source extensions the baseline noise rule maps to classes
// (changedTestClassKeys): class-per-file languages, whose classes map
// through fileClassKeys (a pytest module too, whose classname is the
// dotted module path: "tests.test_foo" for a module function), and
// languages whose JUnit classname is the test file's own path (Vitest and
// Jest reporters write "src/foo.test.ts"). Go and pytest reporters never
// write a file path as the classname, so ".go" and ".py" are no path
// extensions (issue #1321).
var (
	classFileExtensions = map[string]bool{".java": true, ".kt": true, ".scala": true, ".groovy": true, ".py": true}
	pathFileExtensions  = map[string]bool{".js": true, ".jsx": true, ".mjs": true, ".cjs": true, ".ts": true, ".tsx": true,
		".mts": true, ".cts": true}
)

// changedTestClassKeys adds the keys a test class of the changed test file
// may have, for the baseline noise rule: fileClassKeys for a class-per-file
// source, and, for a source whose classname is a path, the key of every
// trailing part of the path with its extension (the classname
// "src/foo.test.ts" has ClassKey("src/foo.test.ts"); a trailing part covers
// a reporter rooted in a subdirectory). The match is on whole path
// components, so a classname that is only a byte suffix of the file
// ("oo.test.ts" of "src/foo.test.ts") never maps. Any other file, a test
// resource or helper data, adds nothing: a resource named after a class
// must not bring that class's test back as evidence. Unlike fileClassKeys
// for the compile-failure rule, which reads the compiler's own files, the
// noise rule reads the delta, whose test globs also match resources.
//
// Residual over-matching remains (issue #1321): a classname equal to a
// trailing part maps to any file that ends with it, not only to the test's
// own file. A basename-only JS reporter classname ("foo.test.ts") matches
// a changed "*/foo.test.ts" of any directory; a Python dotted suffix
// ("x.test_a") matches a changed "*/x/test_a.py"; and the '.' of a
// classname folds to '/', so a dotted classname also maps to a changed
// file of another language ("tests.test_x" to "*/tests/test_x.java"). Each
// case needs the candidate to change a test source whose trailing
// components equal the classname, and the reviewer sees that change in
// Summary.ChangedTestFiles.
func changedTestClassKeys(file string, keys map[string]bool) {
	slash, dot := strings.LastIndexByte(file, '/'), strings.LastIndexByte(file, '.')
	if dot <= slash {
		return
	}
	extension := file[dot:]
	if classFileExtensions[extension] {
		fileClassKeys(file, keys)
	}
	if pathFileExtensions[extension] {
		parts := strings.Split(file, "/")
		for i := range parts {
			keys[ClassKey(strings.Join(parts[i:], "/"))] = true
		}
	}
}

// MaxCompileErrorFiles bounds the files a CompileErrors lists. With every
// file at failuresummary.MaxName bytes, the list fits ResultReserveBytes
// with the other optional fields, so a cross result at MaxTests still fits
// MaxResultBytes.
const MaxCompileErrorFiles = 16

// CompileErrors is the set of repository files the compiler reported an
// error in during a failed cross run: sorted, unique, clean relative paths.
// Truncated means the set may be incomplete: an error named a file outside
// the workspace, a path outside the allowed charset or credential-shaped, more
// than MaxCompileErrorFiles files, or a dependency missing from the offline
// cache. Decide uses it only when it is complete.
//
// Trust boundary: the paths are read from the output of a run that executes
// the candidate's test files, so a test that runs can print a forged
// compiler error line. A forged line can only add files, which never makes
// the compile-failure rule apply to a run whose real errors it would refuse;
// Decide's documentation explains why the remaining cases add no acceptance
// power. Paths are repository data, never logged.
type CompileErrors struct {
	Files     []string `json:"files"`
	Truncated bool     `json:"truncated"`
}

// validCompileErrors checks the shape: a non-nil, bounded, sorted, unique
// list of clean paths without a credential-shaped one, empty only when
// truncated.
func validCompileErrors(c CompileErrors) bool {
	if c.Files == nil || len(c.Files) > MaxCompileErrorFiles || (len(c.Files) == 0 && !c.Truncated) {
		return false
	}
	for i, file := range c.Files {
		if !validLocation(SourceLocation{Path: file, Line: 1}) || failuresummary.CredentialShaped(file) || (i > 0 && c.Files[i-1] >= file) {
			return false
		}
	}
	return true
}

// Kinds of deterministic test collection errors (CollectionError.Kind).
const (
	CollectionErrorSyntax = "SyntaxError"
	CollectionErrorImport = "ImportError"
)

// CollectionError is the deterministic test collection error observed during a
// failed run (issue #1832): Kind ("SyntaxError" or "ImportError") and the
// sorted, unique, clean relative workspace paths where it was raised.
// Truncated means the error set may be incomplete (mixed kinds, a file outside
// the workspace, beyond MaxCompileErrorFiles, or a cut output line); Decide
// uses it only when complete.
type CollectionError struct {
	Kind      string   `json:"kind"`
	Files     []string `json:"files"`
	Truncated bool     `json:"truncated,omitempty"`
}

func validCollectionError(c CollectionError) bool {
	if (c.Kind != CollectionErrorSyntax && c.Kind != CollectionErrorImport) ||
		c.Files == nil || len(c.Files) > MaxCompileErrorFiles || (len(c.Files) == 0 && !c.Truncated) {
		return false
	}
	for i, file := range c.Files {
		if !validLocation(SourceLocation{Path: file, Line: 1}) || failuresummary.CredentialShaped(file) || (i > 0 && c.Files[i-1] >= file) {
			return false
		}
	}
	return true
}

// ParseRun accepts exactly one bounded runner result; the exit code must be
// stated explicitly, so a missing value can never read as success.
func ParseRun(raw []byte) (Run, error) {
	var r Run
	var fields map[string]json.RawMessage
	if len(raw) == 0 || len(raw) > MaxResultBytes || authority.DecodeStrict(raw, &r) != nil ||
		json.Unmarshal(raw, &fields) != nil || fields["exitCode"] == nil || string(fields["exitCode"]) == "null" ||
		r.ExitCode < 0 || r.ExitCode > 255 || len(r.Tests) > MaxTests || len(r.Analysis) > project.MaxAnalysisCommands {
		return Run{}, ErrResult
	}
	// Only a failed run explains itself, within the diagnostic's shape.
	if r.Diagnostic != "" && (r.ExitCode == 0 || !validDiagnostic(r.Diagnostic)) {
		return Run{}, ErrResult
	}
	if r.Failure != nil && (r.ExitCode == 0 || !ValidFailureSummary(*r.Failure)) {
		return Run{}, ErrResult
	}
	if !validAnalysisFindings(r) {
		return Run{}, ErrResult
	}
	if r.CompileErrors != nil && (r.ExitCode == 0 || !validCompileErrors(*r.CompileErrors)) {
		return Run{}, ErrResult
	}
	if r.CollectionError != nil && (r.ExitCode == 0 || !validCollectionError(*r.CollectionError)) {
		return Run{}, ErrResult
	}
	if r.Progress != nil && (r.ExitCode == 0 || *r.Progress < 0 || *r.Progress > 100) {
		return Run{}, ErrResult
	}
	if r.MissingDependencies && r.ExitCode == 0 {
		return Run{}, ErrResult
	}
	// Only the runner's timeout kills with 124, and only a failed run had a
	// process killed for memory that matters.
	if (r.TimedOut && r.ExitCode != 124) || (r.OutOfMemory && r.ExitCode == 0) {
		return Run{}, ErrResult
	}
	if len(r.Classes) > MaxTests {
		return Run{}, ErrResult
	}
	for id, class := range r.Classes {
		if _, ok := r.Tests[id]; !ok || !classKeyPattern.MatchString(class) {
			return Run{}, ErrResult
		}
	}
	// A collection error is a failing case of a failed run, without a
	// class: a subset of Tests disjoint from Classes, so within MaxTests.
	if len(r.CollectionErrorModules) > 0 && r.ExitCode == 0 {
		return Run{}, ErrResult
	}
	for id, module := range r.CollectionErrorModules {
		_, classed := r.Classes[id]
		if r.Tests[id] != Fail || classed || !classKeyPattern.MatchString(module) {
			return Run{}, ErrResult
		}
	}
	for _, code := range r.Analysis {
		if code < 0 || code > 255 {
			return Run{}, ErrResult
		}
	}
	for id, status := range r.Tests {
		if !testID.MatchString(id) || (status != Pass && status != Fail && status != Skip) {
			return Run{}, ErrResult
		}
	}
	return r, nil
}

// MaxSummaryPaths bounds the changed test files listed in a summary.
const MaxSummaryPaths = 64

// Change is one path of the candidate delta.
type Change struct {
	Path    string
	Deleted bool // the candidate removes the file (a rename is a delete and an add)
	Added   bool // the file does not exist at the base revision
	// VersionOnly is set by BuildTrees on a modified pom.xml the manifest
	// lets carry a dependency version update (project.VersionUpdatable)
	// whose change is nothing else (project.DependencyVersionChanges), with
	// those changes in DependencyVersions (empty for a whitespace or comment
	// change). Decide then does not count it as a harness change. It is
	// also set, with one Added change, on the pom.xml an admitted issue's
	// advised dependency override names when the change is exactly that
	// override (BuildTreesWith, project.AdvisedOverrideChange).
	VersionOnly        bool
	DependencyVersions []project.DependencyVersionChange
	// RemovesLines is set by BuildTrees on a modified test file (neither
	// added nor deleted, and no version update) whose candidate content
	// lacks a non-blank line of its base content (removesLines): an
	// assertion, a test or a whole check may be gone, which a per-test
	// report cannot show when the test keeps its identity and still passes.
	// Only the already-satisfied rule reads it (decide/v12, issue #1337): a
	// possibly weakened test is never evidence that the base code already
	// does what the issue asks.
	RemovesLines bool
	// AddsLines is set by BuildTrees on the same files when the candidate
	// content has a non-blank line the base content lacks. A modified file
	// that only gained blank lines (or only lost them) is no evidence.
	AddsLines bool
	// SharedClassKeys are set by BuildTrees on the same files, and since
	// decide/v14 on an added test file too: the class keys of the file
	// (changedTestClassKeys) that another file of the candidate tree also
	// has, for example an unchanged class with the same fully qualified name
	// in another module. A report case with such a class cannot be
	// attributed to this file. For a Python source (".py") a key of a
	// directory that holds a conftest.py (in the base or candidate tree)
	// is shared too: pytest names an import error in tests/sub/conftest.py
	// "tests.sub", which a module file tests/sub.py would otherwise claim.
	// An __init__.py that raises is reported under each module instead,
	// and a data directory (tests/test_foo/ beside tests/test_foo.py) is
	// no package, so neither shares a key.
	SharedClassKeys []string
}

// Evidence is everything a decision depends on.
type Evidence struct {
	Baseline  Run
	Cross     Run
	Candidate []Run
	Changes   []Change
	// Overlay reports that the candidate runs mounted a sealed dependency
	// overlay: the releases its dependency version changes need, resolved
	// by the trusted resolution stage from those changes' coordinates only.
	// Only the dependency maintenance rule reads it.
	Overlay bool
}

// Decision is the verification outcome and its reviewable summary.
type Decision struct {
	Passed  bool    `json:"passed"`
	Reason  string  `json:"reason"`
	Summary Summary `json:"summary"`
}

// Summary is safe to show the independent reviewer and to bind into a proof.
type Summary struct {
	BaselineExitCode  int  `json:"baselineExitCode"`
	CrossExitCode     int  `json:"crossExitCode"`
	CandidateExitCode int  `json:"candidateExitCode"`
	CandidateRuns     int  `json:"candidateRuns"`
	TestReport        bool `json:"testReport"`
	// Weak marks a decision without a per-test report: it shows only that
	// the candidate's tests fail on the base code, so the reviewer must
	// judge whether they test the requested behaviour.
	Weak             bool     `json:"weak"`
	FailToPass       int      `json:"failToPass"`
	Regressions      int      `json:"regressions"`
	ChangedTestFiles []string `json:"changedTestFiles"` // sorted, unique, at most MaxSummaryPaths
	BaselineFailing  bool     `json:"baselineFailing"`
	// With analysis only (omitted otherwise, so summaries without it are
	// unchanged): the number of analysis commands, those that already fail
	// on the baseline and so give no signal, and those the candidate newly
	// fails.
	AnalysisCommands        int `json:"analysisCommands,omitempty"`
	AnalysisBaselineFailing int `json:"analysisBaselineFailing,omitempty"`
	AnalysisNewFailures     int `json:"analysisNewFailures,omitempty"`
	// With the compile-failure rule only (omitted otherwise, so other
	// summaries are unchanged): how many of FailToPass count only because
	// the base code could not compile the candidate's test files, and those
	// files. This is weaker evidence than an explicit failure: it shows the
	// tests depend on the change, not that they check the requested
	// behaviour, so the reviewer must judge them.
	CompileFailToPass int      `json:"compileFailToPass,omitempty"`
	CompileErrorFiles []string `json:"compileErrorFiles,omitempty"`
	// With the collection-failure rule only (decide/v14, issue #1870;
	// omitted otherwise, so other summaries are unchanged): how many of
	// FailToPass count only because their test module could not be
	// collected (imported) on the base code, and those modules' files,
	// sorted. Like the compile-failure fields this is file-level evidence:
	// it shows the tests depend on the change, not that they check the
	// requested behaviour, so the reviewer must judge them.
	CollectionFailToPass int      `json:"collectionFailToPass,omitempty"`
	CollectionErrorFiles []string `json:"collectionErrorFiles,omitempty"`
	// With a dependency version update only (omitted otherwise, so other
	// summaries are unchanged): every dependency whose version the
	// candidate's pom.xml files change, sorted, at most
	// project.MaxDependencyVersionChanges. The reviewer judges whether the
	// update is the one requested.
	DependencyVersionChanges []project.DependencyVersionChange `json:"dependencyVersionChanges,omitempty"`
	// DependencyMaintenance marks a decision that passed by the dependency
	// maintenance rule (omitted otherwise, so other summaries are
	// unchanged): no test fails on the base code, and the reviewer must
	// judge whether the update is the one requested and safe.
	DependencyMaintenance bool `json:"dependencyMaintenance,omitempty"`
	// With the baseline noise rule only (omitted otherwise, so other
	// summaries are unchanged): tests that pass on the candidate and fail in
	// the cross run but are not counted in FailToPass, because they already
	// fail in the baseline report (BaselineNoise), or because they are
	// existing tests in a file the candidate did not change whose result
	// differs between the baseline and the cross run, two runs of the same
	// test on the same base code (CrossNoise).
	BaselineNoise int `json:"baselineNoise,omitempty"`
	CrossNoise    int `json:"crossNoise,omitempty"`
	// ExecutedTestFiles (decide/v11, issue #1022) are the changed test
	// files, sorted, at most MaxSummaryPaths, of which the first candidate
	// run's report has at least one passing case whose class maps to the
	// file (Run.Classes, changedTestClassKeys). It is the only evidence that
	// a changed test file ran: a file matching the test globs may be a test
	// the runner skips (an *IT class outside Surefire, a disabled class), a
	// helper or a fixture. Omitted when there is none, including every
	// decision without a report or without classes, so earlier summaries
	// are unchanged. The mapping covers class-per-file languages (a class
	// named as its file), Vitest/Jest-style path classnames and pytest
	// module functions; other report shapes (a Go package import path,
	// Jest describe text, a pytest class, a JUnit 5 display name) map to no
	// file, so a missing file is not evidence that its tests did not run.
	ExecutedTestFiles []string `json:"executedTestFiles,omitempty"`
	// ExecutedTestFilesUnmatched (decide/v11) is set when the first
	// candidate run's report has passing cases with classes but none of
	// them maps to a changed test file. It says only that the mapping
	// matched nothing, never that no test passed.
	ExecutedTestFilesUnmatched bool `json:"executedTestFilesUnmatched,omitempty"`
	// AlreadySatisfiedEvidence (decide/v12, issue #1337) is set only on an
	// AlreadySatisfied decision: EvidenceNewTests when a new test identity
	// passes on the base code, otherwise EvidenceModifiedFiles. The verifier
	// reads it to decide what the stop needs (verificationflow): modified-
	// file evidence names a candidate already satisfied only on the
	// independent reviewer's explicit confirmation.
	AlreadySatisfiedEvidence string `json:"alreadySatisfiedEvidence,omitempty"`
}

// The kinds of already-satisfied evidence (Summary.AlreadySatisfiedEvidence).
const (
	// EvidenceNewTests: at least one new test identity passes on the
	// candidate and on the base code (decide/v7).
	EvidenceNewTests = "new-tests"
	// EvidenceModifiedFiles: no new test identity; the test files the
	// candidate modified by adding lines have tests that ran and passed on
	// both (modifiedEvidence, decide/v12). The report cannot show that the
	// added lines ran or assert anything, so this evidence is weaker.
	EvidenceModifiedFiles = "modified-files"
)

// Decide applies the reviewed rules. A non-pass decision carries one reason,
// checked in this order:
//
//	"incomplete-evidence": the number of candidate runs differs from Repeat,
//	other than a candidate that stopped repeating after an infrastructure
//	kill (see below);
//	"invalid-delta": a changed path is invalid or both added and deleted;
//	"harness-changed": the candidate changes a test harness file, other than
//	a dependency version update of a pom.xml (Change.VersionOnly);
//	"test-deleted": the candidate deletes or renames a test file;
//	"no-test-change": the candidate changes no test file;
//	"verification-out-of-memory", then "verification-timeout": the runner
//	observed a run being killed (the infrastructure kill rule below); an
//	infrastructure stop, not a refusal;
//	"uncertain": candidate runs disagree (flaky or nondeterministic);
//	"candidate-dependencies-unavailable": the candidate runs exit non-zero
//	only because the offline cache lacks an artifact (the missing-dependency
//	rule below); an infrastructure stop, not a refusal;
//	"candidate-failed": a candidate run exits non-zero;
//	"no-cross-report": with a report, the candidate run produced none, or
//	the cross run produced none and the compile-failure rule does not apply;
//	"regression": a test passing on the baseline no longer passes;
//	"baseline-failing": without a report, the baseline does not pass;
//	"already-satisfied": no candidate test fails on the base code, the
//	candidate changes only test files and its new tests pass on the base
//	code (the already-satisfied rule below);
//	"no-failing-test": no candidate test fails on the base code;
//	"candidate-analysis": with analysis, an analysis command that passes on
//	the baseline fails on the candidate.
//
// With analysis, evidence without exactly one exit code per command on the
// baseline and the first candidate run (and none elsewhere) is incomplete;
// without analysis, any analysis result is incomplete evidence.
//
// With a report, a test counts as failing to pass when it passes on the
// candidate and fails explicitly on the base code, or, by the compile-failure
// rule, when all of these hold:
//
//   - the cross run exited non-zero, not by a timeout (124) or a command
//     that could not run (125);
//   - its CompileErrors is complete and names at least one file, and every
//     file it names is a test file the candidate adds or modifies;
//   - the test is new: it is in neither the baseline nor the cross report;
//   - the test's class maps to one of those files: its ClassKey, recorded by
//     the candidate run, is a key of one of the files (fileClassKeys). So a
//     new test in a module the build never reached, next to the failing
//     file, does not count. Languages without one class per file named
//     after it (Go, TypeScript, a Kotlin file named otherwise) never map,
//     and are refused as before.
//
// Those tests are counted in FailToPass and CompileFailToPass, and the
// compiler's files are listed in the summary for the reviewer.
//
// Gaming: the rule grants nothing an explicit failure could not. Harness
// files cannot change and the cross tree differs from the candidate tree only
// in the candidate's non-test files, so a compile error confined to the
// candidate's test files is caused by that non-test change. A test can
// already observe any such change and fail explicitly on the base code (by
// reflection on a new symbol, or by reading a changed file), which the
// explicit rule accepts. A deliberately broken extra test file fails the
// candidate run unless a non-test change excludes it from the candidate's
// build, and that exclusion is itself a change a test could observe. A
// forged compiler line, printed by a test that ran, only adds files, so it
// can make the rule refuse but never apply where a real error lies
// elsewhere. The conditions therefore guard against misattribution, not
// against an adversary: the base code broken on its own (an error in a
// non-test file), an untouched test file that no longer compiles, an
// incomplete error list, and existing tests that are missing only because
// their module did not compile (they are in the baseline report). What the
// rule cannot show is that the tests check the requested behaviour; the
// summary marks it for the reviewer.
//
// The collection-failure rule (decide/v14, issue #1870) is the
// compile-failure rule for pytest. A new test module that imports a name
// only the candidate adds cannot be imported on the base code: pytest then
// writes one error case named after the module (CollectionFailureMessage)
// instead of the module's tests, and interrupts the session (exit code 2).
// With a report, a test also counts as failing to pass when all of these
// hold:
//
//   - the cross run exited non-zero, not by a timeout (124) or a command
//     that could not run (125), and its runner recorded at least one
//     collection error (Run.CollectionErrorModules);
//   - every collection error is attributable (collectionFailure): its
//     module key belongs to exactly one changed test file, a ".py" file
//     (never a harness file: a candidate that changes one is refused
//     earlier) whose key no other candidate file shares,
//     and the baseline report does not have the error;
//   - the test is new: it is in neither the baseline nor the cross report,
//     so existing tests of a modified module, missing only because the
//     module did not import, never count;
//   - it passes on the candidate (every repetition agrees, or the decision
//     is "uncertain"), and its class, as the candidate run recorded it, is
//     the module key of an attributed collection error: a pytest module
//     function, whose classname is the module's dotted path. A test method
//     of a pytest class (its classname adds the class) never maps, and
//     neither does a report written with a classname prefix.
//
// Those tests are counted in FailToPass and CollectionFailToPass, and their
// files are listed in the summary for the reviewer (CollectionErrorFiles).
// The evidence is at file level: it shows that the module depends on the
// change, not which test checks what.
//
// Gaming: as for the compile-failure rule, the rule grants nothing an
// explicit failure could not. The cross tree differs from the candidate
// tree only in the candidate's non-test files, so a module that imports on
// the candidate and not on the base code observes that change, which a test
// can already do explicitly (by importing the new name inside the test, or
// by reading a changed file). The candidate's test code runs in the cross
// run and can forge a collection error case or rewrite the report; a forged
// case grants only what such an explicit failure grants, and only for a
// changed, non-harness test file whose new tests pass on the candidate. A
// module that fails to import on purpose, or whose tests assert nothing,
// passes the rule as the same tests would pass the explicit one: the rules
// never judge what a test asserts, and the reviewer is told the evidence is
// file-level. The conditions guard against misattribution: an unchanged
// test file, a helper or a harness file that does not import, a module key
// two files share, a module the base code could not import on its own, and
// collateral existing tests.
//
// The missing-dependency rule (decide/v6, issue #1082) names a failed
// candidate "candidate-dependencies-unavailable" instead of
// "candidate-failed" when all of these hold:
//
//   - the manifest declares a JUnit report;
//   - the baseline exits zero: the base cache resolves the base tree;
//   - the delta carries at least one accepted dependency version update
//     (Change.VersionOnly, not a harness change): only a POM change makes the
//     candidate resolve anything the baseline did not;
//   - every candidate run exits non-zero, not by a timeout (124), a
//     command that could not run (125) or a signal (128 or above, since
//     decide/v8: a run killed after printing the line, for example by the
//     OOM killer with 137, may have failed for that reason), with
//     Run.MissingDependencies set (its output named an artifact missing
//     from the offline cache on a line the capture kept whole, cut no such
//     line, and showed no sign of a compiler error);
//   - no test in the candidate's report fails: a test that ran and failed
//     is a candidate failure whatever else the output says.
//
// Gaming: the candidate's code runs in the candidate run and can print a
// missing-dependency line, so the rule must not let a real failure escape.
// It cannot make anything pass: both reasons stop the work and the candidate
// is never delivered; a retry runs the same candidate again and stops the
// same way. A forged line only trades the candidate's own repair attempt for
// a safe stop the operator sees, with the run's operator-only excerpt. To
// get there a candidate with a real failure must also keep every failing
// test out of the report (a test that fails is reported) and change a
// dependency version, a reviewed POM change. The opposite error, a genuine
// missing artifact classified "candidate-failed" (for example on a line the
// output capture cut, or next to a compiler error), only spends the repair
// as before. Without a report nothing tells a test that ran from one that
// did not, so the rule does not apply (such a refusal is not repairable
// anyway: repair requires a report).
//
// Precision: the Quarkus bootstrap's line is a disjunction ("either its POM
// could not be resolved from the available Maven repositories or the
// artifact does not have any dependencies ..."), so the marker also matches
// a deployment artifact that resolved but is broken (it declares no
// dependencies). Such a candidate is stopped as an infrastructure outcome
// instead of repaired. That costs yield only: the stop passes nothing, and
// the operator sees the run's excerpt, which names the artifact.
//
// The already-satisfied rule (decide/v7, issue #1100) names a candidate
// AlreadySatisfied instead of "no-failing-test" when all of these hold:
//
//   - the manifest declares a JUnit report;
//   - the candidate changes at least one test file and nothing else: no
//     non-test file, not even an accepted dependency version update (a test
//     file deleted, or a harness change, is refused earlier);
//   - the baseline, the cross run and every candidate run exit zero, with no
//     regression and no test failing on the base code (FailToPass is zero);
//   - every new test (in the candidate's report but not the baseline's)
//     that passes on the candidate also passes on the base code: it is in
//     the cross report with status pass (a test skipped or missing there
//     proves nothing); and there is evidence: at least one such new test,
//     or (decide/v12, issue #1337) every test file the candidate modified,
//     only by adding lines, has tests that ran and all passed on the
//     candidate and on the base code (modifiedEvidence);
//   - no test was weakened (decide/v12, issue #1337): every test of the
//     baseline report is in the candidate's report, none that ran on the
//     baseline is skipped on the candidate, and no modified test file lost
//     a non-blank line of its base content (Change.RemovesLines). A deleted,
//     disabled or rewritten test can make the remaining tests pass on the
//     base code without the behaviour existing, so such a candidate keeps
//     the repairable "no-failing-test".
//
// For a test-only candidate BuildTrees makes the cross tree identical to the
// candidate tree, so the last condition holds whenever the candidate run is
// green: it only filters a flaky or nondeterministic difference between the
// two runs. It is no safeguard that the tests check the requested behaviour.
//
// Any other "no-failing-test" refusal stands, in particular one with a
// non-test change: the change then did something the tests do not show, and
// the repair's fixed feedback asks for the missing failing test.
//
// The decision is evidence, not proof. A generator that writes trivially
// true or unrelated tests also gets it, and so does one that only renames a
// test class (its tests are new by identity) or adds one trivial test next
// to disabled ones (a skipped test is neither required nor counted).
//
// Gaming: the rule passes nothing. Both reasons refuse the candidate, so it
// is never delivered. A generator that writes only passing tests (to escape
// a repair, or because it did not find the work) costs at most the one
// repair the issue would otherwise have had, and the safe stop is named for
// the operator and in the flow console. The cost of a wrong name is that a
// missing behaviour is stopped as already satisfied instead of being
// repaired once. With verification repair enabled, the verifier asks the
// independent reviewer one fixed question about the candidate's test
// changes before it stops (verificationflow.AlreadySatisfiedConfirmer,
// issue #1102), and since issue #1337 records the already-satisfied stop
// only on an explicit confirmation; without verification repair nothing is
// asked and nothing is recorded as already satisfied. The operator's
// confirmation before the issue is closed stays the final safeguard. The
// work can be asked for again.
//
// The infrastructure kill rule (decide/v9, issue #1303) stops a
// verification whose baseline, cross run or any candidate repetition the
// runner observed being killed, whatever else the runs show:
// "verification-out-of-memory" when any of them has Run.OutOfMemory (the
// out-of-memory killer killed a process during a failed run), otherwise
// "verification-timeout" when any of them has Run.TimedOut (the runner's
// timeout killed it). InfrastructureStop names the first such run. Before
// decide/v9 a killed candidate run was the repairable "candidate-failed",
// which spent the work's single repair on feedback about a run that never
// finished; a killed cross run could be "no-failing-test" or
// "no-cross-report"; and a killed baseline left a partial report against
// which regressions were counted, so a candidate could pass. A killed run's
// evidence is incomplete, so no rule decides on it. The runner stops
// repeating the candidate after a killed repetition (the verification
// stops anyway), so such evidence may hold fewer than Repeat candidate
// runs, the last of them killed.
//
// Gaming: the candidate's code runs in the cross and candidate runs and can
// hang or exhaust memory on purpose. The rule cannot make anything pass:
// it stops the work, and the candidate is never delivered. A deliberate or
// genuine hang only trades the candidate's own repair attempt for a safe
// stop the operator sees, with the run named in the log and its
// operator-only excerpt. An exit code alone (124 or 137 printed by the
// repository's own tools) never qualifies: only the runner's observation
// does. The delta refusals above still apply first, since they do not
// depend on the runs.
//
// The baseline noise rule (decide/v10, issue #1317) keeps a flaky or
// already failing test from counting as fail-to-pass evidence. With a
// report, a test that passes on the candidate and fails in the cross run is
// not counted in FailToPass when:
//
//   - it already fails in the baseline report (Summary.BaselineNoise): the
//     base code fails it without the candidate's tests, so its failure in
//     the cross run says nothing about them. This covers a test that errors
//     because the environment was slow (an integration test whose packaged
//     application did not report its start in time) as well as one the base
//     code genuinely fails;
//   - it is in the baseline report but its class, as the candidate run
//     recorded it (Run.Classes), maps to none of the test source files the
//     candidate adds or modifies (changedTestClassKeys; Summary.CrossNoise).
//     The test's own source is then the base code's in both runs, so a
//     different result is either nondeterminism or an indirect effect of a
//     changed test resource, helper or base class, and neither shows that
//     the test checks the candidate's change. A test the candidate modified
//     (its class maps to the changed file) still counts.
//
// New tests (not in the baseline report) are read as before. A test failing
// in the baseline was already no regression (only a test passing there
// counts), so the rule changes only what proves fail-to-pass. A candidate
// left without evidence is refused as "no-failing-test", repairable as
// before, also when the discarded test is one it changed: the refusal asks
// for a test that fails on the base code, which a new test can provide.
// An empty baseline report (for example a base that does not compile)
// makes every test new, so neither exclusion applies; regressions already
// cannot be counted against such a baseline.
//
// Before decide/v10 a test that passed on the candidate and failed in the
// cross run counted whatever the baseline showed, so an integration test
// that failed to start in the cross run (or in both base code runs), in a
// module the candidate never touched, passed a candidate whose own tests
// failed nowhere. The rule is fail-closed: it only removes evidence, so it
// can turn a pass into a refusal but never a refusal into a pass. Its cost
// is yield. These no longer count, so such a candidate gets the repairable
// "no-failing-test" and needs a new failing test:
//
//   - a test the base code already fails, whether or not the candidate
//     changed it (a fix to a broken test, or an integration test that
//     failed in both base code runs);
//   - Go: a table case added to an existing test without t.Run (the case
//     is no new test identity, and a Go classname, the package path, never
//     maps to a file), and an existing test whose golden file under
//     testdata changed while the test file did not;
//   - JavaScript and TypeScript: a modified existing it() whose reporter
//     writes a classname other than the test file's path;
//   - Python: a modified test method of a pytest class (its classname adds
//     the class to the module path);
//   - Java and other class-per-file languages: a resource-driven test whose
//     resource changed but not its class, a test that fails on the base code
//     only through a changed shared helper or base class, and a class whose
//     file is named otherwise (a Kotlin file).
//
// Gaming: a candidate cannot produce baseline noise, since the baseline runs
// the base code only. Its tests run in the cross run, but there a failure of
// an existing test it did not change is exactly what the rule discards, and
// a failure in a file it changed counts as before. The residual
// over-matching changedTestClassKeys documents can attribute an unchanged
// test's cross-run failure to a changed file that merely ends with the
// classname, but only when the candidate changed a test source with those
// trailing components — a change the reviewer sees in
// Summary.ChangedTestFiles.
//
// Decide applies the default Policy; see DecideWith.
func Decide(v project.Verification, e Evidence) Decision {
	return DecideWith(v, e, Policy{})
}

// DecideWith is Decide under the installation's Policy. With
// Policy.DependencyMaintenance, a candidate that Decide would refuse with
// "no-test-change" or "no-failing-test" passes instead, with the reason
// DependencyMaintenance and Summary.DependencyMaintenance set, when all of
// these hold (otherwise the refusal stands, unchanged):
//
//   - the candidate changes no test file at all (added, modified or
//     deleted, test resources included): the existing suite, unchanged, is
//     the only evidence, so the candidate cannot rewrite it;
//   - every other change is an accepted dependency version update
//     (Change.VersionOnly, the same rule that keeps it from being a harness
//     change), and no non-test file is added or deleted;
//   - at least one dependency version changes (DependencyVersionChanges is
//     not empty), every change is an upgrade to a strictly newer release
//     (Upgrade: no downgrade, no removal of a pinned version), and the
//     candidate ran with a sealed overlay (Evidence.Overlay);
//   - the manifest declares a JUnit report, and the baseline, the cross run
//     and every candidate run exit zero, the candidate's report lists at
//     least one passing test and no regression: the unchanged suite passes
//     on the candidate offline and on the base code;
//   - the version changes fit project.MaxDependencyVersionChanges (a larger
//     update already is a harness change).
//
// Every earlier refusal (incomplete evidence, harness change, deleted test,
// uncertain, candidate failure, missing report, regression) and the
// analysis rule apply as before. The rule accepts no change a test could
// observe other than the version update itself: the reviewer is told the
// decision passed in maintenance mode and judges the update.
func DecideWith(v project.Verification, e Evidence, policy Policy) Decision {
	report := v.Result.JUnitPath != ""
	s := Summary{BaselineExitCode: e.Baseline.ExitCode, CrossExitCode: e.Cross.ExitCode, CandidateRuns: len(e.Candidate),
		TestReport: report, Weak: !report, BaselineFailing: e.Baseline.ExitCode != 0, ChangedTestFiles: []string{},
		AnalysisCommands: v.AnalysisCommands()}
	result := func(passed bool, reason string) Decision { return Decision{Passed: passed, Reason: reason, Summary: s} }
	if len(e.Candidate) == 0 || (len(e.Candidate) != v.Repeat && !stoppedRepeating(v, e.Candidate)) || !completeAnalysis(v, e) {
		return result(false, "incomplete-evidence")
	}
	// Analysis is counted first so the summary is canonical whatever the
	// decision; it refuses only after every test rule passed.
	for i := 0; i < s.AnalysisCommands; i++ {
		switch {
		case e.Baseline.Analysis[i] != 0:
			s.AnalysisBaselineFailing++
		case e.Candidate[0].Analysis[i] != 0:
			s.AnalysisNewFailures++
		}
	}
	pass := func() Decision {
		if s.AnalysisNewFailures > 0 {
			return result(false, "candidate-analysis")
		}
		return result(true, "")
	}
	s.CandidateExitCode = e.Candidate[0].ExitCode
	// The summary's test file list is computed from the whole delta first,
	// so it is canonical whatever the decision.
	tests, deleted, harness := map[string]bool{}, false, false
	// other: a non-test change that is not an accepted version update,
	// which the dependency maintenance rule refuses. nonTest: any change
	// other than a changed test file, which the already-satisfied rule
	// refuses. weakened: a modified test file that lost a line of its base
	// content, which the already-satisfied rule refuses too (decide/v12).
	other, nonTest, weakened := false, false, false
	// modified: the changed test files that exist at the base revision,
	// which the already-satisfied rule's modified-file evidence reads.
	modified := map[string]Change{}
	// changed: all files the candidate added or modified (not deleted),
	// which the deterministic collection failure rule checks (decide/v14).
	changed := map[string]bool{}
	for _, change := range e.Changes {
		if project.CleanPath(change.Path) != nil || (change.Added && change.Deleted) {
			return result(false, "invalid-delta")
		}
		if !change.Deleted {
			changed[change.Path] = true
		}
		update := versionUpdate(v, change)
		if !update && !v.MatchesTest(change.Path) {
			other = true
		}
		if update || !v.MatchesTest(change.Path) {
			nonTest = true
		}
		if v.MatchesHarness(change.Path) && !update {
			harness = true
		}
		if !harness && update {
			s.DependencyVersionChanges = append(s.DependencyVersionChanges, change.DependencyVersions...)
		}
		// A version update is never a changed test, even when testGlobs
		// match the POM: it does not test the requested behaviour, and
		// BuildTrees keeps it out of the cross tree.
		if v.MatchesTest(change.Path) && !update {
			if change.Deleted {
				deleted = true
			} else {
				tests[change.Path] = true
				weakened = weakened || (change.RemovesLines && !change.Added)
				if !change.Added {
					modified[change.Path] = change
				}
			}
		}
	}
	for path := range tests {
		s.ChangedTestFiles = append(s.ChangedTestFiles, path)
	}
	sort.Strings(s.ChangedTestFiles)
	if len(s.ChangedTestFiles) > MaxSummaryPaths {
		s.ChangedTestFiles = s.ChangedTestFiles[:MaxSummaryPaths]
	}
	if harness || len(s.DependencyVersionChanges) == 0 {
		s.DependencyVersionChanges = nil
	} else if len(s.DependencyVersionChanges) > project.MaxDependencyVersionChanges {
		// The reviewer must see every changed version: a larger update
		// stays a harness change.
		s.DependencyVersionChanges, harness = nil, true
	}
	// maintenance is the part of the dependency maintenance rule the delta
	// decides; the runs decide the rest (see maintenancePass).
	maintenance := policy.DependencyMaintenance && report && !other && !harness && !deleted && e.Overlay &&
		len(tests) == 0 && len(s.DependencyVersionChanges) > 0 && allUpgrades(s.DependencyVersionChanges)
	maintenancePass := func() (Decision, bool) {
		if !maintenance || e.Baseline.ExitCode != 0 || e.Cross.ExitCode != 0 || s.Regressions != 0 || !anyPass(e.Candidate[0].Tests) {
			return Decision{}, false
		}
		s.DependencyMaintenance = true
		if s.AnalysisNewFailures > 0 {
			return result(false, "candidate-analysis"), true
		}
		return result(true, DependencyMaintenance), true
	}
	switch {
	case harness:
		return result(false, "harness-changed")
	case deleted:
		return result(false, "test-deleted")
	case len(tests) == 0 && !maintenance:
		return result(false, "no-test-change")
	}
	// A killed run decided nothing (the infrastructure kill rule); this is
	// also the only way past a candidate that stopped repeating.
	// Precedence refinement (decide/v14, issue #1832): when the baseline or
	// cross run was killed, but every candidate repetition completed and
	// failed deterministically at test collection with the same SyntaxError
	// or ImportError in the candidate's own changed files, decide
	// "candidate-failed" (repairable) instead of stopping as infrastructure.
	// This can never pass a candidate; it only turns an infrastructure stop
	// into repair feedback.
	if reason, _, _ := InfrastructureStop(e); reason != "" {
		if deterministicCollectionFailure(v, e, changed) {
			return result(false, "candidate-failed")
		}
		return result(false, reason)
	}
	first := e.Candidate[0]
	for _, run := range e.Candidate[1:] {
		if run.ExitCode != first.ExitCode || !sameTests(run.Tests, first.Tests) || !sameTests(run.Classes, first.Classes) {
			return result(false, "uncertain")
		}
	}
	if first.ExitCode != 0 {
		if dependenciesUnavailable(e, report, len(s.DependencyVersionChanges) > 0) {
			return result(false, CandidateDependenciesUnavailable)
		}
		return result(false, "candidate-failed")
	}
	if report {
		compiled := compileFailure(e.Cross, tests)
		compiledClasses := map[string]bool{}
		for _, file := range compiled {
			fileClassKeys(file, compiledClasses)
		}
		// collected maps the module key of each attributed pytest
		// collection error to its changed test file (the collection-failure
		// rule), or is nil.
		collected := collectionFailure(e, tests)
		collectedFiles := map[string]bool{}
		if len(first.Tests) == 0 || (len(e.Cross.Tests) == 0 && compiled == nil) {
			// Without a cross report (for example the base code failed to
			// compile with the new tests) only the compile-failure rule can
			// prove fail-to-pass.
			return result(false, "no-cross-report")
		}
		for id, status := range e.Baseline.Tests {
			if status == Pass && first.Tests[id] != Pass {
				s.Regressions++
			}
		}
		// changedClasses holds the keys a class of a changed test source
		// file may have (the baseline noise rule).
		changedClasses := map[string]bool{}
		for file := range tests {
			changedTestClassKeys(file, changedClasses)
		}
		s.ExecutedTestFiles, s.ExecutedTestFilesUnmatched = executedTestFiles(tests, first)
		for id, status := range first.Tests {
			// An explicit failure on the base code counts, unless it is
			// baseline noise; a test that is skipped there proves nothing,
			// and one that is missing counts only by the compile-failure
			// rule, when it is new.
			cross, inCross := e.Cross.Tests[id]
			base, inBaseline := e.Baseline.Tests[id]
			changed := changedClasses[first.Classes[id]]
			switch {
			case status != Pass:
			case cross == Fail && inBaseline && base == Fail:
				s.BaselineNoise++
			case cross == Fail && inBaseline && !changed:
				s.CrossNoise++
			case cross == Fail:
				s.FailToPass++
			case !inCross && !inBaseline && compiled != nil && compiledClasses[first.Classes[id]]:
				s.FailToPass++
				s.CompileFailToPass++
			case !inCross && !inBaseline && collected[first.Classes[id]] != "":
				s.FailToPass++
				s.CollectionFailToPass++
				collectedFiles[collected[first.Classes[id]]] = true
			}
		}
		if s.CompileFailToPass > 0 {
			s.CompileErrorFiles = compiled
		}
		if s.CollectionFailToPass > 0 {
			for file := range collectedFiles {
				s.CollectionErrorFiles = append(s.CollectionErrorFiles, file)
			}
			sort.Strings(s.CollectionErrorFiles)
			if len(s.CollectionErrorFiles) > MaxSummaryPaths {
				s.CollectionErrorFiles = s.CollectionErrorFiles[:MaxSummaryPaths]
			}
		}
		if s.Regressions > 0 {
			return result(false, "regression")
		}
		// Without a changed test (reached only when the delta qualifies for
		// the dependency maintenance rule) a test failing on the base code
		// never passes the candidate: only that rule can.
		if s.FailToPass == 0 || len(tests) == 0 {
			if d, ok := maintenancePass(); ok {
				return d
			}
			if len(tests) == 0 {
				return result(false, "no-test-change")
			}
			if !nonTest && !weakened {
				if kind := alreadySatisfied(e, tests, modified); kind != "" {
					s.AlreadySatisfiedEvidence = kind
					return result(false, AlreadySatisfied)
				}
			}
			return result(false, "no-failing-test")
		}
		return pass()
	}
	// Without a report: the baseline must pass and the candidate's tests must
	// fail on the base code. The decision is marked weak for the reviewer.
	if e.Baseline.ExitCode != 0 {
		return result(false, "baseline-failing")
	}
	// A timeout (124) or a command that could not run (125) is not a test
	// failure on the base code.
	if e.Cross.ExitCode == 0 || e.Cross.ExitCode == 124 || e.Cross.ExitCode == 125 {
		return result(false, "no-failing-test")
	}
	s.FailToPass = 1
	return pass()
}

// executedTestFiles returns the changed test files of which run's report
// has at least one passing case whose recorded class maps to the file
// (changedTestClassKeys) and to no other changed test file, sorted and
// bounded by MaxSummaryPaths, or nil. A file without such a case, or a run
// without classes, contributes nothing: nothing else shows that a file's
// tests ran. A passing class that maps to more than one changed test file
// is ambiguous and confirms none of them: the report records the class, not
// the module or source root, so two modules' com/example/OrderTest (or two
// default-package OrderTest files) cannot be told apart, and the one
// verification did not run must never be listed. unmatched is true when
// the run has passing cases with classes but no file is confirmed.
func executedTestFiles(tests map[string]bool, run Run) (files []string, unmatched bool) {
	passing := map[string]bool{}
	for id, status := range run.Tests {
		if class := run.Classes[id]; status == Pass && class != "" {
			passing[class] = true
		}
	}
	if len(passing) == 0 {
		return nil, false
	}
	matched := map[string][]string{}
	owners := map[string]int{}
	for file := range tests {
		keys := map[string]bool{}
		changedTestClassKeys(file, keys)
		for key := range keys {
			if passing[key] {
				matched[file] = append(matched[file], key)
				owners[key]++
			}
		}
	}
	var out []string
	for file, keys := range matched {
		for _, key := range keys {
			if owners[key] == 1 {
				out = append(out, file)
				break
			}
		}
	}
	sort.Strings(out)
	if len(out) > MaxSummaryPaths {
		out = out[:MaxSummaryPaths]
	}
	return out, len(out) == 0 && len(tests) > 0
}

// deterministicCollectionFailure reports whether every candidate repetition
// completed (all v.Repeat runs, none killed) and failed deterministically at
// test collection with the same SyntaxError or ImportError raised in the
// candidate's own added or modified files (decide/v14, issue #1832).
func deterministicCollectionFailure(v project.Verification, e Evidence, changed map[string]bool) bool {
	if len(e.Candidate) != v.Repeat {
		return false
	}
	first := e.Candidate[0]
	for _, run := range e.Candidate {
		if run.InfrastructureKill() != "" || run.ExitCode == 0 || run.ExitCode == 124 || run.ExitCode == 125 || run.ExitCode >= 128 {
			return false
		}
		if anyPass(run.Tests) {
			return false
		}
		c := run.CollectionError
		if c == nil || c.Truncated || len(c.Files) == 0 || (c.Kind != CollectionErrorSyntax && c.Kind != CollectionErrorImport) {
			return false
		}
		for _, file := range c.Files {
			if !changed[file] {
				return false
			}
		}
		if run.ExitCode != first.ExitCode || !sameTests(run.Tests, first.Tests) ||
			c.Kind != first.CollectionError.Kind || !sameStrings(c.Files, first.CollectionError.Files) {
			return false
		}
	}
	return true
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// InfrastructureStop names the infrastructure kill rule's outcome (see
// Decide) for the evidence: the decision, VerificationOutOfMemory or
// VerificationTimeout, and the first run (RunBaseline, RunCross or
// RunCandidate, in that order) with that kill and its 1-based repetition
// (always 1 outside the candidate). It returns "" when no run was killed.
// The run and repetition only refine the operator's stop log.
func InfrastructureStop(e Evidence) (reason, run string, repetition int) {
	for _, kill := range []string{VerificationOutOfMemory, VerificationTimeout} {
		if e.Baseline.InfrastructureKill() == kill {
			return kill, RunBaseline, 1
		}
		if e.Cross.InfrastructureKill() == kill {
			return kill, RunCross, 1
		}
		for i, candidate := range e.Candidate {
			if candidate.InfrastructureKill() == kill {
				return kill, RunCandidate, i + 1
			}
		}
	}
	return "", "", 0
}

// stoppedRepeating reports whether candidate runs fewer than Repeat are a
// candidate run that stopped repeating after an infrastructure kill: only
// its last run was killed.
func stoppedRepeating(v project.Verification, runs []Run) bool {
	if len(runs) == 0 || len(runs) >= v.Repeat || runs[len(runs)-1].InfrastructureKill() == "" {
		return false
	}
	for _, run := range runs[:len(runs)-1] {
		if run.InfrastructureKill() != "" {
			return false
		}
	}
	return true
}

// alreadySatisfied is the part of the already-satisfied rule the runs decide
// (see Decide), for a report-backed decision that found no regression and no
// test failing on the base code, a test-only delta and no weakened test file:
// every run passed, no test of the baseline report is missing from the
// candidate's or newly skipped there (decide/v12: a deleted or disabled test
// is never evidence), every new test that passes on the candidate also
// passes on the base code, and there is evidence. It returns the kind:
// EvidenceNewTests when at least one such new test exists, otherwise
// EvidenceModifiedFiles when modifiedEvidence holds, otherwise "".
func alreadySatisfied(e Evidence, tests map[string]bool, modified map[string]Change) string {
	if e.Baseline.ExitCode != 0 || e.Cross.ExitCode != 0 {
		return ""
	}
	newPassing := 0
	for _, run := range e.Candidate {
		if run.ExitCode != 0 {
			return ""
		}
	}
	for id, base := range e.Baseline.Tests {
		// A passing baseline test that no longer passes is already a
		// regression; this also catches a failing or skipped one the
		// candidate removed, and a failing one it disabled.
		if status, ok := e.Candidate[0].Tests[id]; !ok || (status == Skip && base != Skip) {
			return ""
		}
	}
	for id, status := range e.Candidate[0].Tests {
		if _, inBaseline := e.Baseline.Tests[id]; status != Pass || inBaseline {
			continue
		}
		if e.Cross.Tests[id] != Pass {
			return ""
		}
		newPassing++
	}
	switch {
	case newPassing > 0:
		return EvidenceNewTests
	case modifiedEvidence(e, tests, modified):
		return EvidenceModifiedFiles
	}
	return ""
}

// modifiedEvidence is the already-satisfied rule's evidence from test files
// the candidate modified only by adding lines (decide/v12, issue #1337;
// quarkus-super-heroes #94 added an assertion inside an existing test
// method, so no test identity was new). It holds when there is at least one
// modified test file and every one of them:
//
//   - gained a non-blank line (Change.AddsLines; the caller has already
//     refused one that lost a line, Change.RemovesLines);
//   - has at least one test in the candidate run whose class maps to the
//     file (changedTestClassKeys, as for ExecutedTestFiles), and to no other
//     changed test file and no other file of the candidate tree
//     (Change.SharedClassKeys);
//   - has every such test passing on the candidate and in the cross run
//     (the base code with the candidate's test files).
//
// It shows only that the modified files' tests ran and passed on the base
// code. A per-test report cannot show that an added line ran or asserts
// anything: a method without a test annotation, a commented-out assertion,
// an assertion inside a catch-all, after an early return or in an unused
// helper, or an added comment all qualify. It is therefore evidence for the
// independent reviewer, not a verdict: the verifier names such a candidate
// already satisfied only on an explicit confirmation, and otherwise keeps
// the repairable "no-failing-test" (verificationflow). A modified file with
// no test that ran (a helper, a fixture, a report shape whose class maps to
// no path, such as a Go package or a pytest class), a class another file
// shares, or a test there that did not pass in both runs leaves it unproven.
func modifiedEvidence(e Evidence, tests map[string]bool, modified map[string]Change) bool {
	if len(modified) == 0 {
		return false
	}
	owners := map[string]int{}
	fileKeys := map[string]map[string]bool{}
	for file := range tests {
		keys := map[string]bool{}
		changedTestClassKeys(file, keys)
		fileKeys[file] = keys
		for key := range keys {
			owners[key]++
		}
	}
	for file, change := range modified {
		if !change.AddsLines {
			return false
		}
		shared := map[string]bool{}
		for _, key := range change.SharedClassKeys {
			shared[key] = true
		}
		ran := 0
		for id, status := range e.Candidate[0].Tests {
			class := e.Candidate[0].Classes[id]
			if class == "" || !fileKeys[file][class] {
				continue
			}
			if owners[class] != 1 || shared[class] || status != Pass || e.Cross.Tests[id] != Pass {
				return false
			}
			ran++
		}
		if ran == 0 {
			return false
		}
	}
	return true
}

// Kinds of a harness change (HarnessKind), for the operator's stop log.
const (
	// HarnessGlob: a path one of the manifest's harnessGlobs names.
	HarnessGlob = "harness-glob"
	// HarnessDependencyKeyFile: a dependency key file (only the dependency
	// key globs make it harness) whose change is not an accepted dependency
	// version update, for example a POM change other than a literal or
	// property version update, or one whose property reaches another file.
	HarnessDependencyKeyFile = "dependency-key-file"
)

// HarnessKind names why Decide counts a delta as a harness change: HarnessGlob
// when any refused path is named by harnessGlobs, otherwise
// HarnessDependencyKeyFile (also for accepted version updates that together
// exceed project.MaxDependencyVersionChanges), or "" when no path is a
// harness change. It reads the same rule as Decide and changes no decision.
func HarnessKind(v project.Verification, changes []Change) string {
	kind, updates := "", 0
	for _, change := range changes {
		if !v.MatchesHarness(change.Path) {
			continue
		}
		if versionUpdate(v, change) {
			updates += len(change.DependencyVersions)
			continue
		}
		if v.MatchesHarnessGlobs(change.Path) {
			return HarnessGlob
		}
		kind = HarnessDependencyKeyFile
	}
	if kind == "" && updates > project.MaxDependencyVersionChanges {
		kind = HarnessDependencyKeyFile
	}
	return kind
}

// versionUpdate reports whether a change is a dependency version update the
// manifest accepts: a modified pom.xml only the dependency key globs make
// harness, whose recorded changes are each well formed.
func versionUpdate(v project.Verification, change Change) bool {
	if !change.VersionOnly || change.Added || change.Deleted || !v.VersionUpdatable(change.Path) ||
		len(change.DependencyVersions) > project.MaxDependencyVersionChanges {
		return false
	}
	for _, d := range change.DependencyVersions {
		if d.Path != change.Path || !project.ValidDependencyVersionChange(d) {
			return false
		}
	}
	return true
}

// compileFailure returns the files of a cross run that failed only because
// the base code could not compile the candidate's changed test files (tests,
// which never holds a deleted file), or nil when the compile-failure rule
// does not apply.
func compileFailure(cross Run, tests map[string]bool) []string {
	c := cross.CompileErrors
	if cross.ExitCode == 0 || cross.ExitCode == 124 || cross.ExitCode == 125 || c == nil || c.Truncated || len(c.Files) == 0 {
		return nil
	}
	for _, file := range c.Files {
		if !tests[file] {
			return nil
		}
	}
	return append([]string{}, c.Files...)
}

// collectionFailure returns, by module key, the changed test file each
// pytest collection error of a failed cross run is attributed to (the
// collection-failure rule, see Decide), or nil when the rule does not apply:
// the cross run passed, was killed by the timeout (124) or could not run
// (125), has no collection error, or has one that is not attributable. A
// collection error is attributable when its module key belongs to exactly
// one changed test file (tests, which never holds a deleted file), that
// file is a Python source (".py"), no other file
// of the candidate tree has the key (Change.SharedClassKeys), and the
// baseline report does not have the error (the base code with its own
// test files could not collect it either). A harness file is never one:
// Decide refuses a candidate that changes one ("harness-changed") before
// any rule reads the runs. One collection error that is
// not attributable makes the whole rule refuse: an unchanged test file, a
// helper or a harness file that does not import on the base code means
// something other than the candidate's new tests failed.
func collectionFailure(e Evidence, tests map[string]bool) map[string]string {
	cross := e.Cross
	if cross.ExitCode == 0 || cross.ExitCode == 124 || cross.ExitCode == 125 || len(cross.CollectionErrorModules) == 0 {
		return nil
	}
	shared := map[string]map[string]bool{}
	for _, change := range e.Changes {
		if !tests[change.Path] {
			continue
		}
		for _, key := range change.SharedClassKeys {
			if shared[change.Path] == nil {
				shared[change.Path] = map[string]bool{}
			}
			shared[change.Path][key] = true
		}
	}
	owners := map[string][]string{}
	for file := range tests {
		keys := map[string]bool{}
		changedTestClassKeys(file, keys)
		for key := range keys {
			owners[key] = append(owners[key], file)
		}
	}
	out := map[string]string{}
	for id, module := range cross.CollectionErrorModules {
		files := owners[module]
		if len(files) != 1 {
			return nil
		}
		file := files[0]
		_, inBaseline := e.Baseline.Tests[id]
		if inBaseline || cross.Tests[id] != Fail || !strings.HasSuffix(file, ".py") || shared[file][module] {
			return nil
		}
		out[module] = file
	}
	return out
}

// dependenciesUnavailable reports whether the missing-dependency rule (see
// Decide) applies to a failed candidate: with a report, a passing baseline
// and an accepted dependency version update (update), every candidate run
// failed with Run.MissingDependencies, not by a timeout, a command that
// could not run or a signal, and none reports a failing test.
func dependenciesUnavailable(e Evidence, report, update bool) bool {
	if !report || !update || e.Baseline.ExitCode != 0 {
		return false
	}
	for _, run := range e.Candidate {
		if run.ExitCode == 0 || run.ExitCode == 124 || run.ExitCode == 125 || run.ExitCode >= 128 || !run.MissingDependencies {
			return false
		}
		for _, status := range run.Tests {
			if status == Fail {
				return false
			}
		}
	}
	return true
}

// completeAnalysis reports whether the runs carry exactly the analysis
// evidence the settings ask for: one exit code per command on the baseline
// and on the first candidate run, and none on the cross run or a repetition.
func completeAnalysis(v project.Verification, e Evidence) bool {
	n := v.AnalysisCommands()
	if len(e.Cross.Analysis) != 0 || len(e.Baseline.Analysis) != n || len(e.Candidate[0].Analysis) != n {
		return false
	}
	for _, run := range e.Candidate[1:] {
		if len(run.Analysis) != 0 {
			return false
		}
	}
	return true
}

// allUpgrades reports whether every change is an Upgrade.
func allUpgrades(changes []project.DependencyVersionChange) bool {
	for _, c := range changes {
		if !Upgrade(c) {
			return false
		}
	}
	return true
}

// releaseNumbers is the leading numeric release of a version ("2.25.0" of
// "2.25.0.Final") and its remainder (".Final").
var releaseNumbers = regexp.MustCompile(`^([0-9]{1,9}(?:\.[0-9]{1,9}){0,7})(.*)$`)

// Upgrade reports whether a dependency version change moves to a strictly
// newer release: both versions start with a dotted numeric release, their
// remainders (qualifiers such as ".Final" or "-jre") are identical, and the
// new release is greater, comparing numbers one by one with missing ones
// read as zero. A removed version (To == ""), a downgrade, an equal
// release, a changed qualifier or a version this cannot order is not an
// upgrade.
func Upgrade(c project.DependencyVersionChange) bool {
	// An advised override's added BOM import (issue #1531) is never an
	// upgrade, so the dependency maintenance rule never accepts it: its pass
	// needs a test that fails on the base code.
	if c.Added {
		return false
	}
	from, to := releaseNumbers.FindStringSubmatch(c.From), releaseNumbers.FindStringSubmatch(c.To)
	if from == nil || to == nil || from[2] != to[2] {
		return false
	}
	a, b := strings.Split(from[1], "."), strings.Split(to[1], ".")
	for i := 0; i < len(a) || i < len(b); i++ {
		x, y := 0, 0
		if i < len(a) {
			x, _ = strconv.Atoi(a[i])
		}
		if i < len(b) {
			y, _ = strconv.Atoi(b[i])
		}
		if x != y {
			return y > x
		}
	}
	return false
}

// anyPass reports whether a report lists a passing test.
func anyPass(tests map[string]string) bool {
	for _, status := range tests {
		if status == Pass {
			return true
		}
	}
	return false
}

func sameTests(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for id, status := range a {
		if b[id] != status {
			return false
		}
	}
	return true
}

// Digest binds a decision and its summary into signed evidence.
func (d Decision) Digest() string {
	raw, _ := json.Marshal(d)
	return authority.Digest(raw)
}
