package execution

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// A repair child's own window is a full generation lifetime from its
// derivation, at most MaxRepairWindow, never the remainder of its parent's.
func TestRepairExpiry(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	for _, c := range []struct {
		seconds, start int
		want           time.Duration
	}{
		{600, 0, 22*time.Minute + 20*time.Second},
		{900, 0, 27*time.Minute + 20*time.Second},
		{900, store.MaxStartSeconds, 27*time.Minute + 20*time.Second + time.Duration(store.MaxStartSeconds)*time.Second},
		{900, 1 << 30, 27*time.Minute + 20*time.Second + time.Duration(store.MaxStartSeconds)*time.Second},
		{1800, 0, 42*time.Minute + 20*time.Second},
		{1800, store.MaxStartSeconds, 47*time.Minute + 20*time.Second},
	} {
		want := min(c.want, MaxRepairWindow)
		if got := time.UnixMilli(RepairExpiry(now, c.seconds, c.start, 0)).Sub(now); got != want {
			t.Fatal("window", c.seconds, c.start, got, want)
		}
	}
	if MaxRepairWindow >= time.Hour {
		t.Fatal("a repair window must stay below every verifier's one-hour bound")
	}
	// The claim's whole overhead: readiness, launcher start and capture.
	if RepairStartSeconds(0) != 260 || RepairStartSeconds(-3) != 260 || RepairStartSeconds(1<<30) != 260+store.MaxStartSeconds ||
		RepairStartSeconds(0) != store.ClaimOverheadSeconds {
		t.Fatal("start seconds")
	}
}
