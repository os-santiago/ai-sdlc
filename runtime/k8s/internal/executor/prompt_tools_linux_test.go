package executor

import (
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/generatortools"
)

// liveToolProfile is the live quarkus shape: a 900 s generation with a 600 s
// model call window and 4 tool calls of 300 s.
func liveToolProfile() Profile {
	p := toolProfileFixture()
	p.CallSeconds, p.Tools = 600, &ToolProfile{Calls: 4, Seconds: 300}
	return p
}

func quarkusTools() *generatortools.Spec {
	return &generatortools.Spec{Tools: []generatortools.Tool{{Name: "build_test", Kind: "maven-build-test", Targets: []string{"rest-villains", "rest-heroes"}}}}
}

func mustContain(t *testing.T, prompt string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt lacks %q:\n%s", want, prompt)
		}
	}
}

func mustNotContain(t *testing.T, prompt string, unwanted ...string) {
	t.Helper()
	for _, u := range unwanted {
		if strings.Contains(prompt, u) {
			t.Fatalf("prompt contains %q:\n%s", u, prompt)
		}
	}
}

// The guidance plans only the whole runs that fit SCC's own time after a
// reserve for the change, never more than the call budget, and at least one.
func TestToolRunsFitTheGenerationTime(t *testing.T) {
	live := liveToolProfile()
	if SCCSeconds(live) != 788 || ToolRuns(live) != 2 {
		t.Fatal("live profile runs", SCCSeconds(live), ToolRuns(live))
	}
	short := live
	short.Tools = &ToolProfile{Calls: 4, Seconds: 120}
	if ToolRuns(short) != 4 {
		t.Fatal("call budget must cap the runs", ToolRuns(short))
	}
	short.Tools = &ToolProfile{Calls: 3, Seconds: 120}
	if ToolRuns(short) != 3 {
		t.Fatal("call budget must cap the runs", ToolRuns(short))
	}
	cut := live
	cut.MaxSeconds = 200 // a repair with little time left
	if ToolRuns(cut) != 1 {
		t.Fatal("at least one run", ToolRuns(cut))
	}
	if ToolRuns(profileFixture()) != 0 {
		t.Fatal("runs without tools")
	}
}

// Without a toolchain the generator builds each changed module once with the
// CI tool when the change is complete, retries only while a whole run fits, and
// never starts a run that cannot finish. Live generations without guidance
// never called the tool.
func TestToolPromptPlansRealisticCIRuns(t *testing.T) {
	a := assignmentFixture(time.Now())
	a.Workspace, a.Tools = WorkspaceOfflineTests, quarkusTools()
	prompt := BuildToolPrompt(a, "policy", liveToolProfile())
	mustContain(t, prompt,
		"- build_test (mcp__ai-sdlc__build_test), modules: rest-villains, rest-heroes\n",
		"about 788 seconds in total", "up to\n300 seconds", "at most 2 CI tool run(s) in total",
		"run a CI tool once for each module you\nchanged", "only while a whole run still fits",
		"Never start a run that cannot finish in time", "which changed modules were\nnot built",
		"no build toolchain", "Check every expected value by hand")
	mustNotContain(t, prompt, "Because you cannot run the tests", "same kind of run as verification", "The test command above")
	// Verification, not the CI tool, decides, and tests must not depend on
	// their order (#980).
	mustContain(t, prompt, CIToolAuthorityNote, "Verification runs\nthe repository's own test command and decides", "Write tests that pass in any\norder")
	if guidance, untrusted := strings.Index(prompt, "mcp__ai-sdlc__build_test"), strings.Index(prompt, "<untrusted-issue-data>"); guidance < 0 || guidance > untrusted {
		t.Fatal("tool guidance must precede the untrusted issue block")
	}
	// Several tools share one budget and are named in the plural.
	a.Tools = &generatortools.Spec{Tools: []generatortools.Tool{{Name: "build_villains", Kind: "maven-build-test", Targets: []string{"rest-villains"}},
		{Name: "build_heroes", Kind: "maven-build-test", Targets: []string{"rest-heroes"}}}}
	prompt = BuildToolPrompt(a, "policy", liveToolProfile())
	mustContain(t, prompt, "- build_villains (mcp__ai-sdlc__build_villains), modules: rest-villains\n- build_heroes (mcp__ai-sdlc__build_heroes), modules: rest-heroes\n",
		"one budget shared by all\nCI tools")
}

// With at least two CI runs and no toolchain, the generator runs a CI tool
// as soon as a first complete edit exists; with one run it keeps that run
// for the complete change. Either way a fixed step notice names the
// step limit and the step from which it stops adding scope:
// LowSteps = max(3, 25% of the limit). A toolchain generation keeps its
// prompt (TestSurfacesWithoutShellOmissionOrPackAreByteIdenticalToMain).
func TestToolPromptCompilesEarlyAndNarrowsNearTheStepLimit(t *testing.T) {
	for steps, low := range map[int]int{1: 3, 3: 3, 4: 3, 8: 3, 12: 3, 15: 3, 16: 4, 20: 5, 32: 8} {
		if LowSteps(steps) != low {
			t.Fatalf("LowSteps(%d) = %d, want %d", steps, LowSteps(steps), low)
		}
	}
	a := assignmentFixture(time.Now())
	a.Workspace, a.Tools = WorkspaceOfflineTests, quarkusTools()
	live := liveToolProfile()
	live.MaxSteps = 32
	prompt := BuildToolPrompt(a, "policy", live)
	mustContain(t, prompt, "As soon as a first complete edit exists", "run a CI tool on its\nmodule to catch compiler errors early",
		"Your tool calls are limited to 32 steps in total", "From step 25 on (8 steps or fewer\nleft), add no new scope",
		"making the changed modules compile and their tests pass with the CI\ntool")
	mustNotContain(t, prompt, "before the change is\ncomplete")
	if early, notice, surface := strings.Index(prompt, "As soon as a first complete edit"), strings.Index(prompt, "limited to 32 steps"), strings.Index(prompt, "<untrusted-issue-data>"); early < 0 || notice < early || notice > surface {
		t.Fatal("guidance and notice must precede the untrusted issue block")
	}
	// A call limit that can end the generation before its steps (#957) adds
	// the turn notice; one that cannot leaves the prompt unchanged.
	limited := a
	limited.ModelCalls = 24
	turns := BuildToolPrompt(a, "policy", live)
	mustNotContain(t, turns, "model turns")
	turns = BuildToolPrompt(limited, "policy", live)
	mustContain(t, turns, "limited to 32 steps in total", "From step 25 on",
		"Your responses are also limited to 24 model turns (each response is one turn,\nhowever many tool calls it makes)",
		"request independent reads and edits together in one turn. From turn 19 on (6\nturns or fewer left), add no new scope either.")
	limited.ModelCalls = 33
	if BuildToolPrompt(limited, "policy", live) != prompt {
		t.Fatal("a call limit above the steps changed the prompt")
	}
	limited.ModelCalls = 3
	mustContain(t, BuildToolPrompt(limited, "policy", live), "limited to 3 model turns", "together in one turn.\n")
	mustNotContain(t, BuildToolPrompt(limited, "policy", live), "From turn")
	live.MaxSteps = 3
	small := BuildToolPrompt(a, "policy", live)
	mustContain(t, small, "limited to 3 steps in total", "Add no scope beyond the smallest\ncomplete change")
	mustNotContain(t, small, "From step")
	// One CI run: kept for the complete change, the notice still applies.
	one := liveToolProfile()
	one.MaxSeconds = 200
	one.MaxSteps = 20
	if ToolRuns(one) != 1 {
		t.Fatal("fixture runs", ToolRuns(one))
	}
	single := BuildToolPrompt(a, "policy", one)
	mustContain(t, single, "Once your change and its tests are complete, run a CI tool once for each\nmodule you changed", "before the change is\ncomplete",
		"limited to 20 steps in total", "From step 16 on (5 steps or fewer\nleft)")
	mustNotContain(t, single, "As soon as a first complete edit exists")
	// Deterministic: the same inputs give the same prompt.
	if BuildToolPrompt(a, "policy", one) != single {
		t.Fatal("prompt not deterministic")
	}
	// A toolchain generation and a generation without tools get neither.
	a.Toolchain = toolchainFixture()
	mustNotContain(t, BuildToolPrompt(a, "policy", liveToolProfile()), "As soon as a first complete edit exists", "steps in total (each tool call")
	a.Toolchain, a.Tools = nil, nil
	mustNotContain(t, BuildToolPrompt(a, "policy", liveToolProfile()), "As soon as a first complete edit exists", "steps in total (each tool call")
}

// With a toolchain the local test command stays the check; a CI run is at
// most one final check, and the finishing rule says so.
func TestToolPromptWithAToolchainKeepsTheLocalTestCommand(t *testing.T) {
	a := assignmentFixture(time.Now())
	a.Workspace, a.Toolchain, a.Tools = WorkspaceOfflineTests, toolchainFixture(), quarkusTools()
	prompt := BuildToolPrompt(a, "policy", liveToolProfile())
	mustContain(t, prompt, "run the\nrepository's test command with run_shell", "The test command above is your check. Use a CI tool at most once",
		"only if a whole run still fits", "stop calling tools,\napart from the one optional final CI check below")
	mustNotContain(t, prompt, "run a CI tool once for each", "stop calling tools\nand finish")
	plain := BuildPrompt(a, "policy")
	mustContain(t, plain, "stop calling tools\nand finish with a short summary.\n")
	mustNotContain(t, plain, "mcp__", "CI tool")
}

// The launcher's prompt switch: review prompt for review, tool prompt only
// when the generation is offered tools, BuildPrompt otherwise.
func TestLaunchPromptOffersToolGuidanceOnlyWithTools(t *testing.T) {
	a := assignmentFixture(time.Now())
	a.Workspace, a.Tools = WorkspaceOfflineTests, quarkusTools()
	if got := launchPrompt(a, "policy", liveToolProfile()); got != BuildToolPrompt(a, "policy", liveToolProfile()) || !strings.Contains(got, "mcp__ai-sdlc__build_test") {
		t.Fatal("tool generation without tool guidance")
	}
	if launchPrompt(a, "policy", profileFixture()) != BuildPrompt(a, "policy") {
		t.Fatal("tool guidance without the profile's tool budget")
	}
	if BuildToolPrompt(a, "policy", profileFixture()) != BuildPrompt(a, "policy") {
		t.Fatal("BuildToolPrompt without the profile's tool budget")
	}
	review := profileFixture()
	review.Version = ReviewProfileVersion
	if launchPrompt(a, "policy", review) != BuildReviewPrompt(a, "policy", review.MaxSteps) {
		t.Fatal("review prompt")
	}
	withoutTools := a
	withoutTools.Tools = nil
	if launchPrompt(withoutTools, "policy", liveToolProfile()) != BuildPrompt(withoutTools, "policy") {
		t.Fatal("tool guidance without manifest tools")
	}
	unoffered := a
	unoffered.Tools = &generatortools.Spec{Tools: []generatortools.Tool{{Name: "lock_update", Kind: "npm-lock-update", Targets: []string{"ui"}}}}
	if got := launchPrompt(unoffered, "policy", liveToolProfile()); got != BuildPrompt(unoffered, "policy") {
		t.Fatal("tool guidance for a tool SCC is not offered", got)
	}
}
