package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"sort"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
)

// DeliveryControllerComponent is the optional delivery controller
// (docs/operations/delivery-controller.md). Like the flow console it is not
// a workflow component: it holds no outbox, inbox, nonce or identity, and its
// role exists only while the installation's credential document names it.
const DeliveryControllerComponent = "delivery-controller"

// DeliveryControllerRole is the dedicated login role of the delivery controller.
const DeliveryControllerRole = "aisdlc_delivery_controller"

var (
	// ErrDelivery is the single sanitized error of the delivery journal.
	ErrDelivery = errors.New("delivery journal unavailable or conflicting")
	// ErrDeliveryClaimLost reports a write whose claim is no longer live
	// (another state, another token, or the lease lapsed).
	ErrDeliveryClaimLost = errors.New("delivery claim lost")
	// ErrDeliveryEffectRecorded refuses a second intent of the same effect
	// kind for a run: every effect, and so the rollback, happens at most once.
	ErrDeliveryEffectRecorded = errors.New("delivery effect already recorded")
	// ErrDeliveryUnverified reports a merged record that was read and does
	// not verify (archived authority, digests); a failed read is ErrDelivery.
	ErrDeliveryUnverified = errors.New("merged record does not verify")
	// ErrDeliveryChangedPaths reports a merge whose changed paths cannot be
	// read and verified from its publication lineage. The controller stops
	// such a delivery; it never treats an unknown change as "every module".
	ErrDeliveryChangedPaths = errors.New("merged change has no verified changed paths")
	// ErrDeliveryNotQuarantined refuses a quarantine clear that names no
	// quarantined run.
	ErrDeliveryNotQuarantined = errors.New("delivery run is not quarantined")
	// ErrDeliveryLaterQuarantine refuses a clear of a quarantined run while a
	// later quarantine of the same module blocks it: the operator clears the
	// newest one, which covers the older ones.
	ErrDeliveryLaterQuarantine = errors.New("a later quarantine of the module blocks it")
	// ErrDeliveryNotAwaitingApproval refuses an approval of a run that is
	// not held for one (never held, already resumed, superseded or expired).
	ErrDeliveryNotAwaitingApproval = errors.New("delivery run is not awaiting approval")
	// ErrDeliveryApprovalExpired refuses an approval of a hold whose
	// deadline has passed: the controller stops it safely.
	ErrDeliveryApprovalExpired = errors.New("delivery approval deadline passed")
	// ErrDeliveryNewerRun refuses an approval of a held run whose module has
	// a newer run that entered the queue: approving it could roll
	// production back.
	ErrDeliveryNewerRun = errors.New("a newer run of the module exists")
)

// Delivery run states, stages, effect kinds, outcomes and reasons (0052, 0062, 0063, 0065).
const (
	DeliveryQueued  = "queued"
	DeliveryClaimed = "claimed"
	// DeliveryAwaitingApproval is a run held before its production patch
	// until an operator approves it (0065): open, at stage deploy, with no
	// claim.
	DeliveryAwaitingApproval = "awaiting-approval"
	DeliverySucceeded        = "succeeded"
	DeliveryFailed           = "failed"
	DeliveryStopped          = "stopped"
	DeliveryQuarantined      = "quarantined"

	StageBuild            = "build"
	StageRelease          = "release"
	StageDeploy           = "deploy"
	StageProductionVerify = "production-verify"

	EffectPipelineRun = "pipeline-run"
	EffectRelease     = "release"
	EffectPatch       = "patch"
	EffectRollout     = "rollout"
	EffectSmoke       = "smoke"
	EffectRollback    = "rollback"
	EffectRecovery    = "recovery"
	// EffectDependencyRefresh and EffectDependencyRefreshBrowser are the
	// maven-dependencies runs that refresh the shared Maven cache before a
	// merge that changed dependency key files is packaged (0062).
	EffectDependencyRefresh        = "dependency-refresh"
	EffectDependencyRefreshBrowser = "dependency-refresh-browser"
	// EffectSoak is the production soak window after the first passing
	// smoke round (delivery.soakSeconds): its intent marks the soak start
	// and its outcome the soak end (0063).
	EffectSoak = "soak"
	// EffectApproval is the approval hold before the production patch
	// (0065): its intent names the released image and marks the hold start,
	// its outcome is succeeded (approved) or failed approval-expired.
	EffectApproval = "approval"

	// ApprovalExpired is the run reason and effect diagnostic of a hold that
	// no approval answered before the deadline.
	ApprovalExpired = "approval-expired"

	OutcomeSucceeded = "succeeded"
	OutcomeFailed    = "failed"
	OutcomeNotSent   = "not-sent"
)

// DeliveryReasons is the closed reason vocabulary of a finished run.
var DeliveryReasons = []string{"superseded", "environment-mismatch", "registry-mismatch", "no-changed-paths", "module-plan-too-long", "module-unknown", "module-unselected", "source-unverified", "deployment-unavailable", "expired",
	"uncertain", "build-failed", "build-timeout", "image-push-failed", "registry-unavailable", "digest-mismatch", "revision-mismatch", "patch-precondition",
	"patch-failed", "rolled-back", "rollback-uncertain", "recovery-failed", "dependency-refresh-failed", "dependency-refresh-timeout", ApprovalExpired, "policy-frozen"}

// DeliveryCauses are the failures a rollback answered (DrillSmokeFailed: an
// operator's failure drill, 0066).
var DeliveryCauses = []string{"rollout-timeout", "rollout-failed", "smoke-failed", "soak-smoke-failed", "soak-restart", "soak-unready", DrillSmokeFailed}

// DeliveryEffectDiagnostics is the closed diagnostic vocabulary of a failed effect.
var DeliveryEffectDiagnostics = []string{"build-failed", "build-timeout", "image-push-failed", "registry-unavailable", "digest-mismatch", "revision-mismatch",
	"patch-precondition", "patch-failed", "rollout-timeout", "rollout-failed", "smoke-failed", "dependency-refresh-failed", "dependency-refresh-timeout",
	"soak-smoke-failed", "soak-restart", "soak-unready", ApprovalExpired}

// preClaimStops are the reasons a run may be recorded already stopped,
// before any claim or effect.
var preClaimStops = []string{"superseded", "environment-mismatch", "registry-mismatch", "no-changed-paths", "module-plan-too-long", "module-unknown"}

var (
	deliveryModule    = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	deliveryRunID     = regexp.MustCompile(`^delivery-[a-f0-9]{64}$`)
	deliveryResource  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)
	deliveryImage     = regexp.MustCompile(`^[a-z0-9][a-z0-9.:/_-]{0,430}@sha256:[a-f0-9]{64}$`)
	deliveryUID       = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	deliveryRepo      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	deliveryStages    = []string{StageBuild, StageRelease, StageDeploy, StageProductionVerify}
	deliveryKinds     = []string{EffectPipelineRun, EffectRelease, EffectPatch, EffectRollout, EffectSmoke, EffectRollback, EffectRecovery, EffectDependencyRefresh, EffectDependencyRefreshBrowser, EffectSoak, EffectApproval}
	deliveryOutcomes  = []string{OutcomeSucceeded, OutcomeFailed, OutcomeNotSent}
	deliveryTerminals = []string{DeliverySucceeded, DeliveryFailed, DeliveryStopped, DeliveryQuarantined}
)

// AssertDeliveryController refuses any identity other than the dedicated,
// unelevated delivery controller role.
func AssertDeliveryController(ctx context.Context, q Querier) error {
	return assertRole(ctx, q, DeliveryControllerRole)
}

// reconcileDeliveryControllerRole provisions (or disables) the optional
// delivery controller role with exactly deliveryPrivileges.
func reconcileDeliveryControllerRole(ctx context.Context, tx *sql.Tx, quotedSchema string, columnRevocations []string, password string, enabled bool) error {
	return reconcileOptionalRole(ctx, tx, optionalRole{component: DeliveryControllerComponent, role: DeliveryControllerRole, failure: "delivery controller privilege reconciliation failed"},
		quotedSchema, columnRevocations, password, enabled, deliveryPrivileges)
}

// DeliveryRunID is the stable id of the run delivering one module of one merge.
func DeliveryRunID(mergeID, module string) string {
	sum := sha256.Sum256([]byte(mergeID + "\x00" + module))
	return "delivery-" + hex.EncodeToString(sum[:])
}

// deliveryTx runs fn in a transaction as the delivery controller role.
// fn receives the bounded context and must use it for every statement.
func (db *DB) deliveryTx(ctx context.Context, fn func(ctx context.Context, tx *sql.Tx) error) error {
	if db == nil || db.Pool == nil {
		return ErrDelivery
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		if AssertDeliveryController(ctx, tx) != nil {
			return ErrDelivery
		}
		return fn(ctx, tx)
	})
}

// sanitize keeps the journal's own sentinels and maps everything else
// (driver errors, SQL text, row contents) to ErrDelivery.
func sanitize(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrDeliveryClaimLost), errors.Is(err, ErrDeliveryEffectRecorded), errors.Is(err, ErrDeliveryChangedPaths), errors.Is(err, ErrDeliveryUnverified),
		errors.Is(err, ErrDeliveryNotQuarantined), errors.Is(err, ErrDeliveryLaterQuarantine), errors.Is(err, ErrDeliveryNotAwaitingApproval), errors.Is(err, ErrDeliveryApprovalExpired), errors.Is(err, ErrDeliveryNewerRun):
		return err
	default:
		return ErrDelivery
	}
}

// UndeliveredMerges lists the merged records of repository merged at or
// after since that have no delivery run yet, oldest first, at most limit.
// The ids are candidates only: ReadDeliverySource verifies each record.
// exclude names merges the caller could not verify recently, so they never
// hold back the merges after them.
func (db *DB) UndeliveredMerges(ctx context.Context, repository string, since time.Time, limit int, exclude ...string) ([]string, error) {
	if limit < 1 || limit > 100 || !deliveryRepo.MatchString(repository) || len(exclude) > 1000 {
		return nil, ErrDelivery
	}
	for _, id := range exclude {
		if !mergeIDPattern.MatchString(id) {
			return nil, ErrDelivery
		}
	}
	if exclude == nil {
		exclude = []string{}
	}
	var ids []string
	err := db.deliveryTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT f.merge_id FROM merged_records f JOIN merge_requests m ON m.id=f.merge_id
 JOIN publication_requests p ON p.id=m.publication_id
 WHERE p.repository=$1 AND f.merged_at>=$2 AND NOT EXISTS(SELECT 1 FROM delivery_runs d WHERE d.merge_id=f.merge_id)
 AND NOT (f.merge_id = ANY($4::text[]))
 ORDER BY f.merged_at, f.merge_id LIMIT $3`, repository, since, limit, exclude)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, ErrDelivery
	}
	return ids, nil
}

// ReadDeliverySource reads and verifies one merged record exactly as
// ReadMergedBuildSource does, as the delivery controller. The changed paths
// come from the candidate deltas of the merged publication and, for an
// external review republication, every earlier publication of its round
// lineage: each delta must be the one its signed publication command binds.
// A lineage that cannot be read or verified, or that names no path, returns
// the source with ErrDeliveryChangedPaths.
func (db *DB) ReadDeliverySource(ctx context.Context, mergeID string) (MergedBuildSource, []string, error) {
	var source MergedBuildSource
	var paths []string
	err := db.deliveryTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		r, err := readMergedRecord(ctx, tx, mergeID, DeliveryControllerComponent)
		if errors.Is(err, ErrObservationUnavailable) {
			return ErrDelivery
		}
		if err != nil {
			return ErrDeliveryUnverified
		}
		if source, err = mergedBuildSource(r); err != nil {
			return ErrDeliveryUnverified
		}
		paths, err = deliveryChangedPaths(ctx, tx, mergeID, source)
		return err
	})
	if errors.Is(err, ErrDeliveryChangedPaths) {
		return source, nil, ErrDeliveryChangedPaths
	}
	if errors.Is(err, ErrDeliveryUnverified) {
		return MergedBuildSource{}, nil, ErrDeliveryUnverified
	}
	if err != nil {
		return MergedBuildSource{}, nil, ErrDelivery
	}
	return source, paths, nil
}

// maxDeliveryLineage bounds the republication lineage walked for paths.
const maxDeliveryLineage = 8

func deliveryChangedPaths(ctx context.Context, tx *sql.Tx, mergeID string, source MergedBuildSource) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `WITH RECURSIVE lineage(publication_id,depth) AS (
 SELECT m.publication_id,0 FROM merge_requests m WHERE m.id=$1
 UNION ALL SELECT x.publication_id,l.depth+1 FROM lineage l JOIN external_review_rounds x ON x.republication_id=l.publication_id WHERE l.depth<$2)
 SELECT p.payload,p.repository,c.delta_sha256,c.delta FROM lineage l JOIN publication_requests p ON p.id=l.publication_id
 JOIN execution_candidates c ON c.request_id=p.candidate_id ORDER BY l.depth`, mergeID, maxDeliveryLineage)
	if err != nil {
		// A failed read is retried on the next poll; only rows that were
		// read and do not verify are ErrDeliveryChangedPaths.
		return nil, ErrDelivery
	}
	defer rows.Close()
	seen := map[string]bool{}
	publications := 0
	for rows.Next() {
		var payload, delta []byte
		var repository, deltaDigest string
		if rows.Scan(&payload, &repository, &deltaDigest, &delta) != nil {
			return nil, ErrDelivery
		}
		// The publication command's binding fields (internal/publication;
		// that package depends on this one). The payload was verified when
		// the publication was admitted and is immutable since.
		var command struct {
			Repository  string `json:"repository"`
			IssueNumber int    `json:"issueNumber"`
			DeltaSHA256 string `json:"deltaSHA256"`
		}
		if json.Unmarshal(payload, &command) != nil || command.Repository != source.Repository || repository != source.Repository ||
			command.IssueNumber != source.IssueNumber || command.DeltaSHA256 != deltaDigest || authority.Digest(delta) != deltaDigest {
			return nil, ErrDeliveryChangedPaths
		}
		d, err := candidate.Decode(delta)
		if err != nil {
			return nil, ErrDeliveryChangedPaths
		}
		for _, change := range d.Changes {
			seen[change.Path] = true
		}
		publications++
	}
	if rows.Err() != nil {
		return nil, ErrDelivery
	}
	if publications == 0 || len(seen) == 0 {
		return nil, ErrDeliveryChangedPaths
	}
	paths := make([]string, 0, len(seen))
	for path := range seen {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths, nil
}

// DeliveryPlan is one module of a merge to record: queued, or stopped with
// a pre-claim reason (Reason set).
type DeliveryPlan struct {
	Module string
	Reason string
}

// EnqueueDelivery records the runs of one verified merge in one transaction,
// serialized with every other enqueue. A queued run stops the queued and
// approval-held runs of the same module from older merges (superseded); a run whose module already
// has a run of a newer merge is recorded stopped (superseded) instead. A
// merge that already has runs is refused, so each (merge, module) is
// recorded once.
func (db *DB) EnqueueDelivery(ctx context.Context, source MergedBuildSource, plans []DeliveryPlan) error {
	if !mergeIDPattern.MatchString(source.MergeID) || !deliveryRepo.MatchString(source.Repository) || source.IssueNumber < 1 ||
		!modelSHA.MatchString(source.SourceSHA) || !modelDigest.MatchString(source.MergeRecordSHA256) || source.MergedAt.IsZero() ||
		len(plans) == 0 || len(plans) > 16 {
		return ErrDelivery
	}
	modules := map[string]bool{}
	for _, plan := range plans {
		if !deliveryModule.MatchString(plan.Module) || modules[plan.Module] || (plan.Reason != "" && !slices.Contains(preClaimStops, plan.Reason)) {
			return ErrDelivery
		}
		modules[plan.Module] = true
	}
	return sanitize(db.deliveryTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(73421052)`); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM delivery_runs WHERE merge_id=$1)`, source.MergeID).Scan(&exists); err != nil || exists {
			return ErrDelivery
		}
		for _, plan := range plans {
			state, reason := DeliveryQueued, plan.Reason
			if reason == "" {
				var newer bool
				// Only a newer run that entered the queue replaces this one;
				// a newer merge refused before any claim never does.
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM delivery_runs WHERE repository=$1 AND module=$2 AND merged_at>$3
 AND (state<>'stopped' OR claim_token IS NOT NULL OR reason='superseded'))`,
					source.Repository, plan.Module, source.MergedAt).Scan(&newer); err != nil {
					return err
				}
				if newer {
					reason = "superseded"
				}
			}
			var finished any
			if reason != "" {
				state, finished = DeliveryStopped, time.Now().UTC()
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO delivery_runs(id,merge_id,module,repository,issue_number,source_sha,merge_record_sha256,merged_at,state,reason,finished_at)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,CASE WHEN $11::timestamptz IS NULL THEN NULL ELSE clock_timestamp() END)`,
				DeliveryRunID(source.MergeID, plan.Module), source.MergeID, plan.Module, source.Repository, source.IssueNumber, source.SourceSHA,
				source.MergeRecordSHA256, source.MergedAt, state, reason, finished); err != nil {
				return err
			}
			if state == DeliveryQueued {
				// A run held for approval (0065) is superseded like a queued
				// one: the newer run carries its change and is approved on
				// its own.
				if _, err := tx.ExecContext(ctx, `UPDATE delivery_runs SET state='stopped',reason='superseded',finished_at=clock_timestamp(),updated_at=clock_timestamp()
 WHERE repository=$1 AND module=$2 AND state IN ('queued','awaiting-approval') AND merged_at<$3`, source.Repository, plan.Module, source.MergedAt); err != nil {
					return err
				}
			}
		}
		return nil
	}))
}

// DeliveryRefreshPending reports whether an earlier run of the claimed
// run's module may have left a dependency refresh undone: a run of an older
// merge, merged after the newest run of the module whose image build or
// dependency refresh succeeded, that itself never built (superseded, stopped,
// failed, quarantined or expired). Its merge's dependency change is part of
// this run's tree, but not of its changed paths. A cache that a later build
// or refresh proved sufficient ends the obligation. Read-only.
func (db *DB) DeliveryRefreshPending(ctx context.Context, run *DeliveryRun) (bool, error) {
	if run == nil || !deliveryRunID.MatchString(run.ID) || !deliveryRepo.MatchString(run.Repository) || !deliveryModule.MatchString(run.Module) {
		return false, ErrDelivery
	}
	var pending bool
	err := db.deliveryTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `WITH proven AS (
   SELECT max(r.merged_at) AS at FROM delivery_runs r JOIN delivery_effects e ON e.run_id=r.id
   WHERE r.repository=$1 AND r.module=$2 AND r.merged_at<$3 AND e.outcome='succeeded'
     AND e.kind IN ('pipeline-run','dependency-refresh','dependency-refresh-browser'))
 SELECT EXISTS(SELECT 1 FROM delivery_runs o, proven
   WHERE o.repository=$1 AND o.module=$2 AND o.merged_at<$3 AND o.id<>$4
     AND o.merged_at>COALESCE(proven.at,'-infinity'::timestamptz) AND o.state IN ('stopped','failed','quarantined')
     AND NOT EXISTS(SELECT 1 FROM delivery_effects x WHERE x.run_id=o.id AND x.kind='pipeline-run' AND x.outcome='succeeded'))`,
			run.Repository, run.Module, run.MergedAt, run.ID).Scan(&pending)
	})
	if err != nil {
		return false, ErrDelivery
	}
	return pending, nil
}

// DeliveryRun is one claimed run.
type DeliveryRun struct {
	ID, MergeID, Module, Repository string
	IssueNumber                     int
	SourceSHA, MergeRecordSHA256    string
	MergedAt                        time.Time
	State, Stage, Reason, Cause     string
	Token                           string
	ClaimUntil                      time.Time
	// Approval is set on a run ResumeDelivery claimed from its approval
	// hold (0065): ApprovalApproved or ApprovalExpired; Image is the
	// released image the hold named.
	Approval string
	Image    string
}

// ApprovalApproved is DeliveryRun.Approval of a run resumed with an approval.
const ApprovalApproved = "approved"

func validLease(lease time.Duration) bool { return lease >= time.Second && lease <= 30*time.Minute }

// ClaimDelivery claims the oldest queued run exactly once: it moves from
// queued to claimed under a fresh token, and no two callers receive the same
// run. A run whose module has another claimed run (an active delivery, or a
// lapsed claim recovery has not stopped yet) waits, and so does a run whose
// module has a blocking quarantine (0064): it stays queued until an operator
// clears the quarantine. Runs of other modules are claimed as before.
func (db *DB) ClaimDelivery(ctx context.Context, lease time.Duration) (DeliveryRun, bool, error) {
	if !validLease(lease) {
		return DeliveryRun{}, false, ErrDelivery
	}
	var run DeliveryRun
	found := false
	err := db.deliveryTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// Another claimer may win the module's single claim (the partial
		// unique index of 0052): that is contention, not an error.
		if _, err := tx.ExecContext(ctx, `SAVEPOINT claim`); err != nil {
			return err
		}
		token := NewID()
		row := tx.QueryRowContext(ctx, `UPDATE delivery_runs SET state='claimed',claim_token=$1,claim_until=clock_timestamp()+make_interval(secs=>$2),updated_at=clock_timestamp()
 WHERE id=(SELECT q.id FROM delivery_runs q WHERE q.state='queued'
   AND NOT EXISTS(SELECT 1 FROM delivery_runs c WHERE c.repository=q.repository AND c.module=q.module AND c.state='claimed')
   AND NOT EXISTS(SELECT 1 FROM delivery_runs b WHERE b.repository=q.repository AND b.module=q.module AND `+blockingQuarantine+`)
   ORDER BY q.merged_at,q.id LIMIT 1 FOR UPDATE SKIP LOCKED) AND state='queued'
 RETURNING id,merge_id,module,repository,issue_number,source_sha,merge_record_sha256,merged_at,state,stage,reason,cause,claim_token::text,claim_until`,
			token, lease.Seconds())
		err := row.Scan(&run.ID, &run.MergeID, &run.Module, &run.Repository, &run.IssueNumber, &run.SourceSHA, &run.MergeRecordSHA256, &run.MergedAt,
			&run.State, &run.Stage, &run.Reason, &run.Cause, &run.Token, &run.ClaimUntil)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			_, err = tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT claim`)
			return err
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		// A run that was claimed while a newer merge was recorded, then
		// parked for approval, was not superseded by that enqueue: the claim
		// of the newer run supersedes it here (0065).
		return supersedeHeld(ctx, tx)
	})
	if err != nil {
		return DeliveryRun{}, false, ErrDelivery
	}
	run.MergedAt, run.ClaimUntil = run.MergedAt.UTC(), run.ClaimUntil.UTC()
	return run, found, nil
}

// live locks the run when it is still claimed under run.Token with a lease
// that has not lapsed.
func live(ctx context.Context, tx *sql.Tx, run *DeliveryRun) error {
	if run == nil || !deliveryRunID.MatchString(run.ID) || !deliveryUID.MatchString(run.Token) {
		return ErrDeliveryClaimLost
	}
	var ok bool
	err := tx.QueryRowContext(ctx, `SELECT true FROM delivery_runs WHERE id=$1 AND state='claimed' AND claim_token=$2::uuid AND claim_until>clock_timestamp() FOR UPDATE`,
		run.ID, run.Token).Scan(&ok)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrDeliveryClaimLost
	}
	return err
}

// RenewDelivery extends the live claim by lease from now.
func (db *DB) RenewDelivery(ctx context.Context, run *DeliveryRun, lease time.Duration) error {
	if !validLease(lease) {
		return ErrDelivery
	}
	return sanitize(db.deliveryTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := live(ctx, tx, run); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `UPDATE delivery_runs SET claim_until=clock_timestamp()+make_interval(secs=>$2),updated_at=clock_timestamp() WHERE id=$1 RETURNING claim_until`,
			run.ID, lease.Seconds()).Scan(&run.ClaimUntil)
	}))
}

// AdvanceDelivery records that the live run entered stage.
func (db *DB) AdvanceDelivery(ctx context.Context, run *DeliveryRun, stage string) error {
	if !slices.Contains(deliveryStages, stage) {
		return ErrDelivery
	}
	return sanitize(db.deliveryTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := live(ctx, tx, run); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE delivery_runs SET stage=$2,updated_at=clock_timestamp() WHERE id=$1`, run.ID, stage); err != nil {
			return err
		}
		run.Stage = stage
		return nil
	}))
}

// DeliveryIntent is what an effect names before it is sent.
type DeliveryIntent struct {
	ResourceName  string
	PreviousImage string
	Image         string
}

// BeginDeliveryEffect records the intent of one effect under the live claim,
// before the effect is sent. A second intent of the same kind for the run is
// refused with ErrDeliveryEffectRecorded.
func (db *DB) BeginDeliveryEffect(ctx context.Context, run *DeliveryRun, kind string, intent DeliveryIntent) error {
	if !slices.Contains(deliveryKinds, kind) || (intent.ResourceName != "" && !deliveryResource.MatchString(intent.ResourceName)) ||
		(intent.Image != "" && !deliveryImage.MatchString(intent.Image)) || len(intent.PreviousImage) > 512 {
		return ErrDelivery
	}
	return sanitize(db.deliveryTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := live(ctx, tx, run); err != nil {
			return err
		}
		var recorded bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM delivery_effects WHERE run_id=$1 AND kind=$2)`, run.ID, kind).Scan(&recorded); err != nil {
			return err
		}
		if recorded {
			return ErrDeliveryEffectRecorded
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO delivery_effects(run_id,kind,token,resource_name,previous_image,image) VALUES($1,$2,$3,NULLIF($4,''),NULLIF($5,''),NULLIF($6,''))`,
			run.ID, kind, NewID(), intent.ResourceName, intent.PreviousImage, intent.Image)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return ErrDeliveryEffectRecorded
		}
		return err
	}))
}

// DeliveryOutcome completes one effect.
type DeliveryOutcome struct {
	Outcome      string
	Diagnostic   string
	ResourceName string
	ResourceUID  string
	Image        string
	// Record is the unsigned release record (release effect only).
	Record []byte
}

// CompleteDeliveryEffect records the outcome of an effect in intent, once,
// under the live claim.
func (db *DB) CompleteDeliveryEffect(ctx context.Context, run *DeliveryRun, kind string, o DeliveryOutcome) error {
	if !slices.Contains(deliveryKinds, kind) || !slices.Contains(deliveryOutcomes, o.Outcome) ||
		(o.Outcome == OutcomeFailed) != (o.Diagnostic != "") || (o.Diagnostic != "" && !slices.Contains(DeliveryEffectDiagnostics, o.Diagnostic)) ||
		(o.ResourceName != "" && !deliveryResource.MatchString(o.ResourceName)) || (o.ResourceUID != "" && !deliveryUID.MatchString(o.ResourceUID)) ||
		(o.Image != "" && !deliveryImage.MatchString(o.Image)) || len(o.Record) > 8192 || (len(o.Record) > 0 && kind != EffectRelease) {
		return ErrDelivery
	}
	var record, digest any
	if len(o.Record) > 0 {
		record, digest = o.Record, authority.Digest(o.Record)
	}
	return sanitize(db.deliveryTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := live(ctx, tx, run); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE delivery_effects SET outcome=$3,diagnostic=$4,resource_name=COALESCE(NULLIF($5,''),resource_name),
 resource_uid=COALESCE(NULLIF($6,'')::uuid,resource_uid),image=COALESCE(NULLIF($7,''),image),record=$8,record_sha256=$9,completed_at=clock_timestamp()
 WHERE run_id=$1 AND kind=$2 AND completed_at IS NULL`, run.ID, kind, o.Outcome, o.Diagnostic, o.ResourceName, o.ResourceUID, o.Image, record, digest)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return ErrDelivery
		}
		return nil
	}))
}

// FinishDelivery ends the live run: succeeded (after production-verify), or
// failed, stopped or quarantined with a reason and, after a rollback, the
// failure it answered.
func (db *DB) FinishDelivery(ctx context.Context, run *DeliveryRun, state, reason, cause string) error {
	rollback := reason == "rolled-back" || reason == "rollback-uncertain" || reason == "recovery-failed"
	if !slices.Contains(deliveryTerminals, state) || (state == DeliverySucceeded) != (reason == "") ||
		(reason != "" && !slices.Contains(DeliveryReasons, reason)) || rollback != (cause != "") || (cause != "" && !slices.Contains(DeliveryCauses, cause)) {
		return ErrDelivery
	}
	return sanitize(db.deliveryTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := live(ctx, tx, run); err != nil {
			return err
		}
		if state == DeliverySucceeded && run.Stage != StageProductionVerify {
			return ErrDelivery
		}
		if _, err := tx.ExecContext(ctx, `UPDATE delivery_runs SET state=$2,reason=$3,cause=$4,finished_at=clock_timestamp(),updated_at=clock_timestamp() WHERE id=$1`,
			run.ID, state, reason, cause); err != nil {
			return err
		}
		run.State, run.Reason, run.Cause = state, reason, cause
		return nil
	}))
}

// RecoverDeliveries ends every run whose claim lapsed; it is never claimed
// again. A run that may have changed production (a patch or rollback intent
// or outcome other than not-sent or a failed precondition) is quarantined as
// uncertain; any other is stopped as expired. It returns how many it ended.
func (db *DB) RecoverDeliveries(ctx context.Context) (int, error) {
	n := 0
	err := db.deliveryTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// Lock the lapsed runs first. An effect intent written under the
		// claim holds the same row lock, so it has committed before this
		// returns, and the effect read below (a later statement, a new
		// snapshot) sees it.
		rows, err := tx.QueryContext(ctx, `SELECT id FROM delivery_runs WHERE state='claimed' AND claim_until<=clock_timestamp() ORDER BY id FOR UPDATE`)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			var sent bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM delivery_effects WHERE run_id=$1 AND kind IN ('patch','rollback') AND outcome NOT IN ('not-sent','failed'))`, id).Scan(&sent); err != nil {
				return err
			}
			state, reason := DeliveryStopped, "expired"
			if sent {
				state, reason = DeliveryQuarantined, "uncertain"
			}
			if _, err := tx.ExecContext(ctx, `UPDATE delivery_runs SET state=$2,reason=$3,finished_at=clock_timestamp(),updated_at=clock_timestamp()
 WHERE id=$1 AND state='claimed' AND claim_until<=clock_timestamp()`, id, state, reason); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	if err != nil {
		return 0, ErrDelivery
	}
	return n, nil
}

// DeliveryEffect is one recorded effect (for the controller's own reads).
type DeliveryEffect struct {
	Kind, ResourceName, ResourceUID, Image, PreviousImage string
	Outcome, Diagnostic                                   string
	Record                                                []byte
	CreatedAt                                             time.Time
	CompletedAt                                           *time.Time
}

// ReadDeliveryEffects returns the effects of one run, oldest first.
func (db *DB) ReadDeliveryEffects(ctx context.Context, runID string) ([]DeliveryEffect, error) {
	if !deliveryRunID.MatchString(runID) {
		return nil, ErrDelivery
	}
	var out []DeliveryEffect
	err := db.deliveryTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT kind,COALESCE(resource_name,''),COALESCE(resource_uid::text,''),COALESCE(image,''),COALESCE(previous_image,''),
 outcome,diagnostic,record,created_at,completed_at FROM delivery_effects WHERE run_id=$1 ORDER BY created_at,kind`, runID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e DeliveryEffect
			var completed sql.NullTime
			if err := rows.Scan(&e.Kind, &e.ResourceName, &e.ResourceUID, &e.Image, &e.PreviousImage, &e.Outcome, &e.Diagnostic, &e.Record, &e.CreatedAt, &completed); err != nil {
				return err
			}
			e.CreatedAt, e.CompletedAt = e.CreatedAt.UTC(), timePtr(completed)
			out = append(out, e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, ErrDelivery
	}
	return out, nil
}

// DeliveryRunState is the recorded state of one run.
type DeliveryRunState struct {
	State, Stage, Reason, Cause string
}

// ReadDeliveryRun returns the recorded state of one run.
func (db *DB) ReadDeliveryRun(ctx context.Context, runID string) (DeliveryRunState, error) {
	if !deliveryRunID.MatchString(runID) {
		return DeliveryRunState{}, ErrDelivery
	}
	var s DeliveryRunState
	err := db.deliveryTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT state,stage,reason,cause FROM delivery_runs WHERE id=$1`, runID).Scan(&s.State, &s.Stage, &s.Reason, &s.Cause)
	})
	if err != nil {
		return DeliveryRunState{}, ErrDelivery
	}
	return s, nil
}

// blockingQuarantine is the condition, over a delivery_runs row aliased b, of
// a quarantine that still blocks its module (0064): the run is quarantined,
// no clear covers it (a clear of a run of the same repository and module
// that finished at or after it), and no run of the module succeeded after it
// (a later delivery proved production again, which can only be a quarantine
// recorded before 0064 existed).
const blockingQuarantine = `b.state='quarantined'
 AND NOT EXISTS(SELECT 1 FROM delivery_runs s WHERE s.repository=b.repository AND s.module=b.module AND s.state='succeeded' AND s.finished_at>b.finished_at)
 AND NOT EXISTS(SELECT 1 FROM delivery_quarantine_clears cl JOIN delivery_runs x ON x.id=cl.run_id
   WHERE x.repository=b.repository AND x.module=b.module AND x.finished_at>=b.finished_at)`

// maxDeliveryQuarantines bounds the modules one read lists (a manifest
// declares at most 16 delivery modules).
const maxDeliveryQuarantines = 100

// DeliveryQuarantine is one quarantined run that still blocks its module.
type DeliveryQuarantine struct {
	RunID, MergeID, Module string
	IssueNumber            int
	SourceSHA, Reason      string
	Cause                  string
	FinishedAt             time.Time
	// Held counts the module's queued runs the quarantine holds.
	Held int
}

// DeliveryQuarantines lists, for each module of repository that a quarantine
// blocks, its newest blocking quarantined run (the one a clear must name; it
// covers the older ones), by module, at most maxDeliveryQuarantines modules.
// Read-only.
func (db *DB) DeliveryQuarantines(ctx context.Context, repository string) ([]DeliveryQuarantine, error) {
	if !deliveryRepo.MatchString(repository) {
		return nil, ErrDelivery
	}
	var out []DeliveryQuarantine
	err := db.deliveryTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT ON (b.module) b.id,b.merge_id,b.module,b.issue_number,b.source_sha,b.reason,b.cause,b.finished_at,
 (SELECT count(*) FROM delivery_runs h WHERE h.repository=b.repository AND h.module=b.module AND h.state='queued')
 FROM delivery_runs b WHERE b.repository=$1 AND `+blockingQuarantine+`
 ORDER BY b.module,b.finished_at DESC,b.id LIMIT $2`, repository, maxDeliveryQuarantines)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var q DeliveryQuarantine
			if err := rows.Scan(&q.RunID, &q.MergeID, &q.Module, &q.IssueNumber, &q.SourceSHA, &q.Reason, &q.Cause, &q.FinishedAt, &q.Held); err != nil {
				return err
			}
			q.FinishedAt = q.FinishedAt.UTC()
			out = append(out, q)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, ErrDelivery
	}
	return out, nil
}

var (
	deliveryActor = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]{0,99}$`)
	// deliveryNote is printable text: no control character (0064 refuses
	// [[:cntrl:]] too).
	deliveryNote = regexp.MustCompile(`^[^\x00-\x1f\x7f-\x{9f}]{1,500}$`)
)

// DeliveryQuarantineClear is the recorded clear of one quarantined run.
type DeliveryQuarantineClear struct {
	RunID, Repository, Module string
	// Recorded is false when the run was already cleared: the clear is
	// idempotent and the first one stands (actor, note and time).
	Recorded  bool
	ClearedAt time.Time
	// Blocked reports a quarantine of the module that still blocks it (one
	// that finished after the cleared run).
	Blocked bool
}

// ClearDeliveryQuarantine records an operator's clear of one quarantined run:
// who cleared it and why, at the database time. The clear covers every
// quarantine of the run's repository and module that finished at or before
// it, so the next claim may take the module's queued runs again. Clearing a
// run twice records nothing more (Recorded false); a run that is not
// quarantined is refused with ErrDeliveryNotQuarantined, and a run with a
// later quarantine of its module that still blocks it with
// ErrDeliveryLaterQuarantine (the newest is cleared, so a clear never leaves
// its module blocked by a quarantine the operator did not name). Only a run
// of repository (the installed scope) is cleared.
func (db *DB) ClearDeliveryQuarantine(ctx context.Context, repository, runID, actor, note string) (DeliveryQuarantineClear, error) {
	if !deliveryRepo.MatchString(repository) || !deliveryRunID.MatchString(runID) || !deliveryActor.MatchString(actor) || len(note) > 500 || !utf8.ValidString(note) || !deliveryNote.MatchString(note) {
		return DeliveryQuarantineClear{}, ErrDelivery
	}
	out := DeliveryQuarantineClear{RunID: runID}
	err := db.deliveryTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var state string
		// A finished run is immutable, so it needs no lock; two concurrent
		// clears of one run meet on the primary key (the second records
		// nothing).
		err := tx.QueryRowContext(ctx, `SELECT state,repository,module FROM delivery_runs WHERE id=$1 AND repository=$2`, runID, repository).Scan(&state, &out.Repository, &out.Module)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && state != DeliveryQuarantined) {
			return ErrDeliveryNotQuarantined
		}
		if err != nil {
			return err
		}
		var recorded, later bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM delivery_quarantine_clears WHERE run_id=$1),
 EXISTS(SELECT 1 FROM delivery_runs r, delivery_runs b WHERE r.id=$1 AND b.repository=r.repository AND b.module=r.module AND b.finished_at>r.finished_at AND `+blockingQuarantine+`)`,
			runID).Scan(&recorded, &later); err != nil {
			return err
		}
		if !recorded && later {
			return ErrDeliveryLaterQuarantine
		}
		err = tx.QueryRowContext(ctx, `INSERT INTO delivery_quarantine_clears(run_id,actor,note) VALUES($1,$2,$3) ON CONFLICT (run_id) DO NOTHING RETURNING cleared_at`,
			runID, actor, note).Scan(&out.ClearedAt)
		switch {
		case err == nil:
			out.Recorded = true
		case errors.Is(err, sql.ErrNoRows):
			if err := tx.QueryRowContext(ctx, `SELECT cleared_at FROM delivery_quarantine_clears WHERE run_id=$1`, runID).Scan(&out.ClearedAt); err != nil {
				return err
			}
		default:
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM delivery_runs b WHERE b.repository=$1 AND b.module=$2 AND `+blockingQuarantine+`)`,
			out.Repository, out.Module).Scan(&out.Blocked)
	})
	if errors.Is(err, ErrDeliveryNotQuarantined) || errors.Is(err, ErrDeliveryLaterQuarantine) {
		return DeliveryQuarantineClear{}, err
	}
	if err != nil {
		return DeliveryQuarantineClear{}, ErrDelivery
	}
	out.ClearedAt = out.ClearedAt.UTC()
	return out, nil
}
