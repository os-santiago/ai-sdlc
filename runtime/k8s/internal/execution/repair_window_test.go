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
	} {
		want := min(c.want, MaxRepairWindow)
		if got := time.UnixMilli(RepairExpiry(now, c.seconds, c.start)).Sub(now); got != want {
			t.Fatal("window", c.seconds, c.start, got, want)
		}
	}
	if MaxRepairWindow >= time.Hour {
		t.Fatal("a repair window must stay below every verifier's one-hour bound")
	}
	if RepairStartSeconds(0) != 120 || RepairStartSeconds(-3) != 120 || RepairStartSeconds(1<<30) != 120+store.MaxStartSeconds {
		t.Fatal("start seconds")
	}
}
