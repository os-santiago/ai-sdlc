package podtransport

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// The lifecycle claim reserves each bound the worker runs under it (#775):
// the Pod's readiness budget, the launcher's start wait and baseline, and the
// export inside the capture margin. A change to any of them must move the
// claim with it.
func TestLifecycleClaimReservesEveryBoundItCovers(t *testing.T) {
	if StartBudget != time.Duration(store.ClaimReadinessSeconds)*time.Second {
		t.Fatal("readiness budget outside the claim", StartBudget, store.ClaimReadinessSeconds)
	}
	if executor.StartWait+executor.BaselineBound != time.Duration(store.ClaimLauncherSeconds)*time.Second {
		t.Fatal("launcher start outside the claim", executor.StartWait+executor.BaselineBound, store.ClaimLauncherSeconds)
	}
	if executor.CaptureSeconds != store.ClaimCaptureSeconds {
		t.Fatal("repair capture margin differs from the claim's", executor.CaptureSeconds, store.ClaimCaptureSeconds)
	}
	if ExportBound >= time.Duration(store.ClaimCaptureSeconds)*time.Second {
		t.Fatal("export outside the capture margin", ExportBound, store.ClaimCaptureSeconds)
	}
	// A toolchain's extra readiness is the start the claim adds for it.
	if executor.ToolchainStartSeconds > store.MaxStartSeconds {
		t.Fatal("toolchain start beyond the claim's start bound")
	}
}
