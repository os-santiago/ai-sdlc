package executor

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/generatortools"
)

// The build check (issue #1097). With generator tools offered, SCC's clean
// exit is not the end of a generation while the final candidate holds an
// unbuilt final edit: a declared module whose files changed after its last
// passing build_test run, or that no passing run covered
// (generatortools.UnbuiltModules). While the generation's own step, time and
// tool budgets allow, the launcher starts SCC once more on the same workspace
// with the original prompt and a fixed note naming those modules
// (BuildCheckNote), at most MaxBuildNudges times. When they do not allow it,
// or the last allowed run still ends with such an edit, the launcher exits
// with UnbuiltFinalEditExitCode: the candidate is exported and captured as
// before, labeled unbuilt-final-edit. No other exit changes: a budget,
// livelock, stop or error exit of the first SCC run is returned as before.
//
// Everything here is deterministic and makes no model call of its own: a
// continuation is the same generator under the same allocation. Its step
// budget keeps the generation within the steps the first run was given,
// less one step for each earlier run's final answer. Its calls share the
// mailbox's call limit with the earlier runs (CallLimit, #957): a
// continuation that reaches it ends on the step budget, as the first run
// would, and is exported with what its completed steps wrote.
//
// The publication scope check (scope_check.go, issue #1296) runs before the
// build check, with at most one continuation of its own. When it ran, the
// build check starts from its end and counts its steps and its run, so the
// whole generation still stays within the first run's steps.

// UnbuiltFinalEditExitCode is the launcher's exit code for a clean generation
// that ended with an unbuilt final edit (candidate.UnbuiltFinalEditExitCode).
const UnbuiltFinalEditExitCode = candidate.UnbuiltFinalEditExitCode

// MaxBuildNudges bounds the build check's continuations of one generation,
// so a generator that keeps editing after its last build cannot keep the
// launcher looping. A scope check continuation before them is not counted
// here; it is at most one, and its steps are.
const MaxBuildNudges = 2

// MinNudgeSteps is the least step budget a continuation starts with: one
// build_test call and one fix or check after it.
const MinNudgeSteps = 3

// BuildCheckNote is the fixed, trusted note a continuation's prompt ends
// with. modules are reviewed manifest targets, never generator text.
func BuildCheckNote(modules []string) string {
	return "\n\n## Build check (ai-sdlc)\n\n" +
		"An earlier session of this generation already changed this workspace and finished, but its last edits to " +
		"these declared modules were not built: no build_test run passed on them after those edits. Modules: " +
		strings.Join(modules, ", ") + ".\n\n" +
		"Keep the existing changes; do not start the task over. Run build_test on each of these modules now. " +
		"If it reports compiler errors or failing tests, fix them with targeted edits and run build_test again. " +
		"Then finish with a short summary.\n"
}

// nudgePlan is the budget of one continuation.
type nudgePlan struct {
	Steps   int
	Seconds int
}

// buildNudge decides whether the n-th continuation (from 0) may start, and
// with which budget. usedSteps are the steps the earlier runs reported
// (their summaries' tool_calls_total), runs how many ran, calls the tool
// calls relayed so far, and elapsed the time since the first run started.
// A continuation needs a tool call left, MinNudgeSteps after one model call
// per earlier run's final answer, and time for one tool window and one model
// call window before SCC's own time budget ends.
func buildNudge(p Profile, n, runs, usedSteps, calls int, elapsed time.Duration) (nudgePlan, bool) {
	if n >= MaxBuildNudges || p.Tools == nil || calls >= p.Tools.Calls || usedSteps < 0 || runs < 1 {
		return nudgePlan{}, false
	}
	steps := p.MaxSteps - usedSteps - runs
	seconds := SCCSeconds(p) - int((elapsed+time.Second-1)/time.Second)
	if steps < MinNudgeSteps || time.Duration(seconds)*time.Second < time.Duration(p.Tools.Seconds)*time.Second+p.CallWindow() {
		return nudgePlan{}, false
	}
	return nudgePlan{Steps: steps, Seconds: seconds}, true
}

// maxSummaryBytes bounds the SCC run summary the launcher reads.
const maxSummaryBytes = 256 << 10

// summarySteps reads the step count (tool_calls_total) of SCC's run summary
// at path without following a symbolic link. SCC writes the summary as its
// last step; a missing, oversized or malformed summary reports false, and no
// continuation starts. The count only sizes a continuation within the
// profile's steps; the controller's call ledger stays authoritative.
func summarySteps(path string) (int, bool) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() > maxSummaryBytes {
		return 0, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxSummaryBytes+1))
	if err != nil || len(raw) > maxSummaryBytes {
		return 0, false
	}
	var summary struct {
		Steps *int `json:"tool_calls_total"`
	}
	if json.Unmarshal(raw, &summary) != nil || summary.Steps == nil || *summary.Steps < 0 || *summary.Steps > 10000 {
		return 0, false
	}
	return *summary.Steps, true
}

// errNoBuildCheck reports a build check that could not read the candidate.
var errNoBuildCheck = errors.New("build check unavailable")

// unbuiltModules is the build check of the workspace's current candidate:
// diff is the candidate (generatortools.GitCandidate), records the build
// record. An unreadable candidate is errNoBuildCheck: the check cannot tell,
// so the generation keeps its clean exit.
func unbuiltModules(spec generatortools.Spec, diff string, diffErr error, records []generatortools.BuildRecord) ([]string, error) {
	if diffErr != nil {
		return nil, errNoBuildCheck
	}
	return generatortools.UnbuiltModules(spec, diff, records), nil
}

// continuationExit maps a continuation's SCC exit to the launcher's: a
// clean exit and SCC's no-change exit 10 (the continuation itself may change
// nothing; the workspace holds the earlier run's change) are clean (ok);
// the budget exit 22 and SCC's livelock 23 keep their meaning (the caller
// maps them as for the first run: SCC ended between steps, so the workspace
// holds what the continuation's completed steps wrote); any other end,
// including a kill when the run's own time ran out (-1), salvages: the
// earlier run's finished change is restored from its snapshot and exported
// as unbuilt. A controller's stop is the caller's (stoppedOnRequest).
func continuationExit(code int) (clean, salvage bool) {
	switch code {
	case 0, candidate.NoChangeExitCode:
		return true, false
	case 22, candidate.LivelockExitCode:
		return false, false
	}
	return false, true
}
