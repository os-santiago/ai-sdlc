package execution

import (
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
)

// Issue #1852: the command window adds the verification runs' budget to the
// generation lifetime, so a 600 s suite repeated twice fits after a
// generation that used its whole default budget; 0 keeps the lifetime
// exactly; the window never passes MaxCommandWindow, which stays below the
// one-hour bound every command verifier enforces.
func TestCommandWindowAddsTheVerificationBudget(t *testing.T) {
	sec := func(n int) time.Duration { return time.Duration(n) * time.Second }
	for _, tc := range []struct {
		name                  string
		seconds, start, check int
		want                  time.Duration
	}{
		{"no verification keeps the lifetime", 600, 0, 0, CommandLifetime(600, 0)},
		{"negative verification keeps the lifetime", 600, 0, -30, CommandLifetime(600, 0)},
		{"600 s x 2 at the default budget", 600, 0, 1800, 52*time.Minute + 20*time.Second},
		{"small suite", 600, 0, 660, CommandLifetime(600, 0) + sec(660)},
		{"verification clamped to the verification command lifetime", 600, 0, 2400, 52*time.Minute + 20*time.Second},
		{"capped at the window bound", 900, 0, 1800, MaxCommandWindow},
		{"longest generation keeps its whole lifetime", executor.MaxGenerationSeconds, store.MaxStartSeconds, 1800, MaxCommandWindow},
	} {
		got := CommandWindow(tc.seconds, tc.start, tc.check)
		if got != tc.want {
			t.Fatal(tc.name, got, tc.want)
		}
		if got < CommandLifetime(tc.seconds, tc.start) || got > MaxCommandWindow || got >= time.Hour {
			t.Fatal(tc.name, "window outside its bounds", got)
		}
	}
	if MaxCommandWindow != 55*time.Minute || MaxRepairWindow != MaxCommandWindow || project.MaxVerificationSeconds != 1800 {
		t.Fatal("window bounds")
	}
}

// The execution window never cuts the verification command below its own
// cap: what the generation leaves of the window after its lifecycle claim
// and handoff room is at least min(candidate run deadline,
// verification.MaxCommandAge), for every manifest budget, at the default
// generation budget. The verification command's own lifetime
// (verification.MaxCommandAge, from the handoff) then binds; what that
// guarantees the runs is tested in internal/verificationflow
// (TestVerificationLifetimeBoundsTheGuaranteedTestTime).
func TestCommandWindowLeavesTheVerificationCommandItsLifetime(t *testing.T) {
	for _, timeout := range []int{project.MinVerificationTimeoutSeconds, 300, project.MaxVerificationTimeoutSeconds} {
		for repeat := 1; repeat <= project.MaxVerificationRepeat; repeat++ {
			v := project.Verification{TimeoutSeconds: timeout, Repeat: repeat}
			deadline := repositorytests.DeadlineSeconds(repositorytests.RunCandidate, v)
			if deadline != v.LongestRunSeconds() {
				t.Fatal("the window must reserve the candidate pod deadline", timeout, repeat)
			}
			window := CommandWindow(600, 0, deadline)
			rest := window - time.Duration(600+store.ClaimOverheadSeconds+HandoffSeconds)*time.Second
			if want := min(time.Duration(deadline)*time.Second, verification.MaxCommandAge); rest < want {
				t.Fatal("window cuts the verification command", timeout, repeat, rest, want)
			}
		}
	}
}

// CommandWindowFor and RepairExpiryFor add exactly the bound manifest's
// longest run deadline (and its toolchain start) to the generation lifetime.
func TestWindowForAddsTheBoundManifestBudget(t *testing.T) {
	t.Cleanup(func() { project.SetInstalled(nil) })
	now := time.UnixMilli(1_800_000_000_000)
	m := project.Manifest{Version: project.ManifestVersion, Repository: "example/service", BaseBranch: "main",
		Verification: &project.Verification{Image: "registry.example/go@sha256:" + strings.Repeat("a", 64), Command: []string{"go", "test", "./..."},
			TimeoutSeconds: 300, CPU: "2", Memory: "1Gi", EphemeralStorage: "1Gi", Network: "none", Result: project.Result{ExitCode: true},
			Repeat: 2, TestGlobs: []string{"**/*_test.go"}}}
	project.SetInstalled(&m)
	budget := m.Verification.LongestRunSeconds() // 600 + 2 x 300
	if budget != 1200 {
		t.Fatal("fixture budget", budget)
	}
	want := CommandLifetime(600, 0) + 1200*time.Second
	if got := CommandWindowFor(m.Repository, m.Digest(), 600); got != want {
		t.Fatal("command window", got, want)
	}
	if got := time.UnixMilli(RepairExpiryFor(now, m.Repository, m.Digest(), 600)).Sub(now); got != want {
		t.Fatal("repair window", got, want)
	}
	// Another policy's digest binds no manifest: the generation lifetime only.
	if got := CommandWindowFor(m.Repository, strings.Repeat("b", 64), 600); got != CommandLifetime(600, 0) {
		t.Fatal("unbound window", got)
	}
	m.Generation = &project.Generation{Toolchain: &project.Toolchain{Root: "/usr/local/go", Path: []string{"bin"}}}
	project.SetInstalled(&m)
	withToolchain := CommandLifetime(600, executor.ToolchainStartSeconds) + 1200*time.Second
	if got := CommandWindowFor(m.Repository, m.Digest(), 600); got != withToolchain {
		t.Fatal("window with a toolchain", got)
	}
	if got := time.UnixMilli(RepairExpiryFor(now, m.Repository, m.Digest(), 600)).Sub(now); got != withToolchain {
		t.Fatal("repair window with a toolchain", got, withToolchain)
	}
}

// What the execution window leaves the verification command at the handoff
// (docs/operations/project-manifest-installation.md): remaining =
// min(verification.MaxCommandAge, expiry - handoff). The handoff comes at
// the earliest at the end of the lifecycle claim (maxSeconds +
// store.ClaimOverheadSeconds + start) when nothing was queued and the
// generation used its whole budget, and at the latest the window plans for at
// the end of the generation lifetime (CommandLifetime: HandoffSeconds more
// for queueing, preparation and the handoff). Once MaxCommandWindow caps the
// window, a late handoff leaves less than the verification command's 1,800 s.
func TestCappedWindowLeavesLessAtALateHandoff(t *testing.T) {
	remaining := func(maxSeconds, start, verify int, handoff time.Duration) time.Duration {
		return min(verification.MaxCommandAge, CommandWindow(maxSeconds, start, verify)-handoff)
	}
	claimEnd := func(maxSeconds, start int) time.Duration {
		return time.Duration(maxSeconds+store.ClaimOverheadSeconds+start) * time.Second
	}
	sec := func(n int) time.Duration { return time.Duration(n) * time.Second }
	for _, tc := range []struct {
		name                      string
		maxSeconds, start         int
		atClaimEnd, atLifetimeEnd time.Duration
	}{
		// 1,340 s lifetime + 1,800 s = 3,140 s, under the cap: the whole
		// verification lifetime even at the planned latest handoff.
		{"default budget", 600, 0, sec(1800), sec(1800)},
		// 1,520 s + 1,800 s is capped at 3,300 s.
		{"default budget with a toolchain", 600, executor.ToolchainStartSeconds, sec(1800), sec(1780)},
		// The worst case: 1,800 s budget and a toolchain. The claim ends at
		// 2,240 s (1,060 s left), the lifetime at 2,720 s (580 s left).
		{"longest generation", executor.MaxGenerationSeconds, executor.ToolchainStartSeconds, sec(1060), sec(580)},
	} {
		if got := remaining(tc.maxSeconds, tc.start, 1800, claimEnd(tc.maxSeconds, tc.start)); got != tc.atClaimEnd {
			t.Fatal(tc.name, "at the claim end", got)
		}
		if got := remaining(tc.maxSeconds, tc.start, 1800, CommandLifetime(tc.maxSeconds, tc.start)); got != tc.atLifetimeEnd {
			t.Fatal(tc.name, "at the lifetime end", got)
		}
	}
	if claimEnd(executor.MaxGenerationSeconds, executor.ToolchainStartSeconds) != sec(2240) {
		t.Fatal("worst-case handoff")
	}
}

// VerificationSecondsFor reads only the bound manifest's verification budget.
func TestVerificationSecondsFollowTheBoundManifest(t *testing.T) {
	t.Cleanup(func() { project.SetInstalled(nil) })
	m := project.Manifest{Version: project.ManifestVersion, Repository: "example/service", BaseBranch: "main",
		Verification: &project.Verification{Image: "registry.example/go@sha256:" + strings.Repeat("a", 64), Command: []string{"go", "test", "./..."},
			TimeoutSeconds: 600, CPU: "2", Memory: "1Gi", EphemeralStorage: "1Gi", Network: "none", Result: project.Result{ExitCode: true},
			Repeat: 2, TestGlobs: []string{"**/*_test.go"}}}
	project.SetInstalled(&m)
	if got := VerificationSecondsFor("example/service", m.Digest()); got != 1800 || got != m.Verification.LongestRunSeconds() {
		t.Fatal("bound verification seconds", got)
	}
	// Another repository, another policy's manifest, or no manifest: none.
	if VerificationSecondsFor("example/other", m.Digest()) != 0 || VerificationSecondsFor("example/service", strings.Repeat("b", 64)) != 0 {
		t.Fatal("unbound verification seconds")
	}
	bare := project.Manifest{Version: project.ManifestVersion, Repository: "example/service", BaseBranch: "main"}
	project.SetInstalled(&bare)
	if VerificationSecondsFor("example/service", bare.Digest()) != 0 {
		t.Fatal("verification seconds without a verification section")
	}
}

// A repair child gets the same verification room as an original attempt.
func TestRepairExpiryCarriesTheVerificationBudget(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	if got := time.UnixMilli(RepairExpiry(now, 600, 0, 1800)).Sub(now); got != CommandWindow(600, 0, 1800) || got != 52*time.Minute+20*time.Second {
		t.Fatal("repair window", got)
	}
	if got := time.UnixMilli(RepairExpiry(now, 1800, store.MaxStartSeconds, 1800)).Sub(now); got != MaxRepairWindow {
		t.Fatal("repair window cap", got)
	}
}
