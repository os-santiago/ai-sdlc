package executor

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"io"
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
// are never opened or kept, so the snapshot stays small: they are left as
// they are on restore. A continuation can only change them in place; new
// paths are removed in any case. Files are hashed by streaming, and content
// is read only for a file that differs from the baseline and fits what is
// left of MaxSnapshotBytes; a larger one refuses the snapshot.
//
// Every file operation goes through an os.Root on the repository, so a path
// a continuation swaps for a link cannot lead a snapshot or restore outside
// it; files are opened non-blocking and checked to be regular after the open.
// Only the repository's top-level .git entry is skipped (the generation's
// Git directory is parent/git); a nested .git a continuation creates is an
// extra path like any other and is removed.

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
	ignored bool   // ignored and not in the baseline: never opened, not restored
}

// workspaceSnapshot is a finished candidate's inventory.
type workspaceSnapshot struct {
	entries map[string]snapshotEntry
	dirs    map[string]bool
}

// workspaceGit runs git on the generation's workspace (parent holds
// repository and git) with a private index file, writing its standard output
// to stdout, or returning at most limit bytes of it when stdout is nil.
func workspaceGit(ctx context.Context, parent, index string, limit int, stdout io.Writer, args ...string) ([]byte, error) {
	env := append([]string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/nonexistent", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0", "GIT_ATTR_NOSYSTEM=1", "GIT_NO_LAZY_FETCH=1", "LC_ALL=C", "GIT_INDEX_FILE=" + index}, GitEnvironment(parent)...)
	command := exec.CommandContext(ctx, "/usr/bin/git", append(append([]string{}, generatortools.GitHardening...), args...)...)
	command.Dir, command.Env = filepath.Join(parent, "repository"), env
	var out bytes.Buffer
	command.Stdout = &limitedWriter{buffer: &out, limit: limit + 1}
	if stdout != nil {
		command.Stdout = stdout
	}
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

// snapshotIndex is the private index file of the snapshot's git calls.
func snapshotIndex(parent string) string {
	return filepath.Join(parent, "tmp", "ai-sdlc-snapshot-index")
}

// baselineBlobs lists the baseline commit's regular files and their blob ids.
func baselineBlobs(ctx context.Context, parent string) (map[string]string, error) {
	raw, err := workspaceGit(ctx, parent, snapshotIndex(parent), maxListingBytes, nil, "ls-tree", "-r", "-z", "--full-tree", generatortools.BaselineRef)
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
	index := snapshotIndex(parent)
	defer os.Remove(index)
	if err := os.Remove(index); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, errSnapshot
	}
	if _, err := workspaceGit(ctx, parent, index, 0, nil, "read-tree", generatortools.BaselineRef); err != nil {
		return nil, errSnapshot
	}
	raw, err := workspaceGit(ctx, parent, index, maxListingBytes, nil, "ls-files", "-z", "--others", "--ignored", "--exclude-standard")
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

// openRepository opens the repository as an os.Root, refusing a repository
// path that is not a real directory (a link would lead outside).
func openRepository(parent string) (*os.Root, error) {
	repo := filepath.Join(parent, "repository")
	if info, err := os.Lstat(repo); err != nil || !info.IsDir() {
		return nil, errSnapshot
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return nil, errSnapshot
	}
	return root, nil
}

// walkRepository visits every directory, regular file and symbolic link in
// root, never following a link; only the top-level .git entry is skipped.
func walkRepository(root *os.Root, visit func(rel string, d fs.DirEntry) error) error {
	return fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if rel == ".git" {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		return visit(rel, d)
	})
}

// openRegular opens a regular file in root without blocking (a FIFO swapped
// in cannot hang the read) and checks its type after the open.
func openRegular(root *os.Root, rel string) (*os.File, fs.FileInfo, error) {
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, nil, errSnapshot
	}
	return f, info, nil
}

// hashRegular streams a regular file into its Git blob id, and returns its
// mode and size; it never holds the content.
func hashRegular(root *os.Root, rel string) (string, fs.FileMode, int64, error) {
	f, info, err := openRegular(root, rel)
	if err != nil {
		return "", 0, 0, err
	}
	defer f.Close()
	h := sha1.New()
	h.Write([]byte("blob " + strconv.FormatInt(info.Size(), 10) + "\x00"))
	n, err := io.Copy(h, f)
	if err != nil || n != info.Size() {
		return "", 0, 0, errSnapshot
	}
	return hex.EncodeToString(h.Sum(nil)), info.Mode().Perm(), info.Size(), nil
}

// readRegular reads a regular file of at most size bytes whose blob id is
// blob.
func readRegular(root *os.Root, rel string, size int64, blob string) ([]byte, error) {
	f, info, err := openRegular(root, rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info.Size() != size {
		return nil, errSnapshot
	}
	content, err := io.ReadAll(io.LimitReader(f, size+1))
	if err != nil || int64(len(content)) != size || blobID(content) != blob {
		return nil, errSnapshot
	}
	return content, nil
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
	root, err := openRepository(parent)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	s := &workspaceSnapshot{entries: map[string]snapshotEntry{}, dirs: map[string]bool{}}
	var kept int64
	err = walkRepository(root, func(rel string, d fs.DirEntry) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch {
		case d.IsDir():
			s.dirs[rel] = true
		case d.Type()&fs.ModeSymlink != 0:
			target, err := root.Readlink(rel)
			if err != nil {
				return err
			}
			s.entries[rel] = snapshotEntry{mode: fs.ModeSymlink, link: target}
		case d.Type().IsRegular():
			if ignored[rel] && baseline[rel] == "" {
				s.entries[rel] = snapshotEntry{ignored: true}
				return nil
			}
			blob, mode, size, err := hashRegular(root, rel)
			if err != nil {
				return err
			}
			e := snapshotEntry{mode: mode, blob: blob}
			if baseline[rel] != blob {
				if size > MaxSnapshotBytes-kept {
					return errSnapshot
				}
				if e.content, err = readRegular(root, rel, size, blob); err != nil {
					return err
				}
				kept += size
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

// restoreWorkspace makes the repository's files the snapshot's again: every
// path and directory the snapshot lacks is removed, and every listed file
// that changed or disappeared is rewritten (ignored build output excepted).
func restoreWorkspace(ctx context.Context, parent string, s *workspaceSnapshot) error {
	if s == nil {
		return errSnapshot
	}
	ctx, cancel := context.WithTimeout(ctx, snapshotBound)
	defer cancel()
	root, err := openRepository(parent)
	if err != nil {
		return err
	}
	defer root.Close()
	var extra []string
	if err := walkRepository(root, func(rel string, d fs.DirEntry) error {
		_, file := s.entries[rel]
		if d.IsDir() && !s.dirs[rel] && !file || !d.IsDir() && !file || d.IsDir() && file {
			extra = append(extra, rel)
			if d.IsDir() {
				return fs.SkipDir
			}
		}
		return nil
	}); err != nil {
		return errSnapshot
	}
	for _, rel := range extra {
		if err := root.RemoveAll(rel); err != nil {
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
		if e.ignored || unchanged(root, rel, e) {
			continue
		}
		if err := restoreEntry(ctx, parent, root, rel, e); err != nil {
			return err
		}
	}
	return nil
}

// unchanged reports whether rel still is the entry, hashing by streaming.
func unchanged(root *os.Root, rel string, e snapshotEntry) bool {
	info, err := root.Lstat(rel)
	if err != nil {
		return false
	}
	if e.mode == fs.ModeSymlink {
		target, err := root.Readlink(rel)
		return err == nil && info.Mode()&fs.ModeSymlink != 0 && target == e.link
	}
	if !info.Mode().IsRegular() {
		return false
	}
	blob, mode, _, err := hashRegular(root, rel)
	return err == nil && blob == e.blob && mode == e.mode
}

// restoreEntry rewrites one entry inside root. Whatever is at its path (a
// changed file, a directory, a link) is removed first, and any non-directory
// on the way is removed so the parents are real directories.
func restoreEntry(ctx context.Context, parent string, root *os.Root, rel string, e snapshotEntry) error {
	dir := filepath.Dir(rel)
	var ancestors []string
	for d := dir; d != "." && d != "/"; d = filepath.Dir(d) {
		ancestors = append([]string{d}, ancestors...)
	}
	for _, d := range ancestors {
		if info, err := root.Lstat(d); err == nil && !info.IsDir() {
			if root.Remove(d) != nil {
				return errSnapshot
			}
		}
	}
	if dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return errSnapshot
		}
	}
	if err := root.RemoveAll(rel); err != nil {
		return errSnapshot
	}
	if e.mode == fs.ModeSymlink {
		if root.Symlink(e.link, rel) != nil {
			return errSnapshot
		}
		return nil
	}
	f, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, e.mode)
	if err != nil {
		return errSnapshot
	}
	if e.content != nil {
		_, err = f.Write(e.content)
	} else {
		// The baseline blob streams from git into the file.
		_, err = workspaceGit(ctx, parent, snapshotIndex(parent), 0, f, "cat-file", "blob", e.blob)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil || root.Chmod(rel, e.mode) != nil {
		return errSnapshot
	}
	if blob, _, _, err := hashRegular(root, rel); err != nil || blob != e.blob {
		return errSnapshot
	}
	return nil
}
