package execution

import (
	"context"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Issue #1188: review parity with the verification reconciliation of issue
// #1186 and a malformed row that does not block the batch. The pollers'
// wiring is tested in cleanup_reconciliation_runtime_test.go.

// quarantineReview leaves a config effect begun but never acknowledged nor
// cancelled, its claim ended, and its cleanup made uncertain by the bounded
// recovery cleanup, as a lost create reply or a failed no-send record would.
func quarantineReview(t *testing.T, db *store.DB, r store.ReviewRun) store.ReviewClaim {
	t.Helper()
	ctx := context.Background()
	c := claimReview(t, db, r)
	if _, err := db.BeginReviewEffect(ctx, c, "config"); err != nil {
		t.Fatal(err)
	}
	if db.StopReview(ctx, c, "uncertain") != nil {
		t.Fatal("stop")
	}
	cleanup, err := db.NextReviewCleanup(ctx)
	if err != nil || cleanup.Claim.ID != r.ID || db.FinishReviewCleanup(ctx, cleanup, true) != nil {
		t.Fatal("recovery", err)
	}
	if blocked, err := db.ReviewCleanupBlocked(ctx); err != nil || !blocked {
		t.Fatal("quarantine must block")
	}
	return cleanup.Claim
}

// settleReview ends the claim past the settle window and makes its
// observation due; only the fixture admin moves time.
func settleReview(t *testing.T, f *lifecycleFixture, id string) {
	t.Helper()
	if _, err := f.Admin.Pool.Exec(`UPDATE review_runs SET claim_until=clock_timestamp()-interval '121 seconds',cleanup_next_at=clock_timestamp() WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
}

// installedReviewPrivileges replaces the fixture's broad grants with the
// installed verification profile's, so reconciliation is shown to need no
// grant beyond them.
func installedReviewPrivileges(t *testing.T, f *lifecycleFixture) {
	t.Helper()
	passwords := map[string]string{}
	for role := range f.Material.Identities {
		passwords[role] = strings.ReplaceAll(role, "-", "_") + strings.Repeat("q", 40)
	}
	if e := f.Admin.ProvisionRolesForOptions(context.Background(), passwords, "verification", true); e != nil {
		t.Fatal(e)
	}
}

func reviewState(t *testing.T, f *lifecycleFixture, id string) (string, int) {
	t.Helper()
	var state string
	var attempts int
	if err := f.Admin.Pool.QueryRow(`SELECT cleanup_state,cleanup_attempts FROM review_runs WHERE id=$1`, id).Scan(&state, &attempts); err != nil {
		t.Fatal(err)
	}
	return state, attempts
}

func TestAQuarantinedReviewIsReconciledFromAnObservedAbsence(t *testing.T) {
	f, db, r := reviewJournalFixture(t)
	ctx := context.Background()
	quarantineReview(t, db, r)
	installedReviewPrivileges(t, f)
	// Within the settle window nothing is offered: the create may be in flight.
	if pending, _, err := db.ReviewReconciliations(ctx, 4); err != nil || len(pending) != 0 {
		t.Fatal("unsettled effect offered", pending, err)
	}
	settleReview(t, f, r.ID)
	if _, _, err := db.ReviewReconciliations(ctx, 0); err == nil {
		t.Fatal("unbounded limit")
	}
	pending, skipped, err := db.ReviewReconciliations(ctx, 4)
	if err != nil || len(skipped) != 0 || len(pending) != 1 || pending[0].Effect.Kind != "config" || pending[0].Effect.Claim.ID != r.ID || pending[0].Effect.Name != "assignment-"+r.AssignmentDigest[:32] || pending[0].Assignment != r.AssignmentDigest || pending[0].WorkItem != r.WorkItem {
		t.Fatal("settled effect not offered", pending, skipped, err)
	}
	// Only the verifier role resolves, only the exact effect and run, once.
	if f.db.ResolveReviewEffect(ctx, pending[0], "") == nil {
		t.Fatal("worker resolved a review effect")
	}
	for _, wrong := range []func(*store.ReviewReconciliation){
		func(w *store.ReviewReconciliation) { w.Effect.Token = store.NewID() },
		func(w *store.ReviewReconciliation) { w.Assignment = strings.Repeat("e", 64) },
		func(w *store.ReviewReconciliation) { w.Effect.Kind = "pod" },
		func(w *store.ReviewReconciliation) { w.Effect.Claim.Token = store.NewID() },
	} {
		forged := pending[0]
		wrong(&forged)
		if db.ResolveReviewEffect(ctx, forged, "") == nil {
			t.Fatal("foreign effect resolved", forged)
		}
	}
	if db.ResolveReviewEffect(ctx, pending[0], "") != nil {
		t.Fatal("observed absence not recorded")
	}
	if db.ResolveReviewEffect(ctx, pending[0], "") == nil || db.ResolveReviewEffect(ctx, pending[0], store.NewID()) == nil {
		t.Fatal("resolution replayed")
	}
	if state, attempts := reviewState(t, f, r.ID); state != "pending" || attempts != 0 {
		t.Fatal("cleanup not reopened", state, attempts)
	}
	// The normal bounded cleanup then completes and unblocks the queue.
	cleanup, err := db.NextReviewCleanup(ctx)
	if err != nil || cleanup.Claim.ID != r.ID {
		t.Fatal("reopened cleanup", err)
	}
	effects, err := db.ReadReviewEffects(ctx, cleanup.Claim)
	if err != nil || len(effects) != 1 || !effects[0].NotSent || effects[0].UID != "" {
		t.Fatal("absence lost", effects, err)
	}
	if db.FinishReviewCleanup(ctx, cleanup, true) != nil {
		t.Fatal("cleanup disposition")
	}
	if blocked, err := db.ReviewCleanupBlocked(ctx); err != nil || blocked {
		t.Fatal("reconciled quarantine still blocks")
	}
	if pending, _, err := db.ReviewReconciliations(ctx, 4); err != nil || len(pending) != 0 {
		t.Fatal("resolved effect offered again")
	}
}

func TestAQuarantinedReviewAdoptsOnlyTheObservedObjectAndIsPaced(t *testing.T) {
	f, db, r := reviewJournalFixture(t)
	ctx := context.Background()
	stale := quarantineReview(t, db, r)
	installedReviewPrivileges(t, f)
	settleReview(t, f, r.ID)
	pending, _, err := db.ReviewReconciliations(ctx, 4)
	if err != nil || len(pending) != 1 {
		t.Fatal(pending, err)
	}
	// Only the listed (current) claim paces, and pacing keeps the quarantine.
	if db.PaceReviewReconciliation(ctx, stale) == nil {
		t.Fatal("stale claim paced")
	}
	if db.PaceReviewReconciliation(ctx, pending[0].Effect.Claim) != nil {
		t.Fatal("pace")
	}
	if again, _, err := db.ReviewReconciliations(ctx, 4); err != nil || len(again) != 0 {
		t.Fatal("paced effect observed again at once")
	}
	if blocked, err := db.ReviewCleanupBlocked(ctx); err != nil || !blocked {
		t.Fatal("pacing lifted the quarantine")
	}
	settleReview(t, f, r.ID)
	if pending, _, err = db.ReviewReconciliations(ctx, 4); err != nil || len(pending) != 1 {
		t.Fatal(pending, err)
	}
	if db.ResolveReviewEffect(ctx, pending[0], "not-a-uid") == nil {
		t.Fatal("invalid UID adopted")
	}
	uid := store.NewID()
	if db.ResolveReviewEffect(ctx, pending[0], uid) != nil {
		t.Fatal("observed object not recorded")
	}
	cleanup, err := db.NextReviewCleanup(ctx)
	if err != nil || cleanup.Claim.ID != r.ID {
		t.Fatal("reopened cleanup", err)
	}
	effects, err := db.ReadReviewEffects(ctx, cleanup.Claim)
	if err != nil || len(effects) != 1 || effects[0].NotSent || effects[0].UID != uid {
		t.Fatal("observed UID lost", effects, err)
	}
}

// A malformed row (a name that is not its run's deterministic name) is
// skipped and counted, never blocking the rest of the batch, and keeps its
// own run quarantined.
func TestAMalformedReconciliationRowDoesNotBlockTheBatch(t *testing.T) {
	t.Run("review", func(t *testing.T) {
		f, db, r := reviewJournalFixture(t)
		ctx := context.Background()
		quarantineReview(t, db, r)
		if _, err := f.Admin.Pool.Exec(`INSERT INTO review_effects(run_id,kind,token,resource_name,created_at) VALUES($1,'pod',$2,'executor-forged',clock_timestamp()-interval '1 hour')`, r.ID, store.NewID()); err != nil {
			t.Fatal(err)
		}
		settleReview(t, f, r.ID)
		pending, skipped, err := db.ReviewReconciliations(ctx, 1)
		if err != nil || len(skipped) != 1 || skipped[0] != r.ID || len(pending) != 1 || pending[0].Effect.Kind != "config" {
			t.Fatal("malformed row blocked the batch", pending, skipped, err)
		}
		if db.ResolveReviewEffect(ctx, pending[0], "") != nil {
			t.Fatal("valid effect not resolved")
		}
		if state, _ := reviewState(t, f, r.ID); state != "uncertain" {
			t.Fatal("malformed effect lifted the quarantine", state)
		}
	})
	t.Run("verification", func(t *testing.T) {
		f, db, r := verificationClaimFixture(t)
		ctx := context.Background()
		quarantineVerification(t, f, db, r)
		if _, err := f.Admin.Pool.Exec(`INSERT INTO verification_effects(request_id,kind,token,resource_name,created_at) VALUES($1,'baseline',$2,$3,clock_timestamp()-interval '1 hour')`, r.ID, store.NewID(), "verify-"+strings.Repeat("0", 32)+"-baseline"); err != nil {
			t.Fatal(err)
		}
		settleVerification(t, f, r.ID)
		pending, skipped, err := db.VerificationReconciliations(ctx, 1)
		if err != nil || len(skipped) != 1 || skipped[0] != r.ID || len(pending) != 1 || pending[0].Kind != "config" {
			t.Fatal("malformed row blocked the batch", pending, skipped, err)
		}
		if db.ResolveVerificationEffect(ctx, pending[0], "") != nil {
			t.Fatal("valid effect not resolved")
		}
		var state string
		if f.Admin.Pool.QueryRow(`SELECT cleanup_state FROM verification_requests WHERE id=$1`, r.ID).Scan(&state) != nil || state != "uncertain" {
			t.Fatal("malformed effect lifted the quarantine", state)
		}
	})
}
