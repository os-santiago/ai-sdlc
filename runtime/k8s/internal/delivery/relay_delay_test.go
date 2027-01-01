package delivery

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

func TestRetriesCoverATargetThatIsStillStarting(t *testing.T) {
	var total time.Duration
	for _, d := range retryDelays {
		total += d
	}
	if len(retryDelays) != 7 || retryDelays[0] != time.Second || total < 15*time.Minute || total >= 20*time.Minute {
		t.Fatal("eight attempts must fit the 20-minute command lifetime, retrying quickly first", total)
	}
}

// The repository lane check bounds a signed hand-off by
// store.OutboxRetryHorizon: the relay's whole retry schedule, plus the last
// attempt's lease, must fit inside it.
func TestRetriesFitTheLaneHandOffHorizon(t *testing.T) {
	total := 30 * time.Second
	for _, d := range retryDelays {
		total += d
	}
	if total > store.OutboxRetryHorizon {
		t.Fatal("the relay retries past the lane check's hand-off horizon", total, store.OutboxRetryHorizon)
	}
}
