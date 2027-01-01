package execution

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowconsole"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// quarantineRun claims the queued run of module, records a patch intent and
// lets its claim lapse: recovery quarantines it as uncertain.
func (d deliveryFixture) quarantineRun(t *testing.T, module string) store.DeliveryRun {
	t.Helper()
	ctx := context.Background()
	run, ok, err := d.delivery.ClaimDelivery(ctx, time.Second)
	if err != nil || !ok || run.Module != module {
		t.Fatal("claim", run.Module, ok, err)
	}
	if err := d.delivery.AdvanceDelivery(ctx, &run, store.StageDeploy); err != nil {
		t.Fatal(err)
	}
	if err := d.delivery.BeginDeliveryEffect(ctx, &run, store.EffectPatch, store.DeliveryIntent{ResourceName: module}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1200 * time.Millisecond)
	if n, err := d.delivery.RecoverDeliveries(ctx); err != nil || n != 1 {
		t.Fatal("recovery", n, err)
	}
	if s, _ := d.delivery.ReadDeliveryRun(ctx, run.ID); s.State != store.DeliveryQuarantined || s.Reason != "uncertain" {
		t.Fatal("not quarantined", s)
	}
	return run
}

// A quarantined module is held in the journal itself: the claim takes no
// run of it (other modules are claimed), the hold survives a new connection
// (a restarted controller), the flow console sees the held run, and only an
// operator's clear, recorded once with who and why, lets the next claim take
// the module again.
func TestDeliveryQuarantineHoldsTheModuleUntilCleared(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	if err := d.delivery.EnqueueDelivery(ctx, d.source, []store.DeliveryPlan{{Module: "rest-heroes"}}); err != nil {
		t.Fatal(err)
	}
	quarantined := d.quarantineRun(t, "rest-heroes")
	newer := d.fakeMerge(t, "merge-"+strings.Repeat("7", 64), d.source.MergedAt.Add(time.Minute))
	if err := d.delivery.EnqueueDelivery(ctx, newer, []store.DeliveryPlan{{Module: "rest-villains"}, {Module: "rest-heroes"}}); err != nil {
		t.Fatal(err)
	}
	// Only the other module is claimed.
	villains, ok, err := d.delivery.ClaimDelivery(ctx, time.Minute)
	if err != nil || !ok || villains.Module != "rest-villains" {
		t.Fatal("other module", villains.Module, ok, err)
	}
	if err := d.delivery.FinishDelivery(ctx, &villains, store.DeliveryStopped, "module-unknown", ""); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := d.delivery.ClaimDelivery(ctx, time.Minute); err != nil || ok {
		t.Fatal("a quarantined module was claimed", ok, err)
	}
	heldID := store.DeliveryRunID(newer.MergeID, "rest-heroes")
	if s, _ := d.delivery.ReadDeliveryRun(ctx, heldID); s.State != store.DeliveryQueued {
		t.Fatal("the held run left the queue", s)
	}
	list, err := d.delivery.DeliveryQuarantines(ctx, d.source.Repository)
	if err != nil || len(list) != 1 || list[0].RunID != quarantined.ID || list[0].Module != "rest-heroes" || list[0].Held != 1 || list[0].Reason != "uncertain" {
		t.Fatal("quarantines", list, err)
	}
	// The flow console reads the hold (and nothing of the clear yet).
	journal, err := store.ReadFlowJournal(ctx, d.console, time.Now().Add(-time.Hour), 1000)
	if err != nil || journal.Partial {
		t.Fatal(err, journal.Partial)
	}
	for _, r := range journal.Deliveries {
		if (r.ID == heldID) != (r.HeldSince != nil) {
			t.Fatal("held runs read by the console", r.ID, r.HeldSince)
		}
	}
	if !hasOuter(flowconsole.Derive(journal, flowconsole.DeriveOptions{}), "hold", flowevent.KindBlocked, "module-quarantined") {
		t.Fatal("no hold event")
	}
	// A window that starts after the quarantine still reads it, since it
	// holds a run of the window.
	var heldCreated time.Time
	if err := d.f.Admin.Pool.QueryRowContext(ctx, `SELECT created_at FROM delivery_runs WHERE id=$1`, heldID).Scan(&heldCreated); err != nil {
		t.Fatal(err)
	}
	journal, err = store.ReadFlowJournal(ctx, d.console, heldCreated.Add(-time.Millisecond), 1000)
	if err != nil || !hasRun(journal, quarantined.ID) || !hasRun(journal, heldID) {
		t.Fatal("the blocking quarantine outside the window", err, len(journal.Deliveries))
	}
	// Even a window that starts after every run, at a one-row limit, still
	// reads the quarantine: it holds its module until cleared, so the
	// console's blocked list must not lose it to the window or the bound.
	journal, err = store.ReadFlowJournal(ctx, d.console, time.Now(), 1)
	if err != nil || !hasRun(journal, quarantined.ID) || hasRun(journal, heldID) {
		t.Fatal("the still-blocking quarantine", err, len(journal.Deliveries))
	}
	// Refusals: a run that is not quarantined (a run of another repository
	// is refused the same way: only the installed scope is cleared), a
	// malformed actor or note, and any identity other than the delivery
	// controller.
	if _, err := d.delivery.ClearDeliveryQuarantine(ctx, d.source.Repository, heldID, "ops-oncall", "checked"); !errors.Is(err, store.ErrDeliveryNotQuarantined) {
		t.Fatal("a queued run was cleared", err)
	}
	if _, err := d.delivery.ClearDeliveryQuarantine(ctx, d.source.Repository, "delivery-"+strings.Repeat("0", 64), "ops-oncall", "checked"); !errors.Is(err, store.ErrDeliveryNotQuarantined) {
		t.Fatal("an unknown run was cleared", err)
	}
	if _, err := d.delivery.ClearDeliveryQuarantine(ctx, "other/repository", quarantined.ID, "ops-oncall", "checked"); !errors.Is(err, store.ErrDeliveryNotQuarantined) {
		t.Fatal("a run of another repository was cleared", err)
	}
	for _, c := range [][2]string{{"", "checked"}, {"ops oncall", "checked"}, {"ops-oncall", ""}, {"ops-oncall", "line\nbreak"}, {"ops-oncall", strings.Repeat("x", 501)}} {
		if _, err := d.delivery.ClearDeliveryQuarantine(ctx, d.source.Repository, quarantined.ID, c[0], c[1]); !errors.Is(err, store.ErrDelivery) {
			t.Fatal("a malformed clear was recorded", c, err)
		}
	}
	if _, err := d.console.ClearDeliveryQuarantine(ctx, d.source.Repository, quarantined.ID, "ops-oncall", "checked"); err == nil {
		t.Fatal("the flow console cleared a quarantine")
	}
	if _, err := d.console.Pool.ExecContext(ctx, `INSERT INTO delivery_quarantine_clears(run_id,actor,note) VALUES($1,'x','y')`, quarantined.ID); err == nil {
		t.Fatal("the flow console wrote a clear")
	}
	// The controller role's own direct SQL is refused too: the writer
	// policy admits only a quarantined run, and cleared_at is never
	// granted, so the time is always the database's.
	if _, err := d.delivery.Pool.ExecContext(ctx, `INSERT INTO delivery_quarantine_clears(run_id,actor,note) VALUES($1,'ops-oncall','x')`, heldID); err == nil {
		t.Fatal("the controller cleared a run that is not quarantined")
	}
	if _, err := d.delivery.Pool.ExecContext(ctx, `INSERT INTO delivery_quarantine_clears(run_id,actor,note,cleared_at) VALUES($1,'ops-oncall','x',clock_timestamp())`, quarantined.ID); err == nil {
		t.Fatal("the controller set a clear's time")
	}
	// The clear.
	cleared, err := d.delivery.ClearDeliveryQuarantine(ctx, d.source.Repository, quarantined.ID, "ops-oncall", "Deployment verified by hand: rest-heroes runs the previous image")
	if err != nil || !cleared.Recorded || cleared.Blocked || cleared.Module != "rest-heroes" || cleared.Repository != d.source.Repository || cleared.ClearedAt.IsZero() {
		t.Fatal("clear", cleared, err)
	}
	again, err := d.delivery.ClearDeliveryQuarantine(ctx, d.source.Repository, quarantined.ID, "someone-else", "again")
	if err != nil || again.Recorded || !again.ClearedAt.Equal(cleared.ClearedAt) {
		t.Fatal("a repeated clear", again, err)
	}
	var actor, note string
	var rows int
	if err := d.f.Admin.Pool.QueryRowContext(ctx, `SELECT count(*),min(actor),min(note) FROM delivery_quarantine_clears`).Scan(&rows, &actor, &note); err != nil ||
		rows != 1 || actor != "ops-oncall" || !strings.HasPrefix(note, "Deployment verified") {
		t.Fatal("clear record", rows, actor, note, err)
	}
	// A clear is immutable, for the controller too.
	for _, statement := range []string{`UPDATE delivery_quarantine_clears SET note='rewritten'`, `DELETE FROM delivery_quarantine_clears`} {
		if _, err := d.delivery.Pool.ExecContext(ctx, statement); err == nil {
			t.Fatal("a clear was changed", statement)
		}
	}
	// A window that starts after both runs still reads the clear made in it,
	// and the run it cleared.
	journal, err = store.ReadFlowJournal(ctx, d.console, cleared.ClearedAt.Add(-time.Millisecond), 1000)
	if err != nil || len(journal.DeliveryClears) != 1 || !hasRun(journal, quarantined.ID) || hasRun(journal, heldID) {
		t.Fatal("a clear made in the window", err, journal.DeliveryClears, len(journal.Deliveries))
	}
	// The console reads the clear but never who or why.
	journal, err = store.ReadFlowJournal(ctx, d.console, time.Now().Add(-time.Hour), 1000)
	if err != nil || len(journal.DeliveryClears) != 1 || journal.DeliveryClears[0].Run != quarantined.ID {
		t.Fatal("console clears", journal.DeliveryClears, err)
	}
	for _, column := range []string{"actor", "note"} {
		var x any
		if err := d.console.Pool.QueryRowContext(ctx, `SELECT `+column+` FROM delivery_quarantine_clears LIMIT 1`).Scan(&x); err == nil {
			t.Fatal("console read", column)
		}
	}
	if list, err := d.delivery.DeliveryQuarantines(ctx, d.source.Repository); err != nil || len(list) != 0 {
		t.Fatal("a cleared quarantine is listed", list, err)
	}
	// A new connection (a restarted controller) claims the held run.
	restarted := d.reopenDelivery(t)
	next, ok, err := restarted.ClaimDelivery(ctx, time.Minute)
	if err != nil || !ok || next.ID != heldID {
		t.Fatal("the cleared module was not claimed", next.ID, ok, err)
	}
}

// A clear names the module's newest quarantine and covers the older ones;
// a clear of an older one while a newer one blocks is refused. A succeeded
// run after a quarantine (one recorded before quarantines held anything)
// ends it without a clear.
func TestDeliveryQuarantineClearCoversOlderAndLaterSuccessEndsIt(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	if err := d.delivery.EnqueueDelivery(ctx, d.source, []store.DeliveryPlan{{Module: "rest-heroes"}}); err != nil {
		t.Fatal(err)
	}
	first := d.quarantineRun(t, "rest-heroes")
	// A second quarantine of the module, recorded as an earlier release
	// would have (the fixture admin bypasses the hold and row security).
	second := d.fakeMerge(t, "merge-"+strings.Repeat("7", 64), d.source.MergedAt.Add(time.Minute))
	secondID := store.DeliveryRunID(second.MergeID, "rest-heroes")
	insert := func(id, mergeID string, mergedAt time.Time, state, stage, reason string) {
		t.Helper()
		if _, err := d.f.Admin.Pool.ExecContext(ctx, `INSERT INTO delivery_runs(id,merge_id,module,repository,issue_number,source_sha,merge_record_sha256,merged_at,state,stage,reason,finished_at)
 VALUES($1,$2,'rest-heroes',$3,$4,$5,$6,$7,$8,$9,$10,clock_timestamp())`, id, mergeID, d.source.Repository, d.source.IssueNumber, d.source.SourceSHA,
			d.source.MergeRecordSHA256, mergedAt, state, stage, reason); err != nil {
			t.Fatal(err)
		}
	}
	insert(secondID, second.MergeID, second.MergedAt, store.DeliveryQuarantined, store.StageDeploy, "uncertain")
	// Only the newest blocking quarantine of the module is listed.
	list, err := d.delivery.DeliveryQuarantines(ctx, d.source.Repository)
	if err != nil || len(list) != 1 || list[0].RunID != secondID {
		t.Fatal("newest per module", list, err)
	}
	if _, err := d.delivery.ClearDeliveryQuarantine(ctx, d.source.Repository, first.ID, "ops-oncall", "older"); !errors.Is(err, store.ErrDeliveryLaterQuarantine) {
		t.Fatal("an older quarantine was cleared under a newer one", err)
	}
	if cleared, err := d.delivery.ClearDeliveryQuarantine(ctx, d.source.Repository, secondID, "ops-oncall", "newest"); err != nil || !cleared.Recorded || cleared.Blocked {
		t.Fatal("newest clear", cleared, err)
	}
	if list, err := d.delivery.DeliveryQuarantines(ctx, d.source.Repository); err != nil || len(list) != 0 {
		t.Fatal("the newest clear does not cover the older quarantine", list, err)
	}
	// Once covered, the older run's clear is admitted (it changes nothing).
	if cleared, err := d.delivery.ClearDeliveryQuarantine(ctx, d.source.Repository, first.ID, "ops-oncall", "older"); err != nil || !cleared.Recorded || cleared.Blocked {
		t.Fatal("covered clear", cleared, err)
	}
	// A third quarantine, then a later succeeded run of the module: the
	// success ends it.
	third := d.fakeMerge(t, "merge-"+strings.Repeat("6", 64), d.source.MergedAt.Add(2*time.Minute))
	insert(store.DeliveryRunID(third.MergeID, "rest-heroes"), third.MergeID, third.MergedAt, store.DeliveryQuarantined, store.StageDeploy, "uncertain")
	if list, _ := d.delivery.DeliveryQuarantines(ctx, d.source.Repository); len(list) != 1 {
		t.Fatal("third quarantine", list)
	}
	fourth := d.fakeMerge(t, "merge-"+strings.Repeat("5", 64), d.source.MergedAt.Add(3*time.Minute))
	insert(store.DeliveryRunID(fourth.MergeID, "rest-heroes"), fourth.MergeID, fourth.MergedAt, store.DeliverySucceeded, store.StageProductionVerify, "")
	if list, err := d.delivery.DeliveryQuarantines(ctx, d.source.Repository); err != nil || len(list) != 0 {
		t.Fatal("a later success does not end the quarantine", list, err)
	}
}

// reopenDelivery opens a new delivery controller connection, as a restarted
// controller does.
func (d deliveryFixture) reopenDelivery(t *testing.T) *store.DB {
	t.Helper()
	u, err := url.Parse(os.Getenv("AI_SDLC_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(store.DeliveryControllerRole, "delivery_controller"+strings.Repeat("q", 40))
	conn, err := store.Open(context.Background(), u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func hasRun(j store.FlowJournal, id string) bool {
	for _, r := range j.Deliveries {
		if r.ID == id {
			return true
		}
	}
	return false
}

func hasOuter(events []flowevent.Event, step, kind, diagnostic string) bool {
	for _, e := range events {
		if e.Component == "delivery-controller" && e.Step == step && e.Kind == kind && e.Diagnostic == diagnostic {
			return true
		}
	}
	return false
}
