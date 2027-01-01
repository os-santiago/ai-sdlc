package executor

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// plantedGitFixture is a generation workspace after InitializeBaseline, with
// an fsmonitor program that leaves a marker when Git runs it, and the
// minimal environment SCC's git calls had before the pin.
func plantedGitFixture(t *testing.T) (parent, marker string, base []string) {
	t.Helper()
	if _, err := os.Stat("/usr/bin/git"); err != nil {
		t.Fatal("real Git required")
	}
	parent = t.TempDir()
	repo := filepath.Join(parent, "repository")
	if os.Mkdir(repo, 0o700) != nil || os.WriteFile(filepath.Join(repo, "A.txt"), []byte("a\n"), 0o600) != nil {
		t.Fatal("workspace")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := InitializeBaseline(ctx, parent, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	marker = filepath.Join(parent, "fsmonitor-ran")
	hook := filepath.Join(parent, "fsmonitor.sh")
	if os.WriteFile(hook, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o700) != nil {
		t.Fatal("hook")
	}
	base = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + parent, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0"}
	return parent, marker, base
}

func gitStatus(t *testing.T, dir string, env []string) string {
	t.Helper()
	command := exec.Command("/usr/bin/git", "status", "--porcelain")
	command.Dir, command.Env = dir, env
	out, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git status: %v %s", err, out)
	}
	return string(out)
}

// write_file can replace the repository's .git file with one naming a Git
// directory whose configuration sets core.fsmonitor to a program; SCC's own
// git calls (its git tool and its status checks) then run that program. The
// generation's pinned Git environment ignores the planted .git file and
// overrides every configuration file, so the program never runs.
func TestPlantedGitConfigurationDoesNotRun(t *testing.T) {
	parent, marker, base := plantedGitFixture(t)
	repo := filepath.Join(parent, "repository")
	evil := filepath.Join(parent, "evil")
	if out, err := exec.Command("/usr/bin/git", "init", "-q", evil).CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	if out, err := exec.Command("/usr/bin/git", "-C", evil, "config", "core.fsmonitor", filepath.Join(parent, "fsmonitor.sh")).CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	if os.WriteFile(filepath.Join(repo, ".git"), []byte("gitdir: "+filepath.Join(evil, ".git")+"\n"), 0o600) != nil {
		t.Fatal("plant")
	}
	// The trick works without the pin.
	gitStatus(t, repo, base)
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("fixture: the planted fsmonitor did not run without the pin")
	}
	os.Remove(marker)
	// With the pin Git uses the real Git directory and runs nothing.
	pinned := append(append([]string{}, base...), GitEnvironment(parent)...)
	out := gitStatus(t, repo, pinned)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the planted fsmonitor ran with the pin")
	}
	// The real baseline tracks A.txt, so the work tree is clean; the planted
	// evil repository tracks nothing and would list A.txt as untracked.
	if out != "" {
		t.Fatalf("status did not read the real Git directory: %q", out)
	}
	// A configuration that sets it anyway (in the real Git directory) is
	// overridden too.
	if out, err := exec.Command("/usr/bin/git", "--git-dir", filepath.Join(parent, "git"), "config", "core.fsmonitor", filepath.Join(parent, "fsmonitor.sh")).CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	gitStatus(t, repo, pinned)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a configured fsmonitor ran with the pin")
	}
	gitStatus(t, repo, append(append([]string{}, base...), "GIT_DIR="+filepath.Join(parent, "git"), "GIT_WORK_TREE="+repo))
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("fixture: the configured fsmonitor did not run without the overrides")
	}
}

// Only generations get the pinned Git environment; reviews have no Git
// directory and keep theirs.
func TestOnlyGenerationsPinGit(t *testing.T) {
	generation := strings.Join(launchEnvironment(profileFixture(), nil, WorkspaceDirectory), "\n")
	for _, want := range GitEnvironment(WorkspaceDirectory) {
		if !strings.Contains(generation, want) {
			t.Fatal("generation environment lacks", want)
		}
	}
	review := profileFixture()
	review.Version = ReviewProfileVersion
	if strings.Contains(strings.Join(launchEnvironment(review, nil, "/review-state"), "\n"), "GIT_DIR") {
		t.Fatal("review environment pins Git")
	}
}
