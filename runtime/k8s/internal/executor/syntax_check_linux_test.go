package executor

import (
	"bytes"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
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
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/syntaxgate"
)

// completeGateway and truncatedGateway replay issue #1831: the candidate
// left src/context_peer/gateway.py with a logging call cut inside its
// string literal (context-peer#48), and pytest failed at collection in both
// candidate repetitions.
const completeGateway = "import logging\n\nlog = logging.getLogger(__name__)\n\n\ndef serve(host, port, hub):\n" +
	"    log.info(\"gateway listening on https://%s:%d (hub %s)\", host, port, hub)\n    return host\n"

const truncatedGateway = "import logging\n\nlog = logging.getLogger(__name__)\n\n\ndef serve(host, port, hub):\n" +
	"    log.info(\"gateway listening on https://%s:%d (hub %s)\", host, port, hub)\n" +
	"    log.info(\"gateway listening on https://%s:%d (hub\n    return host\n"

// fixedGateway is the generator's repair: it changes the file and parses.
const fixedGateway = "import logging\n\nlog = logging.getLogger(__name__)\n\n\ndef serve(host, port, hub):\n" +
	"    log.info(\"gateway listening on https://%s:%d (hub %s)\", host, port, hub)\n" +
	"    log.info(\"gateway ready on https://%s:%d (hub %s)\", host, port, hub)\n    return host\n"

var syntaxBaseline = map[string]string{
	"src/context_peer/gateway.py": completeGateway,
	"cmd/main.go":                 "package main\n\nfunc main() {}\n",
	"config/app.json":             "{\"a\": 1}\n",
	"legacy/broken.json":          "{\n",
	"deploy/app.yaml":             "a: 1\n",
	"README.md":                   "# x\n",
}

// withPython points the gate at the local python3 (the worker image's
// /usr/bin/python3 in production) and captures the gate's log line.
func withPython(t *testing.T) *bytes.Buffer {
	t.Helper()
	path, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal("python3 required for the syntax gate tests")
	}
	savedPython, savedLog := pythonInterpreter, syntaxLog
	var log bytes.Buffer
	pythonInterpreter, syntaxLog = path, &log
	t.Cleanup(func() { pythonInterpreter, syntaxLog = savedPython, savedLog })
	return &log
}

func newSyntaxFixture(t *testing.T, steps int) snapshotFixture {
	t.Helper()
	f := newSnapshotFixture(t, syntaxBaseline)
	if err := os.Mkdir(filepath.Join(f.parent, "run"), 0700); err != nil {
		t.Fatal(err)
	}
	f.writeState("run/summary.json", `{"tool_calls_total":`+strconv.Itoa(steps)+`}`)
	f.writeState("run/prompt.md", "original prompt\n")
	return f
}

// The replay of issue #1831 is a finding with the file and line; its twin,
// a changed file that parses, passes.
func TestWorkspaceSyntaxRefusesTheTruncatedStringReplay(t *testing.T) {
	withPython(t)
	f := newSyntaxFixture(t, 10)
	f.write("src/context_peer/gateway.py", truncatedGateway)
	r, err := workspaceSyntax(f.ctx, f.parent, f.baseline)
	if err != nil || len(r.Findings) != 1 {
		t.Fatal(r, err)
	}
	if got := r.Findings[0]; got.Path != "src/context_peer/gateway.py" || got.Line != 8 || got.Language != syntaxgate.Python || !strings.Contains(got.Message, "unterminated string literal") {
		t.Fatal(got)
	}
	f.write("src/context_peer/gateway.py", fixedGateway)
	if r, err = workspaceSyntax(f.ctx, f.parent, f.baseline); err != nil || r.Refused() || r.Checked != 1 {
		t.Fatal(r, err)
	}
	// The check writes nothing to the repository and leaves no index.
	if _, err := os.Lstat(filepath.Join(f.parent, "tmp", "ai-sdlc-syntax-index")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("index left behind", err)
	}
}

// Every language: a negative twin per changed file, a base that already
// failed is skipped, a deleted file has nothing to parse, a link is skipped
// with its reason, and an unsupported file is skipped with its reason.
func TestWorkspaceSyntaxListsAsTheExportAndRecordsSkips(t *testing.T) {
	withPython(t)
	f := newSyntaxFixture(t, 10)
	f.write("cmd/main.go", "package main\n\nfunc main() { \"x }\n")
	f.write("config/app.json", "{\"a\": 1,}\n")
	f.write("deploy/app.yaml", "a: [1\n")
	f.write("legacy/broken.json", "{\n  \n")
	f.write("README.md", "# y\n")
	f.write("new/ok.py", "x = 1\n")
	if err := os.Symlink("cmd/main.go", filepath.Join(f.repo, "link.go")); err != nil {
		t.Fatal(err)
	}
	r, err := workspaceSyntax(f.ctx, f.parent, f.baseline)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, x := range r.Findings {
		found = append(found, x.Path+":"+x.Language)
	}
	if strings.Join(found, ",") != "cmd/main.go:go,config/app.json:json,deploy/app.yaml:yaml" {
		t.Fatal(found)
	}
	want := []syntaxgate.Skipped{{Path: "README.md", Reason: syntaxgate.SkipUnsupported}, {Path: "legacy/broken.json", Reason: syntaxgate.SkipBaseUnparseable}, {Path: "link.go", Reason: syntaxgate.SkipNotRegular}}
	if !reflect.DeepEqual(r.Skipped, want) {
		t.Fatal(r.Skipped)
	}
	// Positive twins: the same files parsing, and a deleted file.
	f.write("cmd/main.go", "package main\n\nfunc main() { _ = \"x\" }\n")
	f.write("config/app.json", "{\"a\": 2}\n")
	f.write("deploy/app.yaml", "a: [1]\n")
	if err := os.Remove(filepath.Join(f.repo, "src/context_peer/gateway.py")); err != nil {
		t.Fatal(err)
	}
	if r, err = workspaceSyntax(f.ctx, f.parent, f.baseline); err != nil || r.Refused() {
		t.Fatal(r, err)
	}
}

// A gate that cannot tell leaves the generation as it was: a Git directory
// with info/attributes refuses the listing, and a missing interpreter skips
// the Python files with their reason. Neither is a pass that hides a
// finding it could read: the Go file is still refused without Python.
func TestSyntaxGateThatCannotTellKeepsTheExit(t *testing.T) {
	log := withPython(t)
	f := newSyntaxFixture(t, 10)
	f.write("src/context_peer/gateway.py", truncatedGateway)
	pythonInterpreter = "/nonexistent/python3"
	if code, finding := syntaxGateExit(f.ctx, f.parent, 0, f.baseline); code != 0 || finding != nil {
		t.Fatal(code, finding)
	}
	if !strings.Contains(log.String(), "stage=final outcome=passed") || !strings.Contains(log.String(), "skipReasons=interpreter-unavailable=1") ||
		!strings.Contains(log.String(), "skippedFiles=src/context_peer/gateway.py=interpreter-unavailable") {
		t.Fatal(log.String())
	}
	f.write("cmd/main.go", "package main\nfunc main() {\n")
	if code, finding := syntaxGateExit(f.ctx, f.parent, 0, f.baseline); code != SyntaxInvalidExitCode || finding == nil || finding.Path != "cmd/main.go" {
		t.Fatal(code, finding)
	}
	f.write("cmd/main.go", syntaxBaseline["cmd/main.go"])
	if err := os.MkdirAll(filepath.Join(f.parent, "git", "info"), 0700); err != nil {
		t.Fatal(err)
	}
	f.writeState("git/info/attributes", "* -text\n")
	log.Reset()
	if code, finding := syntaxGateExit(f.ctx, f.parent, 0, f.baseline); code != 0 || finding != nil || !strings.Contains(log.String(), "outcome=unavailable") {
		t.Fatal(code, finding, log.String())
	}
}

// The final gate decides every exit the controller would export (a clean
// exit, the budget, livelock, unbuilt-final-edit and model-failure codes)
// and no other; a candidate that parses keeps its code.
func TestSyntaxGateExitDecidesEveryExportedExitOnly(t *testing.T) {
	log := withPython(t)
	f := newSyntaxFixture(t, 10)
	f.write("src/context_peer/gateway.py", truncatedGateway)
	exported := []int{0, candidate.StepBudgetExitCode, candidate.TimeBudgetExitCode, candidate.LivelockExitCode, candidate.UnbuiltFinalEditExitCode, ModelFailureExitCode}
	// A launcher budget keeps its cause (issue #1865): 26 exits 30 and 25
	// exits 31; every other exported exit is 29.
	want := map[int]int{candidate.TimeBudgetExitCode: candidate.TimeBudgetSyntaxExitCode, candidate.StepBudgetExitCode: candidate.StepBudgetSyntaxExitCode}
	for _, code := range exported {
		refused, ok := want[code]
		if !ok {
			refused = SyntaxInvalidExitCode
		}
		got, finding := syntaxGateExit(f.ctx, f.parent, code, f.baseline)
		if got != refused || finding == nil || finding.Path != "src/context_peer/gateway.py" || finding.Line != 8 {
			t.Fatal(code, got, finding)
		}
		if candidate.ExportedExitCode(int32(got)) || exportedLauncherExit(got) || candidate.GenerationEnded(int32(got)) != "" {
			t.Fatal("a refused candidate's exit is exported", code, got)
		}
	}
	if !strings.Contains(log.String(), "stage=final outcome=refused checked=1 findings=1 skipped=0 first=src/context_peer/gateway.py:8") {
		t.Fatal(log.String())
	}
	log.Reset()
	for _, code := range []int{1, 124, candidate.NoChangeExitCode, 20, 21} {
		if got, finding := syntaxGateExit(f.ctx, f.parent, code, f.baseline); got != code || finding != nil {
			t.Fatal(code, got)
		}
	}
	if log.Len() != 0 {
		t.Fatal("the gate ran on an exit that is not exported", log.String())
	}
	// Positive twin.
	f.write("src/context_peer/gateway.py", fixedGateway)
	for _, code := range exported {
		if got, finding := syntaxGateExit(f.ctx, f.parent, code, f.baseline); got != code || finding != nil {
			t.Fatal(code, got, finding)
		}
	}
	// The code is never exported, captured or verified.
	if candidate.ExportedExitCode(SyntaxInvalidExitCode) || exportedLauncherExit(SyntaxInvalidExitCode) || candidate.GenerationEnded(SyntaxInvalidExitCode) != "" {
		t.Fatal("exit 29 is exported")
	}
}

// A clean exit with an unparseable changed file continues with the note
// naming the file, line and message, within the generation's steps; a
// continuation that repairs it ends the loop, and the final gate passes.
func TestSyntaxCheckFeedsTheFindingBackAndStopsWhenItParses(t *testing.T) {
	withPython(t)
	f := newSyntaxFixture(t, 10)
	f.write("src/context_peer/gateway.py", truncatedGateway)
	r := &scopeRun{f: f, edit: func() { f.write("src/context_peer/gateway.py", fixedGateway) }}
	first := sccRun{label: "first"}
	end := syntaxCheck(f.ctx, f.ctx, f.parent, Assignment{}, buildCheckProfile(), f.parent+"/run/prompt.md", time.Now(), first, r.run, f.baseline)
	if len(r.calls) != 1 || end.err != nil || end.salvage || end.unbuilt {
		t.Fatal(len(r.calls), end)
	}
	args := r.calls[0]
	if i := slices.Index(args, "--max-steps"); i < 0 || args[i+1] != "21" {
		t.Fatal("steps", args)
	}
	prompt := promptOf(t, args)
	if !strings.HasPrefix(prompt, "original prompt\n") {
		t.Fatal("the original prompt does not lead")
	}
	for _, want := range []string{"## Syntax check (ai-sdlc)", "  - src/context_peer/gateway.py:8 (python): unterminated string literal", "Do not delete the file"} {
		if !strings.Contains(prompt, want) {
			t.Fatal(want, prompt)
		}
	}
	if raw, err := os.ReadFile(f.parent + "/run/summary-syntax-0.json"); err != nil || !strings.Contains(string(raw), "10") {
		t.Fatal("the first summary was not moved aside", err)
	}
	if code, finding := syntaxGateExit(f.ctx, f.parent, 0, f.baseline); code != 0 || finding != nil {
		t.Fatal(code, finding)
	}
}

// A generator that does not repair the file gets at most MaxSyntaxNudges
// continuations, each counting every earlier run's steps, and the final
// gate then refuses the candidate (29) with its location.
func TestSyntaxCheckIsBoundedAndTheFinalGateRefuses(t *testing.T) {
	withPython(t)
	f := newSyntaxFixture(t, 10)
	f.write("src/context_peer/gateway.py", truncatedGateway)
	r := &scopeRun{f: f, edit: func() { f.write("README.md", "# touched\n") }}
	end := syntaxCheck(f.ctx, f.ctx, f.parent, Assignment{}, buildCheckProfile(), f.parent+"/run/prompt.md", time.Now(), sccRun{label: "first"}, r.run, f.baseline)
	if len(r.calls) != MaxSyntaxNudges || end.err != nil {
		t.Fatal(len(r.calls), end)
	}
	// The second continuation counts both earlier runs: 32 - (10 + 4) - 2.
	if i := slices.Index(r.calls[1], "--max-steps"); i < 0 || r.calls[1][i+1] != "16" {
		t.Fatal("steps", r.calls[1])
	}
	code, finding := syntaxGateExit(f.ctx, f.parent, 0, f.baseline)
	if code != SyntaxInvalidExitCode || finding == nil || finding.Path != "src/context_peer/gateway.py" || finding.Line != 8 {
		t.Fatal(code, finding)
	}
}

// No continuation starts when the budgets do not fit one, when a summary is
// unreadable, or for a candidate that parses; nothing is written then.
func TestSyntaxCheckStaysWithinTheBudgets(t *testing.T) {
	withPython(t)
	for name, c := range map[string]struct {
		steps   int
		summary string
		content string
	}{
		"steps":      {32 - MinNudgeSteps, "", truncatedGateway},
		"unreadable": {10, "not json", truncatedGateway},
		"parses":     {10, "", fixedGateway},
	} {
		f := newSyntaxFixture(t, c.steps)
		if c.summary != "" {
			f.writeState("run/summary.json", c.summary)
		}
		f.write("src/context_peer/gateway.py", c.content)
		r := &scopeRun{f: f}
		first := sccRun{label: "first"}
		before := f.files()
		end := syntaxCheck(f.ctx, f.ctx, f.parent, Assignment{}, buildCheckProfile(), f.parent+"/run/prompt.md", time.Now(), first, r.run, f.baseline)
		if len(r.calls) != 0 || !reflect.DeepEqual(end, first) || !reflect.DeepEqual(f.files(), before) {
			t.Fatal(name, len(r.calls), end)
		}
		entries, _ := os.ReadDir(f.parent + "/run")
		if len(entries) != 2 {
			t.Fatal(name, "run directory", entries)
		}
	}
}

// A profile without generator tools gets the same bounded repair (issue
// #1831 audit P2-1): its slip would otherwise be a terminal syntax stop. The
// note asks for no build_test run, and the budgets still bound it.
func TestSyntaxCheckContinuesWithoutTools(t *testing.T) {
	withPython(t)
	f := newSyntaxFixture(t, 10)
	f.write("src/context_peer/gateway.py", truncatedGateway)
	p := buildCheckProfile()
	p.Tools = nil
	r := &scopeRun{f: f, edit: func() { f.write("src/context_peer/gateway.py", fixedGateway) }}
	end := syntaxCheck(f.ctx, f.ctx, f.parent, Assignment{}, p, f.parent+"/run/prompt.md", time.Now(), sccRun{label: "first"}, r.run, f.baseline)
	if len(r.calls) != 1 || end.err != nil || end.salvage {
		t.Fatal("did not continue without tools", len(r.calls), end)
	}
	if i := slices.Index(r.calls[0], "--max-steps"); i < 0 || r.calls[0][i+1] != "21" {
		t.Fatal("steps", r.calls[0])
	}
	if prompt := promptOf(t, r.calls[0]); strings.Contains(prompt, "build_test") || !strings.Contains(prompt, "src/context_peer/gateway.py:8 (python)") {
		t.Fatal(prompt)
	}
	// Bounded: an unrepaired file gets MaxSyntaxNudges continuations.
	g := newSyntaxFixture(t, 10)
	g.write("src/context_peer/gateway.py", truncatedGateway)
	spent := &scopeRun{f: g}
	syntaxCheck(g.ctx, g.ctx, g.parent, Assignment{}, p, g.parent+"/run/prompt.md", time.Now(), sccRun{}, spent.run, g.baseline)
	if len(spent.calls) != MaxSyntaxNudges {
		t.Fatal(len(spent.calls))
	}
	// And within the steps and time.
	h := newSyntaxFixture(t, 32-MinNudgeSteps)
	h.write("src/context_peer/gateway.py", truncatedGateway)
	none := &scopeRun{f: h}
	if syntaxCheck(h.ctx, h.ctx, h.parent, Assignment{}, p, h.parent+"/run/prompt.md", time.Now(), sccRun{}, none.run, h.baseline); len(none.calls) != 0 {
		t.Fatal("continued past the steps")
	}
	if syntaxCheck(h.ctx, h.ctx, h.parent, Assignment{}, p, h.parent+"/run/prompt.md", time.Now().Add(-time.Duration(SCCSeconds(p))*time.Second), sccRun{}, none.run, h.baseline); len(none.calls) != 0 {
		t.Fatal("continued past the time")
	}
}

func TestSyntaxNudgeBudgets(t *testing.T) {
	if MaxSyntaxNudges != 2 {
		t.Fatal("MaxSyntaxNudges", MaxSyntaxNudges)
	}
	p := buildCheckProfile()
	plan, ok := syntaxNudge(p, true, 1, 10, 100*time.Second)
	if !ok || plan.Steps != 32-10-1 || plan.Seconds != SCCSeconds(p)-100 {
		t.Fatal(plan, ok)
	}
	if _, ok := syntaxNudge(p, true, 2, 32-2-MinNudgeSteps+1, 0); ok {
		t.Fatal("fewer than MinNudgeSteps")
	}
	if _, ok := syntaxNudge(p, true, 2, 32-2-MinNudgeSteps, 0); !ok {
		t.Fatal("exactly MinNudgeSteps")
	}
	if _, ok := syntaxNudge(p, true, 0, 0, 0); ok {
		t.Fatal("no earlier run")
	}
	if _, ok := syntaxNudge(p, true, 1, -1, 0); ok {
		t.Fatal("negative steps")
	}
	// Time: one model call window, plus one tool window with tools.
	room := time.Duration(SCCSeconds(p))*time.Second - p.CallWindow() - 240*time.Second
	if _, ok := syntaxNudge(p, true, 1, 0, room); !ok {
		t.Fatal("exact room with tools")
	}
	if _, ok := syntaxNudge(p, true, 1, 0, room+time.Second); ok {
		t.Fatal("past the room with tools")
	}
	// Tools the generation does not offer (ToolsEnabled false: the
	// manifest declares none) reserve no tool window (PR #1833 review).
	if _, ok := syntaxNudge(p, false, 1, 0, room+time.Second); !ok {
		t.Fatal("tools not enabled for the generation reserved a tool window")
	}
	p.Tools = nil
	if _, ok := syntaxNudge(p, true, 1, 0, room+time.Second); !ok {
		t.Fatal("without tools no tool window is reserved")
	}
	if _, ok := syntaxNudge(p, true, 1, 0, time.Duration(SCCSeconds(p))*time.Second-p.CallWindow()+time.Second); ok {
		t.Fatal("past the call window")
	}
}

// The gate lists what the export holds, in both modes (issue #1831 audits
// P2-2 and P2-A): the listing follows the ignore rules, and alignExport
// removes every ignored new file before the final gate with or without
// tools. An ignored vendored file (Python 2 in a virtualenv) is never a
// finding or a nudge; an ignored broken file is not exported either.
func TestSyntaxGateListingIsTheExportInEveryMode(t *testing.T) {
	withPython(t)
	for _, tools := range []bool{false, true} {
		f := newSyntaxFixture(t, 10)
		f.write(".gitignore", ".venv/\ngen/\n")
		f.write(".venv/lib/python3/site-packages/six/py2.py", "print \"python 2\"\n")
		f.write("gen/broken.py", "def f(:\n")
		r, err := workspaceSyntax(f.ctx, f.parent, f.baseline)
		if err != nil || r.Refused() {
			t.Fatal(tools, r, err)
		}
		p, a := buildCheckProfile(), Assignment{Tools: &generatortools.Spec{}}
		if !tools {
			p.Tools, a = nil, Assignment{}
		}
		run := &scopeRun{f: f}
		syntaxCheck(f.ctx, f.ctx, f.parent, a, p, f.parent+"/run/prompt.md", time.Now(), sccRun{}, run.run, f.baseline)
		if len(run.calls) != 0 {
			t.Fatal(tools, "a continuation nudged on an ignored file")
		}
		if code := alignExport(f.ctx, f.parent, 0, f.baseline); code != 0 {
			t.Fatal(tools, "align", code)
		}
		for _, path := range []string{".venv/lib/python3/site-packages/six/py2.py", "gen/broken.py"} {
			if _, err := os.Lstat(filepath.Join(f.repo, path)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal(tools, "an ignored file stays in the export", path, err)
			}
		}
		if code, finding := syntaxGateExit(f.ctx, f.parent, 0, f.baseline); code != 0 || finding != nil {
			t.Fatal(tools, code, finding)
		}
	}
}

// Run aligns the export in every mode before the final gate (P2-A).
func TestRunAlignsTheExportForTheSyntaxGateWithOrWithoutTools(t *testing.T) {
	raw, err := os.ReadFile("launch_linux.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "\tif p.Version == ProfileVersion {\n\t\tcode = alignExport(ctx, WorkspaceDirectory, code, baseline)\n\t}") {
		t.Fatal("alignExport is not run in every mode")
	}
}

// A read that does not fit the budget skips the remaining files as
// over-limit, changed tracked files first, and never makes the whole gate
// unable to tell (P2-A): a truncated tracked file is still refused. Only
// the files the gate parses are read: a large changed README is skipped as
// unsupported-language, not over-limit, and costs no budget (LOW-2).
func TestSyntaxGateReadBudgetSkipsTheRestAndReadsOnlyParseableFiles(t *testing.T) {
	withPython(t)
	saved := syntaxReadLimit
	t.Cleanup(func() { syntaxReadLimit = saved })
	syntaxReadLimit = 4096
	f := newSyntaxFixture(t, 10)
	// A truncated tracked file of about 1.2 KB: read first, it fits; read
	// after the new files, it would not.
	f.write("config/app.json", "{\"a\": \""+strings.Repeat("a", 1200))
	f.write("README.md", strings.Repeat("r", 5000))
	big := "{\"x\": \"" + strings.Repeat("x", 1500) + "\"}\n"
	for _, name := range []string{"a1.json", "a2.json", "a3.json", "a4.json"} {
		f.write("new/"+name, big)
	}
	r, err := workspaceSyntax(f.ctx, f.parent, f.baseline)
	if err != nil {
		t.Fatal("the gate could not tell", err)
	}
	if len(r.Findings) != 1 || r.Findings[0].Path != "config/app.json" {
		t.Fatal("the truncated tracked file passed", r)
	}
	reasons := map[string]string{}
	for _, s := range r.Skipped {
		reasons[s.Path] = s.Reason
	}
	if reasons["README.md"] != syntaxgate.SkipUnsupported {
		t.Fatal("README", reasons)
	}
	// 4096 bytes hold the tracked file and one new one; the rest are
	// skipped as over-limit, in path order.
	if reasons["new/a1.json"] != "" || reasons["new/a2.json"] != syntaxgate.SkipOverLimit || reasons["new/a3.json"] != syntaxgate.SkipOverLimit || reasons["new/a4.json"] != syntaxgate.SkipOverLimit || r.Checked != 2 {
		t.Fatal("over-limit", reasons, r.Checked)
	}
	// Ignored caches (a type checker's) are not listed at all.
	g := newSyntaxFixture(t, 10)
	g.write(".gitignore", ".mypy_cache/\n")
	for _, name := range []string{"a.json", "b.json", "c.json"} {
		g.write(".mypy_cache/3.12/"+name, big+big+big)
	}
	g.write("config/app.json", "{\"a\": ")
	if r, err := workspaceSyntax(g.ctx, g.parent, g.baseline); err != nil || len(r.Findings) != 1 || r.Checked != 1 {
		t.Fatal("ignored cache", r, err)
	}
}

// A base that is not a regular file has no base to decide against (issue
// #1831 audit LOW-2): a link replaced by a broken file is a finding, never
// a false base-unparseable skip or a gate that cannot tell.
func TestSyntaxGateBaseOfALinkIsNoBase(t *testing.T) {
	withPython(t)
	// The link's target name is not Python: read as a base, it would make
	// the file a false base-unparseable skip.
	f := newSnapshotFixture(t, map[string]string{"t(": "x = 1\n"})
	if err := os.Symlink("t(", filepath.Join(f.repo, "mod.py")); err != nil {
		t.Fatal(err)
	}
	// Re-baseline with the link in the tree.
	baseline, err := InitializeBaseline(f.ctx, f.parent, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.repo, "mod.py")); err != nil {
		t.Fatal(err)
	}
	f.write("mod.py", "def f(:\n")
	r, err := workspaceSyntax(f.ctx, f.parent, baseline)
	if err != nil || len(r.Findings) != 1 || r.Findings[0].Path != "mod.py" {
		t.Fatal(r, err)
	}
}

// A continuation the controller's stop ended is not salvaged and leaves the
// workspace as it is; the loop ends there.
func TestSyntaxContinuationStoppedOnRequestIsNotSalvaged(t *testing.T) {
	withPython(t)
	failed := exec.Command("/bin/sh", "-c", "exit 1").Run()
	f := newSyntaxFixture(t, 10)
	f.write("src/context_peer/gateway.py", truncatedGateway)
	r := &scopeRun{f: f, end: sccRun{err: failed, byStop: true}, edit: func() { f.write("src/Half.py", "def") }}
	end := syntaxCheck(f.ctx, f.ctx, f.parent, Assignment{}, buildCheckProfile(), f.parent+"/run/prompt.md", time.Now(), sccRun{label: "first"}, r.run, f.baseline)
	if len(r.calls) != 1 || end.salvage || end.err == nil {
		t.Fatal(len(r.calls), end)
	}
	if _, err := os.Lstat(filepath.Join(f.repo, "src/Half.py")); err != nil {
		t.Fatal("a stopped continuation was restored", err)
	}
	// A salvaged continuation ends the loop too: one call, never a second.
	g := newSyntaxFixture(t, 10)
	g.write("src/context_peer/gateway.py", truncatedGateway)
	salvaged := &scopeRun{f: g, end: sccRun{err: failed}}
	if end := syntaxCheck(g.ctx, g.ctx, g.parent, Assignment{}, buildCheckProfile(), g.parent+"/run/prompt.md", time.Now(), sccRun{}, salvaged.run, g.baseline); len(salvaged.calls) != 1 || !end.salvage {
		t.Fatal(len(salvaged.calls), end)
	}
}

// The log line names the first finding only when its path is clean.
func TestSyntaxLogLineOmitsAnUncleanFirstPath(t *testing.T) {
	r := syntaxgate.Report{Checked: 1, Findings: []syntaxgate.Finding{{Path: "bad path.py", Line: 2}}}
	if line := syntaxLogLine("final", r, nil); strings.Contains(line, "first=") || strings.Contains(line, "bad path") {
		t.Fatal(line)
	}
	r.Findings[0].Path = "ok.py"
	if line := syntaxLogLine("final", r, nil); !strings.Contains(line, " first=ok.py:2") {
		t.Fatal(line)
	}
}

// A continuation that fails on its own gets the finished candidate restored
// and is salvaged, as the build check's; a call-budget end is returned as is.
func TestSyntaxCheckContinuationEnds(t *testing.T) {
	withPython(t)
	failed := exec.Command("/bin/sh", "-c", "exit 1").Run()
	if failed == nil {
		t.Fatal("no exit error")
	}
	f := newSyntaxFixture(t, 10)
	f.write("src/context_peer/gateway.py", truncatedGateway)
	finished := f.files()
	r := &scopeRun{f: f, end: sccRun{err: failed}, edit: func() { f.write("src/Half.py", "def") }}
	end := syntaxCheck(f.ctx, f.ctx, f.parent, Assignment{}, buildCheckProfile(), f.parent+"/run/prompt.md", time.Now(), sccRun{label: "first"}, r.run, f.baseline)
	if len(r.calls) != 1 || !end.salvage || end.err == nil {
		t.Fatal(len(r.calls), end)
	}
	if !reflect.DeepEqual(f.files(), finished) {
		t.Fatal("the finished candidate was not restored")
	}
	// The salvaged candidate still does not parse: the final gate refuses
	// the exit 28 it would have been.
	if code := launcherExit(Assignment{}, buildCheckProfile(), end, false, time.Second, time.Second); code != UnbuiltFinalEditExitCode {
		t.Fatal("exit", code)
	}
	if code, _ := syntaxGateExit(f.ctx, f.parent, UnbuiltFinalEditExitCode, f.baseline); code != SyntaxInvalidExitCode {
		t.Fatal("final", code)
	}
	g := newSyntaxFixture(t, 10)
	g.write("src/context_peer/gateway.py", truncatedGateway)
	spent := &scopeRun{f: g, end: sccRun{byCallBudget: true}}
	if end := syntaxCheck(g.ctx, g.ctx, g.parent, Assignment{}, buildCheckProfile(), g.parent+"/run/prompt.md", time.Now(), sccRun{}, spent.run, g.baseline); len(spent.calls) != 1 || !end.byCallBudget {
		t.Fatal(end)
	}
}

// A clean continuation that left an edit no build_test run covered keeps
// the unbuilt-final-edit label.
func TestSyntaxContinuationKeepsTheUnbuiltLabel(t *testing.T) {
	withPython(t)
	f := newSyntaxFixture(t, 10)
	f.write("src/context_peer/gateway.py", truncatedGateway)
	r := &scopeRun{f: f, edit: func() { f.write("src/context_peer/gateway.py", fixedGateway) }}
	a := Assignment{Tools: &generatortools.Spec{Tools: []generatortools.Tool{{Name: "build_test", Kind: "maven-build-test", Targets: []string{"src"}}}}}
	end := syntaxCheck(f.ctx, f.ctx, f.parent, a, buildCheckProfile(), f.parent+"/run/prompt.md", time.Now(), sccRun{}, r.run, f.baseline)
	if len(r.calls) != 1 || !end.unbuilt {
		t.Fatal(len(r.calls), end)
	}
}

func TestSyntaxCheckNoteIsBoundedAndSanitized(t *testing.T) {
	var findings []syntaxgate.Finding
	findings = append(findings, syntaxgate.Finding{Path: "bad path.py", Language: "python", Line: 1, Message: "m"})
	for i := 0; i < 12; i++ {
		findings = append(findings, syntaxgate.Finding{Path: "f" + strconv.Itoa(i) + ".py", Language: "python", Line: i, Message: "line\nbreak\x1b"})
	}
	findings = append([]syntaxgate.Finding{{Path: strings.Repeat("a", 513) + ".py", Language: "python", Line: 1, Message: "m"}}, findings...)
	note := SyntaxCheckNote(findings, true)
	// An unclean path is listed escaped (LOW-3), a path over 512 bytes is
	// counted, and the control byte never reaches the prompt.
	if !strings.Contains(note, "  - \"bad path.py\":1 (python): m\n") || strings.Contains(note, strings.Repeat("a", 513)) ||
		!strings.Contains(note, "  - and 4 more not listed here") || strings.Contains(note, "\x1b") ||
		!strings.Contains(note, "  - f1.py:1 (python): line break\n") || !strings.Contains(note, "  - f0.py (python)") || !strings.Contains(note, "run build_test") {
		t.Fatal(note)
	}
	if got := SyntaxCheckNote([]syntaxgate.Finding{{Path: "a\x1bb.py", Language: "python", Message: "m"}}, false); !strings.Contains(got, `  - "a\x1bb.py" (python)`) || strings.Contains(got, "\x1b") || strings.Contains(got, "build_test") {
		t.Fatal(got)
	}
}

// Run wires both gates: the continuation after the build check, on clean
// exits only, and the final gate after alignExport and before the exit code
// is returned, writing the termination record when it refuses.
func TestRunWiresTheSyntaxGateAfterTheFinalEdit(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "launch_linux.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "Run" || fn.Recv != nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if id, ok := call.Fun.(*ast.Ident); ok {
					switch id.Name {
					case "buildChecked", "syntaxChecked", "launcherExit", "alignExport", "syntaxGateExit", "writeSCCTermination":
						order = append(order, id.Name)
					}
				}
			}
			return true
		})
	}
	if strings.Join(order, ",") != "buildChecked,syntaxChecked,writeSCCTermination,launcherExit,alignExport,syntaxGateExit,writeSCCTermination" {
		t.Fatal(order)
	}

}

// The Python checker runs in a fresh private directory under the
// generation's tmp (never the shared tmp itself, where the generator could
// have left a module), removed afterwards; a recording stand-in
// interpreter shows where it ran.
func TestSyntaxPythonRunsInAFreshPrivateDirectory(t *testing.T) {
	withPython(t)
	f := newSyntaxFixture(t, 10)
	f.write("src/context_peer/gateway.py", fixedGateway)
	record := filepath.Join(t.TempDir(), "pwd")
	fake := filepath.Join(t.TempDir(), "python3")
	script := "#!/bin/sh\npwd > " + record + "\nls -A >> " + record + "\ncat > /dev/null\nprintf '[{\"ok\":true,\"limit\":false,\"line\":0,\"msg\":\"\"}]'\n"
	if err := os.WriteFile(fake, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	f.writeState("tmp/json.py", "planted\n")
	pythonInterpreter = fake
	if r, err := workspaceSyntax(f.ctx, f.parent, f.baseline); err != nil || r.Refused() || r.Checked != 1 {
		t.Fatal(r, err)
	}
	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	dir := lines[0]
	if filepath.Dir(dir) != filepath.Join(f.parent, "tmp") || !strings.HasPrefix(filepath.Base(dir), "ai-sdlc-syntax-python-") || len(lines) != 1 {
		t.Fatal("the checker did not run in a fresh empty directory:", lines)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the private directory was left behind", err)
	}
}

// Only a file over the read budget is skipped as over-limit: any other read
// failure (here the file vanishing between the listing and its read) still
// makes the syntax listing unable to tell.
func TestSyntaxListingOverLimitIsOnlyTheBudget(t *testing.T) {
	f := newSyntaxFixture(t, 10)
	f.write("new/gone.py", "x = 1\n")
	vanish := changeListing{overLimit: true, read: func(path string) bool {
		if path == "new/gone.py" {
			_ = os.Remove(filepath.Join(f.repo, path))
		}
		return true
	}}
	if _, err := workspaceChanges(f.ctx, f.parent, f.baseline, "ai-sdlc-syntax-index", 1<<20, vanish); err == nil {
		t.Fatal("a vanished file was skipped as over-limit")
	}
}

// A clean continuation recomputes the build check on the whole candidate:
// an earlier unbuilt label (the build check's nudges spent) is cleared when
// no declared module is left unbuilt, and kept when one is.
func TestSyntaxContinuationRecomputesTheUnbuiltLabel(t *testing.T) {
	withPython(t)
	for name, c := range map[string]struct {
		target string
		want   bool
	}{
		"no module left unbuilt": {"docs", false},
		"a module left unbuilt":  {"src", true},
	} {
		f := newSyntaxFixture(t, 10)
		f.write("src/context_peer/gateway.py", truncatedGateway)
		r := &scopeRun{f: f, edit: func() { f.write("src/context_peer/gateway.py", fixedGateway) }}
		a := Assignment{Tools: &generatortools.Spec{Tools: []generatortools.Tool{{Name: "build_test", Kind: "maven-build-test", Targets: []string{c.target}}}}}
		end := syntaxCheck(f.ctx, f.ctx, f.parent, a, buildCheckProfile(), f.parent+"/run/prompt.md", time.Now(), sccRun{unbuilt: true}, r.run, f.baseline)
		if len(r.calls) != 1 || end.unbuilt != c.want {
			t.Fatal(name, len(r.calls), end.unbuilt)
		}
	}
}

// A profile with tools and a manifest without them is a generation without
// tools (ToolsEnabled): its continuation reserves no tool window, so it
// starts where only one model call window is left (PR #1833 review).
func TestSyntaxCheckReservesNoToolWindowWithoutManifestTools(t *testing.T) {
	withPython(t)
	p := buildCheckProfile()
	// Past the room with a tool window, within the room without one.
	elapsed := time.Duration(SCCSeconds(p))*time.Second - p.CallWindow() - 100*time.Second
	f := newSyntaxFixture(t, 10)
	f.write("src/context_peer/gateway.py", truncatedGateway)
	r := &scopeRun{f: f, edit: func() { f.write("src/context_peer/gateway.py", fixedGateway) }}
	end := syntaxCheck(f.ctx, f.ctx, f.parent, Assignment{}, p, f.parent+"/run/prompt.md", time.Now().Add(-elapsed), sccRun{}, r.run, f.baseline)
	if len(r.calls) != 1 || end.err != nil || end.salvage {
		t.Fatal("no continuation without manifest tools", len(r.calls), end)
	}
	// Its twin with tools enabled reserves the tool window and does not
	// start.
	g := newSyntaxFixture(t, 10)
	g.write("src/context_peer/gateway.py", truncatedGateway)
	none := &scopeRun{f: g}
	a := Assignment{Tools: &generatortools.Spec{Tools: []generatortools.Tool{{Name: "build_test", Kind: "maven-build-test", Targets: []string{"docs"}}}}}
	if syntaxCheck(g.ctx, g.ctx, g.parent, a, p, g.parent+"/run/prompt.md", time.Now().Add(-elapsed), sccRun{}, none.run, g.baseline); len(none.calls) != 0 {
		t.Fatal("continued without room for the tool window")
	}
}

// A profile without tools never offered build_test, so a manifest's
// declared build_test cannot leave the continuation's candidate unbuilt
// (PR #1833 review): Run skips buildChecked for it, and so does the
// continuation's recompute.
func TestSyntaxContinuationWithoutProfileToolsIsNeverUnbuilt(t *testing.T) {
	withPython(t)
	f := newSyntaxFixture(t, 10)
	f.write("src/context_peer/gateway.py", truncatedGateway)
	r := &scopeRun{f: f, edit: func() { f.write("src/context_peer/gateway.py", fixedGateway) }}
	p := buildCheckProfile()
	p.Tools = nil
	a := Assignment{Tools: &generatortools.Spec{Tools: []generatortools.Tool{{Name: "build_test", Kind: "maven-build-test", Targets: []string{"src"}}}}}
	end := syntaxCheck(f.ctx, f.ctx, f.parent, a, p, f.parent+"/run/prompt.md", time.Now(), sccRun{}, r.run, f.baseline)
	if len(r.calls) != 1 || end.unbuilt {
		t.Fatal(len(r.calls), end)
	}
}

// A clean continuation that edited a declared module and ran a passing
// build_test on the result clears an earlier unbuilt label (mutant
// unbuilt-sticky).
func TestSyntaxContinuationThatBuiltClearsTheUnbuiltLabel(t *testing.T) {
	withPython(t)
	f := newSyntaxFixture(t, 10)
	f.write("src/context_peer/gateway.py", truncatedGateway)
	a := Assignment{Tools: &generatortools.Spec{Tools: []generatortools.Tool{{Name: "build_test", Kind: "maven-build-test", Targets: []string{"src"}}}}}
	r := &scopeRun{f: f, edit: func() {
		f.write("src/context_peer/gateway.py", fixedGateway)
		diff, err := generatortools.GitCandidate("/usr/bin/git", f.parent+"/git", f.parent+"/repository", f.parent+"/tmp", f.baseline)(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := generatortools.AppendBuildRecord(generatortools.BuildRecordFile(f.parent), generatortools.BuildRecord{Target: "src", Status: 200, Passed: true, Sections: generatortools.SectionDigests(diff)}); err != nil {
			t.Fatal(err)
		}
	}}
	end := syntaxCheck(f.ctx, f.ctx, f.parent, a, buildCheckProfile(), f.parent+"/run/prompt.md", time.Now(), sccRun{unbuilt: true}, r.run, f.baseline)
	if len(r.calls) != 1 || end.unbuilt {
		t.Fatal("a built continuation kept the unbuilt label", len(r.calls), end.unbuilt)
	}
}

// The bases count toward the gate's bounds when failing files are decided
// again; a base that no longer fits with the others never drops a finding
// (PR #1833 review). Seven changed Go files whose 8 MiB bases already fail,
// and an eighth whose 8 MiB base parses and whose new content does not:
// the content fits the first pass (8 MiB), the contents and bases together
// (72 MiB) do not fit one MaxTotalBytes run.
func TestWorkspaceSyntaxKeepsAFindingPastTheBaseBound(t *testing.T) {
	pad := strings.Repeat("a", syntaxgate.MaxFileBytes-1024)
	baseline := map[string]string{}
	for i := 1; i <= 8; i++ {
		base := "package x\n// " + pad + "\nfunc (\n"
		if i == 8 {
			base = "package x\n// " + pad + "\n"
		}
		baseline["pkg/f"+strconv.Itoa(i)+".go"] = base
	}
	f := newSnapshotFixture(t, baseline)
	data := "package x\n// " + strings.Repeat("b", 1<<20) + "\nfunc (\n"
	for i := 1; i <= 8; i++ {
		f.write("pkg/f"+strconv.Itoa(i)+".go", data)
	}
	r, err := workspaceSyntax(f.ctx, f.parent, f.baseline)
	if err != nil || len(r.Findings) != 1 || r.Findings[0].Path != "pkg/f8.go" {
		t.Fatal("the new error was lost", r.Findings, r.Skipped, err)
	}
	for _, s := range r.Skipped {
		if s.Reason != syntaxgate.SkipBaseUnparseable {
			t.Fatal("skip", s)
		}
	}
	if len(r.Skipped) != 7 {
		t.Fatal(r.Skipped)
	}
}

func TestBaseBatchesFitTheBound(t *testing.T) {
	file := func(data, base int) syntaxgate.File {
		return syntaxgate.File{Data: make([]byte, data), Base: make([]byte, base)}
	}
	half := syntaxgate.MaxTotalBytes / 2
	batches := baseBatches([]syntaxgate.File{file(half, 0), file(0, half), file(1, 0), file(syntaxgate.MaxFileBytes, syntaxgate.MaxFileBytes)})
	if len(batches) != 2 || len(batches[0]) != 2 || len(batches[1]) != 2 {
		t.Fatal(len(batches))
	}
	for _, b := range batches {
		total := 0
		for _, f := range b {
			total += len(f.Data) + len(f.Base)
		}
		if total > syntaxgate.MaxTotalBytes {
			t.Fatal("batch over the bound", total)
		}
	}
	if baseBatches(nil) != nil {
		t.Fatal("empty")
	}
}
