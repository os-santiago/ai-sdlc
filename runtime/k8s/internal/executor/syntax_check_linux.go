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

// workspaceSyntax runs the syntax gate over the workspace's changes against
// the baseline commit baseline, listed exactly as the scope check lists them
// (workspaceChanges: the paths the export holds once alignExport pruned the
// ignored ones). Deleted paths have nothing to parse; a changed path that is
// not a regular file is skipped (not-regular-file). The base version of a
// file is read, by its baseline blob id, only for a file that fails, so the
// gate can skip a file that already failed to parse at the base.
func workspaceSyntax(ctx context.Context, parent, baseline string) (syntaxgate.Report, error) {
	ctx, cancel := context.WithTimeout(ctx, syntaxCheckBound)
	defer cancel()
	changes, err := workspaceChanges(ctx, parent, baseline, "ai-sdlc-syntax-index", syntaxgate.MaxTotalBytes)
	if err != nil {
		return syntaxgate.Report{}, errSyntaxCheck
	}
	var files []syntaxgate.File
	var notRegular []syntaxgate.Skipped
	blobs := map[string]string{}
	for _, c := range changes {
		switch {
		case c.Deleted:
			continue
		case c.Mode == 0:
			notRegular = append(notRegular, syntaxgate.Skipped{Path: c.Path, Reason: syntaxgate.SkipNotRegular})
			continue
		}
		files = append(files, syntaxgate.File{Path: c.Path, Data: c.Data})
		if c.BaseBlob != "" {
			blobs[c.Path] = c.BaseBlob
		}
	}
	python := syntaxgate.CommandPython(pythonInterpreter, filepath.Join(parent, "tmp"))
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
		decided := syntaxgate.Check(ctx, again, python)
		report.Findings = append(kept, decided.Findings...)
		report.Skipped = append(report.Skipped, decided.Skipped...)
	}
	report.Skipped = append(report.Skipped, notRegular...)
	report.Sort()
	return report, nil
}

// syntaxChecked runs the syntax gate's continuations after a clean SCC exit
// (syntax_check.go) on the generation's workspace, with SCC's continuation
// run by runGeneration under the generation's ends.
func syntaxChecked(ctx, runCtx context.Context, a Assignment, p Profile, stop ends, env []string, prompt string, started time.Time, tail *stderrTail, end sccRun, baseline string) sccRun {
	run := func(args []string) sccRun { return runGeneration(runCtx, p, stop, env, args, tail) }
	return syntaxCheck(ctx, runCtx, WorkspaceDirectory, a, p, prompt, started, end, run, baseline)
}

// syntaxCheck is the syntax gate's continuation loop on the workspace under
// parent. While a changed file does not parse and buildNudge allows, run
// starts SCC once more with the original prompt and SyntaxCheckNote, its
// summary of the earlier run moved aside, after the finished candidate is
// kept as a snapshot, at most MaxSyntaxNudges times. It returns the last
// run's end; the final gate (syntaxGateExit) decides the exit code. A
// continuation that fails on its own, or that the run's own time cuts, gets
// the finished candidate restored and is salvaged, as the build check's.
// A continuation that ends cleanly is checked again against the build
// record, so an edit it left unbuilt keeps the unbuilt-final-edit label.
func syntaxCheck(ctx, runCtx context.Context, parent string, a Assignment, p Profile, prompt string, started time.Time, end sccRun, run func(args []string) sccRun, baseline string) sccRun {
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
		// Fixing syntax needs no build_test call, so the tool calls spent do
		// not decide (0); the steps and time do.
		if _, fits := buildNudge(p, 0, runs, steps, 0, time.Since(started)); !fits {
			return end
		}
		original, err := os.ReadFile(prompt)
		continued := fmt.Sprintf("%s/run/prompt-syntax-check-%d.md", parent, n+1)
		if err != nil || os.WriteFile(continued, append(original, SyntaxCheckNote(report.Findings)...), 0600) != nil {
			return end
		}
		finished, err := snapshotWorkspace(runCtx, parent, baseline)
		plan, fits := buildNudge(p, 0, runs, steps, 0, time.Since(started))
		if err != nil || !fits || os.Rename(SummaryFile(parent), fmt.Sprintf("%s/run/summary-syntax-%d.json", parent, n)) != nil {
			return end
		}
		unbuilt := end.unbuilt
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
		end.unbuilt = unbuilt || syntaxContinuationUnbuilt(runCtx, parent, a, baseline)
	}
	return end
}

// syntaxContinuationUnbuilt is the build check of the candidate a clean
// syntax continuation left (unbuiltModules): true when a declared module
// changed after its last passing build_test run, or when the check cannot
// read the candidate.
func syntaxContinuationUnbuilt(ctx context.Context, parent string, a Assignment, baseline string) bool {
	if a.Tools == nil {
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
// SyntaxInvalidExitCode and that file's location; any other exit, a
// candidate that parses and a gate that cannot tell keep code.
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
	return SyntaxInvalidExitCode, &first
}
