package publication

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// The expected object SHAs that resolve an ambiguous tree or commit write by
// lookup (issue #1013) must be Git's own object identities for exactly the
// request the journal recorded. The fixture builds them with real git:
//   - the base tree is the pinned source, written from an index;
//   - the created tree is GitHub's create-tree with base_tree: the base
//     tree with the request's entries overlaid (update-index), so the full
//     tree is computable from the journaled plan without the forge;
//   - the commit is commit-tree on that tree with the plan's message and
//     identity, and the claim's commit time as author and committer date.
func TestExpectedObjectSHAsMatchRealGitObjects(t *testing.T) {
	if _, e := exec.LookPath("git"); e != nil {
		t.Skip("git unavailable")
	}
	dir := t.TempDir()
	date := time.Date(2026, 12, 6, 13, 12, 7, 0, time.UTC)
	identity := project.DefaultCommitIdentity
	env := []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "HOME=" + dir, "TZ=America/Santiago",
		"GIT_AUTHOR_NAME=" + identity.Name, "GIT_AUTHOR_EMAIL=" + identity.Email,
		"GIT_COMMITTER_NAME=" + identity.Name, "GIT_COMMITTER_EMAIL=" + identity.Email,
		"GIT_AUTHOR_DATE=" + date.Format(time.RFC3339), "GIT_COMMITTER_DATE=" + date.Format(time.RFC3339)}
	run := func(stdin string, args ...string) string {
		cmd := exec.Command("git", append([]string{"-c", "commit.gpgsign=false", "-c", "core.autocrlf=false", "-C", dir}, args...)...)
		// Inherited Git variables (GIT_INDEX_FILE, GIT_DIR, ...) would point
		// git at another repository's index; only the fixture's apply.
		inherited := slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "GIT_") })
		cmd.Env = append(inherited, env...)
		cmd.Stdin = strings.NewReader(stdin)
		out, e := cmd.Output()
		if e != nil {
			t.Fatal("git", args[0], e)
		}
		return strings.TrimSpace(string(out))
	}
	stage := func(mode, path string, data []byte) {
		blob := run(string(data), "hash-object", "-w", "--stdin")
		run("", "update-index", "--add", "--cacheinfo", mode+","+blob+","+path)
	}
	run("", "init", "-q")

	// Nested directories, an executable, and names that sort differently as
	// a file ("a.txt") and as a directory ("a/", "a-b"), as Git orders them.
	_, c, _, _ := fixture(t)
	source := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: c.SourceSHA, Files: []workspacebundle.File{
		{Path: "README.md", Mode: 0644, Data: []byte("fixture source\n")},
		{Path: "a.txt", Mode: 0644, Data: []byte("file before the directory\n")},
		{Path: "a/b/c.txt", Mode: 0644, Data: []byte("nested\n")},
		{Path: "a-b", Mode: 0644, Data: []byte("dash\n")},
		{Path: "scripts/run.sh", Mode: 0755, Data: []byte("#!/bin/sh\nexit 0\n")},
		{Path: verification.LocaleSource, Mode: 0644, Data: []byte("old source\n")},
		{Path: verification.LocaleExistingTest, Mode: 0644, Data: []byte("existing test\n")},
	}}
	for _, f := range source.Files {
		mode := "100644"
		if f.Mode == 0755 {
			mode = "100755"
		}
		stage(mode, f.Path, f.Data)
	}
	base := run("", "write-tree")
	parent := run("parent\n", "commit-tree", base)

	result := source
	result.Files = append([]workspacebundle.File(nil), source.Files...)
	result.Files[5].Data = []byte("new source\n")
	result.Files = append(result.Files, workspacebundle.File{Path: verification.LocaleNewTest, Mode: 0644, Data: []byte("new test\n")})
	d, err := candidate.Build(source, result)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := candidate.Encode(d)
	if err != nil {
		t.Fatal(err)
	}
	c.DeltaSHA256, c.CandidateTreeSHA256 = workspacebundle.Digest(raw), d.CandidateTreeSHA256
	plan, err := PrepareTree(c, "", source, raw)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Request.BaseTree != base {
		t.Fatalf("planned base tree %s, git %s", plan.Request.BaseTree, base)
	}
	// create-tree with base_tree: the base tree with the request's entries.
	for _, entry := range plan.Request.Tree {
		stage(entry.Mode, entry.Path, []byte(entry.Content))
	}
	created := run("", "write-tree")
	tree, err := ExpectTree(plan, parent)
	if err != nil || plan.ExpectedTreeSHA != created || tree.SHA != created {
		t.Fatalf("expected tree %s (plan %s), git %s: %v", tree.SHA, plan.ExpectedTreeSHA, created, err)
	}

	commit, err := ExpectCommit(plan, parent, date)
	if err != nil {
		t.Fatal(err)
	}
	body := commitBody(plan.CommitMessage, plan.ExpectedTreeSHA, parent, plan.CommitIdentity, date)
	if got := run(body.Message, "commit-tree", created, "-p", parent, "-F", "-"); got != commit.SHA {
		t.Fatalf("expected commit %s, git %s", commit.SHA, got)
	}
	// The SHA is fixed by the journaled request alone: the same date in
	// another zone is the same commit, and a different second is not.
	if again, _ := ExpectCommit(plan, parent, date.In(time.FixedZone("x", -3*3600))); again.SHA != commit.SHA || again.RequestDigest != commit.RequestDigest {
		t.Fatal("the expected commit depends on the date's zone")
	}
	if later, _ := ExpectCommit(plan, parent, date.Add(time.Second)); later.SHA == commit.SHA || later.RequestDigest == commit.RequestDigest {
		t.Fatal("the commit date is not bound into the expected commit")
	}
	if _, err := ExpectCommit(plan, parent, date.Add(time.Millisecond)); err == nil {
		t.Fatal("a sub-second commit date was accepted")
	}
}
