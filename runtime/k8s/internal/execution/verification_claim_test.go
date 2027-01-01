package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
)

// This fixture uses a captured candidate and the real signed worker outbox;
// explicit verifier grants remain confined to the isolated test database.
func verificationClaimFixture(t *testing.T, configure ...func(*fixture)) (*lifecycleFixture, *store.DB, store.VerificationRequest) {
	t.Helper()
	f, l, _, raw := candidateFixture(t, func(f *fixture) {
		f.Material.Policy.Repository = "os-santiago/homedir"
		f.Config.Repository = f.Material.Policy.Repository
		f.command.Repository = f.Material.Policy.Repository
		for _, setup := range configure {
			setup(f)
		}
		f.command.AuthorityRevision = f.Material.Policy.Revision()
		snapshot := f.Snapshot(1, true)
		if f.sourceOverride != nil {
			snapshot.BaseSHA = f.sourceOverride.SourceSHA
		}
		marker := verification.RecipeMarker
		if f.Material.Policy.Repository == "os-santiago/saferus" {
			marker = verification.LifetimeMarker
		}
		snapshot.Issue.Body = f.issueBodyPrefix + snapshot.Issue.Body + "\n" + marker + "\n"
		snapshot.Revision = snapshot.ContentRevision()
		f.seedReadinessSnapshot(t, snapshot)
	})
	ctx := context.Background()
	captured, err := l.CaptureCandidate(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Admin.Pool.Exec(`GRANT SELECT,INSERT ON verification_handoffs TO aisdlc_worker; GRANT UPDATE(cleanup_state) ON execution_lifecycles TO aisdlc_worker; GRANT SELECT ON verification_handoffs,execution_candidates,external_repair_executions,external_repair_model_budgets TO aisdlc_verifier; GRANT SELECT,INSERT,UPDATE ON verification_requests,verification_effects TO aisdlc_verifier`); err != nil {
		t.Fatal(err)
	}
	var config, pod string
	if err = f.Admin.Pool.QueryRow(`SELECT config_uid,pod_uid FROM execution_lifecycles WHERE request_id=$1`, captured.RequestID).Scan(&config, &pod); err != nil {
		t.Fatal(err)
	}
	if err = f.db.ConfirmExecutionCleanup(ctx, l.durable, config, pod); err != nil {
		t.Fatal(err)
	}
	sent, err := HandoffCandidate(ctx, f.db, func() (authority.Policy, authority.Identity, intake.Config, string, error) {
		return f.Material.Policy, f.Material.Identities["worker"], f.Config, f.command.ProfileSHA256, nil
	})
	if err != nil || !sent {
		t.Fatal("handoff", err)
	}
	var r store.VerificationRequest
	if err = f.Admin.Pool.QueryRow(`SELECT payload,receipt FROM authorized_outbox WHERE operation='verify-artifact'`).Scan(&r.Payload, &r.Receipt); err != nil {
		t.Fatal(err)
	}
	var receipt authority.Receipt
	if json.Unmarshal(r.Receipt, &receipt) != nil {
		t.Fatal("receipt")
	}
	c, err := verification.Verify(f.Material.Policy, receipt, r.Payload, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	r.ID = c.ID()
	r.CandidateID = c.CandidateID
	r.PayloadDigest = authority.Digest(r.Payload)
	r.ExpiresAt = time.UnixMilli(c.ExpiresAt)
	u, err := url.Parse(os.Getenv("AI_SDLC_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword("aisdlc_verifier", "verifier"+strings.Repeat("q", 40))
	db, err := store.Open(ctx, u.String())
	if err != nil {
		t.Fatal("verifier connection")
	}
	t.Cleanup(func() { db.Close() })
	if err = db.WithTx(ctx, func(tx *sql.Tx) error { return store.InsertVerification(ctx, tx, r) }); err != nil {
		t.Fatal("enqueue", err)
	}
	return f, db, r
}
func TestVerificationExclusiveClaimEffectsAndFinish(t *testing.T) {
	f, db, r := verificationClaimFixture(t)
	ctx := context.Background()
	if _, err := f.db.ClaimVerification(ctx, r.ID, r.PayloadDigest); err == nil {
		t.Fatal("worker claimed verification")
	}
	var wg sync.WaitGroup
	winners := make(chan store.VerificationClaim, 12)
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if c, e := db.ClaimVerification(ctx, r.ID, r.PayloadDigest); e == nil {
				winners <- c
			}
		}()
	}
	wg.Wait()
	close(winners)
	var c store.VerificationClaim
	count := 0
	for winner := range winners {
		c = winner
		count++
	}
	if count != 1 || c.Until.After(time.Now().Add(181*time.Second)) {
		t.Fatal("nonexclusive or unbounded claim", count)
	}
	wrong := c
	wrong.Token = store.NewID()
	if _, err := db.BeginVerificationEffect(ctx, wrong, "config"); err == nil {
		t.Fatal("foreign token")
	}
	if _, err := db.BeginVerificationEffect(ctx, c, "candidate"); err == nil {
		t.Fatal("pod before config")
	}
	for _, kind := range []string{"config", "baseline", "candidate", "reference", "tests"} {
		e, err := db.BeginVerificationEffect(ctx, c, kind)
		if err != nil {
			t.Fatal(kind, err)
		}
		if _, err = db.BeginVerificationEffect(ctx, c, kind); err == nil {
			t.Fatal("effect replay")
		}
		if err = db.ConfirmVerificationCleanup(ctx, c); err == nil {
			t.Fatal("unacknowledged effect cleaned")
		}
		uid := store.NewID()
		if err = db.AcknowledgeVerificationEffect(ctx, e, uid); err != nil {
			t.Fatal("ack", err)
		}
		if err = db.AcknowledgeVerificationEffect(ctx, e, store.NewID()); err == nil {
			t.Fatal("UID replaced")
		}
	}
	proof := []byte(`{"behaviorVerified":true,"publicationAuthorized":false}`)
	if db.FinishVerification(ctx, c, proof) == nil {
		t.Fatal("finished before cleanup")
	}
	if db.ConfirmVerificationCleanup(ctx, c) != nil || db.FinishVerification(ctx, c, proof) != nil {
		t.Fatal("finish")
	}
	if db.CheckVerificationClaim(ctx, c) == nil || db.FinishVerification(ctx, c, proof) == nil {
		t.Fatal("terminal claim reused")
	}
}
func TestVerificationExpiredClaimDoesNotAdoptUnknownResources(t *testing.T) {
	f, db, r := verificationClaimFixture(t)
	ctx := context.Background()
	c, err := db.ClaimVerification(ctx, r.ID, r.PayloadDigest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.BeginVerificationEffect(ctx, c, "config"); err != nil {
		t.Fatal(err)
	}
	// Crash after intent, before a UID acknowledgement. Only fixture admin moves time.
	if _, err = f.Admin.Pool.Exec(`UPDATE verification_requests SET claim_until=clock_timestamp()-interval '1 second' WHERE id=$1`, r.ID); err != nil {
		t.Fatal(err)
	}
	if db.ExpireVerifications(ctx) != nil {
		t.Fatal("expiry")
	}
	if _, err = db.ClaimVerification(ctx, r.ID, r.PayloadDigest); err == nil {
		t.Fatal("expired claim adopted")
	}
	cleanup, err := db.NextVerificationCleanup(ctx)
	if err != nil || cleanup.Claim.ID != r.ID {
		t.Fatal("recovery", err)
	}
	if db.FinishVerificationCleanup(ctx, cleanup, true) != nil {
		t.Fatal("cleanup disposition")
	}
	var state string
	if f.Admin.Pool.QueryRow(`SELECT cleanup_state FROM verification_requests WHERE id=$1`, r.ID).Scan(&state) != nil || state != "uncertain" {
		t.Fatal("unknown resource considered removed", state)
	}
	blocked, err := db.VerificationCleanupBlocked(ctx)
	if err != nil || !blocked {
		t.Fatal("uncertainty must block")
	}
	again, err := db.NextVerificationCleanup(ctx)
	if err != nil || again.Claim.ID != "" {
		t.Fatal("uncertain cleanup replay")
	}
}
// quarantineVerification reproduces the beta's quarantine (issue #1186): a
// config effect begun but never acknowledged nor cancelled, its claim ended,
// and its cleanup made uncertain by the recovery cleanup.
func quarantineVerification(t *testing.T, f *lifecycleFixture, db *store.DB, r store.VerificationRequest) store.VerificationClaim {
	t.Helper()
	ctx := context.Background()
	c, err := db.ClaimVerification(ctx, r.ID, r.PayloadDigest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.BeginVerificationEffect(ctx, c, "config"); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Admin.Pool.Exec(`UPDATE verification_requests SET claim_until=clock_timestamp()-interval '1 second' WHERE id=$1`, r.ID); err != nil {
		t.Fatal(err)
	}
	if db.ExpireVerifications(ctx) != nil {
		t.Fatal("expiry")
	}
	cleanup, err := db.NextVerificationCleanup(ctx)
	if err != nil || cleanup.Claim.ID != r.ID || db.FinishVerificationCleanup(ctx, cleanup, true) != nil {
		t.Fatal("recovery", err)
	}
	if blocked, err := db.VerificationCleanupBlocked(ctx); err != nil || !blocked {
		t.Fatal("quarantine must block")
	}
	return cleanup.Claim
}

// settleVerification moves the ended claim past the settle window and makes
// its observation due; only the fixture admin moves time.
func settleVerification(t *testing.T, f *lifecycleFixture, id string) {
	t.Helper()
	if _, err := f.Admin.Pool.Exec(`UPDATE verification_requests SET claim_until=claim_until-interval '121 seconds',cleanup_next_at=clock_timestamp() WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
}

func TestAQuarantinedVerificationIsReconciledFromAnObservedAbsence(t *testing.T) {
	f, db, r := verificationClaimFixture(t)
	ctx := context.Background()
	quarantineVerification(t, f, db, r)
	// Within the settle window nothing is offered: the create may be in flight.
	if pending, _, err := db.VerificationReconciliations(ctx, 4); err != nil || len(pending) != 0 {
		t.Fatal("unsettled effect offered", pending, err)
	}
	settleVerification(t, f, r.ID)
	pending, _, err := db.VerificationReconciliations(ctx, 4)
	if err != nil || len(pending) != 1 || pending[0].Kind != "config" || pending[0].Claim.ID != r.ID || !strings.HasSuffix(pending[0].Name, "-inputs") {
		t.Fatal("settled effect not offered", pending, err)
	}
	// Only the verifier role resolves, only the exact effect, only once.
	if f.db.ResolveVerificationEffect(ctx, pending[0], "") == nil {
		t.Fatal("worker resolved a verifier effect")
	}
	wrong := pending[0]
	wrong.Token = store.NewID()
	if db.ResolveVerificationEffect(ctx, wrong, "") == nil {
		t.Fatal("foreign effect resolved")
	}
	if db.ResolveVerificationEffect(ctx, pending[0], "") != nil {
		t.Fatal("observed absence not recorded")
	}
	if db.ResolveVerificationEffect(ctx, pending[0], "") == nil || db.ResolveVerificationEffect(ctx, pending[0], store.NewID()) == nil {
		t.Fatal("resolution replayed")
	}
	var state string
	var attempts int
	if f.Admin.Pool.QueryRow(`SELECT cleanup_state,cleanup_attempts FROM verification_requests WHERE id=$1`, r.ID).Scan(&state, &attempts) != nil || state != "pending" || attempts != 0 {
		t.Fatal("cleanup not reopened", state, attempts)
	}
	// The normal bounded cleanup then completes and unblocks the queue.
	cleanup, err := db.NextVerificationCleanup(ctx)
	if err != nil || cleanup.Claim.ID != r.ID {
		t.Fatal("reopened cleanup", err)
	}
	effects, err := db.ReadVerificationEffects(ctx, cleanup.Claim)
	if err != nil || len(effects) != 1 || !effects[0].NotSent || effects[0].UID != "" {
		t.Fatal("absence lost", effects, err)
	}
	if db.FinishVerificationCleanup(ctx, cleanup, true) != nil {
		t.Fatal("cleanup disposition")
	}
	if blocked, err := db.VerificationCleanupBlocked(ctx); err != nil || blocked {
		t.Fatal("reconciled quarantine still blocks")
	}
	if pending, _, err := db.VerificationReconciliations(ctx, 4); err != nil || len(pending) != 0 {
		t.Fatal("resolved effect offered again")
	}
}

func TestAQuarantinedVerificationAdoptsOnlyTheObservedObject(t *testing.T) {
	f, db, r := verificationClaimFixture(t)
	ctx := context.Background()
	quarantineVerification(t, f, db, r)
	settleVerification(t, f, r.ID)
	pending, _, err := db.VerificationReconciliations(ctx, 4)
	if err != nil || len(pending) != 1 {
		t.Fatal(pending, err)
	}
	if db.ResolveVerificationEffect(ctx, pending[0], "not-a-uid") == nil {
		t.Fatal("invalid UID adopted")
	}
	uid := store.NewID()
	if db.ResolveVerificationEffect(ctx, pending[0], uid) != nil {
		t.Fatal("observed object not recorded")
	}
	cleanup, err := db.NextVerificationCleanup(ctx)
	if err != nil || cleanup.Claim.ID != r.ID {
		t.Fatal("reopened cleanup", err)
	}
	effects, err := db.ReadVerificationEffects(ctx, cleanup.Claim)
	if err != nil || len(effects) != 1 || effects[0].NotSent || effects[0].UID != uid {
		t.Fatal("observed UID lost", effects, err)
	}
	// A delete that keeps failing is still bounded: three attempts, then
	// uncertain again, with no unresolved effect left to observe.
	for attempt := 1; attempt <= 3; attempt++ {
		if attempt > 1 {
			if _, err = f.Admin.Pool.Exec(`UPDATE verification_requests SET cleanup_next_at=clock_timestamp() WHERE id=$1`, r.ID); err != nil {
				t.Fatal(err)
			}
			if cleanup, err = db.NextVerificationCleanup(ctx); err != nil || cleanup.Attempt != attempt {
				t.Fatal("attempt", attempt, err)
			}
		}
		if db.FinishVerificationCleanup(ctx, cleanup, false) != nil {
			t.Fatal("failed cleanup")
		}
	}
	var state string
	if f.Admin.Pool.QueryRow(`SELECT cleanup_state FROM verification_requests WHERE id=$1`, r.ID).Scan(&state) != nil || state != "uncertain" {
		t.Fatal("retry bound", state)
	}
	if pending, _, err := db.VerificationReconciliations(ctx, 4); err != nil || len(pending) != 0 {
		t.Fatal("acknowledged effect offered")
	}
}

func TestAnUnresolvedObservationIsPaced(t *testing.T) {
	f, db, r := verificationClaimFixture(t)
	ctx := context.Background()
	stale := quarantineVerification(t, f, db, r)
	settleVerification(t, f, r.ID)
	if _, _, err := db.VerificationReconciliations(ctx, 0); err == nil {
		t.Fatal("unbounded limit")
	}
	pending, _, err := db.VerificationReconciliations(ctx, 4)
	if err != nil || len(pending) != 1 {
		t.Fatal(pending, err)
	}
	// Only the listed (current) claim paces.
	if db.PaceVerificationReconciliation(ctx, stale) == nil {
		t.Fatal("stale claim paced")
	}
	if db.PaceVerificationReconciliation(ctx, pending[0].Claim) != nil {
		t.Fatal("pace")
	}
	if pending, _, err := db.VerificationReconciliations(ctx, 4); err != nil || len(pending) != 0 {
		t.Fatal("paced effect observed again at once")
	}
	if blocked, err := db.VerificationCleanupBlocked(ctx); err != nil || !blocked {
		t.Fatal("pacing lifted the quarantine")
	}
}

func TestVerificationCleanupAttemptsAreBounded(t *testing.T) {
	f, db, r := verificationClaimFixture(t)
	ctx := context.Background()
	c, err := db.ClaimVerification(ctx, r.ID, r.PayloadDigest)
	if err != nil {
		t.Fatal(err)
	}
	e, err := db.BeginVerificationEffect(ctx, c, "config")
	if err != nil {
		t.Fatal(err)
	}
	if db.AcknowledgeVerificationEffect(ctx, e, store.NewID()) != nil || db.StopVerification(ctx, c, "uncertain") != nil {
		t.Fatal("stop")
	}
	for attempt := 1; attempt <= 3; attempt++ {
		cleanup, err := db.NextVerificationCleanup(ctx)
		if err != nil || cleanup.Attempt != attempt {
			t.Fatal("attempt", attempt, err)
		}
		next, err := db.NextVerificationCleanup(ctx)
		if err != nil || next.Claim.ID != "" {
			t.Fatal("cooldown bypass")
		}
		if db.FinishVerificationCleanup(ctx, cleanup, false) != nil {
			t.Fatal("failed cleanup")
		}
		if attempt < 3 {
			if _, err = f.Admin.Pool.Exec(`UPDATE verification_requests SET cleanup_next_at=clock_timestamp() WHERE id=$1`, r.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	var state string
	if f.Admin.Pool.QueryRow(`SELECT cleanup_state FROM verification_requests WHERE id=$1`, r.ID).Scan(&state) != nil || state != "uncertain" {
		t.Fatal("retry bound", state)
	}
	next, err := db.NextVerificationCleanup(ctx)
	if err != nil || next.Claim.ID != "" {
		t.Fatal("fourth cleanup")
	}
}

func TestVerificationPrivilegesAreIndependentAndRevocable(t *testing.T) {
	f, db, r := verificationClaimFixture(t)
	ctx := context.Background()
	passwords := map[string]string{}
	for role := range f.Material.Identities {
		passwords[role] = strings.ReplaceAll(role, "-", "_") + strings.Repeat("q", 40)
	}
	if err := f.Admin.ProvisionRolesForMode(ctx, passwords, "verification"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ReadVerification(ctx, r.ID); err != nil {
		t.Fatal("verification role unavailable", err)
	}
	if _, err := db.ReadVerificationCandidate(ctx, r.CandidateID); err != nil {
		t.Fatal("candidate evidence unavailable", err)
	}
	for _, query := range []string{`UPDATE execution_candidates SET delta='changed' WHERE false`, `UPDATE intake_observations SET observed_at=clock_timestamp() WHERE false`, `UPDATE verification_requests SET payload='changed' WHERE false`, `DELETE FROM verification_requests WHERE false`, `UPDATE verification_effects SET resource_name='changed' WHERE false`, `SELECT * FROM managed_component_roles`, `UPDATE release_gates SET state='verified' WHERE false`} {
		if _, err := db.Pool.Exec(query); err == nil {
			t.Fatal("forbidden verifier privilege", query)
		}
	}
	if _, err := f.db.Pool.Exec(`SELECT * FROM verification_handoffs`); err != nil {
		t.Fatal("worker handoff unavailable", err)
	}
	if err := f.Admin.ProvisionRolesForMode(ctx, passwords, "candidate"); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{`SELECT * FROM verification_requests`, `UPDATE verification_requests SET state='failed' WHERE false`, `UPDATE verification_effects SET resource_uid=NULL WHERE false`, `SELECT * FROM execution_candidates`} {
		if _, err := db.Pool.Exec(query); err == nil {
			t.Fatal("downgrade retained verifier privilege", query)
		}
	}
	if _, err := f.db.Pool.Exec(`SELECT * FROM verification_handoffs`); err == nil {
		t.Fatal("candidate profile retained handoff")
	}
}

func TestVerificationUnsentEffectCanBeSealedAfterExpiryWithoutReplay(t *testing.T) {
	f, db, r := verificationClaimFixture(t)
	ctx := context.Background()
	// Only fixture admin bounds time; production cannot renew an execution.
	if _, err := f.Admin.Pool.Exec(`UPDATE verification_requests SET expires_at=clock_timestamp()+interval '400 milliseconds' WHERE id=$1`, r.ID); err != nil {
		t.Fatal(err)
	}
	c, err := db.ClaimVerification(ctx, r.ID, r.PayloadDigest)
	if err != nil {
		t.Fatal(err)
	}
	e, err := db.BeginVerificationEffect(ctx, c, "config")
	if err != nil {
		t.Fatal(err)
	}
	wrong := e
	wrong.Token = store.NewID()
	if db.CancelUnsentVerificationEffect(ctx, wrong) == nil {
		t.Fatal("foreign effect cancelled")
	}
	if f.db.CancelUnsentVerificationEffect(ctx, e) == nil {
		t.Fatal("worker cancelled verifier effect")
	}
	if db.ConfirmVerificationCleanup(ctx, c) == nil {
		t.Fatal("unknown effect accepted as no-send")
	}
	time.Sleep(time.Until(c.Until) + 10*time.Millisecond)
	if db.CheckVerificationClaim(ctx, c) == nil {
		t.Fatal("claim still valid")
	}
	if db.CancelUnsentVerificationEffect(ctx, e) != nil {
		t.Fatal("cannot seal no-send after expiry")
	}
	if db.CancelUnsentVerificationEffect(ctx, e) == nil {
		t.Fatal("cancel replay")
	}
	if db.AcknowledgeVerificationEffect(ctx, e, store.NewID()) == nil {
		t.Fatal("cancelled effect acknowledged")
	}
	if _, err = db.BeginVerificationEffect(ctx, c, "config"); err == nil {
		t.Fatal("cancelled effect replayed")
	}
	if db.ConfirmVerificationCleanup(ctx, c) != nil {
		t.Fatal("known no-send blocks cleanup")
	}
	effects, err := db.ReadVerificationEffects(ctx, c)
	if err != nil || len(effects) != 1 || !effects[0].NotSent || effects[0].UID != "" {
		t.Fatal("durable no-send lost")
	}
	if db.FinishVerification(ctx, c, []byte(`{"behaviorVerified":true}`)) == nil {
		t.Fatal("no-send authorized success")
	}
	if db.ExpireVerifications(ctx) != nil {
		t.Fatal("expiry")
	}
	if blocked, err := db.VerificationCleanupBlocked(ctx); err != nil || blocked {
		t.Fatal("no-send blocked next work")
	}
}

func TestLiveVerificationClaimCannotReuseCancelledEffect(t *testing.T) {
	_, db, r := verificationClaimFixture(t)
	ctx := context.Background()
	c, err := db.ClaimVerification(ctx, r.ID, r.PayloadDigest)
	if err != nil {
		t.Fatal(err)
	}
	e, err := db.BeginVerificationEffect(ctx, c, "config")
	if err != nil {
		t.Fatal(err)
	}
	if db.CancelUnsentVerificationEffect(ctx, e) != nil || db.CheckVerificationClaim(ctx, c) != nil {
		t.Fatal("cancel unexpectedly changed live claim")
	}
	if db.AcknowledgeVerificationEffect(ctx, e, store.NewID()) == nil {
		t.Fatal("cancelled effect acknowledged during valid claim")
	}
	if _, err = db.BeginVerificationEffect(ctx, c, "config"); err == nil {
		t.Fatal("cancelled effect replayed during valid claim")
	}
	if db.ConfirmVerificationCleanup(ctx, c) != nil {
		t.Fatal("no-send cleanup")
	}
	if db.FinishVerification(ctx, c, []byte(`{"behaviorVerified":true}`)) == nil {
		t.Fatal("no-send produced success")
	}
}

func TestVerificationClaimRenewalReplacesOnlyALiveClaim(t *testing.T) {
	f, db, r := verificationClaimFixture(t)
	ctx := context.Background()
	c, err := db.ClaimVerification(ctx, r.ID, r.PayloadDigest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Admin.Pool.Exec(`UPDATE verification_requests SET claim_until=clock_timestamp()+interval '5 seconds' WHERE id=$1`, r.ID); err != nil {
		t.Fatal(err)
	}
	if err = f.Admin.Pool.QueryRow(`SELECT claim_until FROM verification_requests WHERE id=$1`, r.ID).Scan(&c.Until); err != nil {
		t.Fatal(err)
	}
	renewed, err := db.RenewVerificationClaim(ctx, c)
	if err != nil || !renewed.Until.After(c.Until) || renewed.Token != c.Token {
		t.Fatal("renewal", err)
	}
	if db.CheckVerificationClaim(ctx, c) == nil || db.CheckVerificationClaim(ctx, renewed) != nil {
		t.Fatal("the renewed claim must replace the old one")
	}
	// A claim that is no longer held is named lost (issue #1861), and still
	// refuses as before.
	if err = db.CheckVerificationClaim(ctx, c); !errors.Is(err, store.ErrVerificationClaimLost) || !errors.Is(err, store.ErrExecution) {
		t.Fatal("replaced claim check", err)
	}
	if _, err = db.RenewVerificationClaim(ctx, c); !errors.Is(err, store.ErrVerificationClaimLost) || !errors.Is(err, store.ErrExecution) {
		t.Fatal("a replaced claim was renewed", err)
	}
	gone := renewed
	gone.ID = "verification-" + strings.Repeat("0", 64)
	if err = db.CheckVerificationClaim(ctx, gone); !errors.Is(err, store.ErrVerificationClaimLost) {
		t.Fatal("missing request check", err)
	}
	// A renewal query that fails for another reason is no lost claim: the
	// row is locked elsewhere, so the UPDATE itself (after the identity
	// check) runs into the caller's deadline and returns a non-NoRows error.
	lock, err := f.Admin.Pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = lock.Exec(`SELECT 1 FROM verification_requests WHERE id=$1 FOR UPDATE`, r.ID); err != nil {
		_ = lock.Rollback()
		t.Fatal(err)
	}
	short, stop := context.WithTimeout(ctx, 2*time.Second)
	_, err = db.RenewVerificationClaim(short, renewed)
	stop()
	if rollback := lock.Rollback(); rollback != nil {
		t.Fatal(rollback)
	}
	if err == nil || errors.Is(err, store.ErrVerificationClaimLost) || !errors.Is(err, store.ErrExecution) {
		t.Fatal("a renewal query timeout was named lost", err)
	}
	// A cancelled context fails at the identity check, before any claim
	// query; the whole call still names no lost claim. (The timed-out UPDATE
	// above may still have run once the lock was released, so the claim it
	// held is not checked again.)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = db.RenewVerificationClaim(cancelled, renewed); err == nil || errors.Is(err, store.ErrVerificationClaimLost) {
		t.Fatal("cancelled renewal named lost", err)
	}
	if err = db.CheckVerificationClaim(cancelled, renewed); err == nil || errors.Is(err, store.ErrVerificationClaimLost) {
		t.Fatal("cancelled check named lost", err)
	}
	if _, err = f.Admin.Pool.Exec(`UPDATE verification_requests SET claim_until=clock_timestamp()-interval '1 second' WHERE id=$1`, r.ID); err != nil {
		t.Fatal(err)
	}
	if err = f.Admin.Pool.QueryRow(`SELECT claim_until FROM verification_requests WHERE id=$1`, r.ID).Scan(&renewed.Until); err != nil {
		t.Fatal(err)
	}
	if _, err = db.RenewVerificationClaim(ctx, renewed); !errors.Is(err, store.ErrVerificationClaimLost) {
		t.Fatal("an expired claim was renewed", err)
	}
}

func TestRepositoryTestsVerificationFinishesWithItsFourResources(t *testing.T) {
	_, db, r := verificationClaimFixture(t)
	ctx := context.Background()
	c, err := db.ClaimVerification(ctx, r.ID, r.PayloadDigest)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"config", "baseline", "tests", "candidate"} {
		e, err := db.BeginVerificationEffect(ctx, c, kind)
		if err != nil {
			t.Fatal(kind, err)
		}
		if err = db.AcknowledgeVerificationEffect(ctx, e, store.NewID()); err != nil {
			t.Fatal("ack", err)
		}
	}
	if db.ConfirmVerificationCleanup(ctx, c) != nil {
		t.Fatal("cleanup")
	}
	proof := []byte(`{"behaviorVerified":true,"publicationAuthorized":false}`)
	if db.FinishVerification(ctx, c, proof) == nil {
		t.Fatal("the five-resource contract accepted four resources")
	}
	if db.FinishVerificationWith(ctx, c, proof, []string{"config", "baseline", "tests", "candidate", "reference"}) == nil {
		t.Fatal("a missing resource was accepted")
	}
	if db.FinishVerificationWith(ctx, c, proof, []string{"config", "baseline", "tests", "candidate", "candidate"}) == nil {
		t.Fatal("duplicate kinds accepted")
	}
	if err := db.FinishVerificationWith(ctx, c, proof, []string{"baseline", "candidate", "config", "tests"}); err != nil {
		t.Fatal("repository-tests proof refused", err)
	}
}

func TestAComparisonRefusalNeedsALiveClaim(t *testing.T) {
	f, db, r := verificationClaimFixture(t)
	ctx := context.Background()
	c, err := db.ClaimVerification(ctx, r.ID, r.PayloadDigest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Admin.Pool.Exec(`UPDATE verification_requests SET claim_until=clock_timestamp()-interval '1 second' WHERE id=$1`, r.ID); err != nil {
		t.Fatal(err)
	}
	if err = f.Admin.Pool.QueryRow(`SELECT claim_until FROM verification_requests WHERE id=$1`, r.ID).Scan(&c.Until); err != nil {
		t.Fatal(err)
	}
	if db.StopVerification(ctx, c, "comparison-failed") == nil {
		t.Fatal("a refusal was recorded under a lapsed claim")
	}
	if err = db.StopVerification(ctx, c, "uncertain"); err != nil {
		t.Fatal("uncertainty must still be recordable", err)
	}
}
