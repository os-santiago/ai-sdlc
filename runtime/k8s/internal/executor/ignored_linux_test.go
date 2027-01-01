package executor

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/generatortools"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

const pruneSourceSHA = "0123456789abcdef0123456789abcdef01234567"

// candidatePaths lists the paths of GitCandidate's diff of the fixture's
// workspace (the view of build_test and the build check).
func (f snapshotFixture) candidatePaths() []string {
	f.t.Helper()
	diff, err := generatortools.GitCandidate("/usr/bin/git", filepath.Join(f.parent, "git"), f.repo, filepath.Join(f.parent, "tmp"), f.baseline)(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	var paths []string
	for _, line := range strings.Split(diff, "\n") {
		if rest, ok := strings.CutPrefix(line, "diff --git a/"); ok {
			name, _, _ := strings.Cut(rest, " b/")
			paths = append(paths, name)
		}
	}
	sort.Strings(paths)
	return paths
}

// exportedChanges lists the paths whose exported content differs from the
// baseline files (the view verification reads).
func exportedChanges(t *testing.T, parent string, baseline map[string]string) []string {
	t.Helper()
	b, err := workspacebundle.Export(parent, pruneSourceSHA)
	if err != nil {
		t.Fatal("export refused", err, workspacebundle.RefusalReason(err))
	}
	var paths []string
	seen := map[string]bool{}
	for _, file := range b.Files {
		seen[file.Path] = true
		if body, ok := baseline[file.Path]; !ok || body != string(file.Data) {
			paths = append(paths, file.Path)
		}
	}
	for name := range baseline {
		if !seen[name] {
			paths = append(paths, name)
		}
	}
	sort.Strings(paths)
	return paths
}

// The export holds exactly what GitCandidate stages (issue #1099): new
// files the candidate's ignore rules ignore (build output, an ignored link,
// a nested repository, a source file a new rule hides) are removed before
// the export, while baseline files stay whatever the rules say, so their
// changes reach both views.
func TestPruneIgnoredExportsWhatGitCandidateSees(t *testing.T) {
	baseline := map[string]string{".gitignore": "target/\n*.log\n", "m/src/A.java": "class A {}\n", "m/src/B.java": "class B {}\n", "kept.log": "tracked\n"}
	f := newSnapshotFixture(t, baseline)
	f.write("m/src/A.java", "class A { int x; }\n")
	f.write("m/src/C.java", "class C {}\n")
	f.write("kept.log", "tracked and changed\n")
	f.write("m/target/classes/A.class", "\xca\xfe\xba\xbe")
	f.write("notes.log", "ignored\n")
	// A new ignore rule hides a new source file, and one that names a
	// baseline file does not hide its change.
	f.write("m/src/.gitignore", "Hidden.java\nB.java\n")
	f.write("m/src/Hidden.java", "class Hidden {}\n")
	f.write("m/src/B.java", "class B { int y; }\n")
	if err := os.Symlink("/etc/passwd", filepath.Join(f.repo, "m/target/link")); err != nil {
		t.Fatal(err)
	}
	f.write("target/nested/x.txt", "x\n")
	if out, err := exec.Command("/usr/bin/git", "init", "--quiet", filepath.Join(f.repo, "target", "nested")).CombinedOutput(); err != nil {
		t.Fatal(string(out), err)
	}

	want := []string{"kept.log", "m/src/.gitignore", "m/src/A.java", "m/src/B.java", "m/src/C.java"}
	if got := f.candidatePaths(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatal("GitCandidate view", got)
	}
	removed, err := pruneIgnored(f.ctx, f.parent, f.baseline)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 5 {
		t.Fatal("removed", removed)
	}
	if got := exportedChanges(t, f.parent, baseline); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatal("export view", got, "want", want)
	}
	if got := f.candidatePaths(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatal("GitCandidate view after the prune", got)
	}
	for _, dir := range []string{"target", "m/target"} {
		if _, err := os.Lstat(filepath.Join(f.repo, dir)); !os.IsNotExist(err) {
			t.Fatal("an emptied directory stayed", dir, err)
		}
	}
	// A second prune finds nothing.
	if removed, err := pruneIgnored(f.ctx, f.parent, f.baseline); err != nil || removed != 0 {
		t.Fatal(removed, err)
	}
}

// A directory that still holds a kept file stays after its ignored files
// are removed; a removal never follows a directory swapped for a link.
func TestPruneIgnoredKeepsDirectoriesWithCandidateFiles(t *testing.T) {
	f := newSnapshotFixture(t, map[string]string{".gitignore": "*.class\n", "m/src/A.java": "class A {}\n"})
	f.write("m/src/A.class", "x")
	f.write("m/src/D.java", "class D {}\n")
	if _, err := pruneIgnored(f.ctx, f.parent, f.baseline); err != nil {
		t.Fatal(err)
	}
	f.equal(f.files(), map[string]string{"m/": "", "m/src/": "", "m/src/A.java": "class A {}\n", "m/src/D.java": "class D {}\n", ".gitignore": "*.class\n"})
}

// A clean exit whose prune fails is labeled unbuilt-final-edit (the export
// may still hold a file no tool run saw); other exported codes keep their
// meaning, and an exit that is not exported is left alone.
func TestAlignExportLabelsACleanExitWhosePruneFailed(t *testing.T) {
	broken := t.TempDir()
	for _, dir := range []string{"repository", "tmp"} {
		if err := os.Mkdir(filepath.Join(broken, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	if got := alignExport(ctx, broken, 0, pruneSourceSHA); got != UnbuiltFinalEditExitCode {
		t.Fatal("clean exit with a failed prune", got)
	}
	for _, code := range []int{StepBudgetExitCode, TimeBudgetExitCode, 23, ModelFailureExitCode, UnbuiltFinalEditExitCode, 1, 10, 124} {
		if got := alignExport(ctx, broken, code, pruneSourceSHA); got != code {
			t.Fatal(code, got)
		}
	}
	f := newSnapshotFixture(t, map[string]string{".gitignore": "target/\n", "a.txt": "a\n"})
	f.write("a.txt", "b\n")
	f.write("target/out", "o\n")
	if got := alignExport(f.ctx, f.parent, 0, f.baseline); got != 0 {
		t.Fatal("clean exit", got)
	}
	if _, err := os.Lstat(filepath.Join(f.repo, "target")); !os.IsNotExist(err) {
		t.Fatal("ignored output exported", err)
	}
	// A code the controller does not export is not pruned.
	f.write("target/out", "o\n")
	if got := alignExport(f.ctx, f.parent, 1, f.baseline); got != 1 {
		t.Fatal(got)
	}
	if _, err := os.Lstat(filepath.Join(f.repo, "target/out")); err != nil {
		t.Fatal("a code that is not exported was pruned", err)
	}
}

func TestExportedLauncherExit(t *testing.T) {
	for code, want := range map[int]bool{0: true, 23: true, 25: true, 26: true, 27: true, 28: true, 1: false, 10: false, 20: false, 21: false, 22: false, 124: false} {
		if exportedLauncherExit(code) != want {
			t.Fatal(code)
		}
	}
}
