package candidate

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"math/rand"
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
	modify := "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -1,3 +1,3 @@\n one\n-two\n+TWO\n three\n"
	if got, err := ApplyGitDiff(source, modify); err != nil || string(got.Files[0].Data) != "one\nTWO\nthree\n" {
		t.Fatal("valid diff", err)
	}
	for name, diff := range map[string]string{
		"offset hunk":         strings.Replace(modify, "@@ -1,3 +1,3 @@", "@@ -2,3 +2,3 @@", 1),
		"stale context":       strings.Replace(modify, "-two", "-tw0", 1),
		"short hunk":          strings.Replace(modify, "@@ -1,3 +1,3 @@", "@@ -1,4 +1,4 @@", 1),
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
		"go-only escape":      "diff --git \"a/\\x41\" \"b/\\x41\"\nnew file mode 100644\n--- /dev/null\n+++ \"b/\\x41\"\n@@ -0,0 +1 @@\n+x\n",
		"unicode escape":      "diff --git \"a/\\u0041\" \"b/\\u0041\"\nnew file mode 100644\n--- /dev/null\n+++ \"b/\\u0041\"\n@@ -0,0 +1 @@\n+x\n",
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

// Hunk placement follows git apply without --unidiff-zero (#989 review): a
// hunk without trailing context must end the file, a hunk with an old start
// of 0 or 1 must start it, a hunk is tried first at its new start, and a hunk
// without a change is refused. The differential check runs git on each case.
func TestApplyGitDiffPlacesHunksAsGitDoes(t *testing.T) {
	header := "diff --git a/f b/f\n--- a/f\n+++ b/f\n"
	for name, tc := range map[string]struct {
		old, body string
		ok        bool
	}{
		"mid-file insertion with context":                 {"a\nb\nc\nd\n", "@@ -2,2 +2,3 @@\n b\n+x\n c\n", true},
		"mid-file hunk without trailing context":          {"a\nb\nc\nd\n", "@@ -2,2 +2,3 @@\n b\n c\n+x\n", false},
		"insertion at end without trailing context":       {"a\nb\nc\nd\n", "@@ -3,2 +3,3 @@\n c\n d\n+x\n", true},
		"new-file hunk on a non-empty file":               {"a\n", "@@ -0,0 +1 @@\n+x\n", false},
		"new-file hunk on an empty file":                  {"", "@@ -0,0 +1 @@\n+x\n", true},
		"insertion before an identical last line":         {"a\nb\nc\nb\n", "@@ -2 +2,2 @@\n b\n+x\n", false},
		"substitution without context, same last line":    {"b\nc\nb\n", "@@ -1 +1 @@\n-b\n+x\n", false},
		"leading-context hunk at the start, file goes on": {"a\nb\na\n", "@@ -1 +1,2 @@\n a\n+x\n", false},
		"second hunk at the start after another":          {"", "@@ -0,0 +1 @@\n+x\n@@ -0,0 +2 @@\n+y\n", false},
		"second start hunk with context after another":    {"a\nb\n", "@@ -1 +1,2 @@\n+x\n a\n@@ -1,2 +2,3 @@\n+y\n a\n b\n", false},
		"context only":                     {"a\nb\n", "@@ -1,2 +1,2 @@\n a\n b\n", false},
		"new start elsewhere":              {"a\nb\nc\nd\ne\nb\nc\nd\n", "@@ -2,3 +6,4 @@\n b\n+x\n c\n d\n", false},
		"second hunk at its shifted start": {"a\nb\nc\nd\ne\nf\ng\nh\ni\nj\n", "@@ -1,2 +1,3 @@\n a\n+x\n b\n@@ -8,2 +9,3 @@\n h\n+y\n i\n", true},
	} {
		source := patchBundle(file("f", tc.old))
		_, err := ApplyGitDiff(source, header+tc.body)
		if (err == nil) != tc.ok {
			t.Fatal(name, err)
		}
		checkAgainstGit(t, name, source, header+tc.body)
	}
}

// checkAgainstGit fails when ApplyGitDiff accepts a diff that git apply,
// with the catalog's flags, refuses or applies to a different tree.
func checkAgainstGit(t *testing.T, name string, source workspacebundle.Bundle, diff string) {
	t.Helper()
	ours, err := ApplyGitDiff(source, diff)
	if err != nil {
		return
	}
	dir, _, try := gitCheckout(t, source)
	if out, err := try(diff, "apply", "--index", "--whitespace=nowarn", "-"); err != nil {
		t.Fatalf("%s: accepted a diff git refuses: %s\n%s", name, out, diff)
	}
	sameTree(t, readTree(t, dir), ours)
}

func TestUnquoteCAcceptsOnlyGitsEscapes(t *testing.T) {
	for in, want := range map[string]string{`"a/b\"c"`: `a/b"c`, `"a\\b"`: `a\b`, `"\303\251"`: "\u00e9", `"\t\n\a\b\f\r\v"`: "\t\n\a\b\f\r\v"} {
		if got, err := unquoteC(in); err != nil || got != want {
			t.Fatal(in, got, err)
		}
	}
	for _, in := range []string{`"\x41"`, `"\u0041"`, `"\'"`, `"\400"`, `"\08"`, `"\1"`, `"a"b"`, `"a`, `a"`, `"\"`} {
		if got, err := unquoteC(in); err == nil {
			t.Fatal("accepted", in, got)
		}
	}
}

// FuzzApplyGitDiff checks ApplyGitDiff against git apply: whatever it
// accepts, git applies to the same tree.
func FuzzApplyGitDiff(f *testing.F) {
	for _, seed := range [][2]string{
		{"a\nb\nc\nd\n", "@@ -2,2 +2,3 @@\n b\n+x\n c\n"},
		{"a\nb\nc\nb\n", "@@ -2 +2,2 @@\n b\n+x\n"},
		{"a\n", "@@ -0,0 +1 @@\n+x\n"},
		{"b\nc\nb\n", "@@ -1 +1 @@\n-b\n+x\n"},
		{"x\ny", "@@ -1,2 +1,2 @@\n x\n-y\n\\ No newline at end of file\n+z\n"},
		{"a\nb\nc\nd\ne\nf\ng\nh\ni\nj\n", "@@ -1,2 +1,3 @@\n a\n+x\n b\n@@ -8,2 +9,3 @@\n h\n+y\n i\n"},
	} {
		f.Add(seed[0], seed[1])
	}
	f.Fuzz(func(t *testing.T, old, body string) {
		if len(old) > 4096 || len(body) > 4096 {
			return
		}
		checkAgainstGit(t, "fuzz", patchBundle(file("f", old)), "diff --git a/f b/f\n--- a/f\n+++ b/f\n"+body)
	})
}

// A large file with two distant edits gets two small hunks, not one hunk
// spanning the file (#989 review).
func TestPatchSplitsDistantChangesIntoHunks(t *testing.T) {
	var old, updated strings.Builder
	for k := range 20000 {
		line := fmt.Sprintf("line %05d of a large generated source file\n", k)
		old.WriteString(line)
		switch k {
		case 10:
			updated.WriteString("changed near the start\n")
		case 19990:
			updated.WriteString("changed near the end\n")
		default:
			updated.WriteString(line)
		}
	}
	source, result := patchBundle(file("Large.java", old.String())), patchBundle(file("Large.java", updated.String()))
	patch, err := Patch(source, result, MaxGitDiffBytes)
	if err != nil {
		t.Fatal(err)
	}
	if old.Len() < 200*1024 || len(patch) > 2048 || strings.Count(patch, "\n@@ ") != 2 {
		t.Fatal("patch size or hunks", old.Len(), len(patch), patch)
	}
	if !strings.Contains(patch, "@@ -8,7 +8,7 @@\n") || !strings.Contains(patch, "@@ -19988,7 +19988,7 @@\n") {
		t.Fatal("hunk headers", patch)
	}
	dir, run := gitRepository(t, source)
	applyLikeCatalog(run, patch)
	sameTree(t, readTree(t, dir), result)
}

// Random edits: every patch rebuilds the result through ApplyGitDiff, and a
// sample goes through git apply as the catalog runs it.
func TestPatchRandomEditsApplyExactly(t *testing.T) {
	r := rand.New(rand.NewSource(989))
	words := []string{"a\n", "b\n", "c\n", "}\n", "\n", "x\r\n", "end"}
	lines := func(n int) string {
		var b strings.Builder
		for k := range n {
			w := words[r.Intn(len(words))]
			if w == "end" {
				if k != n-1 {
					continue
				}
				w = "last"
			}
			b.WriteString(w)
		}
		return b.String()
	}
	for round := range 400 {
		oldText := lines(r.Intn(40))
		newText := []byte(oldText)
		for range 1 + r.Intn(4) {
			at := r.Intn(len(newText) + 1)
			cut := min(at+r.Intn(8), len(newText))
			newText = append(append(append([]byte{}, newText[:at]...), []byte(lines(r.Intn(4)))...), newText[cut:]...)
		}
		if string(newText) == oldText {
			continue
		}
		source, result := patchBundle(file("f", oldText)), patchBundle(file("f", string(newText)))
		patch, err := Patch(source, result, MaxGitDiffBytes)
		if err != nil {
			t.Fatal(round, err)
		}
		applied, err := ApplyGitDiff(source, patch)
		if err != nil {
			t.Fatalf("round %d: own patch refused: %v\n%q\n%q\n%s", round, err, oldText, newText, patch)
		}
		sameTree(t, applied, result)
		if round%20 == 0 {
			checkAgainstGit(t, fmt.Sprint(round), source, patch)
		}
	}
}

// Beyond the edit bound the differing middle becomes one change, still exact.
func TestLineDiffFallsBackBeyondTheEditBound(t *testing.T) {
	var old, updated []string
	for k := range 3 * maxDiffEdits {
		old = append(old, fmt.Sprintf("o%d\n", k))
		updated = append(updated, fmt.Sprintf("n%d\n", k))
	}
	ops := lineDiff(old, updated)
	if len(ops) != len(old)+len(updated) || ops[0].kind != '-' || ops[len(ops)-1].kind != '+' {
		t.Fatal("fallback script", len(ops))
	}
}

// Hunks returns the changed regions Patch writes, with the requested context
// and each line's old and new numbers (issue #1026).
func TestHunksNumberTheChangedRegionsByCandidateLine(t *testing.T) {
	old := []byte("a\nb\nc\nd\ne\nf\ng\nh\n")
	updated := []byte("a\nb\nc\nd\nE\nf\ng\nh\ni\n")
	hunks := Hunks(old, updated, 1)
	if len(hunks) != 2 {
		t.Fatalf("hunks: %+v", hunks)
	}
	want := []HunkLine{{' ', 4, 4, "d"}, {'-', 5, 5, "e"}, {'+', 6, 5, "E"}, {' ', 6, 6, "f"}}
	if fmt.Sprint(hunks[0].Lines) != fmt.Sprint(want) {
		t.Fatalf("first hunk: %+v", hunks[0].Lines)
	}
	if first, last := hunks[0].NewRange(); first != 4 || last != 6 {
		t.Fatalf("first hunk range: %d-%d", first, last)
	}
	if first, last := hunks[1].NewRange(); first != 8 || last != 9 || hunks[1].Lines[1] != (HunkLine{'+', 9, 9, "i"}) {
		t.Fatalf("second hunk: %+v", hunks[1].Lines)
	}
	if Hunks(old, old, 3) != nil {
		t.Fatal("equal contents have hunks")
	}
	removed := Hunks([]byte("a\nb\nc\n"), []byte("a\nc\n"), 0)
	if first, last := removed[0].NewRange(); len(removed) != 1 || first != 2 || last != 2 {
		t.Fatalf("removal: %+v", removed)
	}
}
