package executor

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

type snapshotFixture struct {
	t        *testing.T
	parent   string
	repo     string
	ctx      context.Context
	baseline string // the baseline commit id InitializeBaseline resolved
}

// newSnapshotFixture commits files as the baseline; the executable ones are
// committed with mode 0755.
func newSnapshotFixture(t *testing.T, files map[string]string, executable ...string) snapshotFixture {
	t.Helper()
	if _, err := os.Stat("/usr/bin/git"); err != nil {
		t.Fatal("real Git required for the snapshot test")
	}
	parent := t.TempDir()
	f := snapshotFixture{t: t, parent: parent, repo: filepath.Join(parent, "repository")}
	for _, dir := range []string{f.repo, filepath.Join(parent, "tmp")} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	f.ctx = ctx
	for name, body := range files {
		f.write(name, body)
	}
	for _, name := range executable {
		if err := os.Chmod(filepath.Join(f.repo, name), 0755); err != nil {
			t.Fatal(err)
		}
	}
	baseline, err := InitializeBaseline(ctx, parent, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.baseline = baseline
	return f
}

func (f snapshotFixture) write(name, body string) {
	f.t.Helper()
	path := filepath.Join(f.repo, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		f.t.Fatal(err)
	}
}

// files lists the repository's regular files and links (link targets
// prefixed with "->"), without .git entries.
func (f snapshotFixture) files() map[string]string {
	f.t.Helper()
	out := map[string]string{}
	root, err := os.OpenRoot(f.repo)
	if err != nil {
		f.t.Fatal(err)
	}
	defer root.Close()
	err = walkRepository(root, func(rel string, d fs.DirEntry) error {
		path := filepath.Join(f.repo, rel)
		if d.IsDir() {
			out[rel+"/"] = ""
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			out[rel] = "->" + target
			return err
		}
		body, err := os.ReadFile(path)
		out[rel] = string(body)
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f snapshotFixture) equal(got, want map[string]string) {
	f.t.Helper()
	if len(got) != len(want) {
		f.t.Fatal(got, want)
	}
	for name, body := range want {
		if got[name] != body {
			f.t.Fatalf("%s: %q, want %q", name, got[name], body)
		}
	}
}

// A continuation that fails gets the finished candidate back exactly
// (issue #1097): changed files rewritten, deleted files recreated (from the
// kept content or the baseline), new files removed; ignored build output that
// predates the snapshot is left alone and is not kept.
func TestSnapshotRestoresTheFinishedCandidateExactly(t *testing.T) {
	f := newSnapshotFixture(t, map[string]string{".gitignore": "target/\n", "m/src/A.java": "class A {}\n", "m/src/B.java": "class B {}\n"})
	f.write("m/src/A.java", "class A { int x; }\n")
	f.write("m/src/C.java", "class C {}\n")
	f.write("target/kept.log", "built\n")
	want := f.files()
	s, err := snapshotWorkspace(f.ctx, f.parent, f.baseline)
	if err != nil {
		t.Fatal(err)
	}
	if e := s.entries["target/kept.log"]; !e.ignored || e.content != nil {
		t.Fatal("ignored build output kept", e)
	}
	if e := s.entries["m/src/B.java"]; e.content != nil {
		t.Fatal("a baseline file kept", e)
	}
	if e := s.entries["m/src/A.java"]; string(e.content) != "class A { int x; }\n" {
		t.Fatal("a changed file not kept", e)
	}
	f.write("m/src/A.java", "class A { static @Override\n")
	for _, name := range []string{"m/src/B.java", "m/src/C.java"} {
		if err := os.Remove(filepath.Join(f.repo, name)); err != nil {
			t.Fatal(err)
		}
	}
	f.write("m/src/D.java", "class D {}\n")
	f.write("target/new.log", "x\n")
	if err := os.Chmod(filepath.Join(f.repo, "m/src/A.java"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := restoreWorkspace(f.ctx, f.parent, s); err != nil {
		t.Fatal(err)
	}
	f.equal(f.files(), want)
	if info, _ := os.Stat(filepath.Join(f.repo, "m/src/A.java")); info.Mode().Perm() != 0644 {
		t.Fatal("mode", info.Mode())
	}
	if restoreWorkspace(f.ctx, f.parent, nil) == nil {
		t.Fatal("restored without a snapshot")
	}
}

// What the continuation does to ignore rules, attributes or the directory
// layout cannot keep its partial files: the inventory decides what is
// removed.
func TestSnapshotRestoreIgnoresTheContinuationsRulesAndLinks(t *testing.T) {
	f := newSnapshotFixture(t, map[string]string{"m/src/A.java": "class A {}\n"})
	f.write("m/src/A.java", "class A { int x; }\n")
	want := f.files()
	s, err := snapshotWorkspace(f.ctx, f.parent, f.baseline)
	if err != nil {
		t.Fatal(err)
	}
	// A partial new file hidden by a new ignore rule.
	f.write("m/src/D.java", "class D {")
	f.write(".gitignore", "m/src/D.java\n")
	// A filter named in the Git directory's info/attributes.
	if err := os.MkdirAll(filepath.Join(f.parent, "git", "info"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.parent, "git", "info", "attributes"), []byte("* filter=x\n"), 0600); err != nil {
		t.Fatal(err)
	}
	config, err := os.OpenFile(filepath.Join(f.parent, "git", "config"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(f.parent, "filter-ran")
	_, _ = config.WriteString("[filter \"x\"]\n\tclean = touch " + marker + "; echo same\n\tsmudge = touch " + marker + "; echo same\n")
	_ = config.Close()
	f.write("m/src/A.java", "class A { half")
	// A directory replaced by a link out of the repository.
	outside := t.TempDir()
	if err := os.Rename(filepath.Join(f.repo, "m/src"), filepath.Join(outside, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(f.repo, "m/src")); err != nil {
		t.Fatal(err)
	}
	if err := restoreWorkspace(f.ctx, f.parent, s); err != nil {
		t.Fatal(err)
	}
	f.equal(f.files(), want)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("a generator filter ran", err)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 1 {
		t.Fatal("the restore wrote through a link", entries)
	}
}

// Large files never cost their size in memory (re-audit of #1098): ignored
// build output that is not in the baseline is never opened, and a changed
// file over what is left of the cap refuses the snapshot from its size alone.
func TestSnapshotAllocationStaysBoundedForLargeFiles(t *testing.T) {
	f := newSnapshotFixture(t, map[string]string{".gitignore": "target/\n", "a.txt": "a\n"})
	sparse := func(name string, size int64) {
		t.Helper()
		path := filepath.Join(f.repo, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		file, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := file.Truncate(size); err != nil {
			t.Fatal(err)
		}
		file.Close()
	}
	allocated := func(run func()) uint64 {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		run()
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	sparse("target/huge.bin", 1<<30)
	f.write("a.txt", "changed\n")
	var s *workspaceSnapshot
	var err error
	if got := allocated(func() { s, err = snapshotWorkspace(f.ctx, f.parent, f.baseline) }); err != nil || got > 64<<20 {
		t.Fatalf("snapshot with ignored 1 GiB output: %v, %d bytes allocated", err, got)
	}
	if e := s.entries["target/huge.bin"]; !e.ignored || e.blob != "" {
		t.Fatal("ignored output was opened", e)
	}
	f.write("a.txt", "broken")
	if got := allocated(func() { err = restoreWorkspace(f.ctx, f.parent, s) }); err != nil || got > 64<<20 {
		t.Fatalf("restore: %v, %d bytes allocated", err, got)
	}
	sparse("big.bin", 1<<30)
	if got := allocated(func() { _, err = snapshotWorkspace(f.ctx, f.parent, f.baseline) }); err == nil || got > 64<<20 {
		t.Fatalf("snapshot over the cap: %v, %d bytes allocated", err, got)
	}
}

func TestSnapshotRefusesAnOversizedCandidate(t *testing.T) {
	f := newSnapshotFixture(t, map[string]string{"a.txt": "a\n"})
	big := make([]byte, MaxSnapshotBytes+1)
	if err := os.WriteFile(filepath.Join(f.repo, "big.bin"), big, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshotWorkspace(f.ctx, f.parent, f.baseline); err == nil {
		t.Fatal("kept more than MaxSnapshotBytes")
	}
}

// A nested repository a continuation creates is an extra path and is
// removed; only the repository's own top-level .git is left alone.
func TestSnapshotRestoreRemovesANestedGitDirectory(t *testing.T) {
	f := newSnapshotFixture(t, map[string]string{"m/A.java": "class A {}\n"})
	f.write("m/A.java", "class A { int x; }\n")
	want := f.files()
	s, err := snapshotWorkspace(f.ctx, f.parent, f.baseline)
	if err != nil {
		t.Fatal(err)
	}
	f.write("sub2/.git/HEAD", "ref: refs/heads/main\n")
	f.write("m/.git", "gitdir: /elsewhere\n")
	f.write("newdir/deep/x.java", "x")
	if err := restoreWorkspace(f.ctx, f.parent, s); err != nil {
		t.Fatal(err)
	}
	f.equal(f.files(), want)
	if _, err := os.Lstat(filepath.Join(f.repo, ".git")); err != nil {
		t.Fatal("the top-level .git entry was touched", err)
	}
}

// A repository path replaced by a link is refused: nothing is restored
// outside it.
func TestSnapshotRefusesALinkedRepositoryRoot(t *testing.T) {
	f := newSnapshotFixture(t, map[string]string{"a.txt": "a\n"})
	s, err := snapshotWorkspace(f.ctx, f.parent, f.baseline)
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep"), []byte("k"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f.repo, f.repo+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, f.repo); err != nil {
		t.Fatal(err)
	}
	if restoreWorkspace(f.ctx, f.parent, s) == nil {
		t.Fatal("restored through a linked repository root")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 1 {
		t.Fatal("the restore changed files outside the repository", entries)
	}
}

// A huge sparse file is never hashed to find out whether it is worth
// keeping: its size alone refuses the snapshot, promptly, and a restore
// treats a file of another size as changed without reading it.
func TestSnapshotHandlesHugeSparseFilesPromptly(t *testing.T) {
	f := newSnapshotFixture(t, map[string]string{"a.txt": "a\n", "base.bin": "small\n"})
	s, err := snapshotWorkspace(f.ctx, f.parent, f.baseline)
	if err != nil {
		t.Fatal(err)
	}
	huge := func(name string) {
		t.Helper()
		file, err := os.OpenFile(filepath.Join(f.repo, name), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
		if err != nil {
			t.Fatal(err)
		}
		if err := file.Truncate(64 << 30); err != nil {
			t.Skip("filesystem without 64 GiB sparse files", err)
		}
		file.Close()
	}
	// A new file and a baseline file both grown to 64 GiB.
	huge("new.bin")
	huge("base.bin")
	ctx, cancel := context.WithTimeout(f.ctx, 500*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := snapshotWorkspace(ctx, f.parent, f.baseline); err == nil {
		t.Fatal("kept a 64 GiB file")
	}
	if ctx.Err() != nil {
		t.Fatal("snapshot stopped by the deadline, not the size cap", ctx.Err())
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Fatal("snapshot read the huge files", took)
	}
	started = time.Now()
	if err := restoreWorkspace(f.ctx, f.parent, s); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Fatal("restore read the huge files", took)
	}
	if body, _ := os.ReadFile(filepath.Join(f.repo, "base.bin")); string(body) != "small\n" {
		t.Fatal("baseline file not restored", len(body))
	}
	if _, err := os.Lstat(filepath.Join(f.repo, "new.bin")); !os.IsNotExist(err) {
		t.Fatal("new huge file kept", err)
	}
}

// The repository's top-level gitfile is restored when a continuation
// replaces it with a directory carrying its own hooks or configuration.
func TestSnapshotRestoresTheTopLevelGitfile(t *testing.T) {
	f := newSnapshotFixture(t, map[string]string{"a.txt": "a\n"})
	gitfile := filepath.Join(f.repo, ".git")
	original, err := os.ReadFile(gitfile)
	if err != nil {
		t.Fatal("baseline wrote no gitfile", err)
	}
	s, err := snapshotWorkspace(f.ctx, f.parent, f.baseline)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(gitfile); err != nil {
		t.Fatal(err)
	}
	f.write(".git/hooks/pre-commit", "#!/bin/sh\n")
	f.write(".git/config", "[core]\n\thooksPath = hooks\n")
	if err := restoreWorkspace(f.ctx, f.parent, s); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(gitfile)
	if err != nil || !info.Mode().IsRegular() {
		t.Fatal("gitfile not restored", err)
	}
	if got, _ := os.ReadFile(gitfile); string(got) != string(original) {
		t.Fatal(string(got))
	}
}

// Hashing reuses one buffer instead of allocating per file.
func TestSnapshotHashingReusesItsBuffer(t *testing.T) {
	files := map[string]string{}
	for i := 0; i < 256; i++ {
		files[filepath.Join("m", "f"+string(rune('a'+i%26))+string(rune('a'+i/26))+".java")] = "class X {}\n"
	}
	f := newSnapshotFixture(t, files)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	s, err := snapshotWorkspace(f.ctx, f.parent, f.baseline)
	if err != nil {
		t.Fatal(err)
	}
	if err := restoreWorkspace(f.ctx, f.parent, s); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > 64<<20 {
		t.Fatal("hashing 512 small files allocated", got)
	}
}

// An ignored output file that a continuation replaces with a link (which the
// export refuses) or a directory is removed; a regular one is left as it is.
func TestSnapshotRestoreRemovesANonRegularIgnoredPath(t *testing.T) {
	f := newSnapshotFixture(t, map[string]string{".gitignore": "target/\n", "a.txt": "a\n"})
	f.write("target/result.log", "built\n")
	f.write("target/other.log", "built\n")
	s, err := snapshotWorkspace(f.ctx, f.parent, f.baseline)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.repo, "target/result.log")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(f.repo, "target/result.log")); err != nil {
		t.Fatal(err)
	}
	f.write("target/other.log", "changed in place\n")
	if err := restoreWorkspace(f.ctx, f.parent, s); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(f.repo, "target/result.log")); !os.IsNotExist(err) {
		t.Fatal("a link kept at an ignored path", err)
	}
	if body, _ := os.ReadFile(filepath.Join(f.repo, "target/other.log")); string(body) != "changed in place\n" {
		t.Fatal("ignored regular output was touched", string(body))
	}
}
