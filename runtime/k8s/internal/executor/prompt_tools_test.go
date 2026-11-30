package executor

import (
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/generatortools"
)

// A generation offered build_test is told to verify its change with it before
// finishing, by its SCC name, targets and budget; the toolchain-less workspace
// is no longer described as one where the tests cannot run. Live generations
// without this guidance never called the tool.
func TestToolPromptTellsTheGeneratorToBuildBeforeFinishing(t *testing.T) {
	a := assignmentFixture(time.Now())
	a.Workspace = WorkspaceOfflineTests
	a.Tools = &generatortools.Spec{Tools: []generatortools.Tool{{Name: "build_test", Kind: "maven-build-test", Targets: []string{"rest-villains", "rest-heroes"}}}}
	prompt := BuildToolPrompt(a, "policy", ToolProfile{Calls: 4, Seconds: 300})
	for _, want := range []string{"The build_test tool (mcp__ai-sdlc__build_test)", "are: rest-villains, rest-heroes.",
		"Before you finish, once your change and its tests are complete, call it for\neach module you changed.", "most 4 such calls",
		"no build toolchain", "Check every expected value by hand"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("tool prompt lacks %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "Because you cannot run the tests") {
		t.Fatal("tool prompt still says the tests cannot run")
	}
	if guidance, untrusted := strings.Index(prompt, "mcp__ai-sdlc__build_test"), strings.Index(prompt, "<untrusted-issue-data>"); guidance > untrusted {
		t.Fatal("tool guidance must precede the untrusted issue block")
	}
	plain := BuildPrompt(a, "policy")
	if strings.Contains(plain, "mcp__") || !strings.Contains(plain, "Because you cannot run the tests") {
		t.Fatal("prompt without tools changed")
	}
	a.Tools = nil
	if BuildToolPrompt(a, "policy", ToolProfile{Calls: 4, Seconds: 300}) != BuildPrompt(a, "policy") {
		t.Fatal("tool guidance without manifest tools")
	}
}
