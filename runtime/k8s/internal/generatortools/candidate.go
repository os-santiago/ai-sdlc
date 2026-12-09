package generatortools

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// BaselineRef is the commit the executor records over the imported source
// before generation (internal/executor InitializeBaseline). It is a ref
// outside the checked-out branch, so a generator commit does not move it and
// committed changes stay in the candidate diff.
const BaselineRef = "refs/ai-sdlc/baseline"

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
var GitHardening = []string{"--attr-source=" + EmptyTree, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false",
	"-c", "core.attributesFile=/dev/null", "-c", "diff.noprefix=false", "-c", "diff.mnemonicPrefix=false",
	"-c", "core.ignorecase=false", "-c", "core.autocrlf=false", "-c", "core.fileMode=true"}

// ErrGitAttributes refuses a candidate while the Git directory holds an
// info/attributes file: Git always reads it (--attr-source and
// core.attributesFile do not replace it), so a generation with a shell could
// name a filter there that changes what is staged. The baseline's Git
// directory is created from an empty template, so the file exists only when
// the generation wrote it.
var ErrGitAttributes = errors.New("the generation's Git directory holds info/attributes")

// MaxDiffBytes bounds a candidate diff (the catalog's apply-candidate limit).
const MaxDiffBytes = 768 * 1024

// GitCandidate returns a Candidate that diffs the working tree, including new
// files, against the baseline commit. It stages into a private index file so
// the generator's own index is untouched, and refuses a diff over the bound.
// gitDir is the generation's Git directory: Git never discovers one from the
// repository, so a .git file or directory the generator planted there (which
// could name a configuration with a clean filter or other program) is ignored.
func GitCandidate(gitPath, gitDir, repository, scratch string) Candidate {
	return func(ctx context.Context) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		if _, err := os.Lstat(filepath.Join(gitDir, "info", "attributes")); !errors.Is(err, os.ErrNotExist) {
			return "", ErrGitAttributes
		}
		index := filepath.Join(scratch, "ai-sdlc-tool-index")
		defer os.Remove(index)
		env := append(os.Environ(), "GIT_INDEX_FILE="+index, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_ATTR_NOSYSTEM=1",
			"GIT_TERMINAL_PROMPT=0", "GIT_DIR="+gitDir, "GIT_WORK_TREE="+repository)
		git := func(args ...string) ([]byte, error) {
			command := exec.CommandContext(ctx, gitPath, append(append(append([]string{}, GitHardening...), "-c", "core.quotePath=false"), args...)...)
			command.Dir, command.Env = repository, env
			var out bytes.Buffer
			command.Stdout = &limitedBuffer{buffer: &out, limit: MaxDiffBytes + 1}
			err := command.Run()
			return out.Bytes(), err
		}
		if _, err := git("read-tree", BaselineRef); err != nil {
			return "", errors.New("baseline unavailable")
		}
		if _, err := git("add", "-A", "--", "."); err != nil {
			return "", errors.New("cannot stage the candidate")
		}
		diff, err := git("diff", "--cached", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames", "--src-prefix=a/", "--dst-prefix=b/", BaselineRef)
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
