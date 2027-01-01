package executor

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/generatortools"
)

// BaselineRef records the source baseline commit outside the checked-out
// branch; generator tools diff against its commit, which trusted callers
// receive as an object id (the ref itself is generator-writable, issue #894).
const BaselineRef = generatortools.BaselineRef

// InitializeBaseline is called only after VerifySource, before repository code
// executes. The launcher supplies fixed paths and a fresh, private emptyDir.
// The original source SHA remains assignment metadata, not this synthetic Git
// commit. Candidate provenance is verified externally against the source tree.
// It returns the baseline commit's object id, resolved here while the Git
// directory is still exactly what this function wrote: trusted calls diff
// against that id, never against the ref a generation could repoint.
func InitializeBaseline(ctx context.Context, parent, emptyTemplate string) (string, error) {
	env := []string{
		"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/nonexistent",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=AI-SDLC baseline", "GIT_AUTHOR_EMAIL=baseline@invalid",
		"GIT_COMMITTER_NAME=AI-SDLC baseline", "GIT_COMMITTER_EMAIL=baseline@invalid",
		"GIT_AUTHOR_DATE=2000-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2000-01-01T00:00:00Z",
		"LC_ALL=C",
	}
	repo := filepath.Join(parent, "repository")
	// No attributes apply (the empty tree as the attribute source, no
	// attributes file): the baseline commit holds the imported files' exact
	// bytes. A repository attribute such as "*.txt text" would otherwise
	// store a normalized blob, and every trusted git call, which reads no
	// attributes (generatortools.GitHardening), would then see an untouched
	// CRLF file as changed (issue #1296 review).
	prefix := []string{"--attr-source=" + generatortools.EmptyTree, "-c", "core.attributesFile=/dev/null",
		"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "commit.gpgSign=false", "-c", "core.autocrlf=false"}
	for _, args := range [][]string{
		{"init", "--quiet", "--initial-branch=ai-sdlc-baseline", "--template=" + emptyTemplate, "--separate-git-dir=" + filepath.Join(parent, "git"), "."},
		{"add", "--force", "--all", "--", "."},
		{"commit", "--quiet", "--allow-empty", "--no-gpg-sign", "-m", "AI-SDLC source baseline"},
		// The generator works on the checked-out branch and may commit there;
		// generator tools diff against this ref, which no checkout or commit
		// of the work branch moves.
		{"update-ref", BaselineRef, "HEAD"},
	} {
		command := append(append([]string{}, prefix...), args...)
		if runBounded(ctx, "/usr/bin/git", repo, env, command) != nil {
			return "", ErrProcess
		}
	}
	resolve := exec.CommandContext(ctx, "/usr/bin/git", append(append([]string{}, prefix...), "rev-parse", BaselineRef)...)
	resolve.Dir, resolve.Env = repo, env
	out, err := resolve.Output()
	if err != nil {
		return "", ErrProcess
	}
	baseline := strings.TrimSpace(string(out))
	if !generatortools.CommitID(baseline) {
		return "", ErrProcess
	}
	return baseline, nil
}
