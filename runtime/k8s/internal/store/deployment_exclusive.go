package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"time"
)

// WithDeploymentController excludes competing reconcilers while its session
// holds the lock. Probes cancel work cooperatively. An independent transaction
// can commit before loss is observed, including during a blocked retry.
// Durable claims fence deployment effects separately from session liveness.
// Work must report an abort as an error. Nil means completed work, even if
// cancellation raced its commit. Proven loss and failed unlock still surface.
// The dedicated session never returns to the pool while holding its lock.
func (db *DB) WithDeploymentController(ctx context.Context, work func(context.Context) error) (acquired bool, err error) {
	if db == nil || db.Pool == nil || work == nil {
		return false, ErrExecution
	}
	acquire, cancelAcquire := context.WithTimeout(ctx, 3*time.Second)
	defer cancelAcquire()
	conn, e := db.Pool.Conn(acquire)
	if e != nil {
		return false, ErrExecution
	}
	defer conn.Close()
	if AssertComponent(acquire, conn, "deployer") != nil {
		return false, ErrExecution
	}
	const lockID int64 = 0x414953444C434450
	if e = conn.QueryRowContext(acquire, `SELECT pg_try_advisory_lock($1)`, lockID).Scan(&acquired); e != nil {
		// The lock response may have been lost. Discard the physical session.
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		return false, ErrExecution
	}
	if !acquired {
		return false, nil
	}
	defer func() {
		unlock, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		var released bool
		if e := conn.QueryRowContext(unlock, `SELECT pg_advisory_unlock($1)`, lockID).Scan(&released); e != nil || !released {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			err = errors.Join(err, ErrExecution)
		}
	}()
	active, cancel := context.WithTimeout(ctx, 15*time.Minute)
	done := make(chan struct{})
	var lost bool // Published by closing done.
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-active.Done():
				return
			case <-ticker.C:
				// Not derived from active: the deferred cancel must never
				// interrupt a probe in flight, which closes the session and
				// fails the unlock after committed work (#1239). The
				// deferred <-done waits for it instead, so the unlock never
				// shares the session with a probe.
				probe, stop := context.WithTimeout(context.Background(), 2*time.Second)
				var owned bool
				// Recheck one inconclusive read on this session within the
				// same deadline. A negative result is definitive, and two
				// errors leave ownership unconfirmed, so both fail closed.
				check := func() error {
					return conn.QueryRowContext(probe, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND pid=pg_backend_pid() AND classid=$1::oid AND objid=$2::oid AND objsubid=1 AND mode='ExclusiveLock' AND granted)`, lockID>>32, lockID&0xffffffff).Scan(&owned)
				}
				e := check()
				if e != nil && probe.Err() == nil && active.Err() == nil {
					e = check()
				}
				stop()
				lost = e == nil && !owned
				if e != nil || lost {
					cancel()
					return
				}
			}
		}
	}()
	defer func() {
		cancel()
		<-done
		// A probe already in flight may establish loss after work returns.
		if lost && !errors.Is(err, context.Canceled) {
			err = errors.Join(err, context.Canceled)
		}
	}()
	err = work(active)
	// Only an unsuccessful callback needs additional cancellation context.
	if err != nil && active.Err() != nil {
		err = errors.Join(err, active.Err())
	}
	return true, err
}
