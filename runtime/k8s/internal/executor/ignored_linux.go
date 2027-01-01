package executor

import (
	"context"
	"errors"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
)

// With generator tools, three views read the same candidate: build_test and
// the build check diff it with generatortools.GitCandidate, and verification
// reads the exported workspace (issue #1099). GitCandidate stages with the
// ignore rules the repository and the generation define, so a new file they
// ignore is in neither the tool's candidate nor the build check, while the
// export, which reads every file of the repository, used to ship it. Such a
// file could reach verification and publication without any build_test run
// or build check ever seeing it.
//
// pruneIgnored aligns the export with GitCandidate: before an exported exit,
// the launcher removes every file the candidate's ignore rules ignore that is
// not in the baseline commit, so the exported candidate holds exactly the
// files GitCandidate stages. A baseline file stays whatever the rules say
// (Git keeps tracking it, and GitCandidate stages its changes), so a
// generation cannot hide a source change by ignoring it. The list comes from
// one git listing against a private index holding the baseline (the
// snapshot's ignoredPaths, hardened like every trusted git call), taken with
// the rules in place, so removing an ignored .gitignore does not change what
// is removed. Every removal goes through an os.Root on the repository and
// never follows a link; a link the rules ignore is removed as a link.
//
// Since issue #1831 the launcher aligns the export in every mode, with or
// without generator tools: the syntax gate lists the candidate with the same
// ignore rules, so an ignored new file (a virtualenv, a type checker's cache)
// is neither parsed by the gate nor exported unparsed.

// pruneBound bounds the listing and the removals. They run after the
// generation, inside the command's own deadline.
const pruneBound = 15 * time.Second

// errPrune reports a prune that did not complete.
var errPrune = errors.New("ignored files not pruned")

// pruneIgnored removes the repository's ignored files that the baseline
// commit baseline lacks and returns how many paths it removed. Directories
// left empty by a removal are removed too (the export lists them as nodes;
// Git never stages a directory). An error leaves the files removed so far
// removed.
func pruneIgnored(ctx context.Context, parent, baseline string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, pruneBound)
	defer cancel()
	ignored, err := ignoredPaths(ctx, parent, baseline)
	if err != nil {
		return 0, errPrune
	}
	if len(ignored) == 0 {
		return 0, nil
	}
	root, err := openRepository(parent)
	if err != nil {
		return 0, errPrune
	}
	defer root.Close()
	paths := make([]string, 0, len(ignored))
	for rel := range ignored {
		paths = append(paths, rel)
	}
	sort.Strings(paths)
	removed := 0
	parents := map[string]bool{}
	for _, rel := range paths {
		if ctx.Err() != nil {
			return removed, errPrune
		}
		// Git lists a nested repository as a directory with a trailing
		// slash; everything else is one file or link.
		rel = strings.TrimSuffix(rel, "/")
		if rel == "" || rel == ".git" || strings.HasPrefix(rel, ".git/") {
			continue
		}
		if err := root.RemoveAll(rel); err != nil {
			return removed, errPrune
		}
		removed++
		for dir := path.Dir(rel); dir != "." && dir != "/"; dir = path.Dir(dir) {
			parents[dir] = true
		}
	}
	// Deepest first, so a directory emptied by its children's removal goes
	// too. A directory that still holds anything stays (Remove refuses it).
	dirs := make([]string, 0, len(parents))
	for dir := range parents {
		dirs = append(dirs, dir)
	}
	sort.Slice(dirs, func(i, j int) bool {
		if di, dj := strings.Count(dirs[i], "/"), strings.Count(dirs[j], "/"); di != dj {
			return di > dj
		}
		return dirs[i] > dirs[j]
	})
	for _, dir := range dirs {
		if info, err := root.Lstat(dir); err == nil && info.IsDir() {
			_ = root.Remove(dir)
		}
	}
	return removed, nil
}

// exportedLauncherExit reports whether the controller can export the
// workspace after the launcher's exit code: a clean exit, the exported
// nonzero codes (candidate.ExportedExitCode) and the model-failure code the
// controller exports when it requested the stop itself.
func exportedLauncherExit(code int) bool {
	return code == 0 || candidate.ExportedExitCode(int32(code)) || code == ModelFailureExitCode
}

// alignExport prunes the ignored files of a generation (with or without
// generator tools) before an exported exit (pruneIgnored), against the baseline commit
// baseline. A clean exit whose prune failed is labeled unbuilt-final-edit
// (exit 28), as the build check labels a candidate it cannot read: the
// export may then still hold a file no tool run saw. Every other exit code
// is kept; its prune is best effort.
func alignExport(ctx context.Context, parent string, code int, baseline string) int {
	if !exportedLauncherExit(code) {
		return code
	}
	if _, err := pruneIgnored(ctx, parent, baseline); err != nil && code == 0 {
		return UnbuiltFinalEditExitCode
	}
	return code
}
