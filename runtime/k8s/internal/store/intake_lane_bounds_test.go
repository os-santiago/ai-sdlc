package store

import (
	"testing"
	"time"
)

// Every busy branch of the lane check is bounded, and the bounds keep their
// order: a stop settles first, a slow hand-off or the merge loop's retries
// are not mistaken for a stop, and planning gets both of its hand-offs.
func TestLaneBoundsCoverTheirHandOffs(t *testing.T) {
	var mergeWaits time.Duration
	for _, d := range MergeRetryWaits {
		mergeWaits += d
	}
	if LaneSettle >= LaneMaxIdle || LaneMaxIdle < OutboxRetryHorizon || LaneMaxIdle < mergeWaits ||
		LanePlanningHorizon < 2*OutboxRetryHorizon || LaneDeliveryMax < LaneMaxIdle || LaneMergeWait < LaneDeliveryMax || LaneHistory < LaneMergeWait || LaneSettle <= 90*time.Second {
		t.Fatal("lane bounds out of order", LaneSettle, LaneMaxIdle, OutboxRetryHorizon, mergeWaits, LanePlanningHorizon, LaneDeliveryMax, LaneMergeWait, LaneHistory)
	}
}
