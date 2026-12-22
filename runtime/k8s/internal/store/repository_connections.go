package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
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
// in flight: a claimed stage, a queued stage after generation, or a fresh
// supersession intent. Draining the repository comes first (epic #1639).
var ErrRepositoryBusy = errors.New("repository has work in flight")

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
// It refuses with ErrRepositoryBusy, changing nothing, while the repository
// has work in flight: a claimed generation, verification, review,
// publication, merge or delivery, a queued stage after generation, or a
// fresh supersession intent. Rows of every other repository are untouched.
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
		var busy bool
		if err = tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM public.execution_requests WHERE repository=$1 AND state='claimed')
 OR EXISTS(SELECT 1 FROM public.verification_requests v JOIN public.execution_requests e ON e.id=v.candidate_id WHERE e.repository=$1 AND v.state IN ('queued','claimed'))
 OR EXISTS(SELECT 1 FROM public.review_runs r JOIN public.execution_requests e ON e.id=r.candidate_id WHERE e.repository=$1 AND r.state IN ('queued','claimed'))
 OR EXISTS(SELECT 1 FROM public.publication_requests p JOIN public.execution_requests e ON e.id=p.candidate_id WHERE e.repository=$1 AND p.state IN ('queued','claimed'))
 OR EXISTS(SELECT 1 FROM public.merge_requests m JOIN public.publication_requests p ON p.id=m.publication_id JOIN public.execution_requests e ON e.id=p.candidate_id
   WHERE e.repository=$1 AND m.state IN ('queued','claimed'))
 OR EXISTS(SELECT 1 FROM public.delivery_runs d WHERE d.repository=$1 AND d.state IN ('queued','claimed'))
 OR EXISTS(SELECT 1 FROM public.merge_strandings s WHERE s.repository=$1 AND s.state='intent')`, c.Repository).Scan(&busy); err != nil {
			return ErrRepositoryConnection
		}
		if busy {
			return ErrRepositoryBusy
		}
		if out.Strandings, err = count(`DELETE FROM public.merge_strandings WHERE repository=$1 AND state='stranded'`); err != nil {
			return err
		}
		return insertRepositoryConnection(ctx, tx, c, RepositoryDisconnected)
	})
	if errors.Is(err, ErrRepositoryBusy) {
		return RepositoryDisconnect{}, ErrRepositoryBusy
	}
	if err != nil {
		return RepositoryDisconnect{}, ErrRepositoryConnection
	}
	return out, nil
}
