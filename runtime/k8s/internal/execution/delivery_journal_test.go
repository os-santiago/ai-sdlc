package execution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowconsole"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// deliveryFixture completes one real merge (signed authority, verified
// merged record), then provisions the delivery controller and flow console
// roles exactly as an installation with --delivery and --flow-console does.
type deliveryFixture struct {
	f        *lifecycleFixture
	delivery *store.DB
	console  *store.DB
	mergeID  string
	source   store.MergedBuildSource
}

func newDeliveryFixture(t *testing.T) deliveryFixture {
	t.Helper()
	f, db, r, cmd := mergeJournalFixture(t)
	ctx := context.Background()
	claim := queuedMerge(t, db, r)
	proof := completeMerge(t, db, claim, cmd)
	if err := db.FinishMerge(ctx, claim, proof); err != nil {
		t.Fatal(err)
	}
	passwords := map[string]string{}
	for role := range f.Material.Identities {
		passwords[role] = strings.ReplaceAll(role, "-", "_") + strings.Repeat("q", 40)
	}
	passwords[store.DeliveryControllerComponent] = "delivery_controller" + strings.Repeat("q", 40)
	passwords[store.FlowConsoleComponent] = "flow_console" + strings.Repeat("q", 40)
	if err := f.Admin.ProvisionRolesForMerge(ctx, passwords, "verification", true, true, true); err != nil {
		t.Fatal(err)
	}
	open := func(role, password string) *store.DB {
		u, err := url.Parse(os.Getenv("AI_SDLC_TEST_DATABASE_URL"))
		if err != nil {
			t.Fatal(err)
		}
		u.User = url.UserPassword(role, password)
		conn, err := store.Open(ctx, u.String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	d := deliveryFixture{f: f, mergeID: r.ID,
		delivery: open(store.DeliveryControllerRole, passwords[store.DeliveryControllerComponent]),
		console:  open(store.FlowConsoleRole, passwords[store.FlowConsoleComponent])}
	source, _, err := d.delivery.ReadDeliverySource(ctx, r.ID)
	if err != nil {
		t.Fatal("delivery source", err)
	}
	d.source = source
	return d
}

// fakeMerge records an extra merged record row for mergeID, merged at
// mergedAt, outside the signed flow (fixture admin, foreign keys skipped),
// so a second merge of the same module can be enqueued.
func (d deliveryFixture) fakeMerge(t *testing.T, mergeID string, mergedAt time.Time) store.MergedBuildSource {
	t.Helper()
	tx, err := d.f.Admin.Pool.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(`SET LOCAL session_replication_role = replica`); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if _, err = tx.Exec(`INSERT INTO merged_records(merge_id,payload_digest,payload,receipt,gate,policy,proof_digest,proof,effect_digest,effect,authority_expires_at,merged_at)
 SELECT $1,payload_digest,payload,receipt,gate,policy,proof_digest,proof,effect_digest,effect,$2::timestamptz+interval '1 hour',$2 FROM merged_records WHERE merge_id=$3`,
		mergeID, mergedAt, d.mergeID); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	source := d.source
	// The copied record keeps its merge effect, so its merge commit too.
	source.MergeID, source.MergedAt = mergeID, mergedAt.UTC()
	return source
}

// The delivery controller reads the verified merged source and the changed
// paths of the merged candidate's delta; no other identity reads them as
// the delivery controller.
func TestDeliverySourceIsTheVerifiedMergeAndItsCandidatePaths(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	release, err := d.f.Admin.Pool.QueryContext(ctx, `SELECT c.delta FROM merge_requests m JOIN publication_requests p ON p.id=m.publication_id
 JOIN execution_candidates c ON c.request_id=p.candidate_id WHERE m.id=$1`, d.mergeID)
	if err != nil {
		t.Fatal(err)
	}
	defer release.Close()
	var raw []byte
	for release.Next() {
		if err := release.Scan(&raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := release.Err(); err != nil {
		t.Fatal(err)
	}
	delta, err := candidate.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, change := range delta.Changes {
		want = append(want, change.Path)
	}
	slices.Sort(want)
	source, paths, err := d.delivery.ReadDeliverySource(ctx, d.mergeID)
	if err != nil || !slices.Equal(paths, want) || len(paths) == 0 || source.MergeID != d.mergeID || source.SourceSHA != strings.Repeat("d", 40) {
		t.Fatal("delivery source", source, paths, want, err)
	}
	if ids, err := d.delivery.UndeliveredMerges(ctx, source.Repository, time.Now().Add(-time.Hour), 10); err != nil || !slices.Equal(ids, []string{d.mergeID}) {
		t.Fatal("undelivered merges", ids, err)
	}
	if ids, err := d.delivery.UndeliveredMerges(ctx, "other/repository", time.Now().Add(-time.Hour), 10); err != nil || len(ids) != 0 {
		t.Fatal("another repository's merges", ids, err)
	}
	// The bootstrap owner and the console are not the delivery controller.
	if _, _, err := d.f.Admin.ReadDeliverySource(ctx, d.mergeID); err == nil {
		t.Fatal("the bootstrap owner read as the delivery controller")
	}
	if _, _, err := d.console.ReadDeliverySource(ctx, d.mergeID); err == nil {
		t.Fatal("the console read as the delivery controller")
	}
	// A delta that is not the one the publication command binds yields no
	// paths: a recorded stop, never "every module".
	if _, err := d.f.Admin.Pool.ExecContext(ctx, `UPDATE execution_candidates SET delta_sha256=repeat('0',64) WHERE request_id=(SELECT p.candidate_id FROM merge_requests m
 JOIN publication_requests p ON p.id=m.publication_id WHERE m.id=$1)`, d.mergeID); err != nil {
		t.Fatal(err)
	}
	if source, paths, err := d.delivery.ReadDeliverySource(ctx, d.mergeID); !errors.Is(err, store.ErrDeliveryChangedPaths) || paths != nil || source.MergeID != d.mergeID {
		t.Fatal("unbound delta", paths, err)
	}
	// Another valid, canonical delta: under the original digest (the
	// recorded digest no longer matches the bytes), or under its own digest
	// (the signed publication command does not bind it), it yields no paths.
	altered := delta
	altered.SourceSHA = strings.Repeat("f", 40)
	other, err := candidate.Encode(altered)
	if err != nil {
		t.Fatal(err)
	}
	for name, digest := range map[string]string{"recorded digest": digestOf(raw), "own digest": digestOf(other)} {
		if _, err := d.f.Admin.Pool.ExecContext(ctx, `UPDATE execution_candidates SET delta_sha256=$2, delta=$3 WHERE request_id=(SELECT p.candidate_id FROM merge_requests m
 JOIN publication_requests p ON p.id=m.publication_id WHERE m.id=$1)`, d.mergeID, digest, other); err != nil {
			t.Fatal(err)
		}
		if _, paths, err := d.delivery.ReadDeliverySource(ctx, d.mergeID); !errors.Is(err, store.ErrDeliveryChangedPaths) || paths != nil {
			t.Fatal("altered delta", name, paths, err)
		}
	}
	// The delivery role reads nothing outside its grants.
	for _, query := range []string{`SELECT count(*) FROM work_items`, `SELECT count(*) FROM authorized_outbox`, `SELECT count(payload) FROM execution_requests`,
		`SELECT count(export_sha256) FROM execution_candidates`} {
		var n int
		if err := d.delivery.Pool.QueryRowContext(ctx, query).Scan(&n); err == nil {
			t.Fatal("delivery role read", query)
		}
	}
	// The columns another policy's subquery needs show it no row.
	for _, table := range []string{"execution_requests", "external_repair_executions"} {
		var n int
		if err := d.delivery.Pool.QueryRowContext(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil || n != 0 {
			t.Fatal("delivery role sees rows of", table, n, err)
		}
	}
	if _, err := d.delivery.Pool.ExecContext(ctx, `UPDATE merged_records SET merged_at=merged_at`); err == nil {
		t.Fatal("delivery role wrote merge history")
	}
}

// Each merge is enqueued once; each run is claimed exactly once, even by
// concurrent claimers; every effect is recorded at most once and only under
// the live claim; a finished run is immutable.
func TestDeliveryJournalClaimsAndEffectsAreExactlyOnce(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	plans := []store.DeliveryPlan{{Module: "rest-villains"}, {Module: "rest-heroes"}}
	if err := d.delivery.EnqueueDelivery(ctx, d.source, plans); err != nil {
		t.Fatal(err)
	}
	if err := d.delivery.EnqueueDelivery(ctx, d.source, plans); err == nil {
		t.Fatal("a merge enqueued twice")
	}
	if err := d.delivery.EnqueueDelivery(ctx, d.source, []store.DeliveryPlan{{Module: "rest-fights"}}); err == nil {
		t.Fatal("a merge enqueued again with another module")
	}
	// A run must name a merged record at its merge time.
	if _, err := d.delivery.Pool.ExecContext(ctx, `INSERT INTO delivery_runs(id,merge_id,module,repository,issue_number,source_sha,merge_record_sha256,merged_at)
 VALUES('delivery-'||repeat('9',64),$1,'other',$2,1,repeat('a',40),repeat('b',64),$3::timestamptz-interval '1 second')`, d.mergeID, d.source.Repository, d.source.MergedAt); err == nil {
		t.Fatal("a run with another merge time was admitted")
	}
	if _, err := d.delivery.Pool.ExecContext(ctx, `INSERT INTO delivery_runs(id,merge_id,module,repository,issue_number,source_sha,merge_record_sha256,merged_at,state,claim_token,claim_until)
 VALUES('delivery-'||repeat('8',64),$1,'other',$2,1,repeat('a',40),repeat('b',64),$3,'claimed',gen_random_uuid(),clock_timestamp()+interval '1 minute')`, d.mergeID, d.source.Repository, d.source.MergedAt); err == nil {
		t.Fatal("a run inserted already claimed")
	}
	var wg sync.WaitGroup
	claims := make(chan store.DeliveryRun, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			run, ok, err := d.delivery.ClaimDelivery(ctx, time.Minute)
			if err != nil {
				t.Error(err)
			}
			if ok {
				claims <- run
			}
		}()
	}
	wg.Wait()
	close(claims)
	got := map[string]int{}
	var runs []store.DeliveryRun
	for run := range claims {
		got[run.ID]++
		runs = append(runs, run)
	}
	if len(runs) != 2 || len(got) != 2 {
		t.Fatal("each run must be claimed exactly once", got)
	}
	run := runs[0]
	if _, ok, err := d.delivery.ClaimDelivery(ctx, time.Minute); err != nil || ok {
		t.Fatal("a claimed run was claimed again", ok, err)
	}
	if err := d.delivery.BeginDeliveryEffect(ctx, &run, store.EffectPipelineRun, store.DeliveryIntent{ResourceName: "delivery-abc"}); err != nil {
		t.Fatal(err)
	}
	if err := d.delivery.BeginDeliveryEffect(ctx, &run, store.EffectPipelineRun, store.DeliveryIntent{}); !errors.Is(err, store.ErrDeliveryEffectRecorded) {
		t.Fatal("an effect recorded twice", err)
	}
	other := run
	other.Token = store.NewID()
	for name, err := range map[string]error{
		"begin":    d.delivery.BeginDeliveryEffect(ctx, &other, store.EffectRelease, store.DeliveryIntent{}),
		"complete": d.delivery.CompleteDeliveryEffect(ctx, &other, store.EffectPipelineRun, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded}),
		"advance":  d.delivery.AdvanceDelivery(ctx, &other, store.StageRelease),
		"finish":   d.delivery.FinishDelivery(ctx, &other, store.DeliveryFailed, "build-failed", ""),
		"renew":    d.delivery.RenewDelivery(ctx, &other, time.Minute),
	} {
		if !errors.Is(err, store.ErrDeliveryClaimLost) {
			t.Fatal("a foreign token wrote", name, err)
		}
	}
	image := "registry.ai-sdlc-delivery.svc.cluster.local:5000/" + run.Module + "@sha256:" + strings.Repeat("a", 64)
	if err := d.delivery.CompleteDeliveryEffect(ctx, &run, store.EffectPipelineRun, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded, Image: image, ResourceUID: store.NewID()}); err != nil {
		t.Fatal(err)
	}
	if err := d.delivery.CompleteDeliveryEffect(ctx, &run, store.EffectPipelineRun, store.DeliveryOutcome{Outcome: store.OutcomeFailed, Diagnostic: "build-failed"}); err == nil {
		t.Fatal("an effect completed twice")
	}
	// The release record belongs to the release effect only.
	if err := d.delivery.BeginDeliveryEffect(ctx, &run, store.EffectRollout, store.DeliveryIntent{}); err != nil {
		t.Fatal(err)
	}
	if err := d.delivery.CompleteDeliveryEffect(ctx, &run, store.EffectRollout, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded, Record: []byte(`{}`)}); err == nil {
		t.Fatal("a record on another effect")
	}
	// The same intent completes without a record.
	if err := d.delivery.CompleteDeliveryEffect(ctx, &run, store.EffectRollout, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded}); err != nil {
		t.Fatal(err)
	}
	if err := d.delivery.FinishDelivery(ctx, &run, store.DeliverySucceeded, "", ""); err == nil {
		t.Fatal("succeeded before production verification")
	}
	if err := d.delivery.FinishDelivery(ctx, &run, store.DeliveryFailed, "rolled-back", ""); err == nil {
		t.Fatal("a rollback without its cause")
	}
	if err := d.delivery.FinishDelivery(ctx, &run, store.DeliveryFailed, "build-failed", ""); err != nil {
		t.Fatal(err)
	}
	if n, err := d.delivery.Pool.ExecContext(ctx, `UPDATE delivery_runs SET state='claimed' WHERE id=$1`, run.ID); err != nil {
		t.Fatal(err)
	} else if rows, _ := n.RowsAffected(); rows != 0 {
		t.Fatal("a finished run changed")
	}
	if n, err := d.delivery.Pool.ExecContext(ctx, `UPDATE delivery_effects SET outcome='failed',diagnostic='build-failed' WHERE run_id=$1`, run.ID); err != nil {
		t.Fatal(err)
	} else if rows, _ := n.RowsAffected(); rows != 0 {
		t.Fatal("a completed effect changed")
	}
	// No effect without a claim.
	if _, err := d.delivery.Pool.ExecContext(ctx, `INSERT INTO delivery_effects(run_id,kind,token) VALUES($1,'patch',gen_random_uuid())`, run.ID); err == nil {
		t.Fatal("an effect recorded for a finished run")
	}
	state, err := d.delivery.ReadDeliveryRun(ctx, run.ID)
	if err != nil || state.State != store.DeliveryFailed || state.Reason != "build-failed" {
		t.Fatal(state, err)
	}
}

// The dependency refresh (0062) journals its plain and browser fills as two
// effects, at most once each, and ends a run with its own reasons.
func TestDeliveryJournalRecordsTheDependencyRefresh(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	if err := d.delivery.EnqueueDelivery(ctx, d.source, []store.DeliveryPlan{{Module: "rest-villains"}}); err != nil {
		t.Fatal(err)
	}
	run, ok, err := d.delivery.ClaimDelivery(ctx, time.Minute)
	if err != nil || !ok {
		t.Fatal("claim", ok, err)
	}
	for _, kind := range []string{store.EffectDependencyRefresh, store.EffectDependencyRefreshBrowser} {
		if err := d.delivery.BeginDeliveryEffect(ctx, &run, kind, store.DeliveryIntent{ResourceName: "delivery-deps-abc"}); err != nil {
			t.Fatal(kind, err)
		}
		if err := d.delivery.BeginDeliveryEffect(ctx, &run, kind, store.DeliveryIntent{}); !errors.Is(err, store.ErrDeliveryEffectRecorded) {
			t.Fatal("a refresh recorded twice", kind, err)
		}
	}
	if err := d.delivery.CompleteDeliveryEffect(ctx, &run, store.EffectDependencyRefresh, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded, ResourceUID: store.NewID()}); err != nil {
		t.Fatal(err)
	}
	if err := d.delivery.CompleteDeliveryEffect(ctx, &run, store.EffectDependencyRefreshBrowser, store.DeliveryOutcome{Outcome: store.OutcomeFailed, Diagnostic: "dependency-refresh-timeout"}); err != nil {
		t.Fatal(err)
	}
	if err := d.delivery.FinishDelivery(ctx, &run, store.DeliveryFailed, "dependency-refresh-timeout", ""); err != nil {
		t.Fatal(err)
	}
	effects, err := d.delivery.ReadDeliveryEffects(ctx, run.ID)
	if err != nil || len(effects) != 2 || effects[0].Kind != store.EffectDependencyRefresh || effects[1].Diagnostic != "dependency-refresh-timeout" {
		t.Fatal(effects, err)
	}
	state, err := d.delivery.ReadDeliveryRun(ctx, run.ID)
	if err != nil || state.State != store.DeliveryFailed || state.Reason != "dependency-refresh-timeout" || state.Stage != store.StageBuild {
		t.Fatal(state, err)
	}
}

// The production soak (0063) is one effect of production-verify, at most
// once per run; a failed soak's rollback ends the run with its cause.
func TestDeliveryJournalRecordsTheProductionSoak(t *testing.T) {
	for _, cause := range []string{"soak-smoke-failed", "soak-restart", "soak-unready"} {
		d := newDeliveryFixture(t)
		ctx := context.Background()
		if err := d.delivery.EnqueueDelivery(ctx, d.source, []store.DeliveryPlan{{Module: "rest-villains"}}); err != nil {
			t.Fatal(err)
		}
		run, ok, err := d.delivery.ClaimDelivery(ctx, time.Minute)
		if err != nil || !ok {
			t.Fatal("claim", ok, err)
		}
		if err := d.delivery.AdvanceDelivery(ctx, &run, store.StageProductionVerify); err != nil {
			t.Fatal(err)
		}
		if err := d.delivery.BeginDeliveryEffect(ctx, &run, store.EffectSoak, store.DeliveryIntent{}); err != nil {
			t.Fatal(err)
		}
		if err := d.delivery.BeginDeliveryEffect(ctx, &run, store.EffectSoak, store.DeliveryIntent{}); !errors.Is(err, store.ErrDeliveryEffectRecorded) {
			t.Fatal("a soak recorded twice", err)
		}
		if err := d.delivery.CompleteDeliveryEffect(ctx, &run, store.EffectSoak, store.DeliveryOutcome{Outcome: store.OutcomeFailed, Diagnostic: cause}); err != nil {
			t.Fatal(cause, err)
		}
		if err := d.delivery.FinishDelivery(ctx, &run, store.DeliveryFailed, "rolled-back", cause); err != nil {
			t.Fatal(cause, err)
		}
		effects, err := d.delivery.ReadDeliveryEffects(ctx, run.ID)
		if err != nil || len(effects) != 1 || effects[0].Kind != store.EffectSoak || effects[0].Diagnostic != cause {
			t.Fatal(effects, err)
		}
		state, err := d.delivery.ReadDeliveryRun(ctx, run.ID)
		if err != nil || state.State != store.DeliveryFailed || state.Reason != "rolled-back" || state.Cause != cause {
			t.Fatal(state, err)
		}
	}
}

// A merge whose run never built (superseded) leaves a refresh pending for the
// newer run that carries it, until a later build or refresh succeeds.
func TestDeliveryRefreshPendingFollowsUnbuiltOlderRuns(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	if err := d.delivery.EnqueueDelivery(ctx, d.source, []store.DeliveryPlan{{Module: "rest-villains"}}); err != nil {
		t.Fatal(err)
	}
	newer := d.fakeMerge(t, "merge-"+strings.Repeat("7", 64), d.source.MergedAt.Add(time.Minute))
	if err := d.delivery.EnqueueDelivery(ctx, newer, []store.DeliveryPlan{{Module: "rest-villains"}}); err != nil {
		t.Fatal(err)
	}
	run, ok, err := d.delivery.ClaimDelivery(ctx, time.Minute)
	if err != nil || !ok || run.MergeID != newer.MergeID {
		t.Fatal("claim", run, ok, err)
	}
	if pending, err := d.delivery.DeliveryRefreshPending(ctx, &run); err != nil || !pending {
		t.Fatal("a superseded older run left no pending refresh", pending, err)
	}
	// This run's image builds: a later merge has no obligation left.
	if err := d.delivery.BeginDeliveryEffect(ctx, &run, store.EffectPipelineRun, store.DeliveryIntent{ResourceName: "delivery-x"}); err != nil {
		t.Fatal(err)
	}
	image := "registry.ai-sdlc-delivery.svc.cluster.local:5000/rest-villains@sha256:" + strings.Repeat("a", 64)
	if err := d.delivery.CompleteDeliveryEffect(ctx, &run, store.EffectPipelineRun, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded, Image: image}); err != nil {
		t.Fatal(err)
	}
	if err := d.delivery.FinishDelivery(ctx, &run, store.DeliveryFailed, "digest-mismatch", ""); err != nil {
		t.Fatal(err)
	}
	latest := d.fakeMerge(t, "merge-"+strings.Repeat("8", 64), d.source.MergedAt.Add(2*time.Minute))
	if err := d.delivery.EnqueueDelivery(ctx, latest, []store.DeliveryPlan{{Module: "rest-villains"}}); err != nil {
		t.Fatal(err)
	}
	next, ok, err := d.delivery.ClaimDelivery(ctx, time.Minute)
	if err != nil || !ok || next.MergeID != latest.MergeID {
		t.Fatal("claim", next, ok, err)
	}
	if pending, err := d.delivery.DeliveryRefreshPending(ctx, &next); err != nil || pending {
		t.Fatal("a proven build left a pending refresh", pending, err)
	}
	if _, err := d.delivery.DeliveryRefreshPending(ctx, &store.DeliveryRun{ID: "x"}); err == nil {
		t.Fatal("an invalid run was read")
	}
}

// A newer merge stops the queued runs of older merges of the same module; an
// older merge found after a newer one is recorded stopped.
func TestDeliveryNewerMergeSupersedesQueuedRuns(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	if err := d.delivery.EnqueueDelivery(ctx, d.source, []store.DeliveryPlan{{Module: "rest-villains"}, {Module: "rest-heroes"}}); err != nil {
		t.Fatal(err)
	}
	// rest-heroes of the first merge is in progress: it is not superseded.
	heroes, ok, err := d.delivery.ClaimDelivery(ctx, time.Minute)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	newer := d.fakeMerge(t, "merge-"+strings.Repeat("7", 64), d.source.MergedAt.Add(time.Minute))
	if err := d.delivery.EnqueueDelivery(ctx, newer, []store.DeliveryPlan{{Module: "rest-villains"}, {Module: "rest-heroes"}}); err != nil {
		t.Fatal(err)
	}
	first := func(module string) store.DeliveryRunState {
		s, err := d.delivery.ReadDeliveryRun(ctx, store.DeliveryRunID(d.mergeID, module))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := first(heroes.Module); s.State != store.DeliveryClaimed {
		t.Fatal("an active run was superseded", s)
	}
	other := "rest-villains"
	if heroes.Module == other {
		other = "rest-heroes"
	}
	if s := first(other); s.State != store.DeliveryStopped || s.Reason != "superseded" {
		t.Fatal("the older queued run was not superseded", s)
	}
	// The newer merge's run of the module still in progress waits for it.
	next, ok, err := d.delivery.ClaimDelivery(ctx, time.Minute)
	if err != nil || !ok || next.MergeID != newer.MergeID || next.Module != other {
		t.Fatal("claim order", next, ok, err)
	}
	if _, ok, _ := d.delivery.ClaimDelivery(ctx, time.Minute); ok {
		t.Fatal("two runs of one module claimed at once")
	}
	// An older merge recorded after a newer one is superseded on arrival.
	older := d.fakeMerge(t, "merge-"+strings.Repeat("6", 64), d.source.MergedAt.Add(-time.Minute))
	if err := d.delivery.EnqueueDelivery(ctx, older, []store.DeliveryPlan{{Module: "rest-villains"}}); err != nil {
		t.Fatal(err)
	}
	if s, err := d.delivery.ReadDeliveryRun(ctx, store.DeliveryRunID(older.MergeID, "rest-villains")); err != nil || s.State != store.DeliveryStopped || s.Reason != "superseded" {
		t.Fatal("an older merge was queued", s, err)
	}
	// Pre-claim refusals are recorded stopped with their reason.
	refused := d.fakeMerge(t, "merge-"+strings.Repeat("5", 64), d.source.MergedAt.Add(2*time.Minute))
	if err := d.delivery.EnqueueDelivery(ctx, refused, []store.DeliveryPlan{{Module: "rest-villains", Reason: "environment-mismatch"}, {Module: "rest-heroes", Reason: "no-changed-paths"}}); err != nil {
		t.Fatal(err)
	}
	if s, _ := d.delivery.ReadDeliveryRun(ctx, store.DeliveryRunID(refused.MergeID, "rest-heroes")); s.State != store.DeliveryStopped || s.Reason != "no-changed-paths" {
		t.Fatal(s)
	}
	// A newer merge refused before any claim never supersedes an older one.
	between := d.fakeMerge(t, "merge-"+strings.Repeat("2", 64), d.source.MergedAt.Add(90*time.Second))
	if err := d.delivery.EnqueueDelivery(ctx, between, []store.DeliveryPlan{{Module: "rest-heroes"}}); err != nil {
		t.Fatal(err)
	}
	if s, _ := d.delivery.ReadDeliveryRun(ctx, store.DeliveryRunID(between.MergeID, "rest-heroes")); s.State != store.DeliveryQueued {
		t.Fatal("superseded by a pre-claim refusal", s)
	}
	if err := d.delivery.EnqueueDelivery(ctx, d.fakeMerge(t, "merge-"+strings.Repeat("4", 64), d.source.MergedAt.Add(3*time.Minute)),
		[]store.DeliveryPlan{{Module: "rest-villains", Reason: "rolled-back"}}); err == nil {
		t.Fatal("a post-claim reason recorded before any claim")
	}
}

// A claim that lapses is never claimed again: recovery stops it, or
// quarantines it when production may have changed.
func TestDeliveryRecoveryEndsLapsedClaims(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	if err := d.delivery.EnqueueDelivery(ctx, d.source, []store.DeliveryPlan{{Module: "rest-villains"}, {Module: "rest-heroes"}}); err != nil {
		t.Fatal(err)
	}
	built, _, err := d.delivery.ClaimDelivery(ctx, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	patched, _, err := d.delivery.ClaimDelivery(ctx, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.delivery.BeginDeliveryEffect(ctx, &built, store.EffectPipelineRun, store.DeliveryIntent{}); err != nil {
		t.Fatal(err)
	}
	if err := d.delivery.AdvanceDelivery(ctx, &patched, store.StageDeploy); err != nil {
		t.Fatal(err)
	}
	if err := d.delivery.BeginDeliveryEffect(ctx, &patched, store.EffectPatch, store.DeliveryIntent{ResourceName: "rest-heroes"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1200 * time.Millisecond)
	// A lapsed claim writes nothing.
	if err := d.delivery.CompleteDeliveryEffect(ctx, &built, store.EffectPipelineRun, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded}); !errors.Is(err, store.ErrDeliveryClaimLost) {
		t.Fatal("a lapsed claim completed an effect", err)
	}
	if _, ok, _ := d.delivery.ClaimDelivery(ctx, time.Minute); ok {
		t.Fatal("a lapsed claim was claimed again")
	}
	if n, err := d.delivery.RecoverDeliveries(ctx); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	if s, _ := d.delivery.ReadDeliveryRun(ctx, built.ID); s.State != store.DeliveryStopped || s.Reason != "expired" {
		t.Fatal("a build-only lapse", s)
	}
	if s, _ := d.delivery.ReadDeliveryRun(ctx, patched.ID); s.State != store.DeliveryQuarantined || s.Reason != "uncertain" || s.Stage != store.StageDeploy {
		t.Fatal("a lapse after a patch intent", s)
	}
	if n, err := d.delivery.RecoverDeliveries(ctx); err != nil || n != 0 {
		t.Fatal("recovered twice", n, err)
	}
}

// The flow console reads the delivery journal and derives the outer-loop
// events on the merged issue's lane (v3, delivery-controller).
func TestFlowConsoleDerivesTheDeliveryJournal(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	if err := d.delivery.EnqueueDelivery(ctx, d.source, []store.DeliveryPlan{{Module: "rest-villains"}}); err != nil {
		t.Fatal(err)
	}
	run, _, err := d.delivery.ClaimDelivery(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	image := "registry.ai-sdlc-delivery.svc.cluster.local:5000/rest-villains@sha256:" + strings.Repeat("c", 64)
	step := func(kind string, outcome store.DeliveryOutcome) {
		t.Helper()
		if err := d.delivery.BeginDeliveryEffect(ctx, &run, kind, store.DeliveryIntent{}); err != nil {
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
	step(store.EffectPatch, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded})
	step(store.EffectRollout, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded})
	if err := d.delivery.AdvanceDelivery(ctx, &run, store.StageProductionVerify); err != nil {
		t.Fatal(err)
	}
	step(store.EffectSmoke, store.DeliveryOutcome{Outcome: store.OutcomeFailed, Diagnostic: "smoke-failed"})
	step(store.EffectRollback, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded})
	step(store.EffectRecovery, store.DeliveryOutcome{Outcome: store.OutcomeSucceeded})
	if err := d.delivery.FinishDelivery(ctx, &run, store.DeliveryFailed, "rolled-back", "smoke-failed"); err != nil {
		t.Fatal(err)
	}
	journal, err := store.ReadFlowJournal(ctx, d.console, time.Now().Add(-time.Hour), 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(journal.Deliveries) != 1 || len(journal.DeliveryEffects) != 7 || journal.Deliveries[0].Issue != d.source.IssueNumber ||
		journal.Deliveries[0].Revision != d.source.SourceSHA || journal.Deliveries[0].WorkItem == "" {
		t.Fatal("console delivery journal", journal.Deliveries, len(journal.DeliveryEffects))
	}
	// The console never reads the claim token, names, uids or the record.
	for _, column := range []string{"claim_token", "merge_record_sha256"} {
		var x any
		if err := d.console.Pool.QueryRowContext(ctx, `SELECT `+column+` FROM delivery_runs LIMIT 1`).Scan(&x); err == nil {
			t.Fatal("console read", column)
		}
	}
	for _, column := range []string{"token", "resource_name", "resource_uid", "previous_image", "record"} {
		var x any
		if err := d.console.Pool.QueryRowContext(ctx, `SELECT `+column+` FROM delivery_effects LIMIT 1`).Scan(&x); err == nil {
			t.Fatal("console read", column)
		}
	}
	events := flowconsole.Derive(journal, flowconsole.DeriveOptions{})
	var outer []flowevent.Event
	for _, e := range events {
		if e.Component == "delivery-controller" {
			outer = append(outer, e)
		}
	}
	if len(outer) == 0 {
		t.Fatal("no outer-loop events")
	}
	last := outer[len(outer)-1]
	if last.Stage != "deploy" || last.Step != "verdict" || last.Kind != flowevent.KindFailed || last.Diagnostic != "rolled-back" || last.Attributes["reason"] != "smoke-failed" ||
		last.Attributes["module"] != "rest-villains" || last.Attributes["revision"] != d.source.SourceSHA[:12] || last.Attributes["image"] != strings.Repeat("c", 12) ||
		last.Issue != d.source.IssueNumber {
		t.Fatal("outer verdict", last)
	}
}

func digestOf(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Two merges of a module at the same merge time both queue; concurrent
// claimers still get at most one claimed run of the module (0052's partial
// unique index), and an excluded merge is not listed.
func TestDeliveryOneClaimPerModuleUnderTies(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	if ids, err := d.delivery.UndeliveredMerges(ctx, d.source.Repository, time.Now().Add(-time.Hour), 10, d.mergeID); err != nil || len(ids) != 0 {
		t.Fatal("an excluded merge was listed", ids, err)
	}
	if _, err := d.delivery.UndeliveredMerges(ctx, d.source.Repository, time.Now().Add(-time.Hour), 10, "not-a-merge"); err == nil {
		t.Fatal("an invalid exclusion was accepted")
	}
	if err := d.delivery.EnqueueDelivery(ctx, d.source, []store.DeliveryPlan{{Module: "rest-villains"}}); err != nil {
		t.Fatal(err)
	}
	tie := d.fakeMerge(t, "merge-"+strings.Repeat("3", 64), d.source.MergedAt)
	if err := d.delivery.EnqueueDelivery(ctx, tie, []store.DeliveryPlan{{Module: "rest-villains"}}); err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 3; round++ {
		var wg sync.WaitGroup
		claimed := make(chan bool, 8)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, ok, err := d.delivery.ClaimDelivery(ctx, time.Minute)
				if err != nil {
					t.Error(err)
				}
				claimed <- ok
			}()
		}
		wg.Wait()
		close(claimed)
		n := 0
		for ok := range claimed {
			if ok {
				n++
			}
		}
		if (round == 0 && n != 1) || (round > 0 && n != 0) {
			t.Fatal("claims of one module", round, n)
		}
	}
	var claimed int
	if err := d.f.Admin.Pool.QueryRow(`SELECT count(*) FROM delivery_runs WHERE module='rest-villains' AND state='claimed'`).Scan(&claimed); err != nil || claimed != 1 {
		t.Fatal(claimed, err)
	}
}

// A row the delivery role inserts must copy its merged record: the merge
// commit, repository and issue of the signed record, not a forged revision
// (for example an unmerged fork SHA).
func TestDeliveryRunsCannotBeForged(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	insert := func(repository string, issue int, sha string) error {
		_, err := d.delivery.Pool.ExecContext(ctx, `INSERT INTO delivery_runs(id,merge_id,module,repository,issue_number,source_sha,merge_record_sha256,merged_at)
 VALUES('delivery-'||repeat('7',64),$1,'rest-villains',$2,$3,$4,repeat('b',64),$5)`, d.mergeID, repository, issue, sha, d.source.MergedAt)
		return err
	}
	for name, err := range map[string]error{
		"fork revision": insert(d.source.Repository, d.source.IssueNumber, strings.Repeat("e", 40)),
		"repository":    insert("evil/fork", d.source.IssueNumber, d.source.SourceSHA),
		"issue":         insert(d.source.Repository, d.source.IssueNumber+1, d.source.SourceSHA),
	} {
		if err == nil {
			t.Fatal("a forged run was admitted", name)
		}
	}
	if err := insert(d.source.Repository, d.source.IssueNumber, d.source.SourceSHA); err != nil {
		t.Fatal("the record's own revision was refused", err)
	}
}

// The run lifecycle holds in the database whatever the writer does.
func TestDeliveryRunLifecycleIsEnforcedByTheDatabase(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	if err := d.delivery.EnqueueDelivery(ctx, d.source, []store.DeliveryPlan{{Module: "rest-villains"}, {Module: "rest-heroes"}}); err != nil {
		t.Fatal(err)
	}
	queued := store.DeliveryRunID(d.mergeID, "rest-heroes")
	run, _, err := d.delivery.ClaimDelivery(ctx, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if run.Module == "rest-heroes" {
		queued = store.DeliveryRunID(d.mergeID, "rest-villains")
	}
	exec := func(query string, args ...any) error {
		_, err := d.delivery.Pool.ExecContext(ctx, query, args...)
		return err
	}
	for name, err := range map[string]error{
		"claimed to queued":                  exec(`UPDATE delivery_runs SET state='queued',claim_token=NULL,claim_until=NULL WHERE id=$1`, run.ID),
		"token change":                       exec(`UPDATE delivery_runs SET claim_token=gen_random_uuid() WHERE id=$1`, run.ID),
		"queued to succeeded":                exec(`UPDATE delivery_runs SET state='succeeded',stage='production-verify',claim_token=gen_random_uuid(),claim_until=clock_timestamp(),finished_at=clock_timestamp() WHERE id=$1`, queued),
		"claimed to succeeded without smoke": exec(`UPDATE delivery_runs SET state='succeeded',stage='production-verify',finished_at=clock_timestamp() WHERE id=$1`, run.ID),
		"identity":                           exec(`UPDATE delivery_runs SET source_sha=repeat('e',40) WHERE id=$1`, run.ID),
	} {
		if err == nil {
			t.Fatal("a forbidden transition was admitted", name)
		}
	}
	// The trigger holds for every writer, the bootstrap owner too (the role
	// has no UPDATE grant on identity columns anyway).
	if _, err := d.f.Admin.Pool.ExecContext(ctx, `UPDATE delivery_runs SET source_sha=repeat('e',40) WHERE id=$1`, run.ID); err == nil {
		t.Fatal("an identity change was admitted for the owner")
	}
	time.Sleep(1200 * time.Millisecond)
	if err := exec(`UPDATE delivery_runs SET claim_until=clock_timestamp()+interval '1 minute' WHERE id=$1`, run.ID); err == nil {
		t.Fatal("a lapsed claim was renewed")
	}
	if err := exec(`UPDATE delivery_runs SET stage='deploy' WHERE id=$1`, run.ID); err == nil {
		t.Fatal("a lapsed claim progressed")
	}
	if n, err := d.delivery.RecoverDeliveries(ctx); err != nil || n != 1 {
		t.Fatal("recovery of the lapsed claim", n, err)
	}
}

// Claims follow merge order, and a newer run that was claimed and then
// stopped (for example module-unknown) still supersedes an older merge.
func TestDeliveryClaimOrderAndClaimedStopsSupersede(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	newer := d.fakeMerge(t, "merge-"+strings.Repeat("1", 64), d.source.MergedAt.Add(time.Minute))
	if err := d.delivery.EnqueueDelivery(ctx, newer, []store.DeliveryPlan{{Module: "rest-heroes"}}); err != nil {
		t.Fatal(err)
	}
	if err := d.delivery.EnqueueDelivery(ctx, d.source, []store.DeliveryPlan{{Module: "rest-villains"}}); err != nil {
		t.Fatal(err)
	}
	first, ok, err := d.delivery.ClaimDelivery(ctx, time.Minute)
	if err != nil || !ok || first.MergeID != d.mergeID {
		t.Fatal("the older merge is claimed first", first.MergeID, ok, err)
	}
	second, ok, err := d.delivery.ClaimDelivery(ctx, time.Minute)
	if err != nil || !ok || second.MergeID != newer.MergeID {
		t.Fatal(second.MergeID, ok, err)
	}
	if err := d.delivery.FinishDelivery(ctx, &second, store.DeliveryStopped, "module-unknown", ""); err != nil {
		t.Fatal(err)
	}
	older := d.fakeMerge(t, "merge-"+strings.Repeat("0", 64), d.source.MergedAt.Add(30*time.Second))
	if err := d.delivery.EnqueueDelivery(ctx, older, []store.DeliveryPlan{{Module: "rest-heroes"}}); err != nil {
		t.Fatal(err)
	}
	if s, err := d.delivery.ReadDeliveryRun(ctx, store.DeliveryRunID(older.MergeID, "rest-heroes")); err != nil || s.State != store.DeliveryStopped || s.Reason != "superseded" {
		t.Fatal("an older merge after a claimed newer run", s, err)
	}
}

// A temporary table can never stand in for a journal table: the lifecycle
// trigger names its tables by schema with a fixed search path. (PUBLIC keeps
// PostgreSQL's default TEMPORARY privilege, which the role inherits; the
// role's own grant is revoked.)
func TestDeliveryTriggerIgnoresTemporaryTables(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	if err := d.delivery.EnqueueDelivery(ctx, d.source, []store.DeliveryPlan{{Module: "rest-villains"}}); err != nil {
		t.Fatal(err)
	}
	run, _, err := d.delivery.ClaimDelivery(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.delivery.AdvanceDelivery(ctx, &run, store.StageProductionVerify); err != nil {
		t.Fatal(err)
	}
	// The controller's own session holds a temporary delivery_effects with a
	// fake smoke success, then tries to finish the run as succeeded.
	conn, err := d.delivery.Pool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `CREATE TEMP TABLE delivery_effects(run_id text, kind text, outcome text)`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO delivery_effects VALUES($1,'smoke','succeeded')`, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `UPDATE public.delivery_runs SET state='succeeded', finished_at=clock_timestamp(), updated_at=clock_timestamp() WHERE id=$1`, run.ID); err == nil {
		t.Fatal("a temporary table faked a smoke success")
	}
}
