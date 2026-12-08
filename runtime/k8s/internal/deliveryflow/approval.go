package deliveryflow

import (
	"context"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// The optional approval gate before the production patch
// (docs/operations/delivery-controller.md#approval-gate, migration 0065).
//
// With Settings.ApprovalRequired, a run that built and released its image
// enters stage deploy, records the approval effect (intent: the released
// image, the hold start) and parks as awaiting-approval: the claim is
// released, nothing is patched, the single delivery loop goes on with other
// modules, and the hold survives a restart (it is journal state). An
// operator approves exactly that run and image (delivery-controller
// approve-delivery, an immutable journal row). ResumeDelivery then claims the
// run again and the controller patches the released image; a hold that no
// approval answers within Settings.ApprovalTimeout is claimed the same way
// and stopped safely (approval-expired), with nothing patched. A newer merge
// of the module supersedes a held run like a queued one.

// DefaultApprovalTimeout is the approval deadline when none is configured.
const DefaultApprovalTimeout = 24 * time.Hour

// hold parks the claimed, released run for an approval and returns
// awaiting-approval.
func (c *Controller) hold(ctx context.Context, run *store.DeliveryRun, image string) (string, error) {
	if err := c.Journal.AdvanceDelivery(ctx, run, store.StageDeploy); err != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	if err := c.Journal.BeginDeliveryEffect(ctx, run, store.EffectApproval, store.DeliveryIntent{Image: image}); err != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	// A hold that cannot be written leaves the claim to lapse: recovery
	// stops the run (expired), and nothing was patched.
	if err := c.Journal.HoldDelivery(ctx, run); err != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	return store.DeliveryAwaitingApproval, nil
}

// resume finishes a run ResumeDelivery claimed from its hold: an expired
// hold is stopped safely; an approved one completes its approval effect,
// passes the claim-time checks again (scope, module, merged record) and
// patches the image it released.
func (c *Controller) resume(ctx context.Context, inst Installed, run *store.DeliveryRun) (string, error) {
	if run.Approval != store.ApprovalApproved {
		if c.complete(ctx, run, store.EffectApproval, failed(store.ApprovalExpired)) != nil {
			return "claim-lost", ErrDeliveryFlow
		}
		return c.finish(ctx, run, store.DeliveryStopped, store.ApprovalExpired, "")
	}
	if c.complete(ctx, run, store.EffectApproval, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded}) != nil {
		return "claim-lost", ErrDeliveryFlow
	}
	// The manifest, the policy or the pinned registry may have changed
	// while the run waited.
	module, ok := inst.Delivery.Module(run.Module)
	if reason := c.guard(inst); reason != "" || run.Repository != inst.Repository {
		if reason == "" {
			reason = "environment-mismatch"
		}
		return c.finish(ctx, run, store.DeliveryStopped, reason, "")
	}
	if !ok {
		return c.finish(ctx, run, store.DeliveryStopped, "module-unknown", "")
	}
	reason, _, err := c.verifySource(ctx, inst, run)
	switch {
	case err != nil:
		return "claim-lost", ErrDeliveryFlow
	case reason != "":
		return c.finish(ctx, run, store.DeliveryStopped, reason, "")
	}
	if ImageDigest(run.Image, c.Settings.Registry+"/"+module.Name) == "" {
		return c.finish(ctx, run, store.DeliveryStopped, "registry-mismatch", "")
	}
	return c.deploy(ctx, inst, module, run, run.Image)
}
