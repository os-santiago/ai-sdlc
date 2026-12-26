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

// Repository connection states. RepositoryUnbound (migration 0099, issue
// #1757) records that the installation left c.Repository without binding
// another one: it serves no repository until the next connection record.
const (
	RepositoryConnected    = "connected"
	RepositoryDisconnected = "disconnected"
	RepositoryUnbound      = "unbound"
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
// records that connection, before it disconnects the departing one; a
// disconnect-only operation unbinds it instead (UnbindRepository).
var ErrRepositoryServed = errors.New("repository is the one the installation serves; rebind or unbind first")

// ErrRepositoryNotBound refuses an unbind of a repository the installation
// is not bound to: the newest connection record in state connected or
// unbound must be a connected record naming it (UnbindRepository).
var ErrRepositoryNotBound = errors.New("repository is not the one the installation is bound to")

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

// insertRepositoryConnection records one connection row. Its at is strictly
// after every recorded row's, whatever the clock says: the table's order
// ("ORDER BY at DESC,id DESC", newestServedRecord and the inspection) is the
// order the records were written in, so a record is never hidden behind an
// older one when the clock steps back. Every writer runs in a maintenance
// transaction, which holds the maintenance advisory lock until it commits,
// so the max read here cannot race another insert. The id is a random UUID
// and the table is immutable, so at is the one monotonic key.
func insertRepositoryConnection(ctx context.Context, tx *sql.Tx, c RepositoryConnection, state string) error {
	_, err := insertRepositoryConnectionID(ctx, tx, c, state)
	return err
}

// insertRepositoryConnectionID is insertRepositoryConnection returning the
// recorded row's id (store.ConnectRepository names it in its plan).
func insertRepositoryConnectionID(ctx context.Context, tx *sql.Tx, c RepositoryConnection, state string) (string, error) {
	id := NewID()
	result, err := tx.ExecContext(ctx, `INSERT INTO public.repository_connections(id,repository,state,authority_revision,project_sha256,intake_digest,actor,reason,at)
 SELECT $1,$2,$3,$4,$5,$6,$7,$8,GREATEST(clock_timestamp(),(SELECT max(at) FROM public.repository_connections)+interval '1 microsecond')`,
		id, c.Repository, state, c.AuthorityRevision, c.ProjectSHA256, c.IntakeDigest, c.Actor, c.Reason)
	if err != nil {
		return "", ErrRepositoryConnection
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return "", ErrRepositoryConnection
	}
	return id, nil
}

// ErrRepositoryUnbound refuses RecordRepositoryConnection while the
// installation is unbound (issue #1757, stage S7a): the newest
// connected-or-unbound record is an unbound one. Only a repository connect
// binds an unbound installation again (ConnectRepository, under an active
// connect plan); a rotation's record cannot.
var ErrRepositoryUnbound = errors.New("repository connection refused: unbound")

// RecordRepositoryConnection records that the installation connected to
// c.Repository under the binding c names. It changes nothing else. It
// refuses with ErrRepositoryUnbound, recording nothing, while the
// installation is unbound.
func (db *DB) RecordRepositoryConnection(ctx context.Context, c RepositoryConnection) error {
	if !c.valid() {
		return ErrRepositoryConnection
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err := db.maintenanceTx(ctx, func(tx *sql.Tx) error {
		newest, err := newestServedRecord(ctx, tx)
		if err != nil {
			return err
		}
		if newest.found && newest.state == RepositoryUnbound {
			return ErrRepositoryUnbound
		}
		return insertRepositoryConnection(ctx, tx, c, RepositoryConnected)
	})
	if errors.Is(err, ErrRepositoryUnbound) {
		return ErrRepositoryUnbound
	}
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
//   - with ErrRepositoryServed while the installation serves c.Repository:
//     the newest connection record in state connected or unbound is a
//     connected record naming it. "Rebind first" (or unbind first,
//     UnbindRepository) is enforced from the audit record, which the
//     rotation writes once the rebind to another repository is observed. An
//     installation with no such record is refused too. After an unbind the
//     installation serves no repository, so any repository disconnects;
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
// installation was rebound away (or unbound) first and every stage selector
// is bound to the current policy. Rows of every other repository are
// untouched; their writers only wait, for up to the lock timeout, so a
// disconnect belongs after the intake is paused and the drain is done.
func (db *DB) DisconnectRepository(ctx context.Context, c RepositoryConnection) (RepositoryDisconnect, error) {
	return db.endRepository(ctx, c, RepositoryDisconnected, func(newest servedRecord) error {
		if !newest.found || (newest.state == RepositoryConnected && newest.repository == c.Repository) {
			return ErrRepositoryServed
		}
		return nil
	})
}

// UnbindRepository leaves the installation bound to no repository (issue
// #1757): it ends c.Repository's work exactly as DisconnectRepository does,
// in one maintenance transaction under the same table locks and quiescence
// check, and records one RepositoryUnbound row naming the repository and the
// binding c names (the frozen policy revision the installation keeps).
//
// It replaces "rebind first" for this one case: it refuses with
// ErrRepositoryNotBound, changing nothing, unless the newest connection
// record in state connected or unbound is a connected record naming
// c.Repository. So only the repository the installation is bound to is
// unbound, at most once until the next connection record, and an
// installation with no connection record is refused. It refuses with a
// RepositoryBusyError (ErrRepositoryBusy) as DisconnectRepository does.
//
// The record is the second barrier. The first is the runtime itself: the
// caller freezes the policy and scales the intake and every delivery
// Deployment to zero (chart value runtime.unbound), and waits for their pods
// to terminate, before it unbinds, so no writer of the repository is left
// to race the record; a writer that read before and writes after the record
// is stopped by the frozen policy every stage checks.
func (db *DB) UnbindRepository(ctx context.Context, c RepositoryConnection) (RepositoryDisconnect, error) {
	return db.endRepository(ctx, c, RepositoryUnbound, func(newest servedRecord) error {
		if !newest.found || newest.state != RepositoryConnected || newest.repository != c.Repository {
			return ErrRepositoryNotBound
		}
		return nil
	})
}

// servedRecord is the newest connection record in state connected or
// unbound: what the installation serves (a connected repository) or that it
// serves none (unbound). found is false when no such record exists.
type servedRecord struct {
	found                 bool
	id, repository, state string
	// The binding the record names (#1757 S7c: the connect's content
	// check reads it in the same snapshot as the plan).
	authorityRevision, projectSHA256, intakeDigest string
}

func newestServedRecord(ctx context.Context, tx *sql.Tx) (servedRecord, error) {
	var out servedRecord
	switch err := tx.QueryRowContext(ctx, `SELECT id::text,repository,state,authority_revision,project_sha256,intake_digest FROM public.repository_connections
 WHERE state IN ('connected','unbound') ORDER BY at DESC,id DESC LIMIT 1`).Scan(&out.id, &out.repository, &out.state, &out.authorityRevision,
		&out.projectSHA256, &out.intakeDigest); {
	case err == sql.ErrNoRows:
		return servedRecord{}, nil
	case err != nil:
		return servedRecord{}, ErrRepositoryConnection
	}
	out.found = true
	return out, nil
}

// endRepository is DisconnectRepository's and UnbindRepository's one
// transaction: lock, admit (from the newest served record), stop, check
// quiescence, drop strandings and record state.
func (db *DB) endRepository(ctx context.Context, c RepositoryConnection, state string, admit func(servedRecord) error) (RepositoryDisconnect, error) {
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
		newest, err := newestServedRecord(ctx, tx)
		if err != nil {
			return err
		}
		if err := admit(newest); err != nil {
			return err
		}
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
		return insertRepositoryConnection(ctx, tx, c, state)
	})
	var busy RepositoryBusyError
	if errors.As(err, &busy) {
		return RepositoryDisconnect{}, busy
	}
	if errors.Is(err, ErrRepositoryServed) {
		return RepositoryDisconnect{}, ErrRepositoryServed
	}
	if errors.Is(err, ErrRepositoryNotBound) {
		return RepositoryDisconnect{}, ErrRepositoryNotBound
	}
	if err != nil {
		return RepositoryDisconnect{}, ErrRepositoryConnection
	}
	return out, nil
}
