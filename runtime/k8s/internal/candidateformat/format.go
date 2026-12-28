// Package candidateformat decides the output of a manifest's deterministic
// formatter (project.Format, issue #1512) for one candidate. The formatter
// runs offline in the verification image (repository-tests format); this
// package is the trusted, pure part: it parses the runner's bounded result
// and keeps the formatted tree only when every rule holds. Anything else
// leaves the candidate exactly as generated, with a recorded reason. It never
// reads a filesystem (except Collect, in the runner) or runs a command.
//
// The invariant it keeps: the formatted tree it returns is the tree the
// candidate is captured as, so verification, review and publication all see
// the same tree and its digest (candidate.Build binds it). The unformatted
// tree is kept as the raw export, whose digest the capture already records.
package candidateformat

import (
	"bytes"
	"encoding/json"
	"errors"
	"sort"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// Versions of the runner's result line and of the recorded evidence.
const (
	ResultVersion   = "ai-sdlc.format-result/v1"
	EvidenceVersion = "ai-sdlc.format-evidence/v1"
)

// Bounds of a result. The changed files are bounded by the publication's own
// hard limits: a formatter output larger than any publication could send is
// not worth carrying back.
const (
	MaxChanges = 200
	// MaxChangedBytes is the sum of every changed file's new content.
	MaxChangedBytes = 4 * 1024 * 1024
	// MaxFileBytes is one changed file's new content.
	MaxFileBytes = project.MaxPublishedFileBytes
	// MaxResultBytes bounds the result line: base64 of MaxChangedBytes, the
	// paths and the JSON framing.
	MaxResultBytes = MaxChangedBytes/3*4 + 4 + MaxChanges*(workspacebundle.MaxPathBytes+64) + 4096
	// MaxEvidencePaths bounds the paths the evidence names.
	MaxEvidencePaths = 16
	// MaxEvidenceBytes bounds the encoded evidence (the store checks it too).
	MaxEvidenceBytes = 24 * 1024
)

// Outcomes of the format step.
const (
	// Applied: the candidate is captured as the formatted tree.
	Applied = "applied"
	// Unchanged: the formatter succeeded and changed nothing.
	Unchanged = "unchanged"
	// Failed: the formatter failed or timed out, or its result was invalid;
	// the candidate is captured unformatted.
	Failed = "failed"
	// Refused: the formatter's output broke a rule; the candidate is
	// captured unformatted.
	Refused = "refused"
	// Skipped: the step did not run (see the Skip* reasons); the candidate
	// is captured unformatted.
	Skipped = "skipped"
)

// Reasons for a non-applied outcome.
const (
	ReasonExit          = "formatter-exit"
	ReasonTimeout       = "formatter-timeout"
	ReasonResult        = "result-invalid"
	ReasonNotIdempotent = "not-idempotent"
	ReasonRemovedFile   = "removed-file"
	ReasonTruncated     = "truncated"
	ReasonUnknownPath   = "unknown-path"
	ReasonUntouchedPath = "untouched-path"
	ReasonOutsidePaths  = "outside-paths"
	ReasonHarness       = "harness"
	ReasonPublication   = "publication-scope"
	ReasonLimits        = "publication-limits"
	ReasonRevertsChange = "reverts-candidate"
	SkipInstallation    = "installation"
	SkipTime            = "time"
	SkipDependencies    = "dependencies-unavailable"
	SkipExternalReview  = "external-review"
	SkipInfrastructure  = "infrastructure"
	// SkipFormatterUnavailable: the formatter could not be run at all, its
	// program not found or not executable (exit 127 or 126, the runner's
	// and a shell wrapper's "not found" and "cannot execute"; issue #1831).
	SkipFormatterUnavailable = "formatter-unavailable"
	SkipCandidateInvalid     = "candidate-invalid"
)

var reasons = map[string]map[string]bool{
	Applied:   {"": true},
	Unchanged: {"": true},
	Failed:    {ReasonExit: true, ReasonTimeout: true, ReasonResult: true},
	Refused: {ReasonNotIdempotent: true, ReasonRemovedFile: true, ReasonTruncated: true, ReasonUnknownPath: true, ReasonUntouchedPath: true,
		ReasonOutsidePaths: true, ReasonHarness: true, ReasonPublication: true, ReasonLimits: true, ReasonRevertsChange: true},
	Skipped: {SkipInstallation: true, SkipTime: true, SkipDependencies: true, SkipExternalReview: true, SkipInfrastructure: true, SkipCandidateInvalid: true, SkipFormatterUnavailable: true},
}

// ErrResult is an invalid runner result.
var ErrResult = errors.New("invalid format result")

// Change is one tracked file the formatter rewrote: its whole new content.
type Change struct {
	Path string `json:"path"`
	Data []byte `json:"data"`
}

// Result is the runner's single bounded result line. The formatter runs
// once on the imported tree and, when it exits 0, once more on a fresh copy
// of its own output: Idempotent reports that the second run exited 0 and
// changed no tracked file. A second run that times out, or that a signal
// killed or that never started (Cause), reports its own ExitCode, TimedOut
// and Cause instead, decided as a first run's would be; a second run's own
// nonzero exit judges the formatter's output, not the candidate, and is only
// not idempotent. Changes and Removed compare the first run's
// output with the imported tree, tracked files only (build output the
// formatter writes next to the sources is ignored).
type Result struct {
	Version  string `json:"version"`
	ExitCode int    `json:"exitCode"`
	TimedOut bool   `json:"timedOut"`
	// Idempotent is meaningful only for a first run that exited 0.
	Idempotent bool `json:"idempotent"`
	// Removed are tracked files the first run removed or replaced with
	// something other than a regular file.
	Removed []string `json:"removed"`
	Changes []Change `json:"changes"`
	// Truncated: the changes exceeded MaxChanges, MaxFileBytes or
	// MaxChangedBytes and are not all listed.
	Truncated bool `json:"truncated"`
	// Cause is the runner's own observation behind an exit code that is no
	// verdict of the formatter (issue #1831): CauseUnavailable (not on the
	// reviewed PATH, or not started) or CauseSignal (killed by a signal);
	// empty for a formatter that exited by itself or timed out. It decides,
	// not the exit code: a formatter that exits 125 or 200 by itself is a
	// verdict.
	Cause string `json:"cause,omitempty"`
}

// Result causes (repositorytests.FormatCauseUnavailable and
// FormatCauseSignal).
const (
	CauseUnavailable = "unavailable"
	CauseSignal      = "signal"
)

// Encode is the result's one line (without the newline).
func (r Result) Encode() []byte {
	raw, _ := json.Marshal(r)
	return raw
}

// ParseResult decodes one result line strictly and checks its bounds.
func ParseResult(raw []byte) (Result, error) {
	var r Result
	if len(raw) == 0 || len(raw) > MaxResultBytes || authority.DecodeStrict(raw, &r) != nil || r.Version != ResultVersion ||
		r.Removed == nil || r.Changes == nil || len(r.Removed) > MaxChanges || len(r.Changes) > MaxChanges ||
		r.ExitCode < 0 || r.ExitCode > 255 || (r.Cause != "" && r.Cause != CauseUnavailable && r.Cause != CauseSignal) {
		return Result{}, ErrResult
	}
	seen := map[string]bool{}
	total := 0
	for _, c := range r.Changes {
		if !workspacebundle.ValidPath(c.Path) || seen[c.Path] || len(c.Data) > MaxFileBytes {
			return Result{}, ErrResult
		}
		seen[c.Path] = true
		total += len(c.Data)
	}
	for _, p := range r.Removed {
		if !workspacebundle.ValidPath(p) || seen[p] {
			return Result{}, ErrResult
		}
		seen[p] = true
	}
	if total > MaxChangedBytes {
		return Result{}, ErrResult
	}
	return r, nil
}

// Evidence is the format step's record kept with the candidate. It names
// only enumerated outcomes and reasons, tree digests and repository paths,
// never formatter output.
type Evidence struct {
	Version string `json:"version"`
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
	// InputTreeSHA256 is the exported (unformatted) candidate tree.
	InputTreeSHA256 string `json:"inputTreeSHA256"`
	// OutputTreeSHA256 is the tree the candidate is captured as: the
	// formatted tree when applied, otherwise the input tree.
	OutputTreeSHA256 string `json:"outputTreeSHA256"`
	// Files counts the formatted files (applied) or the offending ones.
	Files int `json:"files,omitempty"`
	// Paths names at most MaxEvidencePaths of them, sorted.
	Paths []string `json:"paths,omitempty"`
}

// Encode returns the canonical evidence, or nil when it is invalid.
func (e Evidence) Encode() []byte {
	if !e.valid() {
		return nil
	}
	raw, err := json.Marshal(e)
	if err != nil || len(raw) > MaxEvidenceBytes {
		return nil
	}
	return raw
}

// DecodeEvidence decodes and checks stored evidence.
func DecodeEvidence(raw []byte) (Evidence, error) {
	var e Evidence
	if len(raw) == 0 || len(raw) > MaxEvidenceBytes || authority.DecodeStrict(raw, &e) != nil || !e.valid() {
		return Evidence{}, ErrResult
	}
	return e, nil
}

func (e Evidence) valid() bool {
	if e.Version != EvidenceVersion || !reasons[e.Outcome][e.Reason] || !workspacebundle.ValidDigest(e.InputTreeSHA256) ||
		!workspacebundle.ValidDigest(e.OutputTreeSHA256) || len(e.Paths) > MaxEvidencePaths || e.Files < len(e.Paths) || e.Files > workspacebundle.MaxFiles {
		return false
	}
	if (e.Outcome == Applied) != (e.InputTreeSHA256 != e.OutputTreeSHA256) {
		return false
	}
	for i, p := range e.Paths {
		if !workspacebundle.ValidPath(p) || (i > 0 && e.Paths[i-1] >= p) {
			return false
		}
	}
	return true
}

// Skip is the evidence of a step that did not run on tree.
func Skip(tree workspacebundle.Bundle, reason string) Evidence {
	digest, _ := tree.TreeDigest()
	return Evidence{Version: EvidenceVersion, Outcome: Skipped, Reason: reason, InputTreeSHA256: digest, OutputTreeSHA256: digest}
}

// formatterSkip names a result that is no verdict of the formatter on the
// candidate (issue #1831), or "" for a verdict. The runner's own
// observation decides first (Result.Cause): a program not on the reviewed
// PATH or not started is formatter-unavailable, a process a signal killed
// (an out-of-memory kill, say) is infrastructure. Of the codes a command
// exits with by itself, only a shell wrapper's conventions are no verdict:
// 126 and 127 ("cannot execute", "not found") are formatter-unavailable,
// and 129 to 192 (128 plus a signal number, a child killed by a signal) are
// infrastructure. Any other exit, 125 or 200 included, is the formatter's
// verdict. The step is then skipped and the candidate is captured
// unformatted, as before; only a verdict is Failed (formatter-exit), which
// capture refuses. A timeout wrapper inside the manifest command exits 124
// on its own expiry, which is such a verdict: bound the formatter with
// format.timeoutSeconds instead.
func formatterSkip(r Result) string {
	switch {
	case r.Cause == CauseUnavailable:
		return SkipFormatterUnavailable
	case r.Cause == CauseSignal:
		return SkipInfrastructure
	case r.ExitCode == 126 || r.ExitCode == 127:
		return SkipFormatterUnavailable
	case r.ExitCode >= 129 && r.ExitCode <= 192:
		return SkipInfrastructure
	}
	return ""
}

// Apply decides the formatter's result r for the exported candidate tree
// against source, the original base tree the candidate's delta is built
// against, under the manifest m. It returns the tree to capture and its
// evidence. The tree is the formatted one only when every rule holds:
//
//   - the formatter exited 0 within its timeout (an exit that is no verdict,
//     formatterSkip, is skipped), and a second run on its own
//     output changed nothing (idempotent);
//   - it removed no tracked file and its changes were not truncated;
//   - every file it changed is a file of the candidate tree that the
//     candidate itself added or changed against source (it never touches a
//     file the generation left alone);
//   - every such file matches format.paths (when set), no harness glob, and
//     the publication allow and deny rules;
//   - the formatted candidate is not the base tree and stays within the
//     publication limits.
//
// Otherwise it returns tree itself, unchanged. Apply is idempotent: applying
// it to its own output with an empty result is Unchanged and returns that
// output.
func Apply(m project.Manifest, source, tree workspacebundle.Bundle, r Result) (workspacebundle.Bundle, Evidence) {
	input, err := tree.TreeDigest()
	if err != nil || m.Verification == nil || m.Verification.Format == nil || source.Validate() != nil || source.SourceSHA != tree.SourceSHA {
		e := Evidence{Version: EvidenceVersion, Outcome: Skipped, Reason: SkipCandidateInvalid, InputTreeSHA256: input, OutputTreeSHA256: input}
		return tree, e
	}
	keep := func(outcome, reason string, paths []string) (workspacebundle.Bundle, Evidence) {
		return tree, evidence(outcome, reason, input, input, paths)
	}
	switch {
	case r.Version != ResultVersion:
		return keep(Failed, ReasonResult, nil)
	case r.TimedOut:
		return keep(Failed, ReasonTimeout, nil)
	case formatterSkip(r) != "":
		return keep(Skipped, formatterSkip(r), nil)
	case r.ExitCode != 0:
		return keep(Failed, ReasonExit, nil)
	case len(r.Removed) > 0:
		return keep(Refused, ReasonRemovedFile, r.Removed)
	case r.Truncated:
		return keep(Refused, ReasonTruncated, nil)
	case !r.Idempotent:
		return keep(Refused, ReasonNotIdempotent, changedPaths(r.Changes))
	case len(r.Changes) == 0:
		return keep(Unchanged, "", nil)
	}
	v, f := *m.Verification, *m.Verification.Format
	base := map[string]workspacebundle.File{}
	for _, file := range source.Files {
		base[file.Path] = file
	}
	files := map[string]int{}
	for i, file := range tree.Files {
		files[file.Path] = i
	}
	formatted := workspacebundle.Bundle{Version: tree.Version, SourceSHA: tree.SourceSHA, Files: append([]workspacebundle.File(nil), tree.Files...)}
	rule := map[string][]string{}
	for _, c := range r.Changes {
		i, ok := files[c.Path]
		if ok && bytes.Equal(tree.Files[i].Data, c.Data) {
			// Not a change (the runner lists none such); nothing to check.
			continue
		}
		var reason string
		switch {
		case !ok:
			reason = ReasonUnknownPath
		case untouched(base, tree.Files[i]):
			reason = ReasonUntouchedPath
		case !f.MatchesFormatPath(c.Path):
			reason = ReasonOutsidePaths
		case v.MatchesHarness(c.Path):
			reason = ReasonHarness
		case !m.Publication.Allows(c.Path):
			reason = ReasonPublication
		}
		if reason != "" {
			rule[reason] = append(rule[reason], c.Path)
			continue
		}
		formatted.Files[i] = workspacebundle.File{Path: c.Path, Mode: tree.Files[i].Mode, Data: bytes.Clone(c.Data)}
	}
	// The first broken rule, in a fixed order, names the refusal.
	for _, reason := range []string{ReasonUnknownPath, ReasonUntouchedPath, ReasonOutsidePaths, ReasonHarness, ReasonPublication} {
		if len(rule[reason]) > 0 {
			return keep(Refused, reason, rule[reason])
		}
	}
	output, err := formatted.TreeDigest()
	if err != nil || formatted.Validate() != nil {
		return keep(Refused, ReasonLimits, changedPaths(r.Changes))
	}
	if output == input {
		// Every listed change equals the exported file: nothing to apply.
		return keep(Unchanged, "", nil)
	}
	if sourceTree, e := source.TreeDigest(); e != nil || output == sourceTree {
		return keep(Refused, ReasonRevertsChange, changedPaths(r.Changes))
	}
	d, err := candidate.Build(source, formatted)
	if err != nil {
		return keep(Refused, ReasonLimits, changedPaths(r.Changes))
	}
	if m.Publication.Violations(candidate.ScopeChanges(d)).Reason() != "" {
		return keep(Refused, ReasonLimits, changedPaths(r.Changes))
	}
	// Only the files whose bytes actually changed are named.
	var applied []string
	for _, c := range r.Changes {
		if !bytes.Equal(tree.Files[files[c.Path]].Data, c.Data) {
			applied = append(applied, c.Path)
		}
	}
	return formatted, evidence(Applied, "", input, output, applied)
}

// untouched reports whether the candidate left file exactly as in base.
func untouched(base map[string]workspacebundle.File, file workspacebundle.File) bool {
	b, ok := base[file.Path]
	return ok && b.Mode == file.Mode && bytes.Equal(b.Data, file.Data)
}

func changedPaths(changes []Change) []string {
	paths := make([]string, 0, len(changes))
	for _, c := range changes {
		paths = append(paths, c.Path)
	}
	return paths
}

func evidence(outcome, reason, input, output string, paths []string) Evidence {
	sorted := append([]string(nil), paths...)
	sort.Strings(sorted)
	e := Evidence{Version: EvidenceVersion, Outcome: outcome, Reason: reason, InputTreeSHA256: input, OutputTreeSHA256: output, Files: len(sorted)}
	if len(sorted) > MaxEvidencePaths {
		sorted = sorted[:MaxEvidencePaths]
	}
	if len(sorted) > 0 {
		e.Paths = sorted
	}
	// The sample shrinks until the encoding fits; Files and the reason stay.
	for len(e.Paths) > 0 {
		if raw, err := json.Marshal(e); err == nil && len(raw) <= MaxEvidenceBytes {
			break
		}
		e.Paths = e.Paths[:len(e.Paths)-1]
	}
	if len(e.Paths) == 0 {
		e.Paths = nil
	}
	return e
}

// Formatted returns tree with changes applied (paths not in tree are
// ignored), for the runner's idempotence run.
func Formatted(tree workspacebundle.Bundle, changes []Change) workspacebundle.Bundle {
	data := map[string][]byte{}
	for _, c := range changes {
		data[c.Path] = c.Data
	}
	out := workspacebundle.Bundle{Version: tree.Version, SourceSHA: tree.SourceSHA, Files: make([]workspacebundle.File, len(tree.Files))}
	for i, f := range tree.Files {
		if d, ok := data[f.Path]; ok {
			f.Data = d
		}
		out.Files[i] = f
	}
	return out
}
