package executor

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// scopeCheckBound bounds the scope check's listing and reads.
const scopeCheckBound = 60 * time.Second

// maxScopeCheckBytes bounds the changed content the scope check reads; a
// larger candidate is not checked (the generation is left as it is). A
// variable only for tests.
var maxScopeCheckBytes = MaxSnapshotBytes

// errScopeCheck reports a scope check that cannot tell.
var errScopeCheck = errors.New("scope check unavailable")

// workspaceScopeChanges lists the workspace's changes against the baseline
// commit baseline (resolved before the generation ran, never a ref it can
// repoint) as the publication scope rules see them. The paths are the ones
// GitCandidate stages (baseline files whatever the ignore rules say, and the
// new files they do not ignore), which is exactly what the exported
// workspace holds once alignExport prunes the ignored ones (issue #1099), so
// the changes are the delta verification builds from the export. Git only
// lists the changed paths and their baseline modes, against a private index
// and a fresh Git directory (no attributes, filters or hooks apply:
// GitHardening and generatortools.FreshGitDir); each new file's mode
// and content are read from the repository as the export reads them,
// through an os.Root that never follows a link. A Git directory with an
// info/attributes file still marks a generation tampering with Git's
// internals, so the check cannot tell.
func workspaceScopeChanges(ctx context.Context, parent, baseline string) ([]project.ScopeChange, error) {
	ctx, cancel := context.WithTimeout(ctx, scopeCheckBound)
	defer cancel()
	listed, err := workspaceChanges(ctx, parent, baseline, "ai-sdlc-scope-index", maxScopeCheckBytes, changeListing{})
	if err != nil {
		return nil, err
	}
	changes := make([]project.ScopeChange, len(listed))
	for i, c := range listed {
		changes[i] = c.ScopeChange
	}
	return changes, nil
}

// workspaceChange is one listed change and the baseline blob id of its
// path ("" for a new file).
type workspaceChange struct {
	project.ScopeChange
	BaseBlob string
	// OverLimit marks a regular file left unread because it did not fit
	// the read budget (changeListing.overLimit).
	OverLimit bool
}

// changeListing selects what workspaceChanges reads.
type changeListing struct {
	// read, when set, names the changed paths whose content is read; any
	// other path keeps its mode (0644 for a regular file, 0 otherwise) and
	// no data. nil reads every changed path.
	read func(path string) bool
	// overLimit, when set, marks a file that does not fit the read budget
	// (or the export's per-file bound) OverLimit, with no data, and goes
	// on with the next one, instead of failing the whole listing. Changed
	// tracked files are read before new ones, so a large new file cannot
	// crowd out an edit to an existing one.
	overLimit bool
}

// workspaceChanges is workspaceScopeChanges' listing with each change's
// baseline blob id, through the private index file indexName under the
// generation's tmp directory, reading at most limit bytes of new content.
// A change's baseline blob id is kept only when the baseline holds a
// regular file at its path (never a link's target or a submodule's commit).
// Every failure is errScopeCheck: the caller cannot tell.
func workspaceChanges(ctx context.Context, parent, baseline, indexName string, limit int, listing changeListing) ([]workspaceChange, error) {
	if _, err := os.Lstat(filepath.Join(parent, "git", "info", "attributes")); !errors.Is(err, os.ErrNotExist) {
		return nil, errScopeCheck
	}
	index := filepath.Join(parent, "tmp", indexName)
	defer os.Remove(index)
	if err := os.Remove(index); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, errScopeCheck
	}
	if _, err := workspaceGit(ctx, parent, index, 0, nil, "read-tree", baseline); err != nil {
		return nil, errScopeCheck
	}
	if _, err := workspaceGit(ctx, parent, index, 0, nil, "add", "-A", "--", "."); err != nil {
		return nil, errScopeCheck
	}
	raw, err := workspaceGit(ctx, parent, index, maxListingBytes, nil, "diff", "--cached", "--raw", "-z", "--no-renames", "--no-abbrev", "--no-ext-diff", baseline)
	if err != nil {
		return nil, errScopeCheck
	}
	root, err := openRepository(parent)
	if err != nil {
		return nil, errScopeCheck
	}
	defer root.Close()
	fields := strings.Split(string(raw), "\x00")
	if len(fields) > 0 && fields[len(fields)-1] == "" {
		fields = fields[:len(fields)-1]
	}
	if len(fields)%2 != 0 {
		return nil, errScopeCheck
	}
	var changes []workspaceChange
	for i := 0; i < len(fields); i += 2 {
		if ctx.Err() != nil {
			return nil, errScopeCheck
		}
		// ":<old mode> <new mode> <old blob> <new blob> <status>"
		meta := strings.Fields(strings.TrimPrefix(fields[i], ":"))
		path := fields[i+1]
		if !strings.HasPrefix(fields[i], ":") || len(meta) != 5 || path == "" {
			return nil, errScopeCheck
		}
		change := workspaceChange{ScopeChange: project.ScopeChange{Path: path}}
		if meta[0] != "000000" {
			change.Before, change.BeforeMode = true, gitFileMode(meta[0])
			if change.BeforeMode != 0 {
				change.BaseBlob = meta[2]
			}
		}
		if meta[4] == "D" {
			change.Deleted = true
			changes = append(changes, change)
			continue
		}
		changes = append(changes, change)
	}
	// Read the content: changed tracked files first, then new ones, each in
	// path order (Git's listing order), within limit.
	order := make([]int, 0, len(changes))
	for _, before := range []bool{true, false} {
		for i, c := range changes {
			if !c.Deleted && c.Before == before {
				order = append(order, i)
			}
		}
	}
	read := 0
	for _, i := range order {
		if ctx.Err() != nil {
			return nil, errScopeCheck
		}
		change := &changes[i]
		if listing.read != nil && !listing.read(change.Path) {
			info, err := root.Lstat(change.Path)
			if err != nil {
				return nil, errScopeCheck
			}
			if info.Mode().IsRegular() {
				change.Mode = 0644
			}
			continue
		}
		mode, data, err := scopeContent(root, change.Path, limit-read)
		if listing.overLimit && errors.Is(err, errOverLimit) {
			change.Mode, change.OverLimit = 0644, true
			continue
		}
		if err != nil {
			return nil, errScopeCheck
		}
		read += len(data)
		change.Mode, change.Data = mode, data
	}
	return changes, nil
}

// errOverLimit is a regular file larger than the export accepts or than the
// listing's remaining read budget.
var errOverLimit = errors.New("changed file over the read limit")

// gitFileMode is the export's mode of a Git tree mode: 0644 or 0755 for a
// regular file, and 0 (never a publishable mode) for anything else.
func gitFileMode(mode string) uint32 {
	switch mode {
	case "100644":
		return 0644
	case "100755":
		return 0755
	}
	return 0
}

// scopeContent reads a changed path's mode and content as the export reads
// them: a regular file is 0755 when its owner may execute it and 0644
// otherwise. Anything else (a link, a nested repository) has mode 0, which no
// publication accepts. A file larger than the export accepts, or than limit,
// is errOverLimit: it cannot be checked.
func scopeContent(root *os.Root, rel string, limit int) (uint32, []byte, error) {
	info, err := root.Lstat(rel)
	if err != nil {
		return 0, nil, err
	}
	if !info.Mode().IsRegular() {
		return 0, nil, nil
	}
	if info.Size() > workspacebundle.MaxFileBytes || info.Size() > int64(limit) {
		return 0, nil, errOverLimit
	}
	f, info, err := openRegular(root, rel)
	if err != nil {
		return 0, nil, err
	}
	defer f.Close()
	if info.Size() > workspacebundle.MaxFileBytes || info.Size() > int64(limit) {
		return 0, nil, errOverLimit
	}
	data, err := io.ReadAll(io.LimitReader(f, info.Size()+1))
	if err != nil || int64(len(data)) != info.Size() {
		return 0, nil, errScopeCheck
	}
	mode := uint32(0644)
	if info.Mode()&0100 != 0 {
		mode = 0755
	}
	return mode, data, nil
}

// changedPaths are the paths of changes.
func changedPaths(changes []project.ScopeChange) []string {
	paths := make([]string, len(changes))
	for i, c := range changes {
		paths[i] = c.Path
	}
	return paths
}

// scopeChecked runs the scope check after a clean SCC exit (scope_check.go)
// on the generation's workspace, with SCC's continuation run by
// runGeneration under the generation's ends (the controller's stop and the
// mailbox's call budget).
func scopeChecked(ctx, runCtx context.Context, a Assignment, p Profile, stop ends, env []string, prompt string, started time.Time, tail *stderrTail, end sccRun, baseline string) (sccRun, int, int) {
	run := func(args []string) sccRun { return runGeneration(runCtx, p, stop, env, args, tail) }
	return scopeCheck(ctx, runCtx, WorkspaceDirectory, a, p, prompt, started, end, run, baseline)
}

// scopeCheck is the scope check of the workspace under parent. While the
// candidate is outside the publication scope and buildNudge allows a first
// continuation, run starts SCC once more with the original prompt and
// ScopeCheckNote, its summary of the earlier run moved aside, after the
// finished candidate is kept as a snapshot. It returns the end the build
// check starts from, and the steps and runs that went before it: (end, 0, 0)
// when no continuation ran, with nothing written. A continuation that fails
// on its own, or that the run's own time cuts, gets the finished candidate
// restored and is salvaged (exit 28), exactly as the build check's, so no
// build check runs after it.
func scopeCheck(ctx, runCtx context.Context, parent string, a Assignment, p Profile, prompt string, started time.Time, end sccRun, run func(args []string) sccRun, baseline string) (sccRun, int, int) {
	summary := SummaryFile(parent)
	steps, readable := summarySteps(summary)
	if !readable {
		return end, 0, 0
	}
	changes, err := workspaceScopeChanges(runCtx, parent, baseline)
	if err != nil {
		return end, 0, 0
	}
	violations := a.Publication.project().Violations(changes)
	if !scopeContinues(violations) {
		return end, 0, 0
	}
	// Reverting or consolidating files needs no build_test call, so the
	// tool calls already spent do not decide (0); the steps and time do.
	if _, fits := buildNudge(p, 0, 1, steps, 0, time.Since(started)); !fits {
		return end, 0, 0
	}
	original, err := os.ReadFile(prompt)
	continued := parent + "/run/prompt-scope-check.md"
	if err != nil || os.WriteFile(continued, append(original, ScopeCheckNote(violations, changedPaths(changes))...), 0600) != nil {
		return end, 0, 0
	}
	finished, err := snapshotWorkspace(runCtx, parent, baseline)
	// The snapshot takes time of its own: the budget is measured again.
	plan, fits := buildNudge(p, 0, 1, steps, 0, time.Since(started))
	if err != nil || !fits || os.Rename(summary, parent+"/run/summary-scope.json") != nil {
		return end, 0, 0
	}
	next := run(continuationArgumentsAt(p, parent, continued, plan))
	if next.byCallBudget && !next.byStop {
		// The continuation spent the generation's call allocation: it
		// ended between steps, and the workspace holds what its completed
		// steps wrote (launcherExit classifies it).
		return next, steps, 1
	}
	if next.err != nil {
		code := -1
		var exit *exec.ExitError
		if errors.As(next.err, &exit) {
			code = exit.ExitCode()
		}
		clean, salvage := continuationExit(code)
		if !clean {
			if !salvage || next.byStop {
				return next, steps, 1
			}
			// As the build check: the finished candidate is restored and
			// exported labeled unbuilt-final-edit (exit 28), so a
			// continuation the run's own time cut keeps the controller's
			// bounded export of a cut generation. The restore is best
			// effort: if it fails the workspace is exported as it is, and
			// verification decides.
			_ = restoreWorkspace(ctx, parent, finished)
			next.salvage = true
			return next, steps, 1
		}
		next.err = nil
	}
	return next, steps, 1
}
