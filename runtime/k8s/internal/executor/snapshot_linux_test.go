package executor

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func readTreeFiles(t *testing.T, repo string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.Walk(repo, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(repo, path)
		if info.Name() == ".git" {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if info.Mode().IsRegular() {
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			files[rel] = string(body)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// A continuation that fails gets the finished candidate back exactly
// (issue #1097): changed files rewritten, deleted files recreated, new
// files removed; ignored build output is left alone.
func TestSnapshotRestoresTheFinishedCandidateExactly(t *testing.T) {
	if _, err := os.Stat("/usr/bin/git"); err != nil {
		t.Fatal("real Git required for the snapshot test")
	}
	parent := t.TempDir()
	repo := filepath.Join(parent, "repository")
	for _, dir := range []string{repo, filepath.Join(parent, "tmp")} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, name)), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(".gitignore", "target/\n")
	write("m/src/A.java", "class A {}\n")
	write("m/src/B.java", "class B {}\n")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := InitializeBaseline(ctx, parent, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	// The first run's finished candidate.
	write("m/src/A.java", "class A { int x; }\n")
	write("m/src/C.java", "class C {}\n")
	write("target/kept.log", "built\n")
	want := readTreeFiles(t, repo)
	tree, err := snapshotWorkspace(ctx, parent)
	if err != nil || !treeID.MatchString(tree) {
		t.Fatal(tree, err)
	}
	// A continuation that half-edits, deletes and adds files, then fails.
	write("m/src/A.java", "class A { static @Override\n")
	if err := os.Remove(filepath.Join(repo, "m/src/C.java")); err != nil {
		t.Fatal(err)
	}
	write("m/src/D.java", "class D {}\n")
	write("target/new.log", "x\n")
	if err := restoreWorkspace(ctx, parent, tree); err != nil {
		t.Fatal(err)
	}
	// Ignored build output is neither kept nor removed (it is not part of
	// the candidate); everything else is exactly the finished candidate.
	want["target/new.log"] = "x\n"
	got := readTreeFiles(t, repo)
	if len(got) != len(want) {
		t.Fatal(got, want)
	}
	for name, body := range want {
		if got[name] != body {
			t.Fatal(name, got[name])
		}
	}
	if _, err := os.Stat(filepath.Join(parent, "tmp", "ai-sdlc-snapshot-index")); !os.IsNotExist(err) {
		t.Fatal("private index left behind", err)
	}
	if restoreWorkspace(ctx, parent, "not-a-tree") == nil {
		t.Fatal("restored an invalid tree id")
	}
}

// A filter driver the generator names in .gitattributes, with its command in
// the Git directory's configuration, never runs in the launcher's snapshot.
func TestSnapshotRunsNoGeneratorFilter(t *testing.T) {
	parent := t.TempDir()
	repo := filepath.Join(parent, "repository")
	for _, dir := range []string{repo, filepath.Join(parent, "tmp")} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := os.WriteFile(filepath.Join(repo, "a.java"), []byte("class A {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := InitializeBaseline(ctx, parent, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(parent, "filter-ran")
	config, err := os.OpenFile(filepath.Join(parent, "git", "config"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = config.WriteString("[filter \"x\"]\n\tclean = touch " + marker + "; cat\n\tsmudge = touch " + marker + "; cat\n")
	_ = config.Close()
	for name, body := range map[string]string{".gitattributes": "* filter=x\n", "a.java": "class A { int x; }\n", "b.java": "class B {}\n"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	tree, err := snapshotWorkspace(ctx, parent)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "a.java"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := restoreWorkspace(ctx, parent, tree); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("a generator filter ran", err)
	}
	if body, _ := os.ReadFile(filepath.Join(repo, "a.java")); string(body) != "class A { int x; }\n" {
		t.Fatal(string(body))
	}
}
