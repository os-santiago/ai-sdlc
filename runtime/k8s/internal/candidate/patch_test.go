package candidate

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

func patchBundle(files ...workspacebundle.File) workspacebundle.Bundle {
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: files}
}

func file(path, data string, mode ...uint32) workspacebundle.File {
	m := uint32(0644)
	if len(mode) > 0 {
		m = mode[0]
	}
	return workspacebundle.File{Path: path, Mode: m, Data: []byte(data)}
}

// gitRepository checks b out as the single commit of a new repository.
func gitRepository(t *testing.T, b workspacebundle.Bundle) (string, func(stdin string, args ...string) string) {
	dir, run, _ := gitCheckout(t, b)
	return dir, run
}

// gitCheckout is gitRepository that also returns a git runner that reports
// errors instead of failing the test.
func gitCheckout(t *testing.T, b workspacebundle.Bundle) (string, func(stdin string, args ...string) string, func(stdin string, args ...string) (string, error)) {
	t.Helper()
	dir, try := gitCommand(t)
	run := func(stdin string, args ...string) string {
		t.Helper()
		out, err := try(stdin, args...)
		if err != nil {
			t.Fatal(args, err, out, stdin)
		}
		return out
	}
	writeTree(t, dir, b)
	run("", "init", "-q", "--initial-branch=main")
	run("", "add", "--force", "--all")
	run("", "-c", "user.name=t", "-c", "user.email=t@e", "commit", "-q", "--allow-empty", "-m", "base")
	return dir, run, try
}

// fixtureEnvironment is the test process environment without any GIT_*
// variable, so an inherited GIT_DIR, GIT_WORK_TREE, GIT_INDEX_FILE or
// configuration cannot point a fixture at another repository.
func fixtureEnvironment() []string {
	var env []string
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			env = append(env, entry)
		}
	}
	return env
}

// gitCommand runs git in a new directory and returns its combined output.
func gitCommand(t *testing.T) (string, func(stdin string, args ...string) (string, error)) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	dir, home := t.TempDir(), t.TempDir()
	return dir, func(stdin string, args ...string) (string, error) {
		command := exec.Command(git, append([]string{"-c", "core.symlinks=false", "-c", "core.autocrlf=false"}, args...)...)
		command.Dir = dir
		command.Env = append(fixtureEnvironment(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "HOME="+home, "LC_ALL=C")
		command.Stdin = strings.NewReader(stdin)
		out, err := command.CombinedOutput()
		return string(out), err
	}
}

func writeTree(t *testing.T, dir string, b workspacebundle.Bundle) {
	t.Helper()
	for _, f := range b.Files {
		path := filepath.Join(dir, f.Path)
		if os.MkdirAll(filepath.Dir(path), 0o755) != nil || os.WriteFile(path, f.Data, fs.FileMode(f.Mode)) != nil || os.Chmod(path, fs.FileMode(f.Mode)) != nil {
			t.Fatal("write", f.Path)
		}
	}
}

// readTree reads the work tree back as a bundle, without the Git directory.
func readTree(t *testing.T, dir string) workspacebundle.Bundle {
	t.Helper()
	var files []workspacebundle.File
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		mode := uint32(0644)
		if info.Mode()&0o100 != 0 {
			mode = 0755
		}
		rel, _ := filepath.Rel(dir, path)
		files = append(files, workspacebundle.File{Path: filepath.ToSlash(rel), Mode: mode, Data: data})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files == nil {
		files = []workspacebundle.File{}
	}
	return patchBundle(files...)
}

func sameTree(t *testing.T, got, want workspacebundle.Bundle) {
	t.Helper()
	g, _ := got.TreeDigest()
	w, _ := want.TreeDigest()
	if g != w {
		for _, f := range got.Files {
			t.Logf("got %s %o %q", f.Path, f.Mode, f.Data)
		}
		t.Fatal("tree differs from the expected result")
	}
}

// applyLikeCatalog applies a patch as the apply-candidate task does.
func applyLikeCatalog(run func(string, ...string) string, patch string) {
	run(patch, "apply", "--index", "--whitespace=nowarn", "--check", "-")
	run(patch, "apply", "--index", "--whitespace=nowarn", "-")
}

func patchFixture() (workspacebundle.Bundle, workspacebundle.Bundle) {
	long := strings.Repeat("line\n", 40)
	source := patchBundle(
		file("middle.java", "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\n"),
		file("long.txt", "start\n"+long+"end\n"),
		file("no-newline.txt", "x\ny"),
		file("add-newline.txt", "x\ny"),
		file("deleted.txt", "gone\n"),
		file("deleted-empty", ""),
		file("mode.sh", "echo\n"),
		file("mode-and-content.sh", "echo a\n"),
		file("dir name/with space.txt", "one\n"),
		file(`quote"d.txt`, "q\n"),
		file("becomes-directory", "file\n"),
		file("was/directory", "nested\n"),
		file("crlf.txt", "a\r\nb\r\n"),
		file("emptied.txt", "content\n"),
		file("unchanged.txt", "same\n"),
	)
	result := patchBundle(
		file("middle.java", "a\nb\nc\nd\nE\nf\ng\nh\ni\nj\n"),
		file("long.txt", "START\n"+long+"END\n"),
		file("no-newline.txt", "x\nz"),
		file("add-newline.txt", "x\ny\n"),
		file("created.txt", "new\nfile"),
		file("created-empty", ""),
		file("mode.sh", "echo\n", 0755),
		file("mode-and-content.sh", "echo b\n", 0755),
		file("dir name/with space.txt", "two\n"),
		file(`quote"d.txt`, "Q\n"),
		file("becomes-directory/child", "child\n"),
		file("was", "now a file\n"),
		file("crlf.txt", "a\r\nB\r\n"),
		file("emptied.txt", ""),
		file("unchanged.txt", "same\n"),
	)
	return source, result
}

func TestPatchAppliesToTheSourceCheckoutAndReconstructsTheResult(t *testing.T) {
	source, result := patchFixture()
	patch, err := Patch(source, result, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(patch, "unchanged.txt") || !strings.Contains(patch, "@@ -2,7 +2,7 @@\n b\n c\n d\n-e\n+E\n f\n g\n h\n") {
		t.Fatal("patch shape", patch)
	}
	dir, run := gitRepository(t, source)
	applyLikeCatalog(run, patch)
	sameTree(t, readTree(t, dir), result)
	if status := run("", "status", "--porcelain=v1", "--no-renames", "--ignored", "--untracked-files=all"); strings.Contains(status, "??") || strings.Contains(status, " M") {
		t.Fatal("work tree differs from the applied index", status)
	}
	if again, _ := Patch(source, result, 1<<20); again != patch {
		t.Fatal("patch is not deterministic")
	}
	if equal, err := Patch(source, source, 0); err != nil || equal != "" {
		t.Fatal("equal trees", equal, err)
	}
}

// gitDiff returns git's own diff, as the generator tools write it, from the
// tree b to the tree result.
func gitDiff(t *testing.T, b, result workspacebundle.Bundle) string {
	t.Helper()
	dir, run := gitRepository(t, b)
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if entry.Name() != ".git" {
			os.RemoveAll(filepath.Join(dir, entry.Name()))
		}
	}
	writeTree(t, dir, result)
	run("", "add", "-A")
	return run("", "-c", "core.quotePath=false", "diff", "--cached", "--no-color", "--no-ext-diff", "--no-renames", "HEAD")
}

func TestApplyGitDiffReproducesGitsOwnDiffs(t *testing.T) {
	source, result := patchFixture()
	diff := gitDiff(t, source, result)
	applied, err := ApplyGitDiff(source, diff)
	if err != nil {
		t.Fatal(err, diff)
	}
	sameTree(t, applied, result)
	// Its own patches too, and the reverse change.
	patch, _ := Patch(source, result, 1<<20)
	if applied, err = ApplyGitDiff(source, patch); err != nil {
		t.Fatal(err, patch)
	}
	sameTree(t, applied, result)
	reverse := gitDiff(t, result, source)
	if applied, err = ApplyGitDiff(result, reverse); err != nil {
		t.Fatal(err, reverse)
	}
	sameTree(t, applied, source)
	if same, err := ApplyGitDiff(source, ""); err != nil {
		t.Fatal(err)
	} else {
		sameTree(t, same, source)
	}
}

// A repair's tool change is a git diff against its starting tree (the
// rejected candidate); the original source does not take it where both
// change the same lines (#988). Applied to the starting tree, the patch from
// the original source to the result applies to the original source and
// yields the repair's tree.
func TestStartTreeDiffBecomesACumulativePatchForTheOriginalSource(t *testing.T) {
	original := patchBundle(
		file("HeroResource.java", "package hero;\nimport a;\nclass HeroResource {\n  int a;\n}\n"),
		file("Other.java", "class Other {}\n"),
		file("Removed.java", "class Removed {}\n"),
	)
	start := patchBundle(
		file("HeroResource.java", "package hero;\nimport a;\nimport b;\nclass HeroResource {\n  int a;\n  int b;\n}\n"),
		file("Other.java", "class Other {}\n"),
		file("Added.java", "class Added {}\n"),
	)
	repaired := patchBundle(
		file("HeroResource.java", "package hero;\nimport a;\nimport c;\nclass HeroResource {\n  int a;\n  int c;\n}\n"),
		file("Other.java", "class Other { int x; }\n"),
		file("Removed.java", "class Removed { int back; }\n"),
	)
	toolDiff := gitDiff(t, start, repaired)
	dir, run, try := gitCheckout(t, original)
	if out, err := try(toolDiff, "apply", "--index", "--whitespace=nowarn", "--check", "-"); err == nil {
		t.Fatal("the start-tree diff applied to the original source", out)
	}
	current, err := ApplyGitDiff(start, toolDiff)
	if err != nil {
		t.Fatal(err)
	}
	cumulative, err := Patch(original, current, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	applyLikeCatalog(run, cumulative)
	sameTree(t, readTree(t, dir), repaired)
}

func TestApplyGitDiffRefusesWhatGitWouldNotApplyExactly(t *testing.T) {
	source := patchBundle(file("a.txt", "one\ntwo\nthree\n"), file("b.txt", "b\n"), file("dir/c.txt", "c\n"))
	modify := "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -2 +2 @@\n-two\n+TWO\n"
	if got, err := ApplyGitDiff(source, modify); err != nil || string(got.Files[0].Data) != "one\nTWO\nthree\n" {
		t.Fatal("valid diff", err)
	}
	for name, diff := range map[string]string{
		"offset hunk":         strings.Replace(modify, "@@ -2 +2 @@", "@@ -1 +1 @@", 1),
		"stale context":       strings.Replace(modify, "-two", "-tw0", 1),
		"short hunk":          strings.Replace(modify, "@@ -2 +2 @@", "@@ -2,2 +2,2 @@", 1),
		"no final newline":    strings.TrimSuffix(modify, "\n"),
		"repeated path":       modify + strings.Replace(modify, "-two\n+TWO", "-TWO\n+two", 1),
		"text before section": "junk\n" + modify,
		"text after hunk":     modify + "junk\n",
		"other names":         strings.Replace(modify, "+++ b/a.txt", "+++ b/b.txt", 1),
		"binary":              "diff --git a/b.txt b/b.txt\nindex 1..2 100644\nGIT binary patch\nliteral 0\n",
		"binary files":        "diff --git a/b.txt b/b.txt\nindex 1..2 100644\nBinary files a/b.txt and b/b.txt differ\n",
		"rename":              "diff --git a/b.txt b/d.txt\nsimilarity index 100%\nrename from b.txt\nrename to d.txt\n",
		"symbolic link":       "diff --git a/l b/l\nnew file mode 120000\n--- /dev/null\n+++ b/l\n@@ -0,0 +1 @@\n+b.txt\n\\ No newline at end of file\n",
		"created over a file": "diff --git a/b.txt b/b.txt\nnew file mode 100644\n--- /dev/null\n+++ b/b.txt\n@@ -0,0 +1 @@\n+x\n",
		"deleted missing":     "diff --git a/x b/x\ndeleted file mode 100644\n--- a/x\n+++ /dev/null\n@@ -1 +0,0 @@\n-x\n",
		"partial delete":      "diff --git a/a.txt b/a.txt\ndeleted file mode 100644\n--- a/a.txt\n+++ /dev/null\n@@ -1 +0,0 @@\n-one\n",
		"wrong old mode":      "diff --git a/b.txt b/b.txt\nold mode 100755\nnew mode 100644\n",
		"no change":           "diff --git a/b.txt b/b.txt\nold mode 100644\nnew mode 100644\n",
		"git directory":       "diff --git a/.git/config b/.git/config\nnew file mode 100644\n--- /dev/null\n+++ b/.git/config\n@@ -0,0 +1 @@\n+x\n",
		"parent path":         "diff --git a/../x b/../x\nnew file mode 100644\n--- /dev/null\n+++ b/../x\n@@ -0,0 +1 @@\n+x\n",
		"file over directory": "diff --git a/dir b/dir\nnew file mode 100644\n--- /dev/null\n+++ b/dir\n@@ -0,0 +1 @@\n+x\n",
		"inner no newline":    "diff --git a/b.txt b/b.txt\n--- a/b.txt\n+++ b/b.txt\n@@ -1 +1,2 @@\n-b\n+x\n\\ No newline at end of file\n+y\n",
	} {
		if _, err := ApplyGitDiff(source, diff); !errors.Is(err, ErrInvalid) {
			t.Fatal("accepted:", name, err)
		}
	}
	if _, err := ApplyGitDiff(source, strings.Repeat("x", MaxGitDiffBytes+1)); !errors.Is(err, ErrInvalid) {
		t.Fatal("accepted an oversized diff")
	}
}

func TestPatchRefusesBinaryChangesInvalidInputsAndOversizedPatches(t *testing.T) {
	source := patchBundle(file("a.txt", "a\n"), file("bin", "x\x00y"))
	for name, result := range map[string]workspacebundle.Bundle{
		"binary change":  patchBundle(file("a.txt", "a\n"), file("bin", "x\x00z")),
		"binary deleted": patchBundle(file("a.txt", "a\n")),
		"binary created": patchBundle(file("a.txt", "a\n"), file("bin", "x\x00y"), file("new", "\x00")),
	} {
		if _, err := Patch(source, result, 1<<20); !errors.Is(err, ErrInvalid) {
			t.Fatal("accepted:", name, err)
		}
	}
	// An unchanged binary file is not part of the patch.
	if patch, err := Patch(source, patchBundle(file("a.txt", "b\n"), file("bin", "x\x00y")), 1<<20); err != nil || strings.Contains(patch, "bin") {
		t.Fatal("unchanged binary", patch, err)
	}
	result := patchBundle(file("a.txt", strings.Repeat("b\n", 100)), file("bin", "x\x00y"))
	full, err := Patch(source, result, 1<<20)
	if err != nil || !bytes.Contains([]byte(full), []byte("+b\n")) {
		t.Fatal(full, err)
	}
	if _, err := Patch(source, result, len(full)-1); !errors.Is(err, ErrInvalid) {
		t.Fatal("accepted a patch over the limit", err)
	}
	if p, err := Patch(source, result, len(full)); err != nil || p != full {
		t.Fatal("refused a patch at the limit", err)
	}
	other := result
	other.SourceSHA = strings.Repeat("b", 40)
	if _, err := Patch(source, other, 1<<20); !errors.Is(err, ErrInvalid) {
		t.Fatal("accepted bundles of different sources", err)
	}
	if _, err := Patch(workspacebundle.Bundle{}, result, 1<<20); !errors.Is(err, ErrInvalid) {
		t.Fatal("accepted an invalid bundle", err)
	}
}
