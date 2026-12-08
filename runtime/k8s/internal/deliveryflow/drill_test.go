package deliveryflow

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

const drillID = "5d0f3c1e-8a6b-4c2d-9e1f-0a1b2c3d4e5f"

// drillRolledBack is the effect order of a drilled delivery: the real smoke
// passed, the drill failed, the real rollback and its verified recovery.
const drillRolledBack = deliveredUntilSmoke + ",drill=failed:drill-smoke-failed,rollback,rollback=succeeded,recovery,recovery=succeeded"

// probedImages records the image digest every smoke request reached.
func probedImages(h *harness) *[]string {
	var images []string
	h.prober.status = func(url, image string) int {
		images = append(images, image)
		return 200
	}
	return &images
}

// An armed drill turns the release's passing smoke checks into a recorded
// drill failure: the real rollback restores the previous image by digest and
// real smoke checks against the restored revision pass, so the run ends
// rolled-back with the cause drill-smoke-failed, and the drill is consumed.
func TestDrillRollsBackAndVerifiesThePreviousImage(t *testing.T) {
	h := newHarness(t)
	var lines []string
	h.c.Log = func(s string) { lines = append(lines, s) }
	images := probedImages(h)
	h.journal.arm(drillID, "rest-villains", time.Hour)
	state, run := h.deliverVillains(t)
	if state != "delivery-failed-rolled-back" || run.State != store.DeliveryFailed || run.Reason != "rolled-back" || run.Cause != store.DrillSmokeFailed ||
		run.Stage != store.StageProductionVerify {
		t.Fatal(state, run, h.order())
	}
	if got := h.order(); got != drillRolledBack {
		t.Fatal("effects", got)
	}
	// Two patches: the release, then the previous image by digest.
	if len(h.cluster.patches) != 2 || h.cluster.deployment.Containers[1].Image != oldImage || h.cluster.running != digestOf(oldImage) {
		t.Fatal("not rolled back to the previous image", len(h.cluster.patches), h.cluster.deployment.Containers[1].Image)
	}
	// The real smoke checks reached the released image first, then (the
	// recovery) the restored one, and the last round passed against it.
	if len(*images) < 4 || (*images)[0] != newDigest || (*images)[len(*images)-1] != digestOf(oldImage) {
		t.Fatal("smoke rounds", *images)
	}
	if h.journal.drills[0].run != run.ID {
		t.Fatal("drill not consumed by the run")
	}
	found := false
	for _, line := range lines {
		found = found || line == "delivery-drill-injected module=rest-villains drill="+drillID+" run="+run.ID
	}
	if !found {
		t.Fatal("no drill log line", lines)
	}
}

// Without an armed drill of the module, delivery is unchanged; a drill of
// another module stays armed.
func TestDrillNotArmedLeavesDeliveryUnchanged(t *testing.T) {
	for name, arm := range map[string]func(*harness){
		"none":         func(*harness) {},
		"other module": func(h *harness) { h.journal.arm(drillID, "rest-heroes", time.Hour) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			arm(h)
			state, run := h.deliverVillains(t)
			if state != "delivery-succeeded" || run.State != store.DeliverySucceeded || h.order() != deliveredUntilSmoke || len(h.cluster.patches) != 1 {
				t.Fatal(state, run, h.order())
			}
			for _, d := range h.journal.drills {
				if d.run != "" {
					t.Fatal("another module's drill was consumed")
				}
			}
		})
	}
}

// A real smoke failure while a drill is armed wins: the run rolls back with
// smoke-failed, no drill effect is recorded and the drill stays armed for a
// later run, which consumes it exactly once.
func TestDrillNeverMasksARealFailure(t *testing.T) {
	h := newHarness(t)
	h.prober.status = func(url, image string) int {
		if image == newDigest {
			return 503
		}
		return 200
	}
	h.journal.arm(drillID, "rest-villains", time.Hour)
	_, run := h.deliverVillains(t)
	if run.State != store.DeliveryFailed || run.Reason != "rolled-back" || run.Cause != "smoke-failed" {
		t.Fatal(run, h.order())
	}
	if got := h.order(); strings.Contains(got, "drill") || !strings.Contains(got, "smoke=failed:smoke-failed,rollback") {
		t.Fatal("effects", got)
	}
	if h.journal.drills[0].run != "" {
		t.Fatal("a real failure consumed the drill")
	}
	// The next merge of the module passes its real smoke checks and uses
	// the drill; the one after it delivers normally.
	h.prober.status = nil
	next := func(merge string) *store.DeliveryRun {
		t.Helper()
		h.journal.order = nil
		h.journal.addMerge(merge, []string{"rest-villains/src/main/java/Villain.java"}, nil)
		if _, err := h.c.PollOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		return h.journal.runs[len(h.journal.runs)-1]
	}
	second := next("merge-" + strings.Repeat("b", 64))
	if second.Cause != store.DrillSmokeFailed || h.order() != drillRolledBack || h.journal.drills[0].run != second.ID {
		t.Fatal("second run", second, h.order())
	}
	third := next("merge-" + strings.Repeat("c", 64))
	if third.State != store.DeliverySucceeded || h.order() != deliveredUntilSmoke {
		t.Fatal("a drill was used twice", third, h.order())
	}
}

// An expired drill is never used.
func TestDrillExpires(t *testing.T) {
	h := newHarness(t)
	// The build and rollout take at least one poll interval.
	h.journal.arm(drillID, "rest-villains", time.Second)
	state, run := h.deliverVillains(t)
	if state != "delivery-succeeded" || run.State != store.DeliverySucceeded || h.order() != deliveredUntilSmoke || h.journal.drills[0].run != "" {
		t.Fatal(state, run, h.order())
	}
}

// With a soak window, the drill fails the release before the soak starts.
func TestDrillPrecedesTheSoak(t *testing.T) {
	h := newSoakHarness(t, 60)
	h.journal.arm(drillID, "rest-villains", time.Hour)
	_, run := h.deliverVillains(t)
	if run.Cause != store.DrillSmokeFailed || h.order() != drillRolledBack {
		t.Fatal(run, h.order())
	}
}

// A drill whose rollback cannot be verified is a real finding: the run is
// quarantined (recovery-failed) and keeps the drill as its cause.
func TestDrillWithAFailedRecoveryQuarantines(t *testing.T) {
	h := newHarness(t)
	h.prober.status = func(url, image string) int {
		if image == digestOf(oldImage) {
			return 500
		}
		return 200
	}
	h.journal.arm(drillID, "rest-villains", time.Hour)
	_, run := h.deliverVillains(t)
	if run.State != store.DeliveryQuarantined || run.Reason != "recovery-failed" || run.Cause != store.DrillSmokeFailed {
		t.Fatal(run, h.order())
	}
	if got := h.order(); got != deliveredUntilSmoke+",drill=failed:drill-smoke-failed,rollback,rollback=succeeded,recovery,recovery=failed:smoke-failed" {
		t.Fatal(got)
	}
}

// A journal failure while consuming the drill sends nothing more: no
// rollback and no finish; the claim lapses and recovery ends the run.
func TestDrillJournalFailureStopsSafely(t *testing.T) {
	h := newHarness(t)
	h.journal.drillErr = store.ErrDelivery
	h.journal.arm(drillID, "rest-villains", time.Hour)
	state, run := h.deliverVillains(t)
	if state != "delivery-claim-lost" || run.State != store.DeliveryClaimed || h.order() != deliveredUntilSmoke || len(h.cluster.patches) != 1 {
		t.Fatal(state, run, h.order())
	}
}
