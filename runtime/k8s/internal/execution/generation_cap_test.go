package execution

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// The 1,800 s generation maximum (#986) is one bound: the store's lifecycle
// binding admits exactly the executor's profile maximum.
func TestGenerationMaximumIsOneBound(t *testing.T) {
	if store.MaxGenerationSeconds != executor.MaxGenerationSeconds || executor.MaxGenerationSeconds != 1800 {
		t.Fatal("generation maximum", store.MaxGenerationSeconds, executor.MaxGenerationSeconds)
	}
}

// A repair child derived at the 1,800 s maximum gets its whole generation
// budget: its window (CommandLifetime, even with the longest toolchain
// start) stays below MaxRepairWindow, so RepairExpiry does not cut it, and
// the launcher's cut (RepairGenerationSeconds) keeps the capture margin
// before that expiry. A child whose expiry was cut (an external review
// round's deadline) gets the rest minus that margin, and none at the margin.
func TestRepairChildWindowAtTheGenerationMaximum(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	for _, start := range []int{0, executor.ToolchainStartSeconds, store.MaxStartSeconds} {
		lifetime := CommandLifetime(executor.MaxGenerationSeconds, start)
		if lifetime >= MaxRepairWindow || lifetime >= time.Hour {
			t.Fatal("child window cut or beyond the verifier bound", start, lifetime)
		}
		expires := RepairExpiry(now, executor.MaxGenerationSeconds, start, 0)
		if time.UnixMilli(expires).Sub(now) != lifetime {
			t.Fatal("child window", start)
		}
		// The child's generation starts after its handoff, readiness and the
		// launcher's start; the budget still fits before the expiry.
		started := now.Add(time.Duration(HandoffSeconds+RepairStartSeconds(start)-executor.CaptureSeconds) * time.Second)
		if seconds, ok := executor.RepairGenerationSeconds(executor.MaxGenerationSeconds, expires, started); !ok || seconds != executor.MaxGenerationSeconds {
			t.Fatal("child generation budget", start, seconds, ok)
		}
	}
	cut := now.Add(20 * time.Minute).UnixMilli()
	if seconds, ok := executor.RepairGenerationSeconds(executor.MaxGenerationSeconds, cut, now); !ok || seconds != 20*60-executor.CaptureSeconds {
		t.Fatal("cut child budget", seconds, ok)
	}
	if _, ok := executor.RepairGenerationSeconds(executor.MaxGenerationSeconds, now.Add(time.Duration(executor.CaptureSeconds)*time.Second).UnixMilli(), now); ok {
		t.Fatal("a child without generation time started")
	}
}
