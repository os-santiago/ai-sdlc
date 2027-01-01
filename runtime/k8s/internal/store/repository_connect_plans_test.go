package store

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests cover the repository connect plans (migration 0101, issue
// #1757 stage S7a) on the real schema: the fencing token's lifecycle, each
// refusal with its admitted twin, the abort/record race in both orders and
// concurrently, ConnectRepository's binding and allowlist checks in its
// own transaction, RecordRepositoryConnection's refusal while unbound, and
// the table's guards.

// connectFixture is an unbound installation: the connection record starts
// over, the parked repository was connected, then unbound. It returns the
// parked repository and the unbound row's binding.
type connectFixture struct {
	t      *testing.T
	admin  *DB
	parked string
	row    RepositoryConnection
}

func newConnectFixture(t *testing.T) *connectFixture {
	t.Helper()
	admin := testDB(t)
	resetRepositoryAllowlist(t, admin)
	if _, err := admin.Pool.Exec(emptyRepositoryConnections); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Pool.Exec(emptyRepositoryConnections) })
	parked := "connect/parked-" + strings.ReplaceAll(NewID(), "-", "")[:8]
	ctx := context.Background()
	if err := admin.RecordRepositoryConnection(ctx, quiescenceConnection(parked)); err != nil {
		t.Fatal(err)
	}
	row := frozenConnection(parked)
	if _, err := admin.UnbindRepository(ctx, row); err != nil {
		t.Fatal(err)
	}
	return &connectFixture{t: t, admin: admin, parked: parked, row: row}
}

// connectAfterUnbind binds an unbound installation (parked) to target the
// one way it can be bound again: an allowlisted target, a registered plan
// and ConnectRepository, with quiescenceConnection's digests.
func connectAfterUnbind(t *testing.T, admin *DB, parked, target string) {
	t.Helper()
	ctx := context.Background()
	resetRepositoryAllowlist(t, admin)
	c := quiescenceConnection(target)
	if _, err := admin.RecordRepositoryAllowlist(ctx, RepositoryAllowlistChange{Document: allowlistFixture(RepositoryAllowlistEntry{Repository: target,
		ManifestSHA256: c.ProjectSHA256}), PreviousDigest: RepositoryAllowlistGenesis, Actor: "gh:operator", Reason: "allow " + target}); err != nil {
		t.Fatal(err)
	}
	plan := connectDigest(parked, target, NewID())
	if _, err := admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: parked, Target: target}); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ConnectRepository(ctx, ConnectRequest{PlanDigest: plan, Repository: target, AuthorityRevision: c.AuthorityRevision,
		FrozenRevision: qhex("frozen", target), ProjectSHA256: c.ProjectSHA256, IntakeDigest: c.IntakeDigest, ManifestSHA256: c.ProjectSHA256}); err != nil {
		t.Fatal(err)
	}
}

func connectDigest(parts ...any) string { return qhex(append([]any{"connect plan"}, parts...)...) }

// toRequest is a connect of target under plan: an unfrozen policy revision,
// the frozen one, and the target's project and intake digests.
func toRequest(plan, target string) ConnectRequest {
	return ConnectRequest{PlanDigest: plan, Repository: target, AuthorityRevision: qhex("policy", target), FrozenRevision: qhex("frozen", target),
		ProjectSHA256: qhex("compiled", target), IntakeDigest: qhex("intake", target), ManifestSHA256: qhex("project", target)}
}

// restoreRequest is the restore of the parked binding: its frozen
// revision, project and intake digests, with the unfrozen revision.
func (f *connectFixture) restoreRequest(plan string) ConnectRequest {
	return ConnectRequest{PlanDigest: plan, Repository: f.parked, AuthorityRevision: qhex("unfrozen", f.parked), FrozenRevision: f.row.AuthorityRevision,
		ProjectSHA256: f.row.ProjectSHA256, IntakeDigest: f.row.IntakeDigest, ManifestSHA256: qhex("reviewed", f.parked)}
}

// allow records an allowlist head that admits repository with manifest
// (replacing its entry) and keeps every other entry.
func (f *connectFixture) allow(repository, manifest string) {
	f.t.Helper()
	inspection, err := f.admin.InspectRepositoryAllowlist(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	entries := []RepositoryAllowlistEntry{{Repository: repository, ManifestSHA256: manifest}}
	if inspection.Document != nil {
		for _, entry := range inspection.Document.Entries {
			if !strings.EqualFold(entry.Repository, repository) {
				entries = append(entries, entry)
			}
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Repository < entries[j].Repository })
	if _, err := f.admin.RecordRepositoryAllowlist(context.Background(), RepositoryAllowlistChange{Document: allowlistFixture(entries...),
		PreviousDigest: inspection.HeadDigest, Actor: "gh:operator", Reason: "allow " + repository}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *connectFixture) state(plan string) string {
	f.t.Helper()
	var state string
	if err := f.admin.Pool.QueryRow(`SELECT state FROM repository_connect_plans WHERE plan_digest=$1`, plan).Scan(&state); err != nil {
		f.t.Fatal(err)
	}
	return state
}

func (f *connectFixture) connections() int {
	f.t.Helper()
	var n int
	if err := f.admin.Pool.QueryRow(`SELECT count(*) FROM repository_connections`).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// The happy path of `connect --to`: the plan registers active naming the
// unbound row, a resume registers it again unchanged, ConnectRepository
// records one connected row by the connect's actor with the plan's reason
// and moves the plan to connected naming that row; a retry returns the same
// row (recovered); the inspection reads each step.
func TestConnectPlanLifecycleConnectsTheTarget(t *testing.T) {
	f := newConnectFixture(t)
	ctx := context.Background()
	target := "connect/target-" + strings.ReplaceAll(NewID(), "-", "")[:8]
	plan := connectDigest("lifecycle")
	f.allow(target, qhex("project", target))
	unboundID := ""
	if inspection, err := f.admin.InspectConnectPlan(ctx, plan); err != nil || inspection.Plan != nil || inspection.Active != nil ||
		inspection.Served == nil || inspection.Served.State != RepositoryUnbound || inspection.UnboundCurrent ||
		inspection.Served.Repository != f.parked || inspection.Served.AuthorityRevision != f.row.AuthorityRevision ||
		inspection.Served.ProjectSHA256 != f.row.ProjectSHA256 || inspection.Served.IntakeDigest != f.row.IntakeDigest {
		t.Fatal("the inspection of an unregistered plan", inspection, err)
	} else {
		unboundID = inspection.Served.ID
	}
	registered, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: f.parked, Target: target})
	if err != nil || registered.State != ConnectPlanActive || registered.UnboundConnectionID != unboundID || registered.Restore ||
		registered.Actor != ConnectActor || registered.Reason != ConnectReason(target, plan) || registered.ConnectionID != "" {
		t.Fatal("the plan did not register active from the unbound row", registered, err)
	}
	again, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: f.parked, Target: target})
	if err != nil || again != registered {
		t.Fatal("a resumed registration changed the plan", again, err)
	}
	inspection, err := f.admin.InspectConnectPlan(ctx, plan)
	if err != nil || inspection.Plan == nil || *inspection.Plan != registered || inspection.Active == nil || *inspection.Active != registered || !inspection.UnboundCurrent {
		t.Fatal("the inspection of the active plan", inspection, err)
	}
	before := f.connections()
	result, err := f.admin.ConnectRepository(ctx, toRequest(plan, target))
	if err != nil || result.Recovered || result.ConnectionID == "" || result.Connection.Repository != target || result.Connection.Actor != ConnectActor ||
		result.Connection.Reason != ConnectReason(target, plan) || result.Connection.AuthorityRevision != qhex("policy", target) {
		t.Fatal("the connect did not record the target", result, err)
	}
	if f.connections() != before+1 || f.state(plan) != ConnectPlanConnected {
		t.Fatal("the connect did not write exactly one row and move the plan to connected")
	}
	if repository, state, revision := newestConnection(t, f.admin); repository != target || state != RepositoryConnected || revision != qhex("policy", target) {
		t.Fatal("the newest connection is not the target's", repository, state, revision)
	}
	inspection, err = f.admin.InspectConnectPlan(ctx, plan)
	if err != nil || inspection.Plan == nil || inspection.Plan.State != ConnectPlanConnected || inspection.Plan.ConnectionID != result.ConnectionID ||
		inspection.Active != nil || inspection.Served == nil || inspection.Served.ID != result.ConnectionID || inspection.UnboundCurrent {
		t.Fatal("the inspection of the connected plan", inspection, err)
	}
	// A retry (an attempt that committed before its caller saw it) returns
	// the same row and writes nothing.
	retry, err := f.admin.ConnectRepository(ctx, toRequest(plan, target))
	if err != nil || !retry.Recovered || retry.ConnectionID != result.ConnectionID || f.connections() != before+1 {
		t.Fatal("a retried connect was not recovered unchanged", retry, err)
	}
	// Another binding for a connected plan, a registration and an abort are
	// refused: the plan is forward only.
	for name, change := range map[string]func(*ConnectRequest){
		"policy":  func(r *ConnectRequest) { r.AuthorityRevision = qhex("another policy") },
		"project": func(r *ConnectRequest) { r.ProjectSHA256 = qhex("another project") },
		"intake":  func(r *ConnectRequest) { r.IntakeDigest = qhex("another intake") },
	} {
		other := toRequest(plan, target)
		change(&other)
		if retried, err := f.admin.ConnectRepository(ctx, other); !errors.Is(err, ErrConnectPlanConnected) || retried.Recovered {
			t.Fatal("a connected plan recorded (or recovered) another binding:", name, err)
		}
	}
	if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: f.parked, Target: target}); !errors.Is(err, ErrConnectPlanConnected) {
		t.Fatal("a connected plan registered again", err)
	}
	if _, err := f.admin.AbortConnectPlan(ctx, plan); !errors.Is(err, ErrConnectPlanConnected) || f.state(plan) != ConnectPlanConnected {
		t.Fatal("a connected plan was aborted", err)
	}
	// The installation is bound again: a rotation's record is admitted.
	if err := f.admin.RecordRepositoryConnection(ctx, quiescenceConnection(target)); err != nil {
		t.Fatal("a bound installation refused a rotation's record", err)
	}
}

// RegisterConnectPlan's refusals, each writing nothing, with the admitted
// twin of each.
func TestConnectPlanRegistrationRefusals(t *testing.T) {
	f := newConnectFixture(t)
	ctx := context.Background()
	count := func() int {
		var n int
		if err := f.admin.Pool.QueryRow(`SELECT count(*) FROM repository_connect_plans`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// Not unbound on the source: another repository is named.
	if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: connectDigest("a"), Source: "connect/other", Target: "connect/b"}); !errors.Is(err, ErrConnectPlanNotUnbound) || count() != 0 {
		t.Fatal("a plan from a repository not parked was registered", err)
	}
	// Twin: the parked repository, in another case, is the source.
	upper := strings.ToUpper(f.parked)
	if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: connectDigest("a"), Source: upper, Target: "connect/b"}); err != nil || count() != 1 {
		t.Fatal("the parked repository in another case was refused", err)
	}
	// Another plan is active.
	if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: connectDigest("b"), Source: f.parked, Target: "connect/c"}); !errors.Is(err, ErrConnectPlanOtherActive) || count() != 1 {
		t.Fatal("a second active plan was registered", err)
	}
	// The same digest naming other repositories.
	if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: connectDigest("a"), Source: upper, Target: "connect/c"}); !errors.Is(err, ErrConnectPlanMismatch) {
		t.Fatal("a digest registered with other repositories", err)
	}
	// Once the first is aborted, it never registers again, and the second
	// plan registers (twin of other-active).
	if _, err := f.admin.AbortConnectPlan(ctx, connectDigest("a")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: connectDigest("a"), Source: upper, Target: "connect/b"}); !errors.Is(err, ErrConnectPlanAborted) {
		t.Fatal("an aborted plan registered again", err)
	}
	if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: connectDigest("b"), Source: f.parked, Target: "connect/c"}); err != nil || count() != 2 {
		t.Fatal("a plan after an abort was refused", err)
	}
	// A bound installation registers nothing.
	f2 := newConnectFixture(t)
	if err := f2.admin.RecordRepositoryConnection(ctx, quiescenceConnection(f2.parked)); !errors.Is(err, ErrRepositoryUnbound) {
		t.Fatal("a rotation's record was admitted while unbound", err)
	}
	if _, err := f2.admin.Pool.Exec(emptyRepositoryConnections); err != nil {
		t.Fatal(err)
	}
	if err := f2.admin.RecordRepositoryConnection(ctx, quiescenceConnection(f2.parked)); err != nil {
		t.Fatal(err)
	}
	if _, err := f2.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: connectDigest("c"), Source: f2.parked, Target: "connect/d"}); !errors.Is(err, ErrConnectPlanNotUnbound) {
		t.Fatal("a plan registered on a bound installation", err)
	}
	// Invalid input is refused as such.
	for _, p := range []ConnectPlan{{PlanDigest: "x", Source: f2.parked, Target: "connect/d"}, {PlanDigest: connectDigest("c"), Source: "nope", Target: "connect/d"},
		{PlanDigest: connectDigest("c"), Source: f2.parked, Target: ""}} {
		if _, err := f2.admin.RegisterConnectPlan(ctx, p); !errors.Is(err, ErrConnectPlan) {
			t.Fatal("an invalid plan was not refused", p, err)
		}
	}
}

// AbortConnectPlan aborts an active plan once, returns an aborted one
// unchanged (a resumed rollback), and refuses an unknown plan; an aborted
// plan never records.
func TestConnectPlanAbortFencesTheRecord(t *testing.T) {
	f := newConnectFixture(t)
	ctx := context.Background()
	target := "connect/target-abort"
	plan := connectDigest("abort")
	f.allow(target, qhex("project", target))
	if _, err := f.admin.AbortConnectPlan(ctx, plan); !errors.Is(err, ErrConnectPlanUnknown) {
		t.Fatal("an unknown plan was aborted", err)
	}
	if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: f.parked, Target: target}); err != nil {
		t.Fatal(err)
	}
	aborted, err := f.admin.AbortConnectPlan(ctx, plan)
	if err != nil || aborted.State != ConnectPlanAborted || aborted.UpdatedAt.Before(aborted.CreatedAt) {
		t.Fatal("the active plan was not aborted", aborted, err)
	}
	again, err := f.admin.AbortConnectPlan(ctx, plan)
	if err != nil || again != aborted {
		t.Fatal("a resumed abort changed the plan", again, err)
	}
	before := f.connections()
	if _, err := f.admin.ConnectRepository(ctx, toRequest(plan, target)); !errors.Is(err, ErrConnectPlanAborted) || f.connections() != before {
		t.Fatal("an aborted plan recorded its connection", err)
	}
	if _, err := f.admin.ConnectRepository(ctx, toRequest(connectDigest("never"), target)); !errors.Is(err, ErrConnectPlanUnknown) || f.connections() != before {
		t.Fatal("an unregistered plan recorded its connection", err)
	}
}

// The split brain the token prevents (design v4 M1): connect A passes its
// barrier (the plan reads active), stalls, and a recovery aborts the plan;
// A's record is then refused, writing nothing. In the other order, A's
// record commits first and the recovery's abort is refused: whichever
// commits first wins, and the other sees its result.
func TestConnectPlanAbortAndRecordRaceInBothOrders(t *testing.T) {
	ctx := context.Background()
	t.Run("abort-first", func(t *testing.T) {
		f := newConnectFixture(t)
		target := "connect/race-a"
		plan := connectDigest("race abort first")
		f.allow(target, qhex("project", target))
		if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: f.parked, Target: target}); err != nil {
			t.Fatal(err)
		}
		if inspection, err := f.admin.InspectConnectPlan(ctx, plan); err != nil || inspection.Plan.State != ConnectPlanActive {
			t.Fatal("A's barrier", inspection, err)
		}
		if _, err := f.admin.AbortConnectPlan(ctx, plan); err != nil {
			t.Fatal(err)
		}
		before := f.connections()
		if _, err := f.admin.ConnectRepository(ctx, toRequest(plan, target)); !errors.Is(err, ErrConnectPlanAborted) || f.connections() != before {
			t.Fatal("the stalled connect recorded after the abort", err)
		}
		if _, _, err := newestServedState(f.admin); err != nil {
			t.Fatal(err)
		}
		if bound(t, f.admin, f.parked) {
			t.Fatal("the installation reads bound after the aborted connect")
		}
	})
	t.Run("record-first", func(t *testing.T) {
		f := newConnectFixture(t)
		target := "connect/race-b"
		plan := connectDigest("race record first")
		f.allow(target, qhex("project", target))
		if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: f.parked, Target: target}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.admin.ConnectRepository(ctx, toRequest(plan, target)); err != nil {
			t.Fatal(err)
		}
		if _, err := f.admin.AbortConnectPlan(ctx, plan); !errors.Is(err, ErrConnectPlanConnected) || f.state(plan) != ConnectPlanConnected {
			t.Fatal("the recovery aborted a recorded connect", err)
		}
	})
	// Concurrently: the two run in real transactions under the maintenance
	// lock; each retries a lock refusal. Exactly one wins, and the state is
	// consistent with it: aborted with no connected row, or connected with
	// its row.
	t.Run("concurrent", func(t *testing.T) {
		for i := 0; i < 8; i++ {
			f := newConnectFixture(t)
			target := "connect/race-c"
			plan := connectDigest("race concurrent", i)
			f.allow(target, qhex("project", target))
			if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: f.parked, Target: target}); err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			var abortErr, connectErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				abortErr = retryConnectPlanLock(connectPlanLockBudget, func() error { _, err := f.admin.AbortConnectPlan(ctx, plan); return err })
			}()
			go func() {
				defer wg.Done()
				connectErr = retryConnectPlanLock(connectPlanLockBudget, func() error { _, err := f.admin.ConnectRepository(ctx, toRequest(plan, target)); return err })
			}()
			wg.Wait()
			if errors.Is(abortErr, errConnectPlanLockStarved) || errors.Is(connectErr, errConnectPlanLockStarved) {
				t.Fatal("the maintenance lock was never acquired", abortErr, connectErr)
			}
			var targetRows int
			if err := f.admin.Pool.QueryRow(`SELECT count(*) FROM repository_connections WHERE repository=$1`, target).Scan(&targetRows); err != nil {
				t.Fatal(err)
			}
			switch state := f.state(plan); {
			case state == ConnectPlanAborted && abortErr == nil && errors.Is(connectErr, ErrConnectPlanAborted) && targetRows == 0:
			case state == ConnectPlanConnected && connectErr == nil && errors.Is(abortErr, ErrConnectPlanConnected) && targetRows == 1:
			default:
				t.Fatal("the race left an inconsistent state", state, abortErr, connectErr, targetRows)
			}
		}
	})
}

// errConnectPlanLockStarved is what a spent retry budget reports: the
// maintenance lock was never acquired inside it. It is a distinct sentinel
// so an exhausted budget fails as the test's own wait failing, never as the
// refusal sentinel a real call returned.
var errConnectPlanLockStarved = errors.New("repository connect plan: the maintenance lock was never acquired")

// connectPlanLockBudget bounds one abort/record attempt's wait for the
// maintenance lock. The contender holds it inside a transaction bounded by
// its own timeouts (10 s context, 5 s statement), so a spent budget is a
// stuck holder, not a runner that could not keep up — the bound is time,
// never a count of tight retries a loaded runner could burn in a burst.
const connectPlanLockBudget = 30 * time.Second

// connectPlanLockBackoff spaces two retries so the loser does not spin
// transactions against the winner's lock.
const connectPlanLockBackoff = 5 * time.Millisecond

// retryConnectPlanLock calls call until it returns anything but the bare
// ErrConnectPlan a refused maintenance try-lock surfaces as
// (ErrRepositoryConnection folds into it), or the budget is spent. No
// named refusal wraps ErrConnectPlan — every terminal answer (aborted,
// connected, unknown, ...) is its own sentinel — so one is never retried
// past. A spent budget returns errConnectPlanLockStarved, never the
// refusal sentinel itself.
func retryConnectPlanLock(budget time.Duration, call func() error) error {
	deadline := time.Now().Add(budget)
	for {
		if err := call(); !errors.Is(err, ErrConnectPlan) {
			return err
		}
		if !time.Now().Before(deadline) {
			return errConnectPlanLockStarved
		}
		time.Sleep(connectPlanLockBackoff)
	}
}

// retryConnectPlanLock, deterministically and without a database: a fake
// call refuses on the lock a bounded number of times, then answers. Each
// mutant runs under its own name.
func TestRetryConnectPlanLock(t *testing.T) {
	t.Run("success-first-call", func(t *testing.T) {
		calls := 0
		if err := retryConnectPlanLock(time.Second, func() error { calls++; return nil }); err != nil || calls != 1 {
			t.Fatal("a succeeding call was retried", err, calls)
		}
	})
	t.Run("terminal-refusal-not-retried", func(t *testing.T) {
		calls := 0
		err := retryConnectPlanLock(time.Hour, func() error { calls++; return ErrConnectPlanAborted })
		if !errors.Is(err, ErrConnectPlanAborted) || calls != 1 {
			t.Fatal("a named refusal was retried or rewritten", err, calls)
		}
	})
	t.Run("other-error-not-retried", func(t *testing.T) {
		other := errors.New("unrelated failure")
		calls := 0
		if err := retryConnectPlanLock(time.Hour, func() error { calls++; return other }); !errors.Is(err, other) || calls != 1 {
			t.Fatal("an error outside the refusal family was retried or rewritten", err, calls)
		}
	})
	t.Run("success-after-n-lock-refusals", func(t *testing.T) {
		calls := 0
		err := retryConnectPlanLock(connectPlanLockBudget, func() error {
			calls++
			if calls <= 3 {
				return ErrConnectPlan
			}
			return nil
		})
		if err != nil || calls != 4 {
			t.Fatal("the answer after lock refusals was not returned", err, calls)
		}
	})
	t.Run("terminal-after-n-lock-refusals", func(t *testing.T) {
		calls := 0
		err := retryConnectPlanLock(connectPlanLockBudget, func() error {
			calls++
			if calls <= 2 {
				return ErrConnectPlan
			}
			return ErrConnectPlanConnected
		})
		if !errors.Is(err, ErrConnectPlanConnected) || calls != 3 {
			t.Fatal("the terminal refusal after lock refusals was not returned", err, calls)
		}
	})
	t.Run("starved-budget-reports-lock", func(t *testing.T) {
		calls := 0
		start := time.Now()
		err := retryConnectPlanLock(50*time.Millisecond, func() error { calls++; return ErrConnectPlan })
		if !errors.Is(err, errConnectPlanLockStarved) || calls == 0 {
			t.Fatal("a spent budget did not report the lock starved", err, calls)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatal("the budget did not bound the retries", elapsed, calls)
		}
	})
}

// newestServedState reads the newest connected-or-unbound record through
// the store's own query.
func newestServedState(db *DB) (string, string, error) {
	var out servedRecord
	err := db.WithTx(context.Background(), func(tx *sql.Tx) error {
		var err error
		out, err = newestServedRecord(context.Background(), tx)
		return err
	})
	return out.repository, out.state, err
}

// ConnectRepository's binding and allowlist checks, each refused writing
// nothing, with the admitted twin.
func TestConnectRepositoryChecksTheBindingAndTheAllowlist(t *testing.T) {
	ctx := context.Background()
	t.Run("target", func(t *testing.T) {
		f := newConnectFixture(t)
		target := "connect/target-x"
		plan := connectDigest("target")
		f.allow(target, qhex("project", target))
		f.allow("connect/target-y", qhex("project", "connect/target-y"))
		if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: f.parked, Target: target}); err != nil {
			t.Fatal(err)
		}
		before := f.connections()
		if _, err := f.admin.ConnectRepository(ctx, toRequest(plan, "connect/target-y")); !errors.Is(err, ErrConnectBinding) || f.connections() != before {
			t.Fatal("a connect of another repository than the plan's target was admitted", err)
		}
		upper := toRequest(plan, target)
		upper.Repository = strings.ToUpper(target)
		if _, err := f.admin.ConnectRepository(ctx, upper); err != nil {
			t.Fatal("the target in another case was refused", err)
		}
	})
	t.Run("allowlist", func(t *testing.T) {
		f := newConnectFixture(t)
		target := "connect/target-z"
		plan := connectDigest("allowlist")
		if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: f.parked, Target: target}); err != nil {
			t.Fatal(err)
		}
		before := f.connections()
		// Never served and not in the allowlist.
		if _, err := f.admin.ConnectRepository(ctx, toRequest(plan, target)); !errors.Is(err, ErrConnectNotAllowed) || f.connections() != before {
			t.Fatal("a target neither allowed nor served before was admitted", err)
		}
		// In the allowlist pinned to another manifest.
		f.allow(target, qhex("another project"))
		if _, err := f.admin.ConnectRepository(ctx, toRequest(plan, target)); !errors.Is(err, ErrConnectNotAllowed) || f.connections() != before {
			t.Fatal("a target allowed with another manifest was admitted", err)
		}
		// Twin: pinned to this manifest (case-insensitively named).
		f.allow(strings.ToUpper(target), qhex("project", target))
		if _, err := f.admin.ConnectRepository(ctx, toRequest(plan, target)); err != nil || f.state(plan) != ConnectPlanConnected {
			t.Fatal("an allowed target was refused", err)
		}
	})
	t.Run("served-before", func(t *testing.T) {
		// Without an allowlist entry, a non-restore target is admitted only
		// when it is a built-in evaluation repository the installation
		// served before and no revision ever listed; an entry with another
		// manifest refuses even then.
		f := newConnectFixture(t)
		eval := "Connect/ai-sdlc-eval-" + strings.ReplaceAll(NewID(), "-", "")[:8]
		home := "connect/home-" + strings.ReplaceAll(NewID(), "-", "")[:8]
		if _, err := f.admin.Pool.Exec(emptyRepositoryConnections); err != nil {
			t.Fatal(err)
		}
		for _, repository := range []string{home, eval, f.parked} {
			if err := f.admin.RecordRepositoryConnection(ctx, quiescenceConnection(repository)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := f.admin.UnbindRepository(ctx, f.row); err != nil {
			t.Fatal(err)
		}
		// A served-before repository outside the evaluation class (the home
		// the store cannot verify) needs an entry.
		plan := connectDigest("served before home")
		if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: f.parked, Target: home}); err != nil {
			t.Fatal(err)
		}
		before := f.connections()
		if _, err := f.admin.ConnectRepository(ctx, toRequest(plan, home)); !errors.Is(err, ErrConnectNotAllowed) || f.connections() != before {
			t.Fatal("a non-evaluation repository was admitted by its history alone", err)
		}
		if _, err := f.admin.AbortConnectPlan(ctx, plan); err != nil {
			t.Fatal(err)
		}
		plan = connectDigest("served before eval")
		if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: f.parked, Target: strings.ToUpper(eval)}); err != nil {
			t.Fatal(err)
		}
		f.allow(eval, qhex("another project"))
		if _, err := f.admin.ConnectRepository(ctx, toRequest(plan, strings.ToUpper(eval))); !errors.Is(err, ErrConnectNotAllowed) {
			t.Fatal("an entry with another manifest was bypassed by the history", err)
		}
		// An evaluation repository never served (and never listed) is
		// refused.
		never := "connect/ai-sdlc-eval-never" + strings.ReplaceAll(NewID(), "-", "")[:6]
		if _, err := f.admin.AbortConnectPlan(ctx, plan); err != nil {
			t.Fatal(err)
		}
		plan = connectDigest("never served eval")
		if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: f.parked, Target: never}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.admin.ConnectRepository(ctx, toRequest(plan, never)); !errors.Is(err, ErrConnectNotAllowed) {
			t.Fatal("an evaluation repository never served was admitted", err)
		}
		// Twin: an evaluation repository served before and never listed.
		g := newConnectFixture(t)
		if _, err := g.admin.Pool.Exec(emptyRepositoryConnections); err != nil {
			t.Fatal(err)
		}
		for _, repository := range []string{eval, g.parked} {
			if err := g.admin.RecordRepositoryConnection(ctx, quiescenceConnection(repository)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := g.admin.UnbindRepository(ctx, g.row); err != nil {
			t.Fatal(err)
		}
		plan = connectDigest("served before eval twin")
		if _, err := g.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: g.parked, Target: strings.ToUpper(eval)}); err != nil {
			t.Fatal(err)
		}
		if _, err := g.admin.ConnectRepository(ctx, toRequest(plan, strings.ToUpper(eval))); err != nil {
			t.Fatal("an evaluation repository served before was refused", err)
		}
	})
	t.Run("revoked", func(t *testing.T) {
		// The audit's probe (F1): allowlist B, connect B, unbind, record a
		// revision without B, then a plan --to B with any manifest digest.
		// The removal is sticky, also for an evaluation-class name and for
		// a restore of the parked repository.
		for _, target := range []string{"connect/revoked-" + strings.ReplaceAll(NewID(), "-", "")[:8],
			"connect/ai-sdlc-eval-revoked" + strings.ReplaceAll(NewID(), "-", "")[:6]} {
			f := newConnectFixture(t)
			connectAfterUnbind(t, f.admin, f.parked, target)
			if _, err := f.admin.UnbindRepository(ctx, frozenConnection(target)); err != nil {
				t.Fatal(err)
			}
			inspection, err := f.admin.InspectRepositoryAllowlist(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.admin.RecordRepositoryAllowlist(ctx, RepositoryAllowlistChange{Document: allowlistFixture(RepositoryAllowlistEntry{Repository: "connect/unrelated",
				ManifestSHA256: qhex("project")}), PreviousDigest: inspection.HeadDigest, Actor: "gh:operator", Reason: "remove " + target}); err != nil {
				t.Fatal(err)
			}
			// --to the revoked repository from another parked one is not
			// possible here (the parked repository is target itself), so
			// both a restore and a fresh plan to it are checked.
			plan := connectDigest("revoked restore", target)
			if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: target, Target: target}); err != nil {
				t.Fatal(err)
			}
			before := f.connections()
			restore := ConnectRequest{PlanDigest: plan, Repository: target, AuthorityRevision: qhex("unfrozen", target),
				FrozenRevision: frozenConnection(target).AuthorityRevision, ProjectSHA256: frozenConnection(target).ProjectSHA256,
				IntakeDigest: frozenConnection(target).IntakeDigest, ManifestSHA256: qhex("reviewed", target)}
			if _, err := f.admin.ConnectRepository(ctx, restore); !errors.Is(err, ErrConnectRevoked) || f.connections() != before {
				t.Fatal("a restore of a revoked repository was admitted", target, err)
			}
			if _, err := f.admin.AbortConnectPlan(ctx, plan); err != nil {
				t.Fatal(err)
			}
			g := newConnectFixture(t)
			connectAfterUnbind(t, g.admin, g.parked, target)
			if _, err := g.admin.Pool.Exec(emptyRepositoryConnections); err != nil {
				t.Fatal(err)
			}
			for _, repository := range []string{target, g.parked} {
				if err := g.admin.RecordRepositoryConnection(ctx, quiescenceConnection(repository)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := g.admin.UnbindRepository(ctx, g.row); err != nil {
				t.Fatal(err)
			}
			inspection, err = g.admin.InspectRepositoryAllowlist(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := g.admin.RecordRepositoryAllowlist(ctx, RepositoryAllowlistChange{Document: allowlistFixture(RepositoryAllowlistEntry{Repository: "connect/unrelated",
				ManifestSHA256: qhex("project")}), PreviousDigest: inspection.HeadDigest, Actor: "gh:operator", Reason: "remove " + target}); err != nil {
				t.Fatal(err)
			}
			plan = connectDigest("revoked to", target)
			if _, err := g.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: g.parked, Target: target}); err != nil {
				t.Fatal(err)
			}
			arbitrary := toRequest(plan, target)
			arbitrary.ManifestSHA256 = qhex("arbitrary", target)
			before = g.connections()
			if _, err := g.admin.ConnectRepository(ctx, arbitrary); !errors.Is(err, ErrConnectRevoked) || g.connections() != before ||
				g.state(plan) != ConnectPlanActive {
				t.Fatal("a revoked repository was admitted through the served-before fallback", target, err)
			}
			// Twin: listed again with this manifest, it is admitted.
			g.allow(target, arbitrary.ManifestSHA256)
			if _, err := g.admin.ConnectRepository(ctx, arbitrary); err != nil {
				t.Fatal("a repository listed again was refused", target, err)
			}
		}
	})
	t.Run("restore", func(t *testing.T) {
		f := newConnectFixture(t)
		plan := connectDigest("restore")
		registered, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: f.parked, Target: f.parked})
		if err != nil || !registered.Restore {
			t.Fatal("a restore plan did not register as one", registered, err)
		}
		before := f.connections()
		for name, change := range map[string]func(*ConnectRequest){
			"frozen revision": func(r *ConnectRequest) { r.FrozenRevision = qhex("other frozen") },
			"project":         func(r *ConnectRequest) { r.ProjectSHA256 = qhex("other project") },
			"intake":          func(r *ConnectRequest) { r.IntakeDigest = qhex("other intake") },
		} {
			request := f.restoreRequest(plan)
			change(&request)
			if _, err := f.admin.ConnectRepository(ctx, request); !errors.Is(err, ErrConnectBinding) || f.connections() != before {
				t.Fatal("a restore of another binding than the parked one was admitted:", name, err)
			}
		}
		result, err := f.admin.ConnectRepository(ctx, f.restoreRequest(plan))
		if err != nil || result.Connection.Repository != f.parked || result.Connection.AuthorityRevision != qhex("unfrozen", f.parked) {
			t.Fatal("the restore of the parked binding was refused", result, err)
		}
	})
	t.Run("unbound-changed", func(t *testing.T) {
		// A connection row written behind the store (no store writer can
		// while a plan is active; a database restored from a backup, E14)
		// makes the plan's unbound row stale: the register resume and the
		// record refuse, but the abort is admitted (it only narrows), so the
		// active slot is freed for a new plan.
		f := newConnectFixture(t)
		target := "connect/target-stale"
		plan := connectDigest("stale")
		f.allow(target, qhex("project", target))
		if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: f.parked, Target: target}); err != nil {
			t.Fatal(err)
		}
		if err := f.admin.maintenanceTx(ctx, func(tx *sql.Tx) error {
			return insertRepositoryConnection(ctx, tx, frozenConnection(f.parked), RepositoryUnbound)
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: f.parked, Target: target}); !errors.Is(err, ErrConnectPlanUnboundChanged) {
			t.Fatal("a resume with a stale unbound row was admitted", err)
		}
		if _, err := f.admin.ConnectRepository(ctx, toRequest(plan, target)); !errors.Is(err, ErrConnectPlanUnboundChanged) {
			t.Fatal("a record with a stale unbound row was admitted", err)
		}
		if inspection, err := f.admin.InspectConnectPlan(ctx, plan); err != nil || inspection.UnboundCurrent {
			t.Fatal("the inspection did not report the stale unbound row", inspection, err)
		}
		other := connectDigest("stale other")
		if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: other, Source: f.parked, Target: target}); !errors.Is(err, ErrConnectPlanOtherActive) {
			t.Fatal("a second plan registered while the stale one was active", err)
		}
		if aborted, err := f.admin.AbortConnectPlan(ctx, plan); err != nil || aborted.State != ConnectPlanAborted || f.state(plan) != ConnectPlanAborted {
			t.Fatal("an abort with a stale unbound row was refused", err)
		}
		if _, err := f.admin.ConnectRepository(ctx, toRequest(plan, target)); !errors.Is(err, ErrConnectPlanAborted) {
			t.Fatal("the aborted stale plan recorded", err)
		}
		if registered, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: other, Source: f.parked, Target: target}); err != nil ||
			registered.State != ConnectPlanActive {
			t.Fatal("a new plan was refused once the stale one was aborted", err)
		}
	})
	t.Run("invalid", func(t *testing.T) {
		f := newConnectFixture(t)
		same := toRequest(connectDigest("invalid"), "connect/x")
		same.FrozenRevision = same.AuthorityRevision
		for _, r := range []ConnectRequest{same, {PlanDigest: "x"}, func() ConnectRequest { r := toRequest(connectDigest("i"), "nope"); return r }()} {
			if _, err := f.admin.ConnectRepository(ctx, r); !errors.Is(err, ErrConnectPlan) {
				t.Fatal("an invalid connect was not refused", r, err)
			}
		}
	})
}

// The table's guards hold for the owner too: a plan is inserted active,
// moves only from active to aborted or connected (with its connection),
// keeps every other column, is never deleted or truncated, at most one is
// active, a restore is exactly a plan whose source is its target, and row
// security is forced with no policy and no PUBLIC grant.
func TestConnectPlanTableGuards(t *testing.T) {
	f := newConnectFixture(t)
	ctx := context.Background()
	plan := connectDigest("guards")
	if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: f.parked, Target: "connect/guard"}); err != nil {
		t.Fatal(err)
	}
	unbound := ""
	if err := f.admin.Pool.QueryRow(`SELECT unbound_connection_id::text FROM repository_connect_plans WHERE plan_digest=$1`, plan).Scan(&unbound); err != nil {
		t.Fatal(err)
	}
	// Connection rows the transitions may name: a connected row of
	// another reason, and a connected row carrying this plan's reason
	// (written behind the store, as no store writer can here).
	connectedID, ownID := "", ""
	if err := f.admin.Pool.QueryRow(`SELECT id::text FROM repository_connections WHERE state='connected' ORDER BY at DESC LIMIT 1`).Scan(&connectedID); err != nil {
		t.Fatal(err)
	}
	if err := f.admin.Pool.QueryRow(`INSERT INTO repository_connections(id,repository,state,authority_revision,project_sha256,intake_digest,actor,reason)
 VALUES(gen_random_uuid(),'connect/guard','connected',$1,$2,$3,$4,$5) RETURNING id::text`, qhex("g policy"), qhex("g project"), qhex("g intake"),
		ConnectActor, ConnectReason("connect/guard", plan)).Scan(&ownID); err != nil {
		t.Fatal(err)
	}
	// X21 (#1781 delta audit): rows that carry this plan's reason but are
	// not connected: a move to connected naming one is refused.
	disconnectedID := ""
	if err := f.admin.Pool.QueryRow(`INSERT INTO repository_connections(id,repository,state,authority_revision,project_sha256,intake_digest,actor,reason)
 VALUES(gen_random_uuid(),'connect/guard','disconnected',$1,$2,$3,$4,$5) RETURNING id::text`, qhex("g2 policy"), qhex("g2 project"), qhex("g2 intake"),
		ConnectActor, ConnectReason("connect/guard", plan)).Scan(&disconnectedID); err != nil {
		t.Fatal(err)
	}
	insert := `INSERT INTO repository_connect_plans(plan_digest,source,target,restore,unbound_connection_id,state,actor,reason) VALUES($1,$2,$3,$4,$5::uuid,$6,'repository-connect','r')`
	for name, statement := range map[string][]any{
		"inserted aborted":                 {insert, connectDigest("g1"), f.parked, "connect/g1", false, unbound, "aborted"},
		"inserted connected":               {insert, connectDigest("g2"), f.parked, "connect/g2", false, unbound, "connected"},
		"second active":                    {insert, connectDigest("g3"), f.parked, "connect/g3", false, unbound, "active"},
		"connected without connection":     {`UPDATE repository_connect_plans SET state='connected' WHERE plan_digest=$1`, plan},
		"another target":                   {`UPDATE repository_connect_plans SET target='connect/other' WHERE plan_digest=$1`, plan},
		"another unbound row":              {`UPDATE repository_connect_plans SET unbound_connection_id=gen_random_uuid(),state='aborted' WHERE plan_digest=$1`, plan},
		"aborted with another source":      {`UPDATE repository_connect_plans SET source='connect/other',state='aborted' WHERE plan_digest=$1`, plan},
		"aborted with another target":      {`UPDATE repository_connect_plans SET target='connect/other',state='aborted' WHERE plan_digest=$1`, plan},
		"aborted as a restore":             {`UPDATE repository_connect_plans SET restore=true,target=source,state='aborted' WHERE plan_digest=$1`, plan},
		"aborted by another actor":         {`UPDATE repository_connect_plans SET actor='someone',state='aborted' WHERE plan_digest=$1`, plan},
		"aborted with another reason":      {`UPDATE repository_connect_plans SET reason='other',state='aborted' WHERE plan_digest=$1`, plan},
		"aborted created later":            {`UPDATE repository_connect_plans SET created_at=created_at+interval '1 second',state='aborted' WHERE plan_digest=$1`, plan},
		"aborted updated earlier":          {`UPDATE repository_connect_plans SET updated_at=updated_at-interval '1 second',state='aborted' WHERE plan_digest=$1`, plan},
		"connected naming another row":     {`UPDATE repository_connect_plans SET state='connected',connection_id=$2::uuid WHERE plan_digest=$1`, plan, connectedID},
		"connected naming no row":          {`UPDATE repository_connect_plans SET state='connected',connection_id=gen_random_uuid() WHERE plan_digest=$1`, plan},
		"connected naming its unbound row": {`UPDATE repository_connect_plans SET state='connected',connection_id=$2::uuid WHERE plan_digest=$1`, plan, unbound},
		"connected naming a disconnected row of its reason": {`UPDATE repository_connect_plans SET state='connected',connection_id=$2::uuid WHERE plan_digest=$1`,
			plan, disconnectedID},
		"connected with another actor": {`UPDATE repository_connect_plans SET state='connected',connection_id=$2::uuid,actor='someone' WHERE plan_digest=$1`, plan, ownID},
		"delete":                       {`DELETE FROM repository_connect_plans WHERE plan_digest=$1`, plan},
		"truncate":                     {`TRUNCATE repository_connect_plans`},
		"truncate cascade":             {`TRUNCATE repository_connect_plans CASCADE`},
	} {
		if _, err := f.admin.Pool.Exec(statement[0].(string), statement[1:]...); err == nil {
			t.Fatal("the guard admitted:", name)
		} else if strings.HasPrefix(name, "truncate") && !strings.Contains(err.Error(), "only moves from active to aborted or connected") {
			// The TRUNCATE guard itself refused (not a reference check).
			t.Fatal("TRUNCATE was refused by something other than its guard:", name, err)
		}
	}
	if f.state(plan) != ConnectPlanActive {
		t.Fatal("a refused statement changed the plan")
	}
	// Twin: active to aborted is the one admitted manual transition; back
	// to active is refused.
	if _, err := f.admin.Pool.Exec(`UPDATE repository_connect_plans SET state='aborted',updated_at=clock_timestamp() WHERE plan_digest=$1`, plan); err != nil {
		t.Fatal("active to aborted was refused", err)
	}
	if _, err := f.admin.Pool.Exec(`UPDATE repository_connect_plans SET state='active' WHERE plan_digest=$1`, plan); err == nil {
		t.Fatal("an aborted plan returned to active")
	}
	// With no plan active (so the one-active index cannot refuse first),
	// an insert must name an unbound row of its source.
	for name, args := range map[string][]any{
		"inserted from a connected row": {connectDigest("g6"), f.parked, "connect/g6", false, connectedID, "active"},
		"inserted from another source":  {connectDigest("g7"), "connect/someone-else", "connect/g7", false, unbound, "active"},
		"inserted from no row":          {connectDigest("g8"), f.parked, "connect/g8", false, NewID(), "active"},
	} {
		if _, err := f.admin.Pool.Exec(insert, args...); err == nil || !strings.Contains(err.Error(), "starts from an unbound record naming its source") {
			t.Fatal("the insert guard admitted:", name, err)
		}
	}
	// With no plan active, a restore whose source is not its target is
	// refused by the check alone; the twin (a plan to another repository,
	// not a restore) is admitted.
	if _, err := f.admin.Pool.Exec(insert, connectDigest("g4"), f.parked, "connect/g4", true, unbound, "active"); err == nil {
		t.Fatal("a restore to another repository was admitted")
	}
	if _, err := f.admin.Pool.Exec(insert, connectDigest("g5"), f.parked, "connect/g5", false, unbound, "active"); err != nil {
		t.Fatal("a valid active plan was refused", err)
	}
	// Twin of the connected-row checks: a move to connected naming a
	// connected row of this plan's reason is admitted.
	reasonID := ""
	if err := f.admin.Pool.QueryRow(`INSERT INTO repository_connections(id,repository,state,authority_revision,project_sha256,intake_digest,actor,reason)
 VALUES(gen_random_uuid(),'connect/g5','connected',$1,$2,$3,$4,'r') RETURNING id::text`, qhex("g5 policy"), qhex("g5 project"), qhex("g5 intake"),
		ConnectActor).Scan(&reasonID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.Pool.Exec(`UPDATE repository_connect_plans SET state='connected',connection_id=$2::uuid WHERE plan_digest=$1`,
		connectDigest("g5"), reasonID); err != nil {
		t.Fatal("a move to connected naming its own connected row was refused", err)
	}
	var forced, public bool
	var policies, guards int
	if err := f.admin.Pool.QueryRow(`SELECT c.relrowsecurity AND c.relforcerowsecurity,
 (SELECT count(*) FROM pg_policy WHERE polrelid=c.oid),
 has_table_privilege('public', c.oid, 'SELECT') OR has_table_privilege('public', c.oid, 'INSERT'),
 (SELECT count(*) FROM pg_trigger WHERE tgrelid=c.oid AND tgenabled='O' AND tgname IN ('repository_connect_plan_transition','repository_connect_plan_no_truncate'))
 FROM pg_class c WHERE c.oid='public.repository_connect_plans'::regclass`).Scan(&forced, &policies, &public, &guards); err != nil {
		t.Fatal(err)
	}
	if !forced || policies != 0 || public || guards != 2 {
		t.Fatal("the connect plans are not forced row security with no policy, no PUBLIC grant and both guards", forced, policies, public, guards)
	}
	// Positive control: the fixture's guarded empty works and re-enables
	// the guard.
	if _, err := f.admin.Pool.Exec(emptyRepositoryConnections); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.Pool.Exec(`TRUNCATE repository_connect_plans`); err == nil {
		t.Fatal("the fixture left the TRUNCATE guard disabled")
	}
}

// The admission gaps of the #1781 delta audit and the S7c manifest pin.
func TestConnectAdmissionPinsAndFailsClosed(t *testing.T) {
	ctx := context.Background()
	t.Run("reviewed-manifest-pin", func(t *testing.T) {
		// An entry pins the reviewed manifest (the installer's
		// manifest_digest), never the compiled project digest the policy
		// binds: an entry pinned to the compiled digest refuses, the
		// reviewed one admits.
		f := newConnectFixture(t)
		target := "connect/pinned-" + strings.ReplaceAll(NewID(), "-", "")[:8]
		plan := connectDigest("pin", target)
		request := toRequest(plan, target)
		if request.ProjectSHA256 == request.ManifestSHA256 {
			t.Fatal("the fixture must tell the two digests apart")
		}
		if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: f.parked, Target: target}); err != nil {
			t.Fatal(err)
		}
		f.allow(target, request.ProjectSHA256)
		before := f.connections()
		if _, err := f.admin.ConnectRepository(ctx, request); !errors.Is(err, ErrConnectNotAllowed) || f.connections() != before {
			t.Fatal("an entry pinned to the compiled project digest admitted the connect", err)
		}
		missing := request
		missing.ManifestSHA256 = ""
		if _, err := f.admin.ConnectRepository(ctx, missing); !errors.Is(err, ErrConnectPlan) {
			t.Fatal("a connect without the reviewed manifest digest was not refused as invalid", err)
		}
		f.allow(target, request.ManifestSHA256)
		if _, err := f.admin.ConnectRepository(ctx, request); err != nil || f.state(plan) != ConnectPlanConnected {
			t.Fatal("an entry pinned to the reviewed manifest was refused", err)
		}
	})
	t.Run("Z5-restore-entry-pin", func(t *testing.T) {
		// #1801 L3: a restore of a repository with an allowlist entry
		// presents the reviewed manifest the entry must pin, as a --to
		// does: an entry pinned to another manifest refuses not-allowed
		// (the installer's restore_pin refuses first; the store is pinned
		// too). Twin: the entry pinned to the presented manifest admits.
		target := "connect/ai-sdlc-eval-rpin" + strings.ReplaceAll(NewID(), "-", "")[:6]
		f := newConnectFixture(t)
		connectAfterUnbind(t, f.admin, f.parked, target)
		if _, err := f.admin.UnbindRepository(ctx, frozenConnection(target)); err != nil {
			t.Fatal(err)
		}
		plan := connectDigest("restore pin", target)
		if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: target, Target: target}); err != nil {
			t.Fatal(err)
		}
		restore := ConnectRequest{PlanDigest: plan, Repository: target, AuthorityRevision: qhex("unfrozen", target),
			FrozenRevision: frozenConnection(target).AuthorityRevision, ProjectSHA256: frozenConnection(target).ProjectSHA256,
			IntakeDigest: frozenConnection(target).IntakeDigest, ManifestSHA256: qhex("reviewed", target)}
		other := qhex("another reviewed", target)
		if other == restore.ManifestSHA256 || restore.ManifestSHA256 == restore.ProjectSHA256 {
			t.Fatal("the fixture must tell the digests apart")
		}
		f.allow(target, other)
		before := f.connections()
		if _, err := f.admin.ConnectRepository(ctx, restore); !errors.Is(err, ErrConnectNotAllowed) || f.connections() != before ||
			f.state(plan) != ConnectPlanActive {
			t.Fatal("a restore whose entry pins another manifest was admitted", err)
		}
		f.allow(target, restore.ManifestSHA256)
		if _, err := f.admin.ConnectRepository(ctx, restore); err != nil || f.state(plan) != ConnectPlanConnected {
			t.Fatal("a restore whose entry pins the presented manifest was refused", err)
		}
	})
	t.Run("X8-broken-chain", func(t *testing.T) {
		// A broken allowlist chain fails closed (not-allowed): it is never
		// read as an empty allowlist, which would lose the revocation of a
		// repository and admit the restore of it.
		target := "connect/ai-sdlc-eval-chain" + strings.ReplaceAll(NewID(), "-", "")[:6]
		f := newConnectFixture(t)
		connectAfterUnbind(t, f.admin, f.parked, target)
		if _, err := f.admin.UnbindRepository(ctx, frozenConnection(target)); err != nil {
			t.Fatal(err)
		}
		inspection, err := f.admin.InspectRepositoryAllowlist(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.admin.RecordRepositoryAllowlist(ctx, RepositoryAllowlistChange{Document: allowlistFixture(RepositoryAllowlistEntry{Repository: "connect/unrelated",
			ManifestSHA256: qhex("project")}), PreviousDigest: inspection.HeadDigest, Actor: "gh:operator", Reason: "remove " + target}); err != nil {
			t.Fatal(err)
		}
		plan := connectDigest("broken chain", target)
		if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: target, Target: target}); err != nil {
			t.Fatal(err)
		}
		restore := ConnectRequest{PlanDigest: plan, Repository: target, AuthorityRevision: qhex("unfrozen", target),
			FrozenRevision: frozenConnection(target).AuthorityRevision, ProjectSHA256: frozenConnection(target).ProjectSHA256,
			IntakeDigest: frozenConnection(target).IntakeDigest, ManifestSHA256: qhex("reviewed", target)}
		// Twin: the intact chain refuses it as revoked.
		if _, err := f.admin.ConnectRepository(ctx, restore); !errors.Is(err, ErrConnectRevoked) {
			t.Fatal("the intact chain did not refuse the revoked repository", err)
		}
		// The owner renumbers the head past a gap behind the store.
		if _, err := f.admin.Pool.Exec(`ALTER TABLE public.repository_allowlist_revisions DISABLE TRIGGER USER;
UPDATE public.repository_allowlist_revisions SET revision=revision+10 WHERE revision=(SELECT max(revision) FROM public.repository_allowlist_revisions);
ALTER TABLE public.repository_allowlist_revisions ENABLE TRIGGER USER`); err != nil {
			t.Fatal(err)
		}
		if _, err := f.admin.InspectRepositoryAllowlist(ctx); !errors.Is(err, ErrRepositoryAllowlistChain) {
			t.Fatal("the tampered chain still validated", err)
		}
		before := f.connections()
		if _, err := f.admin.ConnectRepository(ctx, restore); !errors.Is(err, ErrConnectNotAllowed) || f.connections() != before ||
			f.state(plan) != ConnectPlanActive {
			t.Fatal("a broken allowlist chain did not refuse the connect as not-allowed", err)
		}
	})
	t.Run("X9-revoked-mixed-case", func(t *testing.T) {
		// An entry named in another case is revoked by its removal: --to
		// the lower-case name is refused revoked, never read as unlisted.
		f := newConnectFixture(t)
		suffix := strings.ReplaceAll(NewID(), "-", "")[:8]
		listed, target := "Connect/Revoked-"+suffix, "connect/revoked-"+strings.ToLower(suffix)
		f.allow(listed, qhex("project", target))
		inspection, err := f.admin.InspectRepositoryAllowlist(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.admin.RecordRepositoryAllowlist(ctx, RepositoryAllowlistChange{Document: allowlistFixture(RepositoryAllowlistEntry{Repository: "connect/unrelated",
			ManifestSHA256: qhex("project")}), PreviousDigest: inspection.HeadDigest, Actor: "gh:operator", Reason: "remove " + listed}); err != nil {
			t.Fatal(err)
		}
		plan := connectDigest("mixed case", target)
		if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: f.parked, Target: target}); err != nil {
			t.Fatal(err)
		}
		before := f.connections()
		if _, err := f.admin.ConnectRepository(ctx, toRequest(plan, target)); !errors.Is(err, ErrConnectRevoked) || f.connections() != before {
			t.Fatal("a repository listed in another case and removed was not refused revoked", err)
		}
	})
}
