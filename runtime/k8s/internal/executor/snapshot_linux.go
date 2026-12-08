package executor

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// The build check keeps the finished candidate before each continuation
// (issue #1097): a continuation edits the same workspace, so one that fails
// on its own could otherwise leave half of a fix, or no change at all, where
// the earlier run's finished change was. The snapshot is a Git tree object in
// the generation's Git directory, written from a private index; restoring it
// makes the repository's files exactly that tree again. Git runs with the
// generation's pinned environment (GitEnvironment: no hooks, no fsmonitor,
// no ssh command) and never reads a .git the generator planted.

// snapshotBound bounds one snapshot or restore.
const snapshotBound = 60 * time.Second

var treeID = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// errSnapshot reports a snapshot or restore that did not complete.
var errSnapshot = errors.New("workspace snapshot failed")

// workspaceGit runs git on the generation's workspace (parent holds
// repository and git) with a private index file, and returns its bounded
// standard output.
func workspaceGit(ctx context.Context, parent, index string, args ...string) (string, error) {
	env := append([]string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/nonexistent", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "GIT_INDEX_FILE=" + index}, GitEnvironment(parent)...)
	command := exec.CommandContext(ctx, "/usr/bin/git", append([]string{"-c", "core.autocrlf=false"}, args...)...)
	command.Dir, command.Env = filepath.Join(parent, "repository"), env
	var out bytes.Buffer
	command.Stdout = &limitedWriter{buffer: &out, limit: 4096}
	command.WaitDelay = 5 * time.Second
	err := command.Run()
	return strings.TrimSpace(out.String()), err
}

type limitedWriter struct {
	buffer *bytes.Buffer
	limit  int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if room := w.limit - w.buffer.Len(); room > 0 {
		w.buffer.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// stageWorkspace stages every file of the repository, ignored ones included
// (as the baseline does), into a fresh private index.
func stageWorkspace(ctx context.Context, parent, index string) error {
	if err := os.Remove(index); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errSnapshot
	}
	if _, err := workspaceGit(ctx, parent, index, "add", "--force", "--all", "--", "."); err != nil {
		return errSnapshot
	}
	return nil
}

// snapshotWorkspace writes the repository's current files as a tree object
// and returns its id.
func snapshotWorkspace(ctx context.Context, parent string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, snapshotBound)
	defer cancel()
	index := filepath.Join(parent, "tmp", "ai-sdlc-snapshot-index")
	defer os.Remove(index)
	if err := stageWorkspace(ctx, parent, index); err != nil {
		return "", err
	}
	tree, err := workspaceGit(ctx, parent, index, "write-tree")
	if err != nil || !treeID.MatchString(tree) {
		return "", errSnapshot
	}
	return tree, nil
}

// restoreWorkspace makes the repository's files exactly the snapshot tree:
// the private index is staged from the current files, so a reset read-tree
// with -u rewrites every changed file and removes every file the tree lacks.
func restoreWorkspace(ctx context.Context, parent, tree string) error {
	if !treeID.MatchString(tree) {
		return errSnapshot
	}
	ctx, cancel := context.WithTimeout(ctx, snapshotBound)
	defer cancel()
	index := filepath.Join(parent, "tmp", "ai-sdlc-snapshot-index")
	defer os.Remove(index)
	if err := stageWorkspace(ctx, parent, index); err != nil {
		return err
	}
	if _, err := workspaceGit(ctx, parent, index, "read-tree", "--reset", "-u", tree); err != nil {
		return errSnapshot
	}
	return nil
}
