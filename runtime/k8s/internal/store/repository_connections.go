package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"
)

// Repository connections (migration 0092, issue #1641, epic #1639): the
// audit record of an installation connecting to and disconnecting from a
// repository, and the disconnect that ends a departing repository's work.

// Repository connection states.
const (
	RepositoryConnected    = "connected"
	RepositoryDisconnected = "disconnected"
)

// RepositoryDisconnectedStop is the stop reason of a queued generation whose
// repository was disconnected (migration 0092).
const RepositoryDisconnectedStop = "repository-disconnected"

// ErrRepositoryConnection never carries driver errors or row contents.
var ErrRepositoryConnection = errors.New("repository connection refused")

// ErrRepositoryBusy refuses a disconnect while the repository still has work
// in flight (RepositoryQuiescence.Busy). Draining the repository comes first
// (epic #1639). A refusal is a RepositoryBusyError naming the counts.
var ErrRepositoryBusy = errors.New("repository has work in flight")

// ErrRepositoryServed refuses a disconnect of the repository the
// installation serves: the rotation rebinds to another repository first, and
// records that connection, before it disconnects the departing one.
var ErrRepositoryServed = errors.New("repository is the one the installation serves; rebind first")

// RepositoryConnection is one connection change: the repository, the binding
// it names (public SHA-256 digests of the signed authority policy, the
// project manifest and the intake configuration), who made it and why.
type RepositoryConnection struct {
	Repository, AuthorityRevision, ProjectSHA256, IntakeDigest string
	Actor, Reason                                              string
}

func (c RepositoryConnection) valid() bool {
	return laneRepository.MatchString(c.Repository) && modelDigest.MatchString(c.AuthorityRevision) && modelDigest.MatchString(c.ProjectSHA256) &&
		modelDigest.MatchString(c.IntakeDigest) && deliveryActor.MatchString(c.Actor) && deliveryNote.MatchString(c.Reason) && len(c.Reason) <= 500
}

// RepositoryDisconnect is what one disconnect ended: the work items stopped
// (failed), the queued generations stopped with RepositoryDisconnectedStop,
// the stranded publication records dropped, and the stale supersession
// intents recorded uncertain.
type RepositoryDisconnect struct {
	WorkItems, Executions, Strandings, StaleIntents int
}

// maintenanceTx opens a maintenance transaction: the caller must be the
// installation's maintenance identity (a superuser or a BYPASSRLS owner, as
// for the upgrade fence) on a primary, and holds the maintenance advisory
// lock that also excludes migrations and upgrade fences for the
// transaction's life. Row security is off, so a non-maintenance role fails
// instead of reading a filtered view.
func (db *DB) maintenanceTx(ctx context.Context, fn func(*sql.Tx) error) error {
	if db == nil || db.Pool == nil {
		return ErrRepositoryConnection
	}
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		for _, statement := range []string{`SET LOCAL statement_timeout='5000ms'`, `SET LOCAL lock_timeout='2000ms'`, `SET LOCAL row_security=off`} {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return ErrRepositoryConnection
			}
		}
		var maintenance bool
		if err := tx.QueryRowContext(ctx, `SELECT NOT pg_is_in_recovery()
 AND EXISTS(SELECT 1 FROM pg_roles WHERE rolname=current_user AND (rolsuper OR rolbypassrls))
 AND pg_try_advisory_xact_lock(73421019)`).Scan(&maintenance); err != nil || !maintenance {
			return ErrRepositoryConnection
		}
		return fn(tx)
	})
}

func insertRepositoryConnection(ctx context.Context, tx *sql.Tx, c RepositoryConnection, state string) error {
	result, err := tx.ExecContext(ctx, `INSERT INTO public.repository_connections(id,repository,state,authority_revision,project_sha256,intake_digest,actor,reason)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, NewID(), c.Repository, state, c.AuthorityRevision, c.ProjectSHA256, c.IntakeDigest, c.Actor, c.Reason)
	if err != nil {
		return ErrRepositoryConnection
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return ErrRepositoryConnection
	}
	return nil
}

// RecordRepositoryConnection records that the installation connected to
// c.Repository under the binding c names. It changes nothing else.
func (db *DB) RecordRepositoryConnection(ctx context.Context, c RepositoryConnection) error {
	if !c.valid() {
		return ErrRepositoryConnection
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err := db.maintenanceTx(ctx, func(tx *sql.Tx) error { return insertRepositoryConnection(ctx, tx, c, RepositoryConnected) })
	if err != nil {
		return ErrRepositoryConnection
	}
	return nil
}

// DisconnectRepository ends c.Repository's work in one maintenance
// transaction and records the disconnect (c names the departing binding):
//   - every work item of the repository that is not completed or failed is
//     failed, a terminal status no stage selects again;
//   - every queued generation of the repository is stopped with
//     RepositoryDisconnectedStop (no claim exists, so no pod runs for it);
//   - the repository's stranded publication records are dropped, and its
//     supersession intents older than SupersessionIntentAge are recorded
//     uncertain, as an observation would; finished supersessions and their
//     branch deletions stay as history.
//
// It refuses, changing nothing:
//   - with ErrRepositoryServed unless the newest connection record names
//     another repository: "rebind first" is enforced from the audit record,
//     which the rotation writes once the rebind to that repository is
//     observed. An installation with no connection record is refused too;
//   - with a RepositoryBusyError (ErrRepositoryBusy) while the repository
//     has work in flight by the one quiescence definition
//     (RepositoryQuiescence.Busy) that the drain polls, read after the
//     queued generations are stopped and the stale intents recorded.
//     Publications awaiting merge do not refuse it: their work items are
//     failed with the rest. Neither do stop, note, admission or readiness
//     feedback intents older than their intent age: by the feedback intent
//     age rule (repositoryQuiescenceQuery, issue #1756) they are no work in
//     flight, and they stay in intent for the release manager's sweep.
//
// Before it reads anything it locks every table the quiescence definition
// reads in SHARE mode (repositoryQuiescenceTables). A writer at READ
// COMMITTED that inserted or updated one of them (a handoff, a claim, an
// intent) holds ROW EXCLUSIVE until it commits, so the lock waits for it
// (bounded by lock_timeout) and the check, a later statement, sees its row;
// a writer that starts later waits until the disconnect commits. A writer
// that read before the disconnect and writes after it commits is not
// stopped by the lock: the served refusal covers it, because the
// installation was rebound away first and every stage selector is bound to
// the current policy. Rows of every other repository are untouched; their
// writers only wait, for up to the lock timeout, so a disconnect belongs
// after the intake is paused and the drain is done.
func (db *DB) DisconnectRepository(ctx context.Context, c RepositoryConnection) (RepositoryDisconnect, error) {
	if !c.valid() {
		return RepositoryDisconnect{}, ErrRepositoryConnection
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out RepositoryDisconnect
	err := db.maintenanceTx(ctx, func(tx *sql.Tx) error {
		out = RepositoryDisconnect{}
		count := func(statement string) (int, error) {
			result, err := tx.ExecContext(ctx, statement, c.Repository)
			if err != nil {
				return 0, ErrRepositoryConnection
			}
			n, err := result.RowsAffected()
			if err != nil {
				return 0, ErrRepositoryConnection
			}
			return int(n), nil
		}
		if _, err := tx.ExecContext(ctx, `LOCK TABLE `+strings.Join(repositoryQuiescenceTables, ",")+` IN SHARE MODE`); err != nil {
			return ErrRepositoryConnection
		}
		var served sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT repository FROM public.repository_connections WHERE state='connected' ORDER BY at DESC,id LIMIT 1`).Scan(&served); err != nil && err != sql.ErrNoRows {
			return ErrRepositoryConnection
		}
		if !served.Valid || served.String == c.Repository {
			return ErrRepositoryServed
		}
		var err error
		// Stopping the queued generations first locks them: a worker's claim
		// waits for this transaction and then finds them stopped.
		if out.Executions, err = count(`UPDATE public.execution_requests SET state='stopped',stop_reason='` + RepositoryDisconnectedStop + `',updated_at=clock_timestamp()
 WHERE repository=$1 AND state='queued'`); err != nil {
			return err
		}
		if out.WorkItems, err = count(`UPDATE public.work_items w SET status='failed',updated_at=clock_timestamp() FROM public.plans p
 WHERE w.plan_id=p.id AND p.repository=$1 AND w.status NOT IN ('completed','failed')`); err != nil {
			return err
		}
		if out.StaleIntents, err = count(`UPDATE public.merge_strandings SET state='uncertain',finished_at=clock_timestamp()
 WHERE repository=$1 AND state='intent' AND started_at<=clock_timestamp()-interval '` + strconv.Itoa(int(SupersessionIntentAge/time.Second)) + ` seconds'`); err != nil {
			return err
		}
		counts, err := repositoryQuiescence(ctx, tx, c.Repository)
		if err != nil {
			return ErrRepositoryConnection
		}
		if counts.Busy() {
			return RepositoryBusyError{Counts: counts}
		}
		if out.Strandings, err = count(`DELETE FROM public.merge_strandings WHERE repository=$1 AND state='stranded'`); err != nil {
			return err
		}
		return insertRepositoryConnection(ctx, tx, c, RepositoryDisconnected)
	})
	var busy RepositoryBusyError
	if errors.As(err, &busy) {
		return RepositoryDisconnect{}, busy
	}
	if errors.Is(err, ErrRepositoryServed) {
		return RepositoryDisconnect{}, ErrRepositoryServed
	}
	if err != nil {
		return RepositoryDisconnect{}, ErrRepositoryConnection
	}
	return out, nil
}
