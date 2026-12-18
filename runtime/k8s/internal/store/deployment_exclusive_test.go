package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Exercise the real sql.Conn lifecycle with scripted responses on one session.
type controllerSession struct {
	driver.Conn
	probeErrors             int
	lost, unlockError       bool
	probes, unlocks, closes int
}

func (s *controllerSession) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *controllerSession) Driver() driver.Driver                        { return nil }
func (s *controllerSession) Close() error                                 { s.closes++; return nil }
func (s *controllerSession) QueryContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	switch {
	case strings.Contains(query, "current_user"):
		return controllerRow{"aisdlc_deployer", "aisdlc_deployer", false}, nil
	case strings.Contains(query, "pg_try_advisory_lock"):
		return controllerRow{true}, nil
	case strings.Contains(query, "pg_locks"):
		s.probes++
		if s.probes <= s.probeErrors {
			return nil, errors.New("probe unavailable")
		}
		return controllerRow{!s.lost}, nil
	case strings.Contains(query, "pg_advisory_unlock"):
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) != 3*time.Second || ctx.Err() != nil {
			return nil, errors.New("unexpected unlock context")
		}
		s.unlocks++
		if s.unlockError {
			return nil, errors.New("unlock failed")
		}
		return controllerRow{true}, nil
	default:
		return nil, errors.New("unexpected controller query")
	}
}

type controllerRow []driver.Value

func (r controllerRow) Columns() []string { return make([]string, len(r)) }
func (r controllerRow) Close() error      { return nil }
func (r controllerRow) Next(dest []driver.Value) error {
	if r[0] == nil {
		return io.EOF
	}
	copy(dest, r)
	r[0] = nil
	return nil
}

func TestDeploymentControllerProbe(t *testing.T) {
	for _, tc := range []struct {
		name        string
		probeErrors int
		lost, abort bool
		wantProbes  int
	}{
		{"transient", 1, false, false, 2},
		{"lost", 0, true, true, 1},
		{"lost after transient", 1, true, true, 2},
		{"unconfirmed", 2, false, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &controllerSession{probeErrors: tc.probeErrors, lost: tc.lost}
				db := &DB{Pool: sql.OpenDB(s)}
				defer db.Pool.Close()
				commits := 0
				acquired, err := db.WithDeploymentController(t.Context(), func(active context.Context) error {
					synctest.Wait()
					time.Sleep(time.Second)
					synctest.Wait()
					// An in-flight commit can succeed despite a concurrent cancellation.
					if !tc.abort || active.Err() == nil {
						commits++
					}
					return nil
				})
				if tc.abort {
					if !errors.Is(err, context.Canceled) || commits != 0 {
						t.Errorf("expected cancellation before commit, got err=%v commits=%d", err, commits)
					}
				} else if err != nil || commits != 1 {
					t.Errorf("expected successful commit, got err=%v commits=%d", err, commits)
				}
				if !acquired || s.probes != tc.wantProbes || s.unlocks != 1 {
					t.Fatalf("acquired=%v err=%v commits=%d probes=%d unlocks=%d", acquired, err, commits, s.probes, s.unlocks)
				}
			})
		})
	}
}

func TestDeploymentControllerUnlockFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &controllerSession{unlockError: true}
		db := &DB{Pool: sql.OpenDB(s)}
		defer db.Pool.Close()
		acquired, err := db.WithDeploymentController(t.Context(), func(context.Context) error { return nil })
		if !acquired || !errors.Is(err, ErrExecution) || s.unlocks != 1 || s.closes != 1 || db.Pool.Stats().OpenConnections != 0 {
			t.Fatalf("acquired=%v err=%v unlocks=%d closes=%d", acquired, err, s.unlocks, s.closes)
		}
	})
}
