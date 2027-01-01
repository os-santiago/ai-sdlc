package generatortools

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// BaselineRef is the commit the executor records over the imported source
// before generation (internal/executor InitializeBaseline). It is a ref
// outside the checked-out branch, so a generator commit does not move it and
// committed changes stay in the candidate diff. A generation with a shell
// can still repoint the ref (the Git directory is its own), so no trusted
// call reads it: the launcher resolves the baseline commit once, before SCC
// starts, and passes the object id to every caller (issue #894).
const BaselineRef = "refs/ai-sdlc/baseline"

// BaselineCommitEnv is the environment variable that carries the resolved
// baseline commit to the tools server: the launcher sets it in the tools
// server's MCP entry of SCC's configuration (resolved by InitializeBaseline
// before SCC starts). SCC gives an MCP server only its scrubbed base
// environment plus that entry's env, and never passes the entry's env to the
// generation's commands. The tools server refuses to run without a valid one
// rather than falling back to the generator-writable BaselineRef.
const BaselineCommitEnv = "AI_SDLC_BASELINE_COMMIT"

// CommitID reports whether s names a commit the way a trusted git call may
// receive it: 40 (SHA-1) or 64 (SHA-256) lowercase hexadecimal digits, never
// a ref, a search expression or an option.
func CommitID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// EmptyTree is Git's empty tree object. Passed as --attr-source, it makes Git
// read no .gitattributes from the repository, so no filter, textconv or diff
// driver a generator names there (with a command it set in the Git
// directory's configuration) runs in a trusted process's git call.
const EmptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// GitHardening are the leading git options of every trusted git call on a
// generation's workspace: no hooks, no fsmonitor, no attributes from the
// repository (EmptyTree), and diffs that always name both sides a/ and b/
// (SectionPath), and path, line-ending and mode handling that the
// generation's Git config cannot change (core.ignorecase=true would hide a
// case-variant file from the staged view while the export still ships it).
// core.excludesFile=/dev/null keeps the global ignore file from changing what
// a candidate stages or the prune lists: only the work tree's own .gitignore
// files apply.
var GitHardening = []string{"--attr-source=" + EmptyTree, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false",
	"-c", "core.attributesFile=/dev/null", "-c", "diff.noprefix=false", "-c", "diff.mnemonicPrefix=false",
	"-c", "core.ignorecase=false", "-c", "core.autocrlf=false", "-c", "core.fileMode=true", "-c", "core.excludesFile=/dev/null"}

// ErrGitAttributes refuses a candidate while the Git directory holds an
// info/attributes file. Trusted calls run against a fresh per-call Git
// directory (FreshGitDir), so the file cannot reach them; the refusal stands
// because the baseline's Git directory is created from an empty template, and
// the file exists only when the generation wrote it.
var ErrGitAttributes = errors.New("the generation's Git directory holds info/attributes")

// MaxDiffBytes bounds a candidate diff (the catalog's apply-candidate limit).
const MaxDiffBytes = 768 * 1024

// FreshGitDir creates a per-call Git directory under scratch through which
// every trusted git call sees the generation's objects but nothing else it
// controls (issue #894): an empty configuration file, so no filter, textconv,
// diff driver, include.path, fsmonitor or hook the generation wrote in
// gitDir's config can apply (per-key overrides cannot cover drivers with
// arbitrary names), an objects directory whose info/alternates names the
// generation's own objects for reads (newly written objects go to the fresh
// directory, which the caller removes), and no refs or info files at all, so
// its info/attributes and info/exclude never apply. The directory is a Git
// directory only by its shape (HEAD, config, objects, refs): a call needs
// the baseline's object id, passed in, never a ref the generation can write.
func FreshGitDir(scratch, gitDir string) (string, error) {
	dir, err := os.MkdirTemp(scratch, "ai-sdlc-git-")
	if err != nil {
		return "", err
	}
	objects := filepath.Join(gitDir, "objects")
	absolute, err := filepath.Abs(objects)
	if err != nil || strings.ContainsAny(absolute, "\n") {
		os.RemoveAll(dir)
		return "", errors.New("the generation's objects path is unusable")
	}
	failed := func(err error) (string, error) {
		os.RemoveAll(dir)
		return "", err
	}
	if err := os.MkdirAll(filepath.Join(dir, "objects", "info"), 0700); err != nil {
		return failed(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "objects", "pack"), 0700); err != nil {
		return failed(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "refs", "heads"), 0700); err != nil {
		return failed(err)
	}
	for name, body := range map[string][]byte{
		"HEAD":   []byte("ref: refs/heads/ai-sdlc\n"),
		"config": {},
		filepath.Join("objects", "info", "alternates"): append([]byte(absolute), '\n'),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0600); err != nil {
			return failed(err)
		}
	}
	return dir, nil
}

// GitCandidate returns a Candidate that diffs the working tree, including new
// files, against baseline, the baseline commit's object id resolved before
// the generation ran (InitializeBaseline). It stages into a private index
// file so the generator's own index is untouched, and refuses a diff over the
// bound. gitDir is the generation's Git directory: every call runs against a
// fresh directory built from it (FreshGitDir), so Git never reads a
// configuration, attributes or excludes file the generator wrote, and a .git
// file or directory planted in the repository is ignored too.
func GitCandidate(gitPath, gitDir, repository, scratch, baseline string) Candidate {
	return func(ctx context.Context) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		if !CommitID(baseline) {
			return "", errors.New("baseline unavailable")
		}
		if _, err := os.Lstat(filepath.Join(gitDir, "info", "attributes")); !errors.Is(err, os.ErrNotExist) {
			return "", ErrGitAttributes
		}
		fresh, err := FreshGitDir(scratch, gitDir)
		if err != nil {
			return "", errors.New("baseline unavailable")
		}
		defer os.RemoveAll(fresh)
		index := filepath.Join(scratch, "ai-sdlc-tool-index")
		defer os.Remove(index)
		env := append(os.Environ(), "GIT_INDEX_FILE="+index, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_ATTR_NOSYSTEM=1",
			"GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "GIT_DIR="+fresh, "GIT_WORK_TREE="+repository)
		git := func(args ...string) ([]byte, error) {
			command := exec.CommandContext(ctx, gitPath, append(append(append([]string{}, GitHardening...), "-c", "core.quotePath=false"), args...)...)
			command.Dir, command.Env = repository, env
			var out bytes.Buffer
			command.Stdout = &limitedBuffer{buffer: &out, limit: MaxDiffBytes + 1}
			err := command.Run()
			return out.Bytes(), err
		}
		if _, err := git("read-tree", baseline); err != nil {
			return "", errors.New("baseline unavailable")
		}
		if _, err := git("add", "-A", "--", "."); err != nil {
			return "", errors.New("cannot stage the candidate")
		}
		diff, err := git("diff", "--cached", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames", "--src-prefix=a/", "--dst-prefix=b/", baseline)
		if err != nil && len(diff) <= MaxDiffBytes {
			return "", errors.New("cannot diff the candidate")
		}
		if len(diff) > MaxDiffBytes {
			return "", errors.New("candidate change exceeds 768 KiB")
		}
		return string(diff), nil
	}
}

type limitedBuffer struct {
	buffer *bytes.Buffer
	limit  int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.buffer.Len(); room > 0 {
		if len(p) > room {
			b.buffer.Write(p[:room])
		} else {
			b.buffer.Write(p)
		}
	}
	return len(p), nil
}

// MailboxRelay posts calls to the loopback mailbox tool route.
func MailboxRelay(wait time.Duration) Relay {
	client := &http.Client{Timeout: wait + 30*time.Second}
	return func(ctx context.Context, call []byte) (int, []byte, error) {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:8091/v1/ai-sdlc/tools", bytes.NewReader(call))
		if err != nil {
			return 0, nil, err
		}
		request.Header.Set("Content-Type", "application/json")
		response, err := client.Do(request)
		if err != nil {
			return 0, nil, err
		}
		defer response.Body.Close()
		var body bytes.Buffer
		_, err = body.ReadFrom(&limitedReader{r: response.Body, n: 64 * 1024})
		return response.StatusCode, body.Bytes(), err
	}
}

type limitedReader struct {
	r interface{ Read([]byte) (int, error) }
	n int
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.n <= 0 {
		return 0, errors.New("tool answer exceeds its bound")
	}
	if len(p) > l.n {
		p = p[:l.n]
	}
	n, err := l.r.Read(p)
	l.n -= n
	return n, err
}
