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
	retryRelease            chan struct{}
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
		if s.probes == 2 && s.retryRelease != nil {
			select {
			case <-s.retryRelease:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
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
		name                       string
		probeErrors                int
		lost, blocked, cooperative bool
		wantProbes                 int
	}{
		{"transient", 1, false, false, false, 2},
		{"lost", 0, true, false, false, 1},
		{"lost after transient", 1, true, false, false, 2},
		{"blocked retry loses lock", 1, true, true, false, 2},
		{"unconfirmed in-flight commit", 2, false, false, false, 2},
		{"unconfirmed cooperative abort", 2, false, false, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &controllerSession{probeErrors: tc.probeErrors, lost: tc.lost}
				if tc.blocked {
					s.retryRelease = make(chan struct{})
				}
				db := &DB{Pool: sql.OpenDB(s)}
				defer db.Pool.Close()
				commits := 0
				acquired, err := db.WithDeploymentController(t.Context(), func(active context.Context) error {
					synctest.Wait()
					time.Sleep(time.Second)
					synctest.Wait()
					wantCanceled := !tc.blocked && (tc.lost || tc.probeErrors == 2)
					if (active.Err() != nil) != wantCanceled || s.probes != tc.wantProbes {
						t.Errorf("before commit: active=%v probes=%d", active.Err(), s.probes)
					}
					if tc.cooperative && active.Err() != nil {
						return active.Err()
					}
					// Once dispatched, a commit can succeed despite cancellation.
					commits++
					if tc.blocked {
						close(s.retryRelease)
					}
					return nil
				})
				wantCommits := 1
				if tc.cooperative {
					wantCommits = 0
				}
				if tc.lost || tc.cooperative {
					if !errors.Is(err, context.Canceled) {
						t.Errorf("expected cancellation, got %v", err)
					}
				} else if err != nil {
					t.Errorf("committed work returned %v", err)
				}
				if commits != wantCommits || !acquired || s.probes != tc.wantProbes || s.unlocks != 1 {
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
