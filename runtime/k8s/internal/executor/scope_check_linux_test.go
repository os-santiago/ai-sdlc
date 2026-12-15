package executor

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/generatortools"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// scopeBaseline is the original source of the scope check fixtures.
var scopeBaseline = map[string]string{
	".gitignore": "target/\n", "src/A.java": "class A {}\n", "src/B.java": "class B {}\n", "src/C.java": "class C {}\n",
	"docs/guide.md": "# Guide\n", "run.sh": "#!/bin/sh\n",
}

// scopePublication allows the sources and at most three changed files.
var scopePublication = Publication{Allow: []string{"src/**", "test/**"}, Deny: []string{"src/gen/**"}, MaxChangedFiles: 3, MaxChangedBytes: 4096, MaxFileBytes: 1024}

// newScopeFixture is a snapshot fixture of scopeBaseline (run.sh
// executable) with the run directory a generation holds, its first run's
// summary and prompt.
func newScopeFixture(t *testing.T, steps int) snapshotFixture {
	t.Helper()
	f := newScopeTree(t)
	if err := os.Mkdir(filepath.Join(f.parent, "run"), 0700); err != nil {
		t.Fatal(err)
	}
	f.writeState("run/summary.json", `{"tool_calls_total":`+strconv.Itoa(steps)+`}`)
	f.writeState("run/prompt.md", "original prompt\n")
	return f
}

func newScopeTree(t *testing.T) snapshotFixture {
	t.Helper()
	return newSnapshotFixture(t, scopeBaseline, "run.sh")
}

func (f snapshotFixture) writeState(name, body string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.parent, name), []byte(body), 0600); err != nil {
		f.t.Fatal(err)
	}
}

// scopeSource is scopeBaseline as the controller holds the original source.
func scopeSource() workspacebundle.Bundle {
	b := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: pruneSourceSHA}
	for name, body := range scopeBaseline {
		mode := uint32(0644)
		if name == "run.sh" {
			mode = 0755
		}
		b.Files = append(b.Files, workspacebundle.File{Path: name, Mode: mode, Data: []byte(body)})
	}
	slices.SortFunc(b.Files, func(x, y workspacebundle.File) int { return strings.Compare(x.Path, y.Path) })
	return b
}

// The scope check counts the workspace's changes exactly as verification
// and publication count the exported delta (issue #1296): the same changed
// paths and the same violations as publication's rules applied to
// candidate.Build of the source and the export after alignExport's prune,
// including ignored build output, a deleted file, a mode change, a binary
// file, an empty file, a denied path and a nested ignored directory.
func TestWorkspaceScopeChangesCountAsVerificationDoes(t *testing.T) {
	f := newScopeTree(t)
	f.write("src/A.java", "class A { int x; }\n")
	f.write("src/D.java", "class D {}\n")
	f.write("src/gen/G.java", "class G {}\n")
	f.write("docs/guide.md", "# Guide\nmore\n")
	f.write("src/Bin.java", "a\x00b")
	f.write("src/Empty.java", "")
	f.write("target/classes/A.class", "\xca\xfe")
	f.write("src/target/out.txt", "ignored\n")
	if err := os.Remove(filepath.Join(f.repo, "src/B.java")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(f.repo, "run.sh"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(f.repo, "src/C.java"), 0755); err != nil {
		t.Fatal(err)
	}
	changes, err := workspaceScopeChanges(f.ctx, f.parent)
	if err != nil {
		t.Fatal(err)
	}
	// The scope check writes nothing to the repository.
	if _, err := os.Lstat(filepath.Join(f.repo, "target/classes/A.class")); err != nil {
		t.Fatal("the check removed an ignored file", err)
	}
	if _, err := pruneIgnored(f.ctx, f.parent); err != nil {
		t.Fatal(err)
	}
	result, err := workspacebundle.Export(f.parent, pruneSourceSHA)
	if err != nil {
		t.Fatal(err)
	}
	d, err := candidate.Build(scopeSource(), result)
	if err != nil {
		t.Fatal(err)
	}
	exported := candidate.ScopeChanges(d)
	if got, want := changedPaths(changes), changedPaths(exported); !reflect.DeepEqual(got, want) {
		t.Fatal("changed paths", got, "verification counts", want)
	}
	for _, p := range []Publication{scopePublication, {Allow: []string{"**"}, MaxChangedFiles: 200, MaxChangedBytes: 1 << 20, MaxFileBytes: 4}} {
		got, want := p.project().Violations(changes), p.project().Violations(exported)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("violations\n%+v\nverification\n%+v", got, want)
		}
	}
	v := scopePublication.project().Violations(changes)
	if v.ChangedFiles != 9 || v.Reason() != project.OutOfPublicationScope || len(v.OutOfScope) != 7 {
		t.Fatalf("%+v", v)
	}
}

// A Git directory with info/attributes cannot be trusted to list every
// changed path: the check cannot tell.
func TestWorkspaceScopeChangesRefuseGitAttributes(t *testing.T) {
	f := newScopeTree(t)
	f.write("src/A.java", "class A { int x; }\n")
	if err := os.MkdirAll(filepath.Join(f.parent, "git", "info"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.parent, "git", "info", "attributes"), []byte("* filter=x\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := workspaceScopeChanges(f.ctx, f.parent); err == nil {
		t.Fatal("checked with planted attributes")
	}
}

// scopeRun is a fake SCC continuation: it records its arguments, applies
// edit to the workspace and writes its own summary.
type scopeRun struct {
	f     snapshotFixture
	calls [][]string
	edit  func()
	end   sccRun
}

func (r *scopeRun) run(args []string) sccRun {
	r.calls = append(r.calls, args)
	if r.edit != nil {
		r.edit()
	}
	r.f.writeState("run/summary.json", `{"tool_calls_total":4}`)
	return r.end
}

func scopeAssignment() Assignment {
	p := scopePublication
	return Assignment{Publication: &p, Tools: &generatortools.Spec{}}
}

func promptOf(t *testing.T, args []string) string {
	t.Helper()
	i := slices.Index(args, "--prompt-file")
	if i < 0 {
		t.Fatal(args)
	}
	raw, err := os.ReadFile(args[i+1])
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// A candidate outside the scope gets exactly one continuation, within the
// generation's remaining steps, with the original prompt and a note listing
// the exact violations; a candidate still outside afterwards is handed off
// as it is, without a second one (issue #1296).
func TestScopeCheckContinuesOnce(t *testing.T) {
	f := newScopeFixture(t, 10)
	f.write("src/A.java", "class A { int x; }\n")
	f.write("src/B.java", "class B { int y; }\n")
	f.write("src/C.java", "class C { int z; }\n")
	f.write("test/ATest.java", "class ATest {}\n")
	f.write("docs/guide.md", "# Guide\nmore\n")
	r := &scopeRun{f: f, edit: func() {
		// The continuation restores the out-of-scope file only.
		f.write("docs/guide.md", scopeBaseline["docs/guide.md"])
	}}
	p := buildCheckProfile()
	end, steps, runs := scopeCheck(f.ctx, f.ctx, f.parent, scopeAssignment(), p, f.parent+"/run/prompt.md", time.Now(), sccRun{label: "first"}, r.run)
	if len(r.calls) != 1 || steps != 10 || runs != 1 || end.err != nil || end.salvage {
		t.Fatal(len(r.calls), steps, runs, end)
	}
	args := r.calls[0]
	if i := slices.Index(args, "--max-steps"); i < 0 || args[i+1] != "21" {
		t.Fatal("steps", args)
	}
	prompt := promptOf(t, args)
	for _, want := range []string{"original prompt\n", "## Publication scope check (ai-sdlc)", "  - docs/guide.md (no allowed pattern matches it, or a denied pattern does)",
		"- 5 changed files, but at most 3 are allowed", "  - src/A.java\n", "  - test/ATest.java\n", "Keep the change that solves the task"} {
		if !strings.Contains(prompt, want) {
			t.Fatal(want, prompt)
		}
	}
	if !strings.HasPrefix(prompt, "original prompt\n") {
		t.Fatal("the original prompt does not lead")
	}
	if raw, err := os.ReadFile(f.parent + "/run/summary-scope.json"); err != nil || !strings.Contains(string(raw), "10") {
		t.Fatal("the first summary was not moved aside", err)
	}
	// Still four changed files: the candidate is handed off as it is.
	changes, err := workspaceScopeChanges(f.ctx, f.parent)
	if err != nil || scopePublication.project().Violations(changes).Reason() != project.DeltaTooLarge {
		t.Fatal(err)
	}
}

// A candidate inside the scope is left exactly as it was: no continuation,
// no file written, its summary in place and its end unchanged.
func TestScopeCheckLeavesAnInScopeCandidate(t *testing.T) {
	f := newScopeFixture(t, 10)
	f.write("src/A.java", "class A { int x; }\n")
	f.write("test/ATest.java", "class ATest {}\n")
	r := &scopeRun{f: f}
	before := f.files()
	first := sccRun{label: "first"}
	end, steps, runs := scopeCheck(f.ctx, f.ctx, f.parent, scopeAssignment(), buildCheckProfile(), f.parent+"/run/prompt.md", time.Now(), first, r.run)
	if len(r.calls) != 0 || !reflect.DeepEqual(end, first) || steps != 0 || runs != 0 {
		t.Fatal(len(r.calls), end, steps, runs)
	}
	entries, err := os.ReadDir(f.parent + "/run")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if strings.Join(names, ",") != "prompt.md,summary.json" {
		t.Fatal("run directory", names)
	}
	if !reflect.DeepEqual(f.files(), before) {
		t.Fatal("the workspace changed")
	}
}

// No continuation starts when the generation's budgets do not fit one, or
// when the first run's summary is unreadable.
func TestScopeCheckStaysWithinTheBudgets(t *testing.T) {
	for name, c := range map[string]struct {
		steps   int
		summary string
	}{
		"steps":      {32 - MinNudgeSteps, ""},
		"unreadable": {10, "not json"},
	} {
		f := newScopeFixture(t, c.steps)
		if c.summary != "" {
			f.writeState("run/summary.json", c.summary)
		}
		f.write("docs/guide.md", "# Guide\nmore\n")
		r := &scopeRun{f: f}
		first := sccRun{label: "first"}
		end, steps, runs := scopeCheck(f.ctx, f.ctx, f.parent, scopeAssignment(), buildCheckProfile(), f.parent+"/run/prompt.md", time.Now(), first, r.run)
		if len(r.calls) != 0 || !reflect.DeepEqual(end, first) || steps != 0 || runs != 0 {
			t.Fatal(name, len(r.calls), end)
		}
	}
}

// A continuation that fails on its own gets the finished candidate
// restored and the first run's end back; one that spends the call
// allocation ends there, its completed steps kept.
func TestScopeCheckContinuationEnds(t *testing.T) {
	failed := exec.Command("/bin/sh", "-c", "exit 1").Run()
	if failed == nil {
		t.Fatal("no exit error")
	}
	t.Run("failed", func(t *testing.T) {
		f := newScopeFixture(t, 10)
		f.write("docs/guide.md", "# Guide\nmore\n")
		finished := f.files()
		r := &scopeRun{f: f, end: sccRun{err: failed}, edit: func() { f.write("src/Half.java", "class") }}
		first := sccRun{label: "first"}
		end, steps, runs := scopeCheck(f.ctx, f.ctx, f.parent, scopeAssignment(), buildCheckProfile(), f.parent+"/run/prompt.md", time.Now(), first, r.run)
		if len(r.calls) != 1 || !reflect.DeepEqual(end, first) || steps != 10 || runs != 1 {
			t.Fatal(len(r.calls), end, steps, runs)
		}
		if !reflect.DeepEqual(f.files(), finished) {
			t.Fatal("the finished candidate was not restored")
		}
	})
	t.Run("call budget", func(t *testing.T) {
		f := newScopeFixture(t, 10)
		f.write("docs/guide.md", "# Guide\nmore\n")
		r := &scopeRun{f: f, end: sccRun{byCallBudget: true, err: failed}, edit: func() { f.write("docs/guide.md", scopeBaseline["docs/guide.md"]) }}
		end, _, runs := scopeCheck(f.ctx, f.ctx, f.parent, scopeAssignment(), buildCheckProfile(), f.parent+"/run/prompt.md", time.Now(), sccRun{}, r.run)
		if len(r.calls) != 1 || !end.byCallBudget || end.salvage || runs != 1 {
			t.Fatal(end)
		}
		if f.files()["docs/guide.md"] != scopeBaseline["docs/guide.md"] {
			t.Fatal("the continuation's steps were not kept")
		}
	})
}
