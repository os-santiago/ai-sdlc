package executor

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/generatortools"
)

func buildCheckProfile() Profile {
	return Profile{Version: ProfileVersion, Model: "m", MaxSteps: 32, MaxSeconds: 900, MaxTokens: 8192, CallSeconds: 300, Tools: &ToolProfile{Calls: 4, Seconds: 240}}
}

// A continuation starts only within the generation's own budgets, at most
// MaxBuildNudges times (issue #1097).
func TestBuildNudgeStaysWithinTheGenerationBudgets(t *testing.T) {
	p := buildCheckProfile()
	// SCCSeconds(p) is 900 - min(315, 112, extra) = 788 here.
	plan, ok := buildNudge(p, 0, 1, 10, 1, 100*time.Second)
	if !ok || plan.Steps != 32-10-1 || plan.Seconds != SCCSeconds(p)-100 {
		t.Fatal(plan, ok)
	}
	// The second continuation reserves one call for each earlier final answer.
	if plan, ok := buildNudge(p, 1, 2, 20, 2, 200*time.Second); !ok || plan.Steps != 32-20-2 {
		t.Fatal(plan, ok)
	}
	for name, refused := range map[string]func() (nudgePlan, bool){
		"nudges":     func() (nudgePlan, bool) { return buildNudge(p, MaxBuildNudges, 3, 1, 1, time.Second) },
		"tool calls": func() (nudgePlan, bool) { return buildNudge(p, 0, 1, 1, 4, time.Second) },
		"steps":      func() (nudgePlan, bool) { return buildNudge(p, 0, 1, 32-MinNudgeSteps, 1, time.Second) },
		"time": func() (nudgePlan, bool) {
			return buildNudge(p, 0, 1, 1, 1, time.Duration(SCCSeconds(p)-240-300+1)*time.Second)
		},
		"no tools": func() (nudgePlan, bool) { q := p; q.Tools = nil; return buildNudge(q, 0, 1, 1, 0, time.Second) },
		"no runs":  func() (nudgePlan, bool) { return buildNudge(p, 0, 0, 1, 0, time.Second) },
		"negative": func() (nudgePlan, bool) { return buildNudge(p, 0, 1, -1, 0, time.Second) },
	} {
		if _, ok := refused(); ok {
			t.Fatal("continuation allowed:", name)
		}
	}
	if plan, ok := buildNudge(p, 0, 1, 32-MinNudgeSteps-1, 3, time.Duration(SCCSeconds(p)-240-300)*time.Second); !ok || plan.Steps != MinNudgeSteps {
		t.Fatal("the smallest continuation", plan, ok)
	}
}

func TestBuildCheckNoteNamesTheModules(t *testing.T) {
	note := BuildCheckNote([]string{"rest-heroes", "rest-villains"})
	for _, want := range []string{"## Build check (ai-sdlc)", "Modules: rest-heroes, rest-villains.", "Run build_test on each of these modules", "do not start the task over"} {
		if !strings.Contains(note, want) {
			t.Fatal(want, note)
		}
	}
}

func TestSummaryStepsReadsOnlyARegularBoundedSummary(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "summary.json")
	if _, ok := summarySteps(path); ok {
		t.Fatal("missing summary read")
	}
	for raw, want := range map[string]int{`{"iterations":9,"tool_calls_total":7}`: 7, `{"tool_calls_total":0}`: 0} {
		if os.WriteFile(path, []byte(raw), 0600) != nil {
			t.Fatal("write")
		}
		if got, ok := summarySteps(path); !ok || got != want {
			t.Fatal(raw, got, ok)
		}
	}
	for _, raw := range []string{`{"iterations":9}`, `{"tool_calls_total":-1}`, `{"tool_calls_total":"7"}`, `not json`, `{"tool_calls_total":` + strings.Repeat(" ", maxSummaryBytes) + `1}`} {
		if os.WriteFile(path, []byte(raw), 0600) != nil {
			t.Fatal("write")
		}
		if got, ok := summarySteps(path); ok {
			t.Fatal("read", raw[:min(len(raw), 40)], got)
		}
	}
	link := filepath.Join(dir, "link.json")
	_ = os.WriteFile(path, []byte(`{"tool_calls_total":1}`), 0600)
	if os.Symlink(path, link) != nil {
		t.Fatal("symlink")
	}
	if _, ok := summarySteps(link); ok {
		t.Fatal("followed a symbolic link")
	}
}

func TestContinuationExitKeepsTheFinishedChange(t *testing.T) {
	for code, want := range map[int][2]bool{
		0: {true, false}, candidate.NoChangeExitCode: {true, false},
		22: {false, false}, candidate.LivelockExitCode: {false, false},
		1: {false, true}, 20: {false, true}, 21: {false, true}, -1: {false, true},
	} {
		if clean, salvage := continuationExit(code); clean != want[0] || salvage != want[1] {
			t.Fatal(code, clean, salvage)
		}
	}
}

func TestContinuationArgumentsUseThePlannedBudget(t *testing.T) {
	p := buildCheckProfile()
	args := continuationArguments(p, "/workspaces/run/prompt-build-check-1.md", nudgePlan{Steps: 5, Seconds: 400})
	want := sccArguments(p, "/workspaces/run/prompt-build-check-1.md", WorkspaceDirectory)
	if len(args) != len(want) {
		t.Fatal(args)
	}
	for i := range args {
		switch {
		case i > 0 && want[i-1] == "--max-steps":
			if args[i] != "5" {
				t.Fatal(args)
			}
		case i > 0 && want[i-1] == "--max-seconds":
			if args[i] != "400" {
				t.Fatal(args)
			}
		case args[i] != want[i]:
			t.Fatal(args)
		}
	}
	if !slices.Contains(args, "--prompt-file") || !slices.Contains(args, "/workspaces/run/prompt-build-check-1.md") {
		t.Fatal(args)
	}
}

func TestUnbuiltModulesOfAnUnreadableCandidateCannotTell(t *testing.T) {
	spec := generatortools.Spec{Tools: []generatortools.Tool{{Name: "build_test", Kind: "maven-build-test", Targets: []string{"a"}}}}
	if _, err := unbuiltModules(spec, "", errors.New("candidate change exceeds 768 KiB"), nil); !errors.Is(err, errNoBuildCheck) {
		t.Fatal(err)
	}
	diff := "diff --git a/a/A.java b/a/A.java\n+x\n"
	if got, err := unbuiltModules(spec, diff, nil, nil); err != nil || !slices.Equal(got, []string{"a"}) {
		t.Fatal(got, err)
	}
}

// A continuation the mailbox ends at the generation's call allocation
// (#957) returns as that end: the workspace keeps what its completed steps
// wrote — the earlier run's snapshot is not restored, the run is not
// salvaged — and no other continuation starts. With the controller's stop
// marker too, the run is the stop's, as for the first run (exit 27, not the
// budget's 25).
func TestBuildCheckContinuationAtTheCallAllocationKeepsItsSteps(t *testing.T) {
	failed := exec.Command("/bin/sh", "-c", "exit 1").Run()
	if failed == nil {
		t.Fatal("no exit error")
	}
	tools := Assignment{Tools: &generatortools.Spec{Tools: []generatortools.Tool{{Name: "build_test", Kind: "maven-build-test", Targets: []string{"src"}}}}}
	t.Run("call budget", func(t *testing.T) {
		f := newScopeFixture(t, 10)
		f.write("src/A.java", "class A { int x; }\n")
		r := &scopeRun{f: f, end: sccRun{byCallBudget: true, err: failed}, edit: func() { f.write("src/Built.java", "class Built {}\n") }}
		end := buildCheck(f.ctx, f.ctx, f.parent, tools, buildCheckProfile(), f.parent+"/run/prompt.md", time.Now(), sccRun{}, 0, 0, r.run, f.baseline)
		if len(r.calls) != 1 || !end.byCallBudget || end.salvage || end.unbuilt {
			t.Fatal(len(r.calls), end)
		}
		if got := f.files()["src/Built.java"]; got != "class Built {}\n" {
			t.Fatal("the continuation's steps were not kept", got)
		}
		if code := launcherExit(Assignment{}, buildCheckProfile(), end, false, time.Second, time.Second); code != StepBudgetExitCode {
			t.Fatal("exit", code)
		}
	})
	t.Run("stop wins", func(t *testing.T) {
		f := newScopeFixture(t, 10)
		f.write("src/A.java", "class A { int x; }\n")
		r := &scopeRun{f: f, end: sccRun{byCallBudget: true, byStop: true, err: ErrProcess}, edit: func() { f.write("src/Built.java", "class Built {}\n") }}
		end := buildCheck(f.ctx, f.ctx, f.parent, tools, buildCheckProfile(), f.parent+"/run/prompt.md", time.Now(), sccRun{}, 0, 0, r.run, f.baseline)
		if len(r.calls) != 1 || end.salvage || end.err == nil {
			t.Fatal(len(r.calls), end)
		}
		if code := launcherExit(Assignment{}, buildCheckProfile(), end, false, time.Second, time.Second); code != ModelFailureExitCode {
			t.Fatal("exit", code)
		}
	})
}

func TestUnbuiltFinalEditExitCodeIsTheLaunchersOwn(t *testing.T) {
	if UnbuiltFinalEditExitCode != 28 || !candidate.ExportedExitCode(UnbuiltFinalEditExitCode) {
		t.Fatal(UnbuiltFinalEditExitCode)
	}
	for _, code := range []int{0, 1, 10, 20, 21, 22, 23, StepBudgetExitCode, TimeBudgetExitCode, ModelFailureExitCode, 124} {
		if code == UnbuiltFinalEditExitCode {
			t.Fatal("ambiguous", code)
		}
	}
}
