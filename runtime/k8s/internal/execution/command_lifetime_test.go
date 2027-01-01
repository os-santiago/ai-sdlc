package execution

import (
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// The default generation budget gets 22 minutes 20 seconds: the original
// 20-minute command plus the lifecycle claim's launcher and capture margins
// (140 s). A larger reviewed budget extends it second for second, bounded at
// 1,800 s (#986); every lifetime at or below 900 s is unchanged.
func TestCommandLifetimeKeepsHandoffRoomForLongerGeneration(t *testing.T) {
	for _, tc := range []struct {
		seconds int
		want    time.Duration
	}{{1, 22*time.Minute + 20*time.Second}, {180, 22*time.Minute + 20*time.Second}, {600, 22*time.Minute + 20*time.Second},
		{750, 24*time.Minute + 50*time.Second}, {900, 27*time.Minute + 20*time.Second}, {1800, 42*time.Minute + 20*time.Second},
		{1801, 42*time.Minute + 20*time.Second}, {5000, 42*time.Minute + 20*time.Second}} {
		got := CommandLifetime(tc.seconds, 0)
		if got != tc.want {
			t.Fatal("lifetime", tc.seconds, got)
		}
		// Queueing, preparation and handoff keep at least the original 480 s
		// beyond the lifecycle claim (maxSeconds + 260 s, at most 2,060 s).
		if claim := time.Duration(min(tc.seconds, executor.MaxGenerationSeconds)+store.ClaimOverheadSeconds) * time.Second; got-claim < 480*time.Second {
			t.Fatal("handoff room", tc.seconds, got-claim)
		}
		if got > time.Hour {
			t.Fatal("beyond the command verification bound")
		}
	}
}

// A generation toolchain extends the lifecycle claim by its start
// (maxSeconds + 260 s + 180 s); the command grows by exactly as much, so the
// handoff keeps 480 s, and the longest command stays under the one-hour
// bound of every command verifier (execution, repair and assignment).
func TestCommandLifetimeCoversTheToolchainStart(t *testing.T) {
	for _, tc := range []struct {
		seconds, start int
		want           time.Duration
	}{
		{600, 0, 22*time.Minute + 20*time.Second},
		{600, executor.ToolchainStartSeconds, 25*time.Minute + 20*time.Second},
		{900, 0, 27*time.Minute + 20*time.Second},
		{900, executor.ToolchainStartSeconds, 30*time.Minute + 20*time.Second},
		{900, store.MaxStartSeconds + 600, 32*time.Minute + 20*time.Second},
		{1800, executor.ToolchainStartSeconds, 45*time.Minute + 20*time.Second},
		{1800, store.MaxStartSeconds + 600, 47*time.Minute + 20*time.Second},
		{600, -5, 22*time.Minute + 20*time.Second},
	} {
		got := CommandLifetime(tc.seconds, tc.start)
		if got != tc.want {
			t.Fatal("lifetime", tc.seconds, tc.start, got)
		}
		start := max(0, min(tc.start, store.MaxStartSeconds))
		claim := time.Duration(min(tc.seconds, executor.MaxGenerationSeconds)+store.ClaimOverheadSeconds+start) * time.Second
		if got-claim != 480*time.Second || got > time.Hour {
			t.Fatal("handoff room or verifier bound", tc.seconds, tc.start, got-claim)
		}
	}
}

// The worst case the claim must cover: a Pod that uses its whole readiness
// budget, the launcher's whole start wait and baseline and the whole
// generation budget still leaves an explicit capture margin before the claim
// ends (#775).
func TestLifecycleClaimKeepsACaptureMarginInTheWorstCase(t *testing.T) {
	if store.ClaimOverheadSeconds != 260 || time.Duration(store.ClaimCaptureSeconds)*time.Second < podtransport.ExportBound+10*time.Second {
		t.Fatal("claim overhead", store.ClaimOverheadSeconds, store.ClaimCaptureSeconds)
	}
	for _, seconds := range []int{180, 600, 750, 900, 1800} {
		for _, start := range []int{0, executor.ToolchainStartSeconds} {
			claim := seconds + store.ClaimOverheadSeconds + start
			worst := store.ClaimReadinessSeconds + start + store.ClaimLauncherSeconds + seconds
			if claim-worst != store.ClaimCaptureSeconds {
				t.Fatal("capture margin", seconds, start, claim-worst)
			}
			p := executor.Profile{Version: executor.ProfileVersion, MaxSeconds: seconds}
			// The Pod outlives the claim, and the command outlives it by the handoff.
			if executor.PodDeadlineSeconds(p)+start-claim < 160 || int(CommandLifetime(seconds, start)/time.Second)-claim < HandoffSeconds {
				t.Fatal("pod or command inside the claim", seconds, start)
			}
		}
	}
}

func TestStartSecondsFollowTheInstalledToolchain(t *testing.T) {
	t.Cleanup(func() { project.SetInstalled(nil) })
	m := project.Manifest{Version: project.ManifestVersion, Repository: "example/service", BaseBranch: "main",
		Verification: &project.Verification{Image: "registry.example/go@sha256:" + strings.Repeat("a", 64), Command: []string{"go", "test", "./..."},
			TimeoutSeconds: 60, CPU: "1", Memory: "1Gi", EphemeralStorage: "1Gi", Network: "none", Result: project.Result{ExitCode: true},
			Repeat: 1, TestGlobs: []string{"**/*_test.go"}}}
	project.SetInstalled(&m)
	if StartSecondsFor("example/service", m.Digest()) != 0 || StartSecondsFor(project.Homedir, "") != 0 {
		t.Fatal("start without a toolchain")
	}
	m.Generation = &project.Generation{Toolchain: &project.Toolchain{Root: "/usr/local/go", Path: []string{"bin"}}}
	project.SetInstalled(&m)
	if StartSecondsFor("example/service", m.Digest()) != executor.ToolchainStartSeconds || StartSecondsFor("example/other", m.Digest()) != 0 {
		t.Fatal("start with a toolchain")
	}
	// A command signed with that lifetime passes the assignment bound.
	expires := time.Now().Add(CommandLifetime(900, StartSecondsFor("example/service", m.Digest())))
	if expires.After(time.Now().Add(time.Hour)) {
		t.Fatal("command beyond the assignment bound")
	}
}
