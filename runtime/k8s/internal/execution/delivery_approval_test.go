package execution

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowconsole"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

func approvalImage(module string) string {
	return "registry.ai-sdlc-delivery.svc.cluster.local:5000/" + module + "@sha256:" + strings.Repeat("d", 64)
}

// releaseAndHold claims the queued run of module, records its build and
// release, enters deploy with the approval effect and parks it.
func (d deliveryFixture) releaseAndHold(t *testing.T, module string) store.DeliveryRun {
	t.Helper()
	run := d.release(t, module)
	d.hold(t, &run)
	return run
}

// release claims the queued run of module and records its build and
// release; the run stays claimed at stage deploy.
func (d deliveryFixture) release(t *testing.T, module string) store.DeliveryRun {
	t.Helper()
	ctx := context.Background()
	run, ok, err := d.delivery.ClaimDelivery(ctx, time.Minute)
	if err != nil || !ok || run.Module != module {
		t.Fatal("claim", run.Module, ok, err)
	}
	image := approvalImage(module)
	step := func(kind string, outcome store.DeliveryOutcome) {
		t.Helper()
		if err := d.delivery.BeginDeliveryEffect(ctx, &run, kind, store.DeliveryIntent{Image: image}); err != nil {
			t.Fatal(kind, err)
		}
		if err := d.delivery.CompleteDeliveryEffect(ctx, &run, kind, outcome); err != nil {
			t.Fatal(kind, err)
		}
	}
	step(store.EffectPipelineRun, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded, Image: image})
	if err := d.delivery.AdvanceDelivery(ctx, &run, store.StageRelease); err != nil {
		t.Fatal(err)
	}
	step(store.EffectRelease, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded, Image: image, Record: []byte(`{"version":"ai-sdlc.delivery-release/v1","signed":false}`)})
	if err := d.delivery.AdvanceDelivery(ctx, &run, store.StageDeploy); err != nil {
		t.Fatal(err)
	}
	// An effect's image never changes once recorded.
	if err := d.delivery.CompleteDeliveryEffect(ctx, &run, store.EffectRelease, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded}); err == nil {
		t.Fatal("a completed effect completed again")
	}
	// Not even the owner (fixture admin, no row security) rewrites it.
	if _, err := d.f.Admin.Pool.ExecContext(ctx, `UPDATE delivery_effects SET image=$2 WHERE run_id=$1 AND kind='release'`, run.ID, approvalImage("other")); err == nil ||
		!strings.Contains(err.Error(), "image is immutable") {
		t.Fatal("an effect image was rewritten", err)
	}
	return run
}

// hold records the approval effect of the released run and parks it.
func (d deliveryFixture) hold(t *testing.T, run *store.DeliveryRun) {
	t.Helper()
	ctx := context.Background()
	image := approvalImage(run.Module)
	// Without the approval effect, the journal refuses the hold.
	if err := d.delivery.HoldDelivery(ctx, run); err == nil {
		t.Fatal("a hold without an approval effect")
	}
	if err := d.delivery.BeginDeliveryEffect(ctx, run, store.EffectApproval, store.DeliveryIntent{}); err == nil {
		t.Fatal("an approval effect without its image")
	}
	if err := d.delivery.BeginDeliveryEffect(ctx, run, store.EffectApproval, store.DeliveryIntent{Image: image}); err != nil {
		t.Fatal(err)
	}
	if err := d.delivery.HoldDelivery(ctx, run); err != nil {
		t.Fatal("hold", err)
	}
	if s, _ := d.delivery.ReadDeliveryRun(ctx, run.ID); s.State != store.DeliveryAwaitingApproval || s.Stage != store.StageDeploy {
		t.Fatal("not held", s)
	}
}

// A held run holds no claim and survives a restarted controller; it is
// claimed again only once approved, for the image its hold names; the
// approval is recorded once with who and why; and the journal itself never
// lets the held run patch or succeed its approval without one.
func TestDeliveryApprovalHoldsTheRunUntilApproved(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	if err := d.delivery.EnqueueDelivery(ctx, d.source, []store.DeliveryPlan{{Module: "rest-heroes"}}); err != nil {
		t.Fatal(err)
	}
	held := d.releaseAndHold(t, "rest-heroes")
	// The old claim is gone: nothing more is written under it.
	if err := d.delivery.BeginDeliveryEffect(ctx, &held, store.EffectPatch, store.DeliveryIntent{}); !errors.Is(err, store.ErrDeliveryClaimLost) {
		t.Fatal("a held run wrote under its old claim", err)
	}
	if _, ok, err := d.delivery.ClaimDelivery(ctx, time.Minute); err != nil || ok {
		t.Fatal("a held run was claimed as queued", ok, err)
	}
	if _, ok, err := d.delivery.ResumeDelivery(ctx, time.Minute, time.Hour); err != nil || ok {
		t.Fatal("an unapproved hold was resumed", ok, err)
	}
	if n, err := d.delivery.RecoverDeliveries(ctx); err != nil || n != 0 {
		t.Fatal("recovery ended a hold", n, err)
	}
	// A restarted controller (a new connection) still sees the hold.
	restarted := d.reopenDelivery(t)
	holds, err := restarted.DeliveryApprovals(ctx, d.source.Repository)
	if err != nil || len(holds) != 1 || holds[0].RunID != held.ID || holds[0].Image != approvalImage("rest-heroes") || holds[0].ApprovedAt != nil || holds[0].Since.IsZero() {
		t.Fatal("holds", holds, err)
	}
	// The console reads a held run even when it started before its window.
	if later, err := store.ReadFlowJournal(ctx, d.console, time.Now().Add(time.Hour), 1000); err != nil || !hasRun(later, held.ID) ||
		!hasOuter(flowconsole.Derive(later, flowconsole.DeriveOptions{}), flowconsole.OuterStepApproval, flowevent.KindBlocked, flowconsole.DiagnosticAwaitingApproval) {
		t.Fatal("held run outside the window", err)
	}
	// Only a held run is approved, and only for its own image.
	if _, err := restarted.ApproveDelivery(ctx, d.source.Repository, "delivery-"+strings.Repeat("0", 64), "change-board", "CHG-1", time.Hour); !errors.Is(err, store.ErrDeliveryNotAwaitingApproval) {
		t.Fatal("approval of an unknown run", err)
	}
	// Only a run of the installed repository is approved.
	if _, err := restarted.ApproveDelivery(ctx, "other-org/other-repo", held.ID, "change-board", "CHG-1", time.Hour); !errors.Is(err, store.ErrDeliveryNotAwaitingApproval) {
		t.Fatal("approval outside the installed repository", err)
	}
	if _, err := restarted.Pool.ExecContext(ctx, `INSERT INTO delivery_approvals(run_id,image,actor,note) VALUES($1,$2,'change-board','forged')`,
		held.ID, approvalImage("rest-villains")); err == nil {
		t.Fatal("an approval of another image was admitted")
	}
	for _, bad := range [][2]string{{"", "note"}, {"change board", "note"}, {"change-board", ""}, {"change-board", "line\nbreak"}} {
		if _, err := restarted.ApproveDelivery(ctx, d.source.Repository, held.ID, bad[0], bad[1], time.Hour); err == nil {
			t.Fatal("approval accepted", bad)
		}
	}
	first, err := restarted.ApproveDelivery(ctx, d.source.Repository, held.ID, "change-board", "CHG-1234 approved", time.Hour)
	if err != nil || !first.Recorded || first.Image != approvalImage("rest-heroes") || first.Module != "rest-heroes" || first.Repository != d.source.Repository {
		t.Fatal("approval", first, err)
	}
	again, err := restarted.ApproveDelivery(ctx, d.source.Repository, held.ID, "someone-else", "again", time.Hour)
	if err != nil || again.Recorded || !again.ApprovedAt.Equal(first.ApprovedAt) {
		t.Fatal("approval not idempotent", again, err)
	}
	var actor, note string
	if err := d.f.Admin.Pool.QueryRowContext(ctx, `SELECT actor,note FROM delivery_approvals WHERE run_id=$1`, held.ID).Scan(&actor, &note); err != nil ||
		actor != "change-board" || note != "CHG-1234 approved" {
		t.Fatal("approval record", actor, note, err)
	}
	// No role updates or deletes an approval.
	if _, err := restarted.Pool.ExecContext(ctx, `UPDATE delivery_approvals SET note='rewritten' WHERE run_id=$1`, held.ID); err == nil {
		t.Fatal("an approval was rewritten")
	}
	if _, err := d.console.Pool.ExecContext(ctx, `SELECT run_id FROM delivery_approvals`); err == nil {
		t.Fatal("the console reads approvals")
	}
	resumed, ok, err := restarted.ResumeDelivery(ctx, time.Minute, time.Hour)
	if err != nil || !ok || resumed.ID != held.ID || resumed.Approval != store.ApprovalApproved || resumed.Image != approvalImage("rest-heroes") ||
		resumed.State != store.DeliveryClaimed || resumed.Stage != store.StageDeploy || resumed.Token == held.Token {
		t.Fatal("resume", resumed, ok, err)
	}
	if _, ok, _ := restarted.ResumeDelivery(ctx, time.Minute, time.Hour); ok {
		t.Fatal("resumed twice")
	}
	if err := restarted.CompleteDeliveryEffect(ctx, &resumed, store.EffectApproval, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded}); err != nil {
		t.Fatal(err)
	}
	// The patch must name the approved image.
	if err := restarted.BeginDeliveryEffect(ctx, &resumed, store.EffectPatch, store.DeliveryIntent{ResourceName: "rest-heroes", Image: approvalImage("rest-villains")}); err == nil {
		t.Fatal("a held run patched another image than the approved one")
	}
	if err := restarted.BeginDeliveryEffect(ctx, &resumed, store.EffectPatch, store.DeliveryIntent{ResourceName: "rest-heroes", Image: resumed.Image}); err != nil {
		t.Fatal("the approved run cannot patch", err)
	}
	// The flow console sees the hold and its approval (not who or why).
	journal, err := store.ReadFlowJournal(ctx, d.console, time.Now().Add(-time.Hour), 1000)
	if err != nil {
		t.Fatal(err)
	}
	events := flowconsole.Derive(journal, flowconsole.DeriveOptions{})
	if !hasOuter(events, flowconsole.OuterStepApproval, flowevent.KindBlocked, flowconsole.DiagnosticAwaitingApproval) ||
		!hasOuter(events, flowconsole.OuterStepApproval, flowevent.KindProgressed, flowconsole.DiagnosticApproved) {
		t.Fatal("console approval events", events)
	}
}

// A hold whose deadline passed is resumed as expired: it cannot be approved
// any more, the journal refuses its patch and a succeeded approval, and it
// stops safely as approval-expired.
func TestDeliveryApprovalHoldExpiresSafely(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	if err := d.delivery.EnqueueDelivery(ctx, d.source, []store.DeliveryPlan{{Module: "rest-heroes"}}); err != nil {
		t.Fatal(err)
	}
	held := d.releaseAndHold(t, "rest-heroes")
	// The hold started two hours ago (fixture admin).
	if _, err := d.f.Admin.Pool.ExecContext(ctx, `UPDATE delivery_effects SET created_at=created_at-interval '2 hours' WHERE run_id=$1 AND kind='approval'`, held.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.delivery.ApproveDelivery(ctx, d.source.Repository, held.ID, "change-board", "late", time.Hour); !errors.Is(err, store.ErrDeliveryApprovalExpired) {
		t.Fatal("a late approval", err)
	}
	if _, ok, err := d.delivery.ResumeDelivery(ctx, time.Minute, 3*time.Hour); err != nil || ok {
		t.Fatal("resumed before its deadline", ok, err)
	}
	run, ok, err := d.delivery.ResumeDelivery(ctx, time.Minute, time.Hour)
	if err != nil || !ok || run.ID != held.ID || run.Approval != store.ApprovalExpired {
		t.Fatal("expired resume", run, ok, err)
	}
	if err := d.delivery.BeginDeliveryEffect(ctx, &run, store.EffectPatch, store.DeliveryIntent{ResourceName: "rest-heroes"}); err == nil {
		t.Fatal("an unapproved held run patched")
	}
	if err := d.delivery.CompleteDeliveryEffect(ctx, &run, store.EffectApproval, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded}); err == nil {
		t.Fatal("an approval succeeded without an approval")
	}
	if err := d.delivery.CompleteDeliveryEffect(ctx, &run, store.EffectApproval, store.DeliveryOutcome{Outcome: store.OutcomeFailed, Diagnostic: store.ApprovalExpired}); err != nil {
		t.Fatal(err)
	}
	if err := d.delivery.FinishDelivery(ctx, &run, store.DeliveryStopped, store.ApprovalExpired, ""); err != nil {
		t.Fatal(err)
	}
	if s, _ := d.delivery.ReadDeliveryRun(ctx, held.ID); s.State != store.DeliveryStopped || s.Reason != store.ApprovalExpired {
		t.Fatal("expired run", s)
	}
	if _, err := d.delivery.ApproveDelivery(ctx, d.source.Repository, held.ID, "change-board", "after", time.Hour); !errors.Is(err, store.ErrDeliveryNotAwaitingApproval) {
		t.Fatal("approval of a stopped run", err)
	}
}

// A newer merge of the module supersedes a held run like a queued one; the
// journal lets a held run only be claimed again or superseded.
func TestDeliveryNewerMergeSupersedesAHeldRun(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	if err := d.delivery.EnqueueDelivery(ctx, d.source, []store.DeliveryPlan{{Module: "rest-heroes"}}); err != nil {
		t.Fatal(err)
	}
	held := d.releaseAndHold(t, "rest-heroes")
	for _, statement := range []string{
		`UPDATE delivery_runs SET state='queued' WHERE id=$1`,
		`UPDATE delivery_runs SET state='failed',reason='build-failed',finished_at=clock_timestamp() WHERE id=$1`,
		`UPDATE delivery_runs SET stage='production-verify' WHERE id=$1`,
	} {
		if _, err := d.delivery.Pool.ExecContext(ctx, statement, held.ID); err == nil {
			t.Fatal("held run transition admitted", statement)
		}
	}
	newer := d.fakeMerge(t, "merge-"+strings.Repeat("7", 64), d.source.MergedAt.Add(time.Minute))
	if err := d.delivery.EnqueueDelivery(ctx, newer, []store.DeliveryPlan{{Module: "rest-heroes"}}); err != nil {
		t.Fatal(err)
	}
	if s, _ := d.delivery.ReadDeliveryRun(ctx, held.ID); s.State != store.DeliveryStopped || s.Reason != "superseded" {
		t.Fatal("held run not superseded", s)
	}
	if holds, err := d.delivery.DeliveryApprovals(ctx, d.source.Repository); err != nil || len(holds) != 0 {
		t.Fatal("a superseded run still waits", holds, err)
	}
	if _, err := d.delivery.ApproveDelivery(ctx, d.source.Repository, held.ID, "change-board", "too late", time.Hour); !errors.Is(err, store.ErrDeliveryNotAwaitingApproval) {
		t.Fatal("approval of a superseded run", err)
	}
	if run, ok, err := d.delivery.ClaimDelivery(ctx, time.Minute); err != nil || !ok || run.MergeID != newer.MergeID {
		t.Fatal("newer run", run, ok, err)
	}
}

// A run that was still claimed (building) when a newer merge of its module
// was recorded is not superseded by that enqueue, and parks afterwards. It
// must never patch after the newer run: an approval is refused while the
// newer run is queued, the newer run's claim supersedes the held one (with
// the gate on, or turned off since), and the journal refuses its patch once
// a newer run was claimed, held or finished.
func TestDeliveryOlderHeldRunNeverPatchesAfterANewerRun(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	if err := d.delivery.EnqueueDelivery(ctx, d.source, []store.DeliveryPlan{{Module: "rest-heroes"}}); err != nil {
		t.Fatal(err)
	}
	older := d.release(t, "rest-heroes")
	newer := d.fakeMerge(t, "merge-"+strings.Repeat("7", 64), d.source.MergedAt.Add(time.Minute))
	if err := d.delivery.EnqueueDelivery(ctx, newer, []store.DeliveryPlan{{Module: "rest-heroes"}}); err != nil {
		t.Fatal(err)
	}
	newerID := store.DeliveryRunID(newer.MergeID, "rest-heroes")
	if s, _ := d.delivery.ReadDeliveryRun(ctx, older.ID); s.State != store.DeliveryClaimed {
		t.Fatal("a claimed run was superseded by the enqueue", s)
	}
	d.hold(t, &older)
	// While the newer run waits in the queue, the older one is not approved.
	if _, err := d.delivery.ApproveDelivery(ctx, d.source.Repository, older.ID, "change-board", "CHG-1", time.Hour); !errors.Is(err, store.ErrDeliveryNewerRun) {
		t.Fatal("an older held run was approved behind a newer queued one", err)
	}
	// The newer run's claim supersedes the held run in the same transaction.
	claimed, ok, err := d.delivery.ClaimDelivery(ctx, time.Minute)
	if err != nil || !ok || claimed.ID != newerID {
		t.Fatal("newer claim", claimed.ID, ok, err)
	}
	if s, _ := d.delivery.ReadDeliveryRun(ctx, older.ID); s.State != store.DeliveryStopped || s.Reason != "superseded" {
		t.Fatal("the held run was not superseded by the newer claim", s)
	}
	if _, err := d.delivery.ApproveDelivery(ctx, d.source.Repository, older.ID, "change-board", "CHG-1", time.Hour); !errors.Is(err, store.ErrDeliveryNotAwaitingApproval) {
		t.Fatal("approval of a superseded run", err)
	}
	if _, ok, err := d.delivery.ResumeDelivery(ctx, time.Minute, time.Hour); err != nil || ok {
		t.Fatal("a superseded run resumed", ok, err)
	}
}

// Defense in depth: an approved held run that is resumed while a newer run
// of the module has already finished (rows written outside the controller's
// order, for example by an older release) is superseded by the resume, and
// the journal refuses its patch even when claimed.
func TestDeliveryJournalRefusesAnApprovedPatchAfterANewerDelivery(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	if err := d.delivery.EnqueueDelivery(ctx, d.source, []store.DeliveryPlan{{Module: "rest-heroes"}}); err != nil {
		t.Fatal(err)
	}
	held := d.releaseAndHold(t, "rest-heroes")
	if _, err := d.delivery.ApproveDelivery(ctx, d.source.Repository, held.ID, "change-board", "CHG-1", time.Hour); err != nil {
		t.Fatal(err)
	}
	resumed, ok, err := d.delivery.ResumeDelivery(ctx, time.Minute, time.Hour)
	if err != nil || !ok || resumed.Approval != store.ApprovalApproved {
		t.Fatal("resume", resumed, ok, err)
	}
	// A newer delivery of the module succeeded meanwhile (fixture admin).
	newer := d.fakeMerge(t, "merge-"+strings.Repeat("6", 64), d.source.MergedAt.Add(time.Minute))
	if _, err := d.f.Admin.Pool.ExecContext(ctx, `INSERT INTO delivery_runs(id,merge_id,module,repository,issue_number,source_sha,merge_record_sha256,merged_at,state,stage,finished_at)
 VALUES($1,$2,'rest-heroes',$3,$4,$5,$6,$7,'succeeded','production-verify',clock_timestamp())`, store.DeliveryRunID(newer.MergeID, "rest-heroes"), newer.MergeID,
		d.source.Repository, d.source.IssueNumber, d.source.SourceSHA, d.source.MergeRecordSHA256, newer.MergedAt); err != nil {
		t.Fatal(err)
	}
	if err := d.delivery.CompleteDeliveryEffect(ctx, &resumed, store.EffectApproval, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded}); err != nil {
		t.Fatal(err)
	}
	if err := d.delivery.BeginDeliveryEffect(ctx, &resumed, store.EffectPatch, store.DeliveryIntent{ResourceName: "rest-heroes", Image: resumed.Image}); err == nil {
		t.Fatal("an older approved run patched after a newer delivery")
	}
}
