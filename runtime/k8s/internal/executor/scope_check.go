package executor

import (
	"fmt"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

// The publication scope check before handoff (issue #1296). The generator
// sees the publication scope only as prompt text (publicationGuidance), and
// verification refuses a candidate outside it as out-of-publication-scope or
// delta-too-large before any pod runs. After SCC's clean exit, and before the
// build check, the launcher counts the workspace's changes against the
// original source exactly as verification and publication count the exported
// delta (project.Publication.Violations over the same changes), and when the
// candidate is outside the scope it starts SCC once more on the same
// workspace with the original prompt and a fixed note listing the violations
// (ScopeCheckNote). There is at most one such continuation per generation.
//
// The check grants nothing and changes no rule: a candidate still outside
// the scope afterwards is handed off unchanged, and verification refuses it
// as before. A candidate inside the scope, a check that cannot tell (an
// unreadable workspace, a Git directory with info/attributes, more changed
// content than it reads), or a continuation the generation's budgets do not
// fit leaves the generation exactly as it was: nothing is written and no
// continuation starts.
//
// It applies only where the workspace's baseline is the original source the
// controller exports the candidate against: a first attempt with generator
// tools and a publication scope (scopeCheckApplies). A repair's workspace
// starts from the refused candidate, so its own changes are not the delta
// verification counts.
//
// The continuation is the build check's (build_check.go): the same generator
// under the same allocation, sized by buildNudge as the first continuation
// of the generation, with the finished candidate kept as a snapshot first.
// Its calls share the mailbox's call limit (CallLimit, #957); unlike the
// build check's, it needs no build_test call left, since reverting or
// consolidating files needs none. A continuation that fails on its own, or
// that the run's own time cuts, is restored and salvaged (exit 28) like the
// build check's. The build
// check runs after it, counting its steps and its run, so a reverted or
// consolidated change is built before handoff; the build check's own
// continuations are not checked against the scope again.

// maxScopeNotePaths bounds each path list of a scope check note.
const maxScopeNotePaths = 20

// scopeCheckApplies reports whether a generation's candidate is checked
// against the publication scope before handoff.
func scopeCheckApplies(a Assignment, p Profile) bool {
	return p.Version == ProfileVersion && ToolsEnabled(p, a.Tools) && a.Publication != nil && a.Publication.valid() &&
		a.Repair == nil && a.ExternalReview == nil
}

// project is the publication scope as the manifest's rules read it.
func (p Publication) project() project.Publication {
	return project.Publication{Allow: p.Allow, Deny: p.Deny, MaxChangedFiles: p.MaxChangedFiles, MaxChangedBytes: p.MaxChangedBytes, MaxFileBytes: p.MaxFileBytes}
}

// scopeContinues reports violations a scope check continuation can address:
// a candidate outside the scope that changes something (an empty candidate
// is refused as no change anyway).
func scopeContinues(v project.ScopeViolations) bool {
	return !v.Empty && v.Reason() != ""
}

// scopeWhy is the fixed explanation of each ScopePath.Why.
var scopeWhy = map[string]string{
	project.ScopeNotAllowed:  "no allowed pattern matches it, or a denied pattern does",
	project.ScopeDeleted:     "deleted; restore it",
	project.ScopeModeChanged: "its file mode changed, or it is not a regular file, or it is an executable file: only regular 0644 files can change; restore its original content and mode, or remove it if it is new",
	project.ScopeContent:     "empty, binary or not UTF-8 text",
}

// notePaths renders at most maxScopeNotePaths repository paths, one per
// line. A path is listed only when it is a clean repository path in the
// manifest's conservative character set (project.CleanPath: no spaces,
// quotes, angle brackets or control characters), so no path can add a line
// or close the note; the others, and those past the bound, are counted.
func notePaths(paths []string, why func(int) string) string {
	var out strings.Builder
	listed, unlisted := 0, 0
	for i, path := range paths {
		if listed >= maxScopeNotePaths || project.CleanPath(path) != nil {
			unlisted++
			continue
		}
		listed++
		out.WriteString("  - " + path)
		if why != nil {
			out.WriteString(" (" + why(i) + ")")
		}
		out.WriteString("\n")
	}
	if unlisted > 0 {
		fmt.Fprintf(&out, "  - and %d more not listed here\n", unlisted)
	}
	return out.String()
}

// ScopeCheckNote is the fixed, installation-authored note a scope check
// continuation's prompt ends with. Its only repository text is the changed
// paths, bounded and sanitized (notePaths); its counts and limits are the
// launcher's own and the manifest's. changed lists every changed path, and
// is listed when the candidate changes too many files or bytes.
func ScopeCheckNote(v project.ScopeViolations, changed []string) string {
	var out strings.Builder
	out.WriteString("\n\n## Publication scope check (ai-sdlc)\n\n" +
		"An earlier session of this generation already changed this workspace and finished, but the candidate is " +
		"outside the repository's publication scope stated above: verification would refuse the whole candidate " +
		"without running it. The launcher counted the workspace's changes against the original source exactly " +
		"as verification and publication count them, and found:\n\n")
	if len(v.OutOfScope) > 0 {
		paths := make([]string, len(v.OutOfScope))
		for i, p := range v.OutOfScope {
			paths[i] = p.Path
		}
		out.WriteString("- changed paths outside the publication scope:\n")
		out.WriteString(notePaths(paths, func(i int) string { return scopeWhy[v.OutOfScope[i].Why] }))
	}
	if v.TooManyFiles() {
		fmt.Fprintf(&out, "- %d changed files, but at most %d are allowed\n", v.ChangedFiles, v.MaxChangedFiles)
	}
	if len(v.Oversized) > 0 {
		fmt.Fprintf(&out, "- changed files larger than %d bytes:\n", v.MaxFileBytes)
		out.WriteString(notePaths(v.Oversized, nil))
	}
	if v.TooManyBytes() {
		fmt.Fprintf(&out, "- %d changed bytes in total (each changed file's whole new content), but at most %d are allowed\n", v.ChangedBytes, v.MaxChangedBytes)
	}
	if v.TooManyFiles() || v.TooManyBytes() {
		out.WriteString("- every changed file (new, changed or deleted against the original source):\n")
		out.WriteString(notePaths(changed, nil))
	}
	out.WriteString("\nKeep the change that solves the task; do not start it over. Restore every path outside the scope to " +
		"its original content and remove every new file outside it. Bring the change within the limits: restore " +
		"every file the change does not need (formatting, unrelated edits, scratch or generated files), and " +
		"combine changes where the code allows it, without weakening, skipping or deleting a test. A file counts " +
		"as changed whenever its content differs from the original source. If you changed code, run build_test " +
		"on its module. Then finish with a short summary.\n")
	return out.String()
}
