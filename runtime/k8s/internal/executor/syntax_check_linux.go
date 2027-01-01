package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/generatortools"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/syntaxgate"
)

// syntaxCheckBound bounds one syntax gate run: the listing, the reads and
// both Python checker calls (each also bounded by syntaxgate.PythonBound).
const syntaxCheckBound = 90 * time.Second

// pythonInterpreter is the worker image's Python (apk python3); a variable
// only for tests.
var pythonInterpreter = "/usr/bin/python3"

// syntaxLog is where the gate's operator line goes; a variable only for
// tests.
var syntaxLog io.Writer = os.Stderr

// errSyntaxCheck reports a syntax gate that cannot tell.
var errSyntaxCheck = errors.New("syntax check unavailable")

var gitObjectID = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// syntaxReadLimit bounds the changed content one gate run reads; a variable
// only for tests.
var syntaxReadLimit = syntaxgate.MaxTotalBytes

// workspaceSyntax runs the syntax gate over the workspace's changes against
// the baseline commit baseline, listed as the export holds them
// (workspaceChanges, with the ignore rules: alignExport removes every
// ignored new file before the final gate, in every mode, so neither gate
// parses or nudges on a file the export will not hold). Only the content of
// a file in a language the gate parses is read, changed tracked files
// first, within syntaxReadLimit; a file that does not fit is skipped as
// over-limit and the gate goes on with the rest, so one large file never
// makes the whole gate unable to tell. Deleted paths have nothing to
// parse; a changed path that is not a regular file is skipped
// (not-regular-file). The base version of a file is read, by its baseline
// blob id, only for a file that fails, so the gate can skip a file that
// already failed to parse at the base; a base that is not a regular file
// has no blob id, and the file is decided without a base. The Python
// checker runs in a fresh private directory, removed afterwards.
func workspaceSyntax(ctx context.Context, parent, baseline string) (syntaxgate.Report, error) {
	ctx, cancel := context.WithTimeout(ctx, syntaxCheckBound)
	defer cancel()
	listing := changeListing{read: func(path string) bool { return syntaxgate.Language(path) != "" }, overLimit: true}
	changes, err := workspaceChanges(ctx, parent, baseline, "ai-sdlc-syntax-index", syntaxReadLimit, listing)
	if err != nil {
		return syntaxgate.Report{}, errSyntaxCheck
	}
	var files []syntaxgate.File
	var unread []syntaxgate.Skipped
	blobs := map[string]string{}
	for _, c := range changes {
		switch {
		case c.Deleted:
			continue
		case c.Mode == 0:
			unread = append(unread, syntaxgate.Skipped{Path: c.Path, Reason: syntaxgate.SkipNotRegular})
			continue
		case c.OverLimit:
			unread = append(unread, syntaxgate.Skipped{Path: c.Path, Reason: syntaxgate.SkipOverLimit})
			continue
		}
		files = append(files, syntaxgate.File{Path: c.Path, Data: c.Data})
		if c.BaseBlob != "" {
			blobs[c.Path] = c.BaseBlob
		}
	}
	scratch, err := os.MkdirTemp(filepath.Join(parent, "tmp"), "ai-sdlc-syntax-python-")
	if err != nil {
		return syntaxgate.Report{}, errSyntaxCheck
	}
	defer os.RemoveAll(scratch)
	python := syntaxgate.CommandPython(pythonInterpreter, scratch)
	report := syntaxgate.Check(ctx, files, python)
	if report.Refused() {
		// Read the base of each failing file that has one, and decide those
		// files again with it; every other outcome stands.
		index := filepath.Join(parent, "tmp", "ai-sdlc-syntax-index")
		defer os.Remove(index)
		var again []syntaxgate.File
		var kept []syntaxgate.Finding
		for _, f := range report.Findings {
			blob, ok := blobs[f.Path]
			if !ok {
				kept = append(kept, f)
				continue
			}
			if !gitObjectID.MatchString(blob) {
				return syntaxgate.Report{}, errSyntaxCheck
			}
			base, err := workspaceGit(ctx, parent, index, syntaxgate.MaxFileBytes, nil, "cat-file", "blob", blob)
			if err != nil {
				return syntaxgate.Report{}, errSyntaxCheck
			}
			for _, file := range files {
				if file.Path == f.Path {
					file.Base, file.HasBase = base, true
					again = append(again, file)
				}
			}
		}
		// The bases count toward the gate's bounds, so the failing files
		// are decided again in batches that each fit them: a base that
		// does not fit with the others never turns a file that already
		// failed into an over-limit skip (PR #1833 review).
		report.Findings = kept
		for _, batch := range baseBatches(again) {
			decided := syntaxgate.Check(ctx, batch, python)
			report.Findings = append(report.Findings, decided.Findings...)
			report.Skipped = append(report.Skipped, decided.Skipped...)
		}
	}
	report.Skipped = append(report.Skipped, unread...)
	report.Sort()
	return report, nil
}

// baseBatches splits files, in order, into batches whose content and base
// content together fit syntaxgate.MaxTotalBytes. Every file fits alone: its
// content and its base are each within syntaxgate.MaxFileBytes.
func baseBatches(files []syntaxgate.File) [][]syntaxgate.File {
	var batches [][]syntaxgate.File
	var batch []syntaxgate.File
	total := 0
	for _, f := range files {
		size := len(f.Data) + len(f.Base)
		if len(batch) > 0 && total+size > syntaxgate.MaxTotalBytes {
			batches = append(batches, batch)
			batch, total = nil, 0
		}
		batch = append(batch, f)
		total += size
	}
	if len(batch) > 0 {
		batches = append(batches, batch)
	}
	return batches
}

// syntaxChecked runs the syntax gate's continuations after a clean SCC exit
// (syntax_check.go) on the generation's workspace, with SCC's continuation
// run by runGeneration under the generation's ends.
func syntaxChecked(ctx, runCtx context.Context, a Assignment, p Profile, stop ends, env []string, prompt string, started time.Time, tail *stderrTail, end sccRun, baseline string) sccRun {
	run := func(args []string) sccRun { return runGeneration(runCtx, p, stop, env, args, tail) }
	return syntaxCheck(ctx, runCtx, WorkspaceDirectory, a, p, prompt, started, end, run, baseline)
}

// syntaxNudge decides whether a syntax gate continuation may start, and with
// which budget. usedSteps are the steps the earlier runs reported, runs how
// many ran, and elapsed the time since the first run started. Unlike the
// build check's buildNudge it needs no generator tools: a generation without
// tools gets the same bounded repair (issue #1831), since its slip would
// otherwise end as a terminal syntax stop. A continuation needs
// MinNudgeSteps after one model call per earlier run's final answer, and
// time for one model call window (and one tool window when the generation
// offers tools, tools: ToolsEnabled) before SCC's own time budget ends.
// MaxSyntaxNudges bounds how many start.
func syntaxNudge(p Profile, tools bool, runs, usedSteps int, elapsed time.Duration) (nudgePlan, bool) {
	if usedSteps < 0 || runs < 1 {
		return nudgePlan{}, false
	}
	steps := p.MaxSteps - usedSteps - runs
	seconds := SCCSeconds(p) - int((elapsed+time.Second-1)/time.Second)
	need := p.CallWindow()
	if tools && p.Tools != nil {
		need += time.Duration(p.Tools.Seconds) * time.Second
	}
	if steps < MinNudgeSteps || time.Duration(seconds)*time.Second < need {
		return nudgePlan{}, false
	}
	return nudgePlan{Steps: steps, Seconds: seconds}, true
}

// syntaxCheck is the syntax gate's continuation loop on the workspace under
// parent. While a changed file does not parse and syntaxNudge allows, run
// starts SCC once more with the original prompt and SyntaxCheckNote, its
// summary of the earlier run moved aside, after the finished candidate is
// kept as a snapshot, at most MaxSyntaxNudges times. It returns the last
// run's end; the final gate (syntaxGateExit) decides the exit code. A
// continuation that fails on its own, or that the run's own time cuts, gets
// the finished candidate restored and is salvaged, as the build check's.
// A continuation that ends cleanly is checked again against the build
// record, on the whole candidate: an edit left unbuilt keeps (or gets) the
// unbuilt-final-edit label, and a candidate whose every changed module was
// built after its last edit loses an earlier one.
func syntaxCheck(ctx, runCtx context.Context, parent string, a Assignment, p Profile, prompt string, started time.Time, end sccRun, run func(args []string) sccRun, baseline string) sccRun {
	tools := ToolsEnabled(p, a.Tools)
	for n := 0; n < MaxSyntaxNudges; n++ {
		report, err := workspaceSyntax(runCtx, parent, baseline)
		_, _ = io.WriteString(syntaxLog, syntaxLogLine("continue", report, err))
		if err != nil || !report.Refused() {
			return end
		}
		steps, runs, readable := generationSteps(parent)
		if !readable {
			return end
		}
		if _, fits := syntaxNudge(p, tools, runs, steps, time.Since(started)); !fits {
			return end
		}
		original, err := os.ReadFile(prompt)
		continued := fmt.Sprintf("%s/run/prompt-syntax-check-%d.md", parent, n+1)
		if err != nil || os.WriteFile(continued, append(original, SyntaxCheckNote(report.Findings, tools)...), 0600) != nil {
			return end
		}
		finished, err := snapshotWorkspace(runCtx, parent, baseline)
		plan, fits := syntaxNudge(p, tools, runs, steps, time.Since(started))
		if err != nil || !fits || os.Rename(SummaryFile(parent), fmt.Sprintf("%s/run/summary-syntax-%d.json", parent, n)) != nil {
			return end
		}
		end = run(continuationArgumentsAt(p, parent, continued, plan))
		if end.byCallBudget && !end.byStop {
			return end
		}
		if end.err != nil {
			code := -1
			var exit *exec.ExitError
			if errors.As(end.err, &exit) {
				code = exit.ExitCode()
			}
			clean, salvage := continuationExit(code)
			if !clean {
				end.salvage = salvage && !end.byStop
				if end.salvage {
					_ = restoreWorkspace(ctx, parent, finished)
				}
				return end
			}
			end.err = nil
		}
		// The build check of the whole candidate as the continuation left
		// it, not of the continuation's own edits: a continuation that
		// built every changed module clears an earlier unbuilt label, and
		// one that cannot be read keeps it (syntaxContinuationUnbuilt).
		end.unbuilt = syntaxContinuationUnbuilt(runCtx, parent, a, p, baseline)
	}
	return end
}

// syntaxContinuationUnbuilt is the build check of the candidate a clean
// syntax continuation left (unbuiltModules): true when a declared module
// changed after its last passing build_test run, or when the check cannot
// read the candidate. A generation without tools (ToolsEnabled: the profile
// or the manifest offers none) had no build_test to run, so, as Run skips
// buildChecked for it, nothing is unbuilt.
func syntaxContinuationUnbuilt(ctx context.Context, parent string, a Assignment, p Profile, baseline string) bool {
	if !ToolsEnabled(p, a.Tools) {
		return false
	}
	diff := generatortools.GitCandidate("/usr/bin/git", parent+"/git", parent+"/repository", parent+"/tmp", baseline)
	records, _ := generatortools.ReadBuildRecords(generatortools.BuildRecordFile(parent))
	current, diffErr := diff(ctx)
	if errors.Is(diffErr, generatortools.ErrGitAttributes) {
		return true
	}
	modules, err := unbuiltModules(*a.Tools, current, diffErr, records)
	return err != nil || len(modules) > 0
}

// generationSteps sums the step counts of every SCC run summary of the
// generation (the current summary and each earlier run's, moved aside by a
// continuation), and counts them. false when any of them is unreadable.
func generationSteps(parent string) (steps, runs int, ok bool) {
	paths, err := filepath.Glob(filepath.Join(parent, "run", "summary-*.json"))
	if err != nil {
		return 0, 0, false
	}
	paths = append(paths, SummaryFile(parent))
	for _, path := range paths {
		n, readable := summarySteps(path)
		if !readable {
			return 0, 0, false
		}
		steps += n
		runs++
	}
	return steps, runs, true
}

// syntaxGateExit is the final syntax gate on the aligned export of a
// generation: for an exit the controller would export (exportedLauncherExit)
// whose candidate holds a changed file that does not parse, it returns
// candidate.SyntaxRefusedExit(code) and that file's location: the budget
// codes keep their cause (30 for the time budget, 31 for the step budget,
// issue #1865), every other exported exit becomes SyntaxInvalidExitCode.
// Any other exit, a candidate that parses and a gate that cannot tell keep
// code.
func syntaxGateExit(ctx context.Context, parent string, code int, baseline string) (int, *syntaxgate.Finding) {
	if !exportedLauncherExit(code) {
		return code, nil
	}
	report, err := workspaceSyntax(ctx, parent, baseline)
	_, _ = io.WriteString(syntaxLog, syntaxLogLine("final", report, err))
	if err != nil || !report.Refused() {
		return code, nil
	}
	first := report.Findings[0]
	return int(candidate.SyntaxRefusedExit(int32(code))), &first
}
