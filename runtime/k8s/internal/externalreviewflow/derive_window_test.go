package externalreviewflow

import (
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/generatortools"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

// A child gets a full generation lifetime cut by its round's deadline; with a
// CI tool budget a window too short for one tool run and the final answer is
// refused, and without one, or for a repository whose assignment carries no
// tools, only an ended window is.
func TestChildExpiry(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	tools := executor.Profile{Version: executor.ProfileVersion, MaxSeconds: 900, CallSeconds: 300, Tools: &executor.ToolProfile{Calls: 4, Seconds: 240}}
	plain := tools
	plain.Tools = nil
	spec := &generatortools.Spec{Tools: []generatortools.Tool{{Name: "build_test", Kind: "maven-build-test", Targets: []string{"m"}}}}
	full := execution.RepairExpiry(now, 900, 0, 0)
	at := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }
	// The claim's 260 s overhead (readiness, launcher start and the capture
	// margin) plus 420 s for one 240 s run and the 180 s reserve.
	room := 680 * time.Second
	for _, c := range []struct {
		name     string
		profile  executor.Profile
		tools    *generatortools.Spec
		deadline int64
		want     int64
		ok       bool
	}{
		{"far deadline", tools, spec, at(2 * time.Hour), full, true},
		{"deadline cuts", tools, spec, at(20 * time.Minute), at(20 * time.Minute), true},
		{"room exactly", tools, spec, at(room), at(room), true},
		{"no room", tools, spec, at(room - time.Second), 0, false},
		{"ended", tools, spec, at(0), 0, false},
		{"tool-less short", plain, spec, at(time.Second), at(time.Second), true},
		{"tool-less ended", plain, spec, at(-time.Second), 0, false},
		{"no repository tools short", tools, nil, at(time.Second), at(time.Second), true},
		{"no repository tools ended", tools, nil, at(0), 0, false},
	} {
		got, ok := childExpiry(now, c.deadline, c.profile, c.tools, 0, 0)
		if got != c.want || ok != c.ok {
			t.Fatal(c.name, got, ok, c.want, c.ok)
		}
	}
}

// The derivation reads the tools from the policy's bound manifest: a short
// window is refused for a repository that declares a CI tool, kept for one
// that declares none on the same tool-enabled installation, and a manifest
// the policy does not bind refuses.
func TestDeriveExpiryReadsTheBoundManifestTools(t *testing.T) {
	t.Cleanup(func() { project.SetInstalled(nil) })
	now := time.UnixMilli(1_800_000_000_000)
	profile := executor.Profile{Version: executor.ProfileVersion, MaxSeconds: 900, CallSeconds: 300, Tools: &executor.ToolProfile{Calls: 4, Seconds: 240}}
	short := now.Add(time.Minute).UnixMilli()
	m := project.Manifest{Version: project.ManifestVersion, Repository: "fixture/product", BaseBranch: "main", Tekton: &project.Tekton{
		Modules: map[string]project.TektonModule{"m": {Services: []string{"none"}}},
		Tools:   []project.TektonTool{{Name: "build_test", Pipeline: project.TektonMavenBuildTest}}}}
	project.SetInstalled(&m)
	if _, ok := deriveExpiry(now, short, profile, m.Repository, m.Digest()); ok {
		t.Fatal("short window kept for a repository with CI tools")
	}
	if _, ok := deriveExpiry(now, short, profile, m.Repository, strings.Repeat("0", 64)); ok {
		t.Fatal("unbound manifest accepted")
	}
	plain := m
	plain.Tekton = nil
	project.SetInstalled(&plain)
	if got, ok := deriveExpiry(now, short, profile, plain.Repository, plain.Digest()); !ok || got != short {
		t.Fatal("short window refused for a repository without CI tools", got, ok)
	}
}

// Issue #1852: a child's window carries the bound manifest's verification
// budget (its longest run's deadline), so its verification runs get the same
// room as an original attempt's.
func TestDeriveExpiryCarriesTheVerificationBudget(t *testing.T) {
	t.Cleanup(func() { project.SetInstalled(nil) })
	now := time.UnixMilli(1_800_000_000_000)
	profile := executor.Profile{Version: executor.ProfileVersion, MaxSeconds: 600, CallSeconds: 300}
	m := project.Manifest{Version: project.ManifestVersion, Repository: "fixture/product", BaseBranch: "main",
		Verification: &project.Verification{Image: "registry.example/go@sha256:" + strings.Repeat("a", 64), Command: []string{"go", "test", "./..."},
			TimeoutSeconds: 600, CPU: "2", Memory: "1Gi", EphemeralStorage: "1Gi", Network: "none", Result: project.Result{ExitCode: true},
			Repeat: 2, TestGlobs: []string{"**/*_test.go"}}}
	project.SetInstalled(&m)
	far := now.Add(2 * time.Hour).UnixMilli()
	got, ok := deriveExpiry(now, far, profile, m.Repository, m.Digest())
	want := now.Add(execution.CommandWindow(600, 0, m.Verification.LongestRunSeconds())).UnixMilli()
	if !ok || got != want || m.Verification.LongestRunSeconds() != 1800 || time.UnixMilli(got).Sub(now) != 52*time.Minute+20*time.Second {
		t.Fatal("child window without the verification budget", time.UnixMilli(got).Sub(now), ok)
	}
}
