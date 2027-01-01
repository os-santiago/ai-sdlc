package deliveryflow

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

const releasedOrder = "pipeline-run,pipeline-run=succeeded,release,release=succeeded"

const deployedOrder = "patch,patch=succeeded,rollout,rollout=succeeded,smoke,smoke=succeeded"

// gated turns the approval gate on with a one-hour deadline.
func (h *harness) gated() *harness {
	h.c.Settings.ApprovalRequired, h.c.Settings.ApprovalTimeout = true, time.Hour
	return h
}

// With the gate off (the default), a delivery is exactly what it was: no
// approval effect, no hold, the same states and effects, and the approval
// reads leave an idle poll idle.
func TestApprovalGateOffLeavesDeliveryUnchanged(t *testing.T) {
	h := newHarness(t)
	state, run := h.deliverVillains(t)
	if state != "delivery-succeeded" || run.State != store.DeliverySucceeded || h.order() != releasedOrder+","+deployedOrder {
		t.Fatal(state, run, h.order())
	}
	if state, err := h.c.PollOnce(context.Background()); err != nil || state != "delivery-idle" {
		t.Fatal("idle poll", state, err)
	}
}

// With the gate on, a released run is held before the patch: the approval
// effect names the released image, the run holds no claim at stage deploy,
// nothing is patched, and every poll reports the hold (logged once).
func TestApprovalGateHoldsBeforeThePatch(t *testing.T) {
	h := newHarness(t).gated()
	lines := h.logged()
	state, run := h.deliverVillains(t)
	if state != "delivery-awaiting-approval" || run.State != store.DeliveryAwaitingApproval || run.Stage != store.StageDeploy || run.Token != "" {
		t.Fatal(state, run)
	}
	if h.order() != releasedOrder+",approval,hold" || h.journal.intents[run.ID][store.EffectApproval].Image != newImage {
		t.Fatal("hold effects", h.order(), h.journal.intents[run.ID])
	}
	for poll := 0; poll < 3; poll++ {
		h.clock = h.clock.Add(time.Minute)
		if state, err := h.c.PollOnce(context.Background()); err != nil || state != "delivery-awaiting-approval" {
			t.Fatal(poll, state, err)
		}
	}
	if len(h.cluster.patches) != 0 || len(h.pipelines.created) != 1 || h.order() != releasedOrder+",approval,hold" {
		t.Fatal("a held run sent an effect", h.cluster.patches, h.order())
	}
	held := 0
	for _, line := range *lines {
		if strings.HasPrefix(line, "delivery-awaiting-approval module=rest-villains run="+run.ID+" since=") && strings.HasSuffix(line, " approved=false") {
			held++
		}
	}
	if held != 1 {
		t.Fatalf("hold log %q", *lines)
	}
}

// An approval resumes the held run at the patch with the image it released:
// no second build or release, and the delivery is verified as usual.
func TestApprovedRunResumesAtThePatch(t *testing.T) {
	h := newHarness(t).gated()
	_, run := h.deliverVillains(t)
	if !h.journal.approve(run.ID) {
		t.Fatal("not held")
	}
	state, err := h.c.PollOnce(context.Background())
	if err != nil || state != "delivery-succeeded" || run.State != store.DeliverySucceeded || run.Stage != store.StageProductionVerify {
		t.Fatal(state, err, run)
	}
	if h.order() != releasedOrder+",approval,hold,approval=succeeded,"+deployedOrder || len(h.pipelines.created) != 1 || len(h.registry.calls) != 1 {
		t.Fatal("resume effects", h.order(), len(h.pipelines.created), h.registry.calls)
	}
	if h.cluster.running != newDigest {
		t.Fatal("production does not run the approved image", h.cluster.running)
	}
	if state, err := h.c.PollOnce(context.Background()); err != nil || state != "delivery-idle" {
		t.Fatal("idle after resume", state, err)
	}
}

// A hold that no approval answers before the deadline is stopped safely:
// the approval effect fails approval-expired and nothing is patched.
func TestUnapprovedHoldExpiresSafely(t *testing.T) {
	h := newHarness(t).gated()
	_, run := h.deliverVillains(t)
	h.clock = h.clock.Add(59 * time.Minute)
	if state, _ := h.c.PollOnce(context.Background()); state != "delivery-awaiting-approval" {
		t.Fatal("expired early", state)
	}
	h.clock = h.clock.Add(time.Minute)
	state, err := h.c.PollOnce(context.Background())
	if err != nil || state != "delivery-stopped-approval-expired" || run.State != store.DeliveryStopped || run.Reason != store.ApprovalExpired {
		t.Fatal(state, err, run)
	}
	if h.order() != releasedOrder+",approval,hold,approval=failed:approval-expired" || len(h.cluster.patches) != 0 {
		t.Fatal("expiry effects", h.order(), h.cluster.patches)
	}
	// A late approval names no held run.
	if h.journal.approve(run.ID) {
		t.Fatal("an expired hold was approved")
	}
}

// The hold is journal state: a restarted controller (a new process, the same
// journal) still holds the run, and resumes it once approved, even with the
// gate turned off since. Approving twice changes nothing.
func TestApprovalHoldSurvivesARestart(t *testing.T) {
	h := newHarness(t).gated()
	_, run := h.deliverVillains(t)
	restarted := *h.c
	restarted.Settings.ApprovalRequired = false
	h.c = &restarted
	if state, err := h.c.PollOnce(context.Background()); err != nil || state != "delivery-awaiting-approval" || run.State != store.DeliveryAwaitingApproval {
		t.Fatal("hold lost on restart", state, err, run)
	}
	if !h.journal.approve(run.ID) || !h.journal.approve(run.ID) {
		t.Fatal("approval")
	}
	if state, err := h.c.PollOnce(context.Background()); err != nil || state != "delivery-succeeded" {
		t.Fatal(state, err)
	}
	if strings.Count(h.order(), "approval=succeeded") != 1 || strings.Count(h.order(), "patch,") != 1 {
		t.Fatal("approved twice", h.order())
	}
}

// A held run frees the single delivery loop: the next poll claims another
// module, which reaches its own hold; each is resumed on its own approval.
func TestHeldRunDoesNotBlockOtherModules(t *testing.T) {
	h := newHarness(t).gated()
	merge := "merge-" + strings.Repeat("a", 64)
	h.journal.addMerge(merge, []string{"pom.xml"}, nil)
	state, err := h.c.PollOnce(context.Background())
	villains := h.runOf(merge, "rest-villains")
	if err != nil || state != "delivery-awaiting-approval" || villains.State != store.DeliveryAwaitingApproval {
		t.Fatal(state, err, villains)
	}
	// The other module is claimed while the first waits (the fake builds
	// only rest-villains images, so its build fails: it was claimed).
	state, err = h.c.PollOnce(context.Background())
	if heroes := h.runOf(merge, "rest-heroes"); err != nil || state != "delivery-failed-image-push-failed" || heroes.State != store.DeliveryFailed {
		t.Fatal("the other module was not claimed", state, err, heroes)
	}
	h.journal.approve(villains.ID)
	if state, err := h.c.PollOnce(context.Background()); err != nil || state != "delivery-succeeded" || villains.State != store.DeliverySucceeded {
		t.Fatal("approved module", state, err, villains)
	}
}

// The claim-time checks run again on resume: a module the manifest dropped
// while it waited is stopped, never patched.
func TestResumeChecksTheScopeAgain(t *testing.T) {
	h := newHarness(t).gated()
	_, run := h.deliverVillains(t)
	h.journal.approve(run.ID)
	h.installed.Delivery.Modules = h.installed.Delivery.Modules[1:]
	state, err := h.c.PollOnce(context.Background())
	if err != nil || state != "delivery-stopped-module-unknown" || len(h.cluster.patches) != 0 {
		t.Fatal(state, err, h.cluster.patches)
	}
	if !strings.HasSuffix(h.order(), ",approval=succeeded") {
		t.Fatal(h.order())
	}
}

// A quarantine of the module holds an approved run too.
func TestQuarantineHoldsAnApprovedRun(t *testing.T) {
	h := newHarness(t).gated()
	_, run := h.deliverVillains(t)
	h.journal.approve(run.ID)
	h.quarantine("rest-villains")
	if state, err := h.c.PollOnce(context.Background()); err != nil || state != "delivery-awaiting-approval" || run.State != store.DeliveryAwaitingApproval || len(h.cluster.patches) != 0 {
		t.Fatal(state, err, run)
	}
}
