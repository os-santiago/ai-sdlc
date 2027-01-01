package executor

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/syntaxgate"
)

// The syntax gate (issue #1831). After the generator's last edit, and before
// the candidate can be handed to verification, every changed Python, Go, JSON
// and YAML file must parse (internal/syntaxgate: CPython's compile in an
// isolated child that writes no bytecode, go/parser, encoding/json, yaml.v3).
// Any other file is skipped with a recorded reason, and so is a file whose
// base version already failed to parse. The gate is deterministic and makes
// no model call; it runs inside the executor's sandbox with the worker
// image's own interpreter and reads no network.
//
// It runs twice:
//
//   - after a clean SCC exit, once the scope and build checks are done: while
//     a changed file does not parse and the generation's step and time
//     budgets allow (syntaxNudge, sized as the build check's continuations
//     but offered with or without generator tools),
//     SCC runs again on the same workspace with the original prompt and a
//     fixed note naming each file, line and parser message (SyntaxCheckNote),
//     at most MaxSyntaxNudges times. The continuation is the build check's:
//     the finished candidate is kept as a snapshot first, and one that fails
//     on its own, or that the run's own time cuts, is restored and salvaged.
//   - after the export is aligned (alignExport), on every exit the controller
//     would export (a clean exit, the budget, livelock, unbuilt-final-edit
//     and model-failure codes): a candidate that still does not parse exits
//     with SyntaxInvalidExitCode instead, or, when the generation ended on a
//     launcher budget, with the code that keeps that cause
//     (candidate.TimeBudgetSyntaxExitCode or StepBudgetSyntaxExitCode, issue
//     #1865: SCC stops between steps, so a budget can cut a multi-step
//     edit). None of these codes is exported, so the candidate never reaches
//     verification and spends no verification attempt or repair; the
//     controller stops the attempt as generation-syntax, or as
//     engine-budget-seconds or engine-budget-steps. The termination message
//     names the first finding's path and line for the operator
//     (FormatSCCTermination).
//
// A gate that cannot tell (an unreadable workspace, a Git directory with
// info/attributes, more changed content than it reads, a missing
// interpreter) leaves the generation as it was, as the scope check does:
// verification still decides. Every gate run writes one bounded line to the
// launcher's stderr (the container log) naming its outcome, its counts and
// the skipped files' reasons.

// SyntaxInvalidExitCode is the launcher's exit code for a candidate that
// still holds an unparseable changed file (candidate.SyntaxInvalidExitCode).
const SyntaxInvalidExitCode = candidate.SyntaxInvalidExitCode

// MaxSyntaxNudges bounds the syntax gate's continuations of one generation.
const MaxSyntaxNudges = 2

// maxSyntaxNoteFindings bounds the findings one note lists.
const maxSyntaxNoteFindings = 10

// maxNotePathBytes bounds a path the note lists; a longer one is counted,
// not listed.
const maxNotePathBytes = 512

// notePath is how the note names a finding's path: as is when it is a clean
// repository path (project.CleanPath), otherwise Go-quoted with every
// non-ASCII or control byte escaped (a name with a space, say), so the
// generator can still find the file and no raw control text reaches the
// prompt. false when the path is too long to list.
func notePath(path string) (string, bool) {
	if len(path) > maxNotePathBytes {
		return "", false
	}
	if project.CleanPath(path) == nil {
		return path, true
	}
	return strconv.QuoteToASCII(path), true
}

// SyntaxCheckNote is the fixed, installation-authored note a syntax gate
// continuation's prompt ends with. Its only repository text is each
// finding's path (notePath: as is when clean, escaped otherwise) and the
// parser's message, already sanitized to printable ASCII and bounded
// (syntaxgate.Sanitize); the line is an integer. tools says whether the
// generation offers generator tools: only then does the note ask for a
// build_test run.
func SyntaxCheckNote(findings []syntaxgate.Finding, tools bool) string {
	var out strings.Builder
	out.WriteString("\n\n## Syntax check (ai-sdlc)\n\n" +
		"An earlier session of this generation already changed this workspace and finished, but these changed " +
		"files do not parse. The launcher parsed every changed file with the language's own parser; verification " +
		"would fail on them before running any test:\n\n")
	listed, unlisted := 0, 0
	for _, f := range findings {
		path, ok := notePath(f.Path)
		if listed >= maxSyntaxNoteFindings || !ok {
			unlisted++
			continue
		}
		listed++
		location := path
		if f.Line > 0 {
			location += ":" + strconv.Itoa(f.Line)
		}
		fmt.Fprintf(&out, "  - %s (%s): %s\n", location, f.Language, syntaxgate.Sanitize(f.Message))
	}
	if unlisted > 0 {
		fmt.Fprintf(&out, "  - and %d more not listed here\n", unlisted)
	}
	out.WriteString("\nKeep the existing changes; do not start the task over. Open each file at the line named, and fix " +
		"the syntax with a targeted edit: complete a truncated line or string, close what is left open, restore " +
		"the indentation. Do not delete the file or the code to make it parse. ")
	if tools {
		out.WriteString("If you changed code, run build_test on its module. ")
	}
	out.WriteString("Then finish with a short summary.\n")
	return out.String()
}

// syntaxLogLine is the gate's one bounded operator line: its stage
// (continue or final), outcome (passed, refused or unavailable), counts, the
// first finding's location and the skip reasons with their counts.
func syntaxLogLine(stage string, r syntaxgate.Report, err error) string {
	outcome := "passed"
	switch {
	case err != nil:
		outcome = "unavailable"
	case r.Refused():
		outcome = "refused"
	}
	line := "ai-sdlc syntax gate: stage=" + stage + " outcome=" + outcome + " checked=" + strconv.Itoa(r.Checked) +
		" findings=" + strconv.Itoa(len(r.Findings)) + " skipped=" + strconv.Itoa(len(r.Skipped))
	if r.Refused() && project.CleanPath(r.Findings[0].Path) == nil {
		line += " first=" + r.Findings[0].Path + ":" + strconv.Itoa(r.Findings[0].Line)
	}
	counts := map[string]int{}
	for _, s := range r.Skipped {
		counts[s.Reason]++
	}
	reasons := make([]string, 0, len(counts))
	for reason, n := range counts {
		reasons = append(reasons, reason+"="+strconv.Itoa(n))
	}
	sort.Strings(reasons)
	if len(reasons) > 0 {
		line += " skipReasons=" + strings.Join(reasons, ",")
	}
	var named []string
	for _, s := range r.Skipped {
		if len(named) < maxSyntaxNoteFindings && project.CleanPath(s.Path) == nil {
			named = append(named, s.Path+"="+s.Reason)
		}
	}
	if len(named) > 0 {
		line += " skippedFiles=" + strings.Join(named, ",")
	}
	return line + "\n"
}
