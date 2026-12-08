package executor

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/generatortools"
)

// The build check keeps the finished candidate before each continuation
// (issue #1097): a continuation edits the same workspace, so one that fails
// on its own could otherwise leave half of a fix, or no change at all, where
// the earlier run's finished change was.
//
// The snapshot is an inventory the launcher holds in its own memory: every
// path of the repository (regular files and symbolic links, never a .git
// entry) with its mode and Git blob id, plus the content of each regular file
// that differs from the baseline commit. Restoring removes every path the
// inventory lacks, whatever the ignore rules say then, and rewrites every
// listed file that changed, from the kept content or the baseline blob. Git
// only lists the baseline tree, reads its blobs (cat-file, which runs no
// filter) and names the files the finished candidate's ignore rules ignore;
// it never stages or checks out, so no attribute or filter applies.
//
// Ignored files that were not in the baseline (build output such as target/)
// are not kept, so the snapshot stays small: they are left as they are on
// restore. A continuation can only change them in place; new paths are
// removed in any case.

// snapshotBound bounds one snapshot or restore.
const snapshotBound = 60 * time.Second

// MaxSnapshotBytes bounds the content a snapshot keeps; a larger candidate
// starts no continuation (it is labeled instead).
const MaxSnapshotBytes = 32 << 20

// maxListingBytes bounds a git listing the snapshot reads.
const maxListingBytes = 16 << 20

// errSnapshot reports a snapshot or restore that did not complete.
var errSnapshot = errors.New("workspace snapshot failed")

type snapshotEntry struct {
	mode    fs.FileMode // fs.ModeSymlink, or a regular file's permission bits
	link    string
	blob    string // Git blob id of a regular file
	content []byte // kept content, nil when the baseline has the same blob
	ignored bool   // ignored and not in the baseline: not restored
}

// workspaceSnapshot is a finished candidate's inventory.
type workspaceSnapshot struct {
	entries map[string]snapshotEntry
}

// workspaceGit runs git on the generation's workspace (parent holds
// repository and git) with a private index file, and returns at most limit
// bytes of its standard output.
func workspaceGit(ctx context.Context, parent, index string, limit int, args ...string) ([]byte, error) {
	env := append([]string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/nonexistent", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0", "GIT_ATTR_NOSYSTEM=1", "LC_ALL=C", "GIT_INDEX_FILE=" + index}, GitEnvironment(parent)...)
	command := exec.CommandContext(ctx, "/usr/bin/git", append(append([]string{}, generatortools.GitHardening...), args...)...)
	command.Dir, command.Env = filepath.Join(parent, "repository"), env
	var out bytes.Buffer
	command.Stdout = &limitedWriter{buffer: &out, limit: limit + 1}
	command.WaitDelay = 5 * time.Second
	err := command.Run()
	if err == nil && out.Len() > limit {
		err = errSnapshot
	}
	return out.Bytes(), err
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

// blobID is Git's object id of a blob with content (SHA-1 repositories, as
// InitializeBaseline creates).
func blobID(content []byte) string {
	h := sha1.New()
	h.Write([]byte("blob " + strconv.Itoa(len(content)) + "\x00"))
	h.Write(content)
	return hex.EncodeToString(h.Sum(nil))
}

// baselineBlobs lists the baseline commit's regular files and their blob ids.
func baselineBlobs(ctx context.Context, parent string) (map[string]string, error) {
	raw, err := workspaceGit(ctx, parent, filepath.Join(parent, "tmp", "ai-sdlc-snapshot-index"), maxListingBytes,
		"ls-tree", "-r", "-z", "--full-tree", generatortools.BaselineRef)
	if err != nil {
		return nil, errSnapshot
	}
	blobs := map[string]string{}
	for _, record := range strings.Split(string(raw), "\x00") {
		meta, path, ok := strings.Cut(record, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 {
			continue
		}
		if fields[1] == "blob" && fields[0] != "120000" {
			blobs[path] = fields[2]
		}
	}
	return blobs, nil
}

// ignoredPaths lists the untracked files the current ignore rules ignore,
// against a private index holding the baseline.
func ignoredPaths(ctx context.Context, parent string) (map[string]bool, error) {
	index := filepath.Join(parent, "tmp", "ai-sdlc-snapshot-index")
	defer os.Remove(index)
	if err := os.Remove(index); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, errSnapshot
	}
	if _, err := workspaceGit(ctx, parent, index, 0, "read-tree", generatortools.BaselineRef); err != nil {
		return nil, errSnapshot
	}
	raw, err := workspaceGit(ctx, parent, index, maxListingBytes, "ls-files", "-z", "--others", "--ignored", "--exclude-standard")
	if err != nil {
		return nil, errSnapshot
	}
	ignored := map[string]bool{}
	for _, path := range strings.Split(string(raw), "\x00") {
		if path != "" {
			ignored[path] = true
		}
	}
	return ignored, nil
}

// walkRepository visits every regular file and symbolic link below repo,
// never following a link and never entering or listing a .git entry.
func walkRepository(repo string, visit func(rel string, d fs.DirEntry) error) error {
	return filepath.WalkDir(repo, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == repo {
			return nil
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(repo, path)
		if err != nil {
			return err
		}
		return visit(filepath.ToSlash(rel), d)
	})
}

// snapshotWorkspace takes the inventory of the repository's current files.
func snapshotWorkspace(ctx context.Context, parent string) (*workspaceSnapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, snapshotBound)
	defer cancel()
	baseline, err := baselineBlobs(ctx, parent)
	if err != nil {
		return nil, err
	}
	ignored, err := ignoredPaths(ctx, parent)
	if err != nil {
		return nil, err
	}
	repo := filepath.Join(parent, "repository")
	s := &workspaceSnapshot{entries: map[string]snapshotEntry{}}
	kept := 0
	err = walkRepository(repo, func(rel string, d fs.DirEntry) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		path := filepath.Join(repo, rel)
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			s.entries[rel] = snapshotEntry{mode: fs.ModeSymlink, link: target}
		case info.Mode().IsRegular():
			content, err := readRegular(path)
			if err != nil {
				return err
			}
			e := snapshotEntry{mode: info.Mode().Perm(), blob: blobID(content)}
			switch {
			case baseline[rel] == e.blob:
			case ignored[rel] && baseline[rel] == "":
				e.ignored = true
			default:
				if kept += len(content); kept > MaxSnapshotBytes {
					return errSnapshot
				}
				e.content = content
			}
			s.entries[rel] = e
		}
		return nil
	})
	if err != nil {
		return nil, errSnapshot
	}
	return s, nil
}

// readRegular reads a regular file without following a final symbolic link.
func readRegular(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out bytes.Buffer
	if _, err := out.ReadFrom(f); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// restoreWorkspace makes the repository's files the snapshot's again: every
// path the snapshot lacks is removed, and every listed file that changed or
// disappeared is rewritten (ignored build output excepted).
func restoreWorkspace(ctx context.Context, parent string, s *workspaceSnapshot) error {
	if s == nil {
		return errSnapshot
	}
	ctx, cancel := context.WithTimeout(ctx, snapshotBound)
	defer cancel()
	repo := filepath.Join(parent, "repository")
	current := map[string]fs.FileMode{}
	if err := walkRepository(repo, func(rel string, d fs.DirEntry) error {
		current[rel] = d.Type()
		return nil
	}); err != nil {
		return errSnapshot
	}
	var extra []string
	for rel := range current {
		if _, ok := s.entries[rel]; !ok {
			extra = append(extra, rel)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(extra)))
	for _, rel := range extra {
		if err := os.Remove(filepath.Join(repo, rel)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return errSnapshot
		}
	}
	paths := make([]string, 0, len(s.entries))
	for rel := range s.entries {
		paths = append(paths, rel)
	}
	sort.Strings(paths)
	for _, rel := range paths {
		if ctx.Err() != nil {
			return errSnapshot
		}
		e := s.entries[rel]
		if e.ignored || unchanged(filepath.Join(repo, rel), e) {
			continue
		}
		if err := restoreEntry(ctx, parent, repo, rel, e); err != nil {
			return err
		}
	}
	return nil
}

// unchanged reports whether path still is the entry.
func unchanged(path string, e snapshotEntry) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	if e.mode == fs.ModeSymlink {
		target, err := os.Readlink(path)
		return err == nil && info.Mode()&fs.ModeSymlink != 0 && target == e.link
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != e.mode {
		return false
	}
	content, err := readRegular(path)
	return err == nil && blobID(content) == e.blob
}

// restoreEntry rewrites one entry. Whatever is at its path (a changed file,
// a directory, a link) is removed first; parent directories are created as
// real directories, a link on the way refusing the restore.
func restoreEntry(ctx context.Context, parent, repo, rel string, e snapshotEntry) error {
	path := filepath.Join(repo, rel)
	dir := filepath.Dir(path)
	for d := dir; d != repo; d = filepath.Dir(d) {
		if info, err := os.Lstat(d); err == nil && !info.IsDir() {
			if err := os.Remove(d); err != nil {
				return errSnapshot
			}
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return errSnapshot
	}
	if err := os.RemoveAll(path); err != nil {
		return errSnapshot
	}
	if e.mode == fs.ModeSymlink {
		if os.Symlink(e.link, path) != nil {
			return errSnapshot
		}
		return nil
	}
	content := e.content
	if content == nil {
		blob, err := workspaceGit(ctx, parent, filepath.Join(parent, "tmp", "ai-sdlc-snapshot-index"), MaxSnapshotBytes*4, "cat-file", "blob", e.blob)
		if err != nil || blobID(blob) != e.blob {
			return errSnapshot
		}
		content = blob
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, e.mode)
	if err != nil {
		return errSnapshot
	}
	_, err = f.Write(content)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil || os.Chmod(path, e.mode) != nil {
		return errSnapshot
	}
	return nil
}
