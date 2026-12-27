package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// These tests cover the home chain and the set-home plans (migration 0105,
// issue #1757 stage S8a) on the real schema: the genesis evidence (G1/G2),
// the set-home lifecycle, each refusal with its admitted twin, the two-way
// exclusion with connect plans, the evaluation class's owner once a chain
// exists, chain verification on read, and the tables' guards. Fixtures give
// semantically different digests different values (the S7c lesson): the
// reviewed manifest, the options digest, the plan digest and the
// connection id are never one value.

type homeFixture struct {
	t     *testing.T
	admin *DB
	home  string
}

// newHomeFixture starts the connection record, the allowlist and the home
// chain over (the shared test database keeps no chain between tests).
func newHomeFixture(t *testing.T) *homeFixture {
	t.Helper()
	admin := testDB(t)
	resetRepositoryAllowlist(t, admin)
	if _, err := admin.Pool.Exec(emptyRepositoryConnections); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Pool.Exec(emptyRepositoryConnections) })
	return &homeFixture{t: t, admin: admin, home: "home/a-" + strings.ReplaceAll(NewID(), "-", "")[:8]}
}

func homeDigest(parts ...any) string { return qhex(append([]any{"home"}, parts...)...) }

func (f *homeFixture) connect(repository string) string {
	f.t.Helper()
	if err := f.admin.RecordRepositoryConnection(context.Background(), quiescenceConnection(repository)); err != nil {
		f.t.Fatal(err)
	}
	return f.newest()
}

func (f *homeFixture) newest() string {
	f.t.Helper()
	var id string
	if err := f.admin.Pool.QueryRow(`SELECT id::text FROM repository_connections WHERE state IN ('connected','unbound') ORDER BY at DESC,id DESC LIMIT 1`).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *homeFixture) genesis(connectionID string) HomeRevision {
	f.t.Helper()
	revision, err := f.admin.RecordHomeGenesis(context.Background(), f.genesisRequest(connectionID))
	if err != nil {
		f.t.Fatal(err)
	}
	return revision
}

func (f *homeFixture) genesisRequest(connectionID string) HomeGenesisRequest {
	return HomeGenesisRequest{Repository: f.home, OptionsDigest: homeDigest("genesis options", f.home), ConnectionID: connectionID,
		Actor: "gh:operator", Reason: "home genesis"}
}

func (f *homeFixture) allow(repository, manifest string) {
	f.t.Helper()
	(&connectFixture{t: f.t, admin: f.admin}).allow(repository, manifest)
}

func (f *homeFixture) revisions() int {
	f.t.Helper()
	var n int
	if err := f.admin.Pool.QueryRow(`SELECT count(*) FROM repository_home_revisions`).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *homeFixture) planState(digest string) string {
	f.t.Helper()
	var state string
	if err := f.admin.Pool.QueryRow(`SELECT state FROM repository_home_plans WHERE plan_digest=$1`, digest).Scan(&state); err != nil {
		f.t.Fatal(err)
	}
	return state
}

// served is a bound installation: home A recorded by a G2 genesis, then B
// connected (as a rotation or connect records it) and allowlisted with its
// reviewed manifest.
func (f *homeFixture) served() (target, manifest string) {
	f.t.Helper()
	f.genesis(f.connect(f.home))
	target = "home/b-" + strings.ReplaceAll(NewID(), "-", "")[:8]
	f.connect(target)
	manifest = homeDigest("reviewed manifest", target)
	f.allow(target, manifest)
	return target, manifest
}

func (f *homeFixture) setRequest(plan, manifest, target string) SetHomeRequest {
	return SetHomeRequest{PlanDigest: plan, ManifestSHA256: manifest, OptionsDigest: homeDigest("options", target)}
}

// G1: before any connection record, the genesis names no connection; a
// repeat is idempotent and another genesis refuses. G1 naming a connection
// where none exists refuses (home-unverified).
func TestHomeGenesisBeforeAnyConnectionRecord(t *testing.T) {
	f := newHomeFixture(t)
	ctx := context.Background()
	if _, err := f.admin.RecordHomeGenesis(ctx, f.genesisRequest(NewID())); !errors.Is(err, ErrHomeUnverified) || f.revisions() != 0 {
		t.Fatal("a genesis naming a connection record that does not exist was admitted", err)
	}
	// A built-in evaluation repository is never the home (the genesis is
	// permanent); the twin below records the home.
	evaluation := f.genesisRequest("")
	evaluation.Repository = "home/ai-sdlc-eval-go"
	if _, err := f.admin.RecordHomeGenesis(ctx, evaluation); !errors.Is(err, ErrHomeEvaluation) || f.revisions() != 0 {
		t.Fatal("a built-in evaluation repository's genesis was not refused as such", err)
	}
	first := f.genesis("")
	if first.Epoch != 1 || first.Kind != HomeGenesis || first.PreviousDigest != homeGenesisDigest || first.ConnectionID != "" || first.PlanDigest != "" {
		t.Fatalf("unexpected genesis %+v", first)
	}
	if again := f.genesis(""); again.Digest != first.Digest || f.revisions() != 1 {
		t.Fatal("a repeated genesis was not idempotent")
	}
	other := f.genesisRequest("")
	other.Repository = "home/other"
	if _, err := f.admin.RecordHomeGenesis(ctx, other); !errors.Is(err, ErrHomeChainExists) || f.revisions() != 1 {
		t.Fatal("a second genesis was admitted", err)
	}
	inspection, err := f.admin.InspectRepositoryHome(ctx, "")
	if err != nil || inspection.Chain != HomeChainPresent || inspection.Head == nil || inspection.Head.Digest != first.Digest {
		t.Fatal("the inspection does not report the genesis head", err)
	}
}

// G2: once connection records exist, the genesis must name the newest
// connected-or-unbound record, connected to its repository.
func TestHomeGenesisNamesTheNewestConnectedRecord(t *testing.T) {
	f := newHomeFixture(t)
	ctx := context.Background()
	inspection, err := f.admin.InspectRepositoryHome(ctx, "")
	if err != nil || inspection.Chain != HomeChainNone || inspection.Head != nil {
		t.Fatal("an installation without a chain does not read chain none", err)
	}
	older := f.connect(f.home)
	newest := f.connect("home/elsewhere")
	for name, id := range map[string]string{"no connection": "", "older record": older, "newest of another repository": newest} {
		if _, err := f.admin.RecordHomeGenesis(ctx, f.genesisRequest(id)); !errors.Is(err, ErrHomeUnverified) || f.revisions() != 0 {
			t.Fatal("a genesis without its evidence was admitted:", name, err)
		}
	}
	served := f.connect(f.home)
	// The newest row is the home's, but the genesis names the home's older
	// row: only the newest row is evidence.
	if _, err := f.admin.RecordHomeGenesis(ctx, f.genesisRequest(older)); !errors.Is(err, ErrHomeUnverified) || f.revisions() != 0 {
		t.Fatal("a genesis naming an older row of its repository was admitted", err)
	}
	if revision := f.genesis(served); revision.ConnectionID != served || revision.ConnectionID == revision.Digest {
		t.Fatal("the genesis does not name its connection record", revision)
	}
}

// The set-home lifecycle: the plan registers active from the head and B's
// connected record, a resume registers it again unchanged, the record
// appends epoch 2 and moves the plan to done in one transaction, and a
// resumed record returns the same revision.
func TestSetRepositoryHomeRecordsTheNextEpoch(t *testing.T) {
	f := newHomeFixture(t)
	ctx := context.Background()
	target, manifest := f.served()
	head := f.genesis(f.newestHomeConnection())
	plan := homeDigest("plan", target)
	record, err := f.admin.RegisterHomePlan(ctx, HomePlan{PlanDigest: plan, Target: target, Actor: "gh:operator"})
	if err != nil || record.State != HomePlanActive || record.SourceHome != f.home || record.HeadDigest != head.Digest || record.ConnectionID != f.newest() {
		t.Fatal("the plan did not register from the head and B's record", record, err)
	}
	if again, err := f.admin.RegisterHomePlan(ctx, HomePlan{PlanDigest: plan, Target: target, Actor: "gh:operator"}); err != nil || again.CreatedAt != record.CreatedAt {
		t.Fatal("a resumed registration was not idempotent", err)
	}
	request := f.setRequest(plan, manifest, target)
	if request.OptionsDigest == request.ManifestSHA256 || request.PlanDigest == record.ConnectionID {
		t.Fatal("the fixture must tell the digests apart")
	}
	revision, err := f.admin.SetRepositoryHome(ctx, request)
	if err != nil || revision.Epoch != 2 || revision.Kind != HomeSetHome || revision.Repository != target || revision.PlanDigest != plan ||
		revision.PreviousDigest != head.Digest || revision.ConnectionID != record.ConnectionID || revision.OptionsDigest != request.OptionsDigest {
		t.Fatalf("unexpected set-home revision %+v %v", revision, err)
	}
	if f.planState(plan) != HomePlanDone {
		t.Fatal("the plan did not move to done")
	}
	if again, err := f.admin.SetRepositoryHome(ctx, request); err != nil || again.Digest != revision.Digest || f.revisions() != 2 {
		t.Fatal("a resumed record was not idempotent", err)
	}
	other := request
	other.OptionsDigest = homeDigest("other options")
	if _, err := f.admin.SetRepositoryHome(ctx, other); !errors.Is(err, ErrHomePlanDone) {
		t.Fatal("a done plan recorded other options", err)
	}
	inspection, err := f.admin.InspectRepositoryHome(ctx, plan)
	if err != nil || inspection.Head == nil || inspection.Head.Epoch != 2 || inspection.Plan == nil || inspection.Plan.HomeEpoch != 2 || inspection.Active != nil {
		t.Fatal("the inspection does not report the new head and the done plan", err)
	}
}

// newestHomeConnection is the genesis evidence served() recorded: the
// connected row of the home before B's (served() already took the genesis).
func (f *homeFixture) newestHomeConnection() string {
	f.t.Helper()
	var id string
	if err := f.admin.Pool.QueryRow(`SELECT connection_id::text FROM repository_home_revisions WHERE epoch=1`).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// Each registration refusal writes nothing; its twin registers.
func TestRegisterHomePlanRefusesEachCase(t *testing.T) {
	ctx := context.Background()
	t.Run("no-chain", func(t *testing.T) {
		f := newHomeFixture(t)
		target := "home/b-nochain"
		f.connect(target)
		if _, err := f.admin.RegisterHomePlan(ctx, HomePlan{PlanDigest: homeDigest("p"), Target: target, Actor: "gh:operator"}); !errors.Is(err, ErrHomeNoChain) {
			t.Fatal("a plan registered without a chain", err)
		}
	})
	t.Run("already-evaluation-notserved-twin", func(t *testing.T) {
		f := newHomeFixture(t)
		target, _ := f.served()
		for name, c := range map[string]struct {
			target string
			want   error
		}{
			"already-home":    {strings.ToUpper(f.home), ErrHomeAlready},
			"evaluation-home": {"home/ai-sdlc-eval-x", ErrHomeEvaluation},
			"not-served":      {"home/c-not-served", ErrHomeNotServed},
		} {
			if _, err := f.admin.RegisterHomePlan(ctx, HomePlan{PlanDigest: homeDigest(name), Target: c.target, Actor: "gh:operator"}); !errors.Is(err, c.want) {
				t.Fatal(name, "not refused:", err)
			}
		}
		first := homeDigest("first", target)
		if _, err := f.admin.RegisterHomePlan(ctx, HomePlan{PlanDigest: first, Target: target, Actor: "gh:operator"}); err != nil {
			t.Fatal("twin: the served target was refused", err)
		}
		if _, err := f.admin.RegisterHomePlan(ctx, HomePlan{PlanDigest: homeDigest("second", target), Target: target, Actor: "gh:operator"}); !errors.Is(err, ErrHomePlanOtherActive) {
			t.Fatal("a second active plan was admitted", err)
		}
		if _, err := f.admin.RegisterHomePlan(ctx, HomePlan{PlanDigest: first, Target: "home/c-other", Actor: "gh:operator"}); !errors.Is(err, ErrHomePlanMismatch) {
			t.Fatal("a registration under another target was admitted", err)
		}
		if _, err := f.admin.AbortHomePlan(ctx, first); err != nil {
			t.Fatal(err)
		}
		if _, err := f.admin.RegisterHomePlan(ctx, HomePlan{PlanDigest: first, Target: target, Actor: "gh:operator"}); !errors.Is(err, ErrHomePlanAborted) {
			t.Fatal("an aborted plan registered again", err)
		}
	})
}

// C6: a set-home plan and a connect plan never run together, in either
// order, in the store and in the triggers.
func TestHomeAndConnectPlansExcludeEachOther(t *testing.T) {
	ctx := context.Background()
	t.Run("connect-active-refuses-home", func(t *testing.T) {
		f := newHomeFixture(t)
		other := f.connect("home/x")
		head := f.genesis(f.connect(f.home))
		row := frozenConnection(f.home)
		if _, err := f.admin.UnbindRepository(ctx, row); err != nil {
			t.Fatal(err)
		}
		connect := connectDigest(f.home, "home/x")
		if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: connect, Source: f.home, Target: "home/x"}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.admin.RegisterHomePlan(ctx, HomePlan{PlanDigest: homeDigest("p"), Target: "home/x", Actor: "gh:operator"}); !errors.Is(err, ErrHomeConnectPlanActive) {
			t.Fatal("a set-home plan registered while a connect plan was active", err)
		}
		if _, err := f.admin.RecordHomeGenesis(ctx, f.genesisRequest("")); !errors.Is(err, ErrHomeChainExists) {
			t.Fatal(err)
		}
		// The trigger refuses it too, for the owner writing directly: the
		// plan is otherwise anchored (the head, a connected row of home/x).
		direct := homeDigest("direct")
		if err := f.insertPlan(direct, f.home, "home/x", head.Digest, other); err == nil {
			t.Fatal("the trigger admitted a set-home plan while a connect plan was active")
		}
		// Twin: once the connect plan is aborted, the refusal is gone (the
		// registration then fails only on what the installation serves).
		if _, err := f.admin.AbortConnectPlan(ctx, connect); err != nil {
			t.Fatal(err)
		}
		if _, err := f.admin.RegisterHomePlan(ctx, HomePlan{PlanDigest: homeDigest("p"), Target: "home/x", Actor: "gh:operator"}); !errors.Is(err, ErrHomeNotServed) {
			t.Fatal("the exclusion outlived the connect plan", err)
		}
		if err := f.insertPlan(direct, f.home, "home/x", head.Digest, other); err != nil {
			t.Fatal("twin: the trigger's exclusion outlived the connect plan", err)
		}
	})
	t.Run("home-active-refuses-connect", func(t *testing.T) {
		f := newHomeFixture(t)
		target, _ := f.served()
		plan := homeDigest("p", target)
		if _, err := f.admin.RegisterHomePlan(ctx, HomePlan{PlanDigest: plan, Target: target, Actor: "gh:operator"}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.admin.UnbindRepository(ctx, frozenConnection(target)); err != nil {
			t.Fatal(err)
		}
		connect := connectDigest(target, "home/x")
		if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: connect, Source: target, Target: "home/x"}); !errors.Is(err, ErrConnectPlanHomeActive) {
			t.Fatal("a connect plan registered while a set-home plan was active", err)
		}
		// The trigger refuses it too, for the owner writing directly.
		if _, err := f.admin.Pool.Exec(`INSERT INTO repository_connect_plans(plan_digest,source,target,restore,unbound_connection_id,state,actor,reason)
 VALUES($1,$2,'home/x',false,$3::uuid,'active','repository-connect','r')`, connect, target, f.newest()); err == nil {
			t.Fatal("the trigger admitted a connect plan while a set-home plan was active")
		}
		if _, err := f.admin.AbortHomePlan(ctx, plan); err != nil {
			t.Fatal(err)
		}
		if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: connect, Source: target, Target: "home/x"}); err != nil {
			t.Fatal("twin: the connect plan was refused once the set-home plan was aborted", err)
		}
	})
}

// Each record refusal writes nothing (no revision, the plan still active);
// its twin records.
func TestSetRepositoryHomeRefusesEachCase(t *testing.T) {
	ctx := context.Background()
	register := func(t *testing.T, f *homeFixture, target string) string {
		t.Helper()
		plan := homeDigest("plan", target, NewID())
		if _, err := f.admin.RegisterHomePlan(ctx, HomePlan{PlanDigest: plan, Target: target, Actor: "gh:operator"}); err != nil {
			t.Fatal(err)
		}
		return plan
	}
	unchanged := func(t *testing.T, f *homeFixture, plan string, err, want error, why string) {
		t.Helper()
		if !errors.Is(err, want) || f.revisions() != 1 || f.planState(plan) != HomePlanActive {
			t.Fatal(why, "was not refused unchanged:", err)
		}
	}
	t.Run("allowlist-pin", func(t *testing.T) {
		f := newHomeFixture(t)
		target, manifest := f.served()
		plan := register(t, f, target)
		request := f.setRequest(plan, manifest, target)
		// The options digest presented as the manifest: distinct values per
		// layer, so a swap refuses.
		swapped := request
		swapped.ManifestSHA256 = request.OptionsDigest
		_, err := f.admin.SetRepositoryHome(ctx, swapped)
		unchanged(t, f, plan, err, ErrHomeNotAllowed, "an entry pinned to another manifest")
		if _, err := f.admin.SetRepositoryHome(ctx, request); err != nil {
			t.Fatal("twin: the pinned manifest was refused", err)
		}
	})
	t.Run("no-entry-and-revoked", func(t *testing.T) {
		f := newHomeFixture(t)
		target, manifest := f.served()
		plan := register(t, f, target)
		resetRepositoryAllowlist(t, f.admin)
		_, err := f.admin.SetRepositoryHome(ctx, f.setRequest(plan, manifest, target))
		unchanged(t, f, plan, err, ErrHomeNotAllowed, "a target with no entry")
		f.allow(target, manifest)
		f.allow("home/unrelated", homeDigest("unrelated"))
		inspection, err := f.admin.InspectRepositoryAllowlist(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.admin.RecordRepositoryAllowlist(ctx, RepositoryAllowlistChange{Document: allowlistFixture(RepositoryAllowlistEntry{Repository: "home/unrelated",
			ManifestSHA256: homeDigest("unrelated")}), PreviousDigest: inspection.HeadDigest, Actor: "gh:operator", Reason: "remove " + target}); err != nil {
			t.Fatal(err)
		}
		_, err = f.admin.SetRepositoryHome(ctx, f.setRequest(plan, manifest, target))
		unchanged(t, f, plan, err, ErrHomeRevoked, "a removed entry")
	})
	t.Run("not-served", func(t *testing.T) {
		f := newHomeFixture(t)
		target, manifest := f.served()
		plan := register(t, f, target)
		f.connect("home/c-later")
		_, err := f.admin.SetRepositoryHome(ctx, f.setRequest(plan, manifest, target))
		unchanged(t, f, plan, err, ErrHomeNotServed, "a target no longer served")
		f.connect(target)
		_, err = f.admin.SetRepositoryHome(ctx, f.setRequest(plan, manifest, target))
		unchanged(t, f, plan, err, ErrHomeNotServed, "a target served again by another record than the plan's")
	})
	t.Run("home-changed", func(t *testing.T) {
		// A database restored from a backup can hand a plan a head it did not
		// start from; the one-active rule makes it unreachable otherwise.
		f := newHomeFixture(t)
		target, manifest := f.served()
		plan := register(t, f, target)
		for _, statement := range [][]any{{`ALTER TABLE repository_home_plans DISABLE TRIGGER repository_home_plan_transition`},
			{`UPDATE repository_home_plans SET head_digest=$1 WHERE plan_digest=$2`, homeDigest("stale head"), plan},
			{`ALTER TABLE repository_home_plans ENABLE TRIGGER repository_home_plan_transition`}} {
			if _, err := f.admin.Pool.Exec(statement[0].(string), statement[1:]...); err != nil {
				t.Fatal(err)
			}
		}
		_, err := f.admin.SetRepositoryHome(ctx, f.setRequest(plan, manifest, target))
		unchanged(t, f, plan, err, ErrHomeChanged, "a plan from another head")
		// S7a L1: an active plan with a stale head can always be aborted.
		if aborted, err := f.admin.AbortHomePlan(ctx, plan); err != nil || aborted.State != HomePlanAbort {
			t.Fatal("a stale active plan could not be aborted", err)
		}
	})
	t.Run("home-work", func(t *testing.T) {
		f := newHomeFixture(t)
		work := newQuiescenceFixture(t, f.admin)
		f.home = work.repository
		target, manifest := f.served()
		work.seed(quiescenceClass(t, "merged without build request")...)
		plan := register(t, f, target)
		_, err := f.admin.SetRepositoryHome(ctx, f.setRequest(plan, manifest, target))
		unchanged(t, f, plan, err, ErrHomeWork, "a departing home with work in flight")
		// Twin: --end-home-work's disconnect of the old home ends its work.
		if _, err := f.admin.DisconnectRepository(ctx, quiescenceConnection(f.home)); err != nil {
			t.Fatal(err)
		}
		if _, err := f.admin.SetRepositoryHome(ctx, f.setRequest(plan, manifest, target)); err != nil {
			t.Fatal("twin: the ended home's work still refused", err)
		}
	})
	t.Run("plan-states", func(t *testing.T) {
		f := newHomeFixture(t)
		target, manifest := f.served()
		if _, err := f.admin.SetRepositoryHome(ctx, f.setRequest(homeDigest("unknown"), manifest, target)); !errors.Is(err, ErrHomePlanUnknown) {
			t.Fatal(err)
		}
		if _, err := f.admin.AbortHomePlan(ctx, homeDigest("unknown")); !errors.Is(err, ErrHomePlanUnknown) {
			t.Fatal(err)
		}
		plan := register(t, f, target)
		if _, err := f.admin.AbortHomePlan(ctx, plan); err != nil {
			t.Fatal(err)
		}
		if again, err := f.admin.AbortHomePlan(ctx, plan); err != nil || again.State != HomePlanAbort {
			t.Fatal("a repeated abort was not idempotent", err)
		}
		if _, err := f.admin.SetRepositoryHome(ctx, f.setRequest(plan, manifest, target)); !errors.Is(err, ErrHomePlanAborted) || f.revisions() != 1 {
			t.Fatal("an aborted plan recorded", err)
		}
		done := register(t, f, target)
		if _, err := f.admin.SetRepositoryHome(ctx, f.setRequest(done, manifest, target)); err != nil {
			t.Fatal(err)
		}
		if _, err := f.admin.AbortHomePlan(ctx, done); !errors.Is(err, ErrHomePlanDone) {
			t.Fatal("a done plan was aborted", err)
		}
	})
}

// Once a chain exists, ConnectRepository admits a built-in evaluation
// repository only of the head's owner; before the genesis, any owner's (as
// S7a). A re-home moves the class to the new owner at once.
func TestEvaluationClassFollowsTheHomeOwner(t *testing.T) {
	connectEval := func(f *homeFixture, parked, target string) error { return f.connectEval(parked, target) }
	f := newHomeFixture(t)
	foreign := "stranger/ai-sdlc-eval-x" + strings.ReplaceAll(NewID(), "-", "")[:6]
	own := "home/ai-sdlc-eval-y" + strings.ReplaceAll(NewID(), "-", "")[:6]
	// Both evaluation repositories were served before (the class's rule).
	f.connect(foreign)
	f.connect(own)
	f.genesis(f.connect(f.home))
	if err := connectEval(f, f.home, foreign); !errors.Is(err, ErrConnectNotAllowed) {
		t.Fatal("another owner's evaluation repository was admitted once a chain exists", err)
	}
	g := newHomeFixture(t)
	g.connect(foreign)
	g.connect(g.home)
	if err := connectEval(g, g.home, foreign); err != nil {
		t.Fatal("twin: before the genesis the evaluation class was narrowed", err)
	}
	h := newHomeFixture(t)
	h.connect(own)
	h.genesis(h.connect(h.home))
	if err := connectEval(h, h.home, own); err != nil {
		t.Fatal("twin: the home owner's evaluation repository was refused", err)
	}
}

// connectEval unbinds parked and connects the evaluation repository target
// (served before, so admitted without an allowlist entry when its owner is).
func (f *homeFixture) connectEval(parked, target string) error {
	f.t.Helper()
	ctx := context.Background()
	if _, err := f.admin.UnbindRepository(ctx, frozenConnection(parked)); err != nil {
		f.t.Fatal(err)
	}
	plan := connectDigest(parked, target, NewID())
	if _, err := f.admin.RegisterConnectPlan(ctx, ConnectPlan{PlanDigest: plan, Source: parked, Target: target}); err != nil {
		f.t.Fatal(err)
	}
	_, err := f.admin.ConnectRepository(ctx, toRequest(plan, target))
	return err
}

// breakChain rewrites the genesis reason in place, which only a dropped
// digest CHECK admits (a restored or hand-edited database). The cleanup
// empties the tables and restores the CHECK for the package's other tests.
func (f *homeFixture) breakChain() {
	f.t.Helper()
	f.t.Cleanup(func() {
		if _, err := f.admin.Pool.Exec(emptyRepositoryConnections); err != nil {
			f.t.Error(err)
		}
		if _, err := f.admin.Pool.Exec(`ALTER TABLE repository_home_revisions ADD CONSTRAINT repository_home_revisions_digest CHECK (digest = encode(sha256(convert_to(concat_ws(E'\n', 'ai-sdlc.repository-home/v1', epoch::text, repository, kind,
 COALESCE(plan_digest, ''), options_digest, COALESCE(connection_id::text, ''), previous_digest, actor, reason), 'UTF8')), 'hex'))`); err != nil {
			f.t.Error(err)
		}
	})
	for _, statement := range []string{`ALTER TABLE repository_home_revisions DROP CONSTRAINT repository_home_revisions_digest`,
		`ALTER TABLE repository_home_revisions DISABLE TRIGGER repository_home_revision_immutable`,
		`UPDATE repository_home_revisions SET reason='rewritten' WHERE epoch=1`,
		`ALTER TABLE repository_home_revisions ENABLE TRIGGER repository_home_revision_immutable`} {
		if _, err := f.admin.Pool.Exec(statement); err != nil {
			f.t.Fatal(err)
		}
	}
}

// The chain is verified whole on every read: a tampered revision refuses
// the inspection, a set-home, a genesis, and the evaluation class (never
// read as no chain).
func TestABrokenHomeChainFailsClosed(t *testing.T) {
	f := newHomeFixture(t)
	ctx := context.Background()
	target, manifest := f.served()
	plan := homeDigest("plan", target)
	if _, err := f.admin.RegisterHomePlan(ctx, HomePlan{PlanDigest: plan, Target: target, Actor: "gh:operator"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.InspectRepositoryHome(ctx, ""); err != nil {
		t.Fatal("twin: the intact chain was refused", err)
	}
	f.breakChain()
	if _, err := f.admin.InspectRepositoryHome(ctx, ""); !errors.Is(err, ErrHome) {
		t.Fatal("a broken chain was inspected", err)
	}
	if _, err := f.admin.SetRepositoryHome(ctx, f.setRequest(plan, manifest, target)); !errors.Is(err, ErrHome) {
		t.Fatal("a broken chain recorded a set-home", err)
	}
	if _, err := f.admin.RecordHomeGenesis(ctx, f.genesisRequest("")); !errors.Is(err, ErrHome) {
		t.Fatal("a broken chain admitted a genesis", err)
	}
	// The plain refusal, never a named one: a broken chain is not "no
	// chain" and not a moved head.
	for _, digest := range []string{plan, homeDigest("another plan", target)} {
		if _, err := f.admin.RegisterHomePlan(ctx, HomePlan{PlanDigest: digest, Target: target, Actor: "gh:operator"}); err != ErrHome {
			t.Fatal("a broken chain registered a plan, or refused it with a named reason", err)
		}
	}
}

// A broken chain is never read as no chain: the evaluation class refuses
// every owner (the twin, an intact chain, admits the home owner's).
func TestABrokenHomeChainRefusesTheEvaluationClass(t *testing.T) {
	f := newHomeFixture(t)
	own := "home/ai-sdlc-eval-z" + strings.ReplaceAll(NewID(), "-", "")[:6]
	f.connect(own)
	f.genesis(f.connect(f.home))
	f.breakChain()
	if err := f.connectEval(f.home, own); !errors.Is(err, ErrConnectNotAllowed) {
		t.Fatal("a broken chain admitted an evaluation repository", err)
	}
}

// The guards: revisions immutable and never truncated; a revision only
// extends the head and completes the active plan naming it; a plan is
// registered active and moves once.
func TestHomeTablesGuards(t *testing.T) {
	f := newHomeFixture(t)
	ctx := context.Background()
	target, manifest := f.served()
	plan := homeDigest("plan", target)
	if _, err := f.admin.RegisterHomePlan(ctx, HomePlan{PlanDigest: plan, Target: target, Actor: "gh:operator"}); err != nil {
		t.Fatal(err)
	}
	head := f.genesis(f.newestHomeConnection())
	forged := HomeRevision{Epoch: 2, Repository: target, Kind: HomeSetHome, PlanDigest: homeDigest("forged plan"), OptionsDigest: homeDigest("o"),
		ConnectionID: f.newest(), PreviousDigest: head.Digest, Actor: "gh:operator", Reason: "forged"}
	forged.Digest = homeRevisionDigest(forged)
	for name, statement := range map[string][]any{
		"update revision":               {`UPDATE repository_home_revisions SET reason='x' WHERE epoch=1`},
		"delete revision":               {`DELETE FROM repository_home_revisions WHERE epoch=1`},
		"truncate revision":             {`TRUNCATE repository_home_revisions`},
		"truncate plans":                {`TRUNCATE repository_home_plans`},
		"delete plan":                   {`DELETE FROM repository_home_plans WHERE plan_digest=$1`, plan},
		"plan to done without revision": {`UPDATE repository_home_plans SET state='done',home_epoch=2 WHERE plan_digest=$1`, plan},
		"plan inserted aborted": {`INSERT INTO repository_home_plans(plan_digest,source_home,target,head_digest,connection_id,state,actor,reason)
 VALUES($1,$2,$3,$4,$5::uuid,'aborted','gh:operator','r')`, homeDigest("aborted plan"), f.home, target, head.Digest, f.newest()},
		"revision of no active plan": {`INSERT INTO repository_home_revisions(epoch,repository,kind,plan_digest,options_digest,connection_id,previous_digest,digest,actor,reason)
 VALUES(2,$1,'set-home',$2,$3,$4::uuid,$5,$6,'gh:operator','forged')`, target, forged.PlanDigest, forged.OptionsDigest, forged.ConnectionID, head.Digest, forged.Digest},
		"second genesis": {`INSERT INTO repository_home_revisions(epoch,repository,kind,options_digest,previous_digest,digest,actor,reason)
 VALUES(1,'home/z','genesis',$1,$2,$3,'gh:operator','again')`, homeDigest("o"), homeGenesisDigest, homeDigest("d")},
	} {
		if _, err := f.admin.Pool.Exec(statement[0].(string), statement[1:]...); err == nil {
			t.Fatal("the guard admitted:", name)
		}
	}
	if f.revisions() != 1 || f.planState(plan) != HomePlanActive {
		t.Fatal("a refused statement changed the tables")
	}
	// Twin: the store's own record passes every guard.
	if _, err := f.admin.SetRepositoryHome(ctx, f.setRequest(plan, manifest, target)); err != nil {
		t.Fatal(err)
	}
	// A done plan never moves again by direct SQL, to aborted or to done.
	for name, statement := range map[string]string{
		"done to aborted": `UPDATE repository_home_plans SET state='aborted',home_epoch=NULL,updated_at=clock_timestamp() WHERE plan_digest=$1`,
		"done to done":    `UPDATE repository_home_plans SET state='done',updated_at=clock_timestamp() WHERE plan_digest=$1`,
	} {
		if _, err := f.admin.Pool.Exec(statement, plan); err == nil {
			t.Fatal("the guard admitted a done plan's move:", name)
		}
	}
	if f.planState(plan) != HomePlanDone || f.revisions() != 2 {
		t.Fatal("a refused move changed the plan")
	}
}

// A revision completes only an active plan: an aborted plan whose head,
// target and connection are all current is refused by the trigger; the twin,
// an active plan with the same anchors, records.
func TestHomeRevisionNeedsAnActivePlan(t *testing.T) {
	f := newHomeFixture(t)
	ctx := context.Background()
	target, _ := f.served()
	head := f.genesis(f.newestHomeConnection())
	aborted := homeDigest("aborted plan", target)
	if _, err := f.admin.RegisterHomePlan(ctx, HomePlan{PlanDigest: aborted, Target: target, Actor: "gh:operator"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.AbortHomePlan(ctx, aborted); err != nil {
		t.Fatal(err)
	}
	revision := func(plan string) HomeRevision {
		return HomeRevision{Epoch: 2, Repository: target, Kind: HomeSetHome, PlanDigest: plan, OptionsDigest: homeDigest("o"),
			ConnectionID: f.newest(), PreviousDigest: head.Digest, Actor: "gh:operator", Reason: "direct"}
	}
	if err := f.insertRevision(revision(aborted)); err == nil || f.revisions() != 1 {
		t.Fatal("the trigger admitted a revision completing an aborted plan")
	}
	active := homeDigest("active plan", target)
	if _, err := f.admin.RegisterHomePlan(ctx, HomePlan{PlanDigest: active, Target: target, Actor: "gh:operator"}); err != nil {
		t.Fatal(err)
	}
	if err := f.insertRevision(revision(active)); err != nil {
		t.Fatal("twin: the active plan's revision was refused", err)
	}
}

// Both home tables are forced row security with no policy and no PUBLIC
// grant (migration 0105), as the connect plans are (0101).
func TestHomeTablesAreForcedRowSecurityWithoutGrants(t *testing.T) {
	f := newHomeFixture(t)
	for _, table := range []string{"repository_home_revisions", "repository_home_plans"} {
		var forced, public bool
		var policies int
		if err := f.admin.Pool.QueryRow(`SELECT c.relrowsecurity AND c.relforcerowsecurity,
 (SELECT count(*) FROM pg_policy WHERE polrelid=c.oid),
 has_table_privilege('public', c.oid, 'SELECT') OR has_table_privilege('public', c.oid, 'INSERT')
 OR has_table_privilege('public', c.oid, 'UPDATE') OR has_table_privilege('public', c.oid, 'DELETE')
 FROM pg_class c WHERE c.oid=('public.' || $1)::regclass`, table).Scan(&forced, &policies, &public); err != nil {
			t.Fatal(err)
		}
		if !forced || policies != 0 || public {
			t.Fatal("the home table is not forced row security with no policy and no PUBLIC grant", table, forced, policies, public)
		}
	}
}

// quiescenceClass is the seed of one named class of the quiescence table.
func quiescenceClass(t *testing.T, name string) []string {
	t.Helper()
	for _, c := range quiescenceClasses {
		if c.name == name {
			return c.seed
		}
	}
	t.Fatal("no quiescence class", name)
	return nil
}

// insertRevision writes a revision as the owner would, bypassing the store,
// with a correct digest: only the trigger stands between it and the chain.
func (f *homeFixture) insertRevision(r HomeRevision) error {
	f.t.Helper()
	r.Digest = homeRevisionDigest(r)
	var plan, connection any
	if r.PlanDigest != "" {
		plan = r.PlanDigest
	}
	if r.ConnectionID != "" {
		connection = r.ConnectionID
	}
	_, err := f.admin.Pool.Exec(`INSERT INTO repository_home_revisions(epoch,repository,kind,plan_digest,options_digest,connection_id,previous_digest,digest,actor,reason)
 VALUES($1,$2,$3,$4,$5,$6::uuid,$7,$8,$9,$10)`, r.Epoch, r.Repository, r.Kind, plan, r.OptionsDigest, connection, r.PreviousDigest, r.Digest, r.Actor, r.Reason)
	return err
}

func (f *homeFixture) insertPlan(plan, source, target, head, connection string) error {
	f.t.Helper()
	_, err := f.admin.Pool.Exec(`INSERT INTO repository_home_plans(plan_digest,source_home,target,head_digest,connection_id,state,actor,reason)
 VALUES($1,$2,$3,$4,$5::uuid,'active','gh:operator','r')`, plan, source, target, head, connection)
	return err
}

// The triggers hold the genesis evidence and the plan's anchors for the
// owner writing directly, each with its admitted twin.
func TestHomeTriggersHoldWithoutTheStore(t *testing.T) {
	f := newHomeFixture(t)
	older := f.connect(f.home)
	f.connect("home/elsewhere")
	genesis := func(connection string) HomeRevision {
		return HomeRevision{Epoch: 1, Repository: f.home, Kind: HomeGenesis, OptionsDigest: homeDigest("o"), ConnectionID: connection,
			PreviousDigest: homeGenesisDigest, Actor: "gh:operator", Reason: "direct genesis"}
	}
	for name, connection := range map[string]string{"G1 with records": "", "older record": older, "newest of another repository": f.newest()} {
		if err := f.insertRevision(genesis(connection)); err == nil {
			t.Fatal("the trigger admitted a genesis without its evidence:", name)
		}
	}
	served := f.connect(f.home)
	head := genesis(served)
	if err := f.insertRevision(head); err != nil {
		t.Fatal("twin: the trigger refused a genesis with its evidence", err)
	}
	head.Digest = homeRevisionDigest(head)
	target := "home/b-direct"
	f.connect(target)
	f.connect("home/x-later")
	if _, err := f.admin.DisconnectRepository(context.Background(), quiescenceConnection(target)); err != nil {
		t.Fatal(err)
	}
	var gone string
	if err := f.admin.Pool.QueryRow(`SELECT id::text FROM repository_connections WHERE state='disconnected' ORDER BY at DESC LIMIT 1`).Scan(&gone); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string][3]string{
		"another head":             {f.home, homeDigest("other head"), f.connect(target)},
		"another source":           {"home/not-head", head.Digest, f.newest()},
		"a disconnected row":       {f.home, head.Digest, gone},
		"another repository's row": {f.home, head.Digest, served},
	} {
		if err := f.insertPlan(homeDigest("plan", name), c[0], target, c[1], c[2]); err == nil {
			t.Fatal("the trigger admitted a plan:", name)
		}
	}
	plan := homeDigest("plan")
	if err := f.insertPlan(plan, f.home, target, head.Digest, f.newest()); err != nil {
		t.Fatal("twin: the trigger refused an anchored plan", err)
	}
	next := HomeRevision{Epoch: 2, Repository: target, Kind: HomeSetHome, PlanDigest: plan, OptionsDigest: homeDigest("o2"), ConnectionID: f.newest(),
		PreviousDigest: head.Digest, Actor: "gh:operator", Reason: "direct"}
	for name, mutate := range map[string]func(r *HomeRevision){
		"another plan":       func(r *HomeRevision) { r.PlanDigest = homeDigest("other plan") },
		"another repository": func(r *HomeRevision) { r.Repository = "home/c-other" },
		"another connection": func(r *HomeRevision) { r.ConnectionID = served },
		"a skipped epoch":    func(r *HomeRevision) { r.Epoch = 3 },
		"another previous":   func(r *HomeRevision) { r.PreviousDigest = homeDigest("other previous") },
	} {
		r := next
		mutate(&r)
		if err := f.insertRevision(r); err == nil {
			t.Fatal("the trigger admitted a set-home revision:", name)
		}
	}
	if err := f.insertRevision(next); err != nil {
		t.Fatal("twin: the trigger refused the plan's revision", err)
	}
}

// The genesis evidence needs the newest row connected: an unbound newest
// row naming the repository is refused by the store and by the trigger.
func TestHomeGenesisRefusesAnUnboundNewestRecord(t *testing.T) {
	f := newHomeFixture(t)
	f.connect(f.home)
	if _, err := f.admin.UnbindRepository(context.Background(), frozenConnection(f.home)); err != nil {
		t.Fatal(err)
	}
	unbound := f.newest()
	if _, err := f.admin.RecordHomeGenesis(context.Background(), f.genesisRequest(unbound)); !errors.Is(err, ErrHomeUnverified) || f.revisions() != 0 {
		t.Fatal("a genesis naming an unbound record was admitted", err)
	}
	if err := f.insertRevision(HomeRevision{Epoch: 1, Repository: f.home, Kind: HomeGenesis, OptionsDigest: homeDigest("o"), ConnectionID: unbound,
		PreviousDigest: homeGenesisDigest, Actor: "gh:operator", Reason: "direct genesis"}); err == nil {
		t.Fatal("the trigger admitted a genesis naming an unbound record")
	}
}

// Every link is verified, not only each row's digest: a revision rewritten
// with a self-consistent digest but another previous digest, or another
// epoch, refuses the read.
func TestHomeChainVerifiesEveryLink(t *testing.T) {
	for name, rewrite := range map[string]func(r *HomeRevision){
		"previous": func(r *HomeRevision) { r.PreviousDigest = homeDigest("forged previous") },
		"epoch":    func(r *HomeRevision) { r.Epoch = 3 },
	} {
		t.Run(name, func(t *testing.T) {
			f := newHomeFixture(t)
			ctx := context.Background()
			target, manifest := f.served()
			plan := homeDigest("plan", target)
			if _, err := f.admin.RegisterHomePlan(ctx, HomePlan{PlanDigest: plan, Target: target, Actor: "gh:operator"}); err != nil {
				t.Fatal(err)
			}
			revision, err := f.admin.SetRepositoryHome(ctx, f.setRequest(plan, manifest, target))
			if err != nil {
				t.Fatal(err)
			}
			forged := revision
			rewrite(&forged)
			forged.Digest = homeRevisionDigest(forged)
			f.t.Cleanup(func() { _, _ = f.admin.Pool.Exec(emptyRepositoryConnections) })
			for _, statement := range [][]any{{`ALTER TABLE repository_home_revisions DISABLE TRIGGER repository_home_revision_immutable`},
				{`UPDATE repository_home_revisions SET epoch=$1,previous_digest=$2,digest=$3 WHERE epoch=2`, forged.Epoch, forged.PreviousDigest, forged.Digest},
				{`ALTER TABLE repository_home_revisions ENABLE TRIGGER repository_home_revision_immutable`}} {
				if _, err := f.admin.Pool.Exec(statement[0].(string), statement[1:]...); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.admin.InspectRepositoryHome(ctx, ""); !errors.Is(err, ErrHome) {
				t.Fatal("a chain with a broken link was read", err)
			}
		})
	}
}

// Each trigger check of a set-home revision holds on its own: with the
// plan's head made stale (a restored database), a revision extending the
// real head is refused for not naming the plan's head, and one naming the
// plan's head is refused for not extending the real head. A second active
// plan written directly is refused by the one-active index alone.
func TestHomeTriggerChecksHoldIndependently(t *testing.T) {
	f := newHomeFixture(t)
	ctx := context.Background()
	target, _ := f.served()
	head := f.genesis(f.newestHomeConnection())
	plan := homeDigest("plan", target)
	if _, err := f.admin.RegisterHomePlan(ctx, HomePlan{PlanDigest: plan, Target: target, Actor: "gh:operator"}); err != nil {
		t.Fatal(err)
	}
	// One-active: an anchored second plan, as the owner writes it directly.
	if err := f.insertPlan(homeDigest("second plan"), f.home, target, head.Digest, f.newest()); err == nil {
		t.Fatal("a second active set-home plan was admitted")
	}
	stale := homeDigest("stale head")
	for _, statement := range [][]any{{`ALTER TABLE repository_home_plans DISABLE TRIGGER repository_home_plan_transition`},
		{`UPDATE repository_home_plans SET head_digest=$1 WHERE plan_digest=$2`, stale, plan},
		{`ALTER TABLE repository_home_plans ENABLE TRIGGER repository_home_plan_transition`}} {
		if _, err := f.admin.Pool.Exec(statement[0].(string), statement[1:]...); err != nil {
			t.Fatal(err)
		}
	}
	revision := HomeRevision{Epoch: 2, Repository: target, Kind: HomeSetHome, PlanDigest: plan, OptionsDigest: homeDigest("o"),
		ConnectionID: f.newest(), Actor: "gh:operator", Reason: "direct"}
	for name, previous := range map[string]string{"the real head, not the plan's": head.Digest, "the plan's head, not the real one": stale} {
		r := revision
		r.PreviousDigest = previous
		if err := f.insertRevision(r); err == nil {
			t.Fatal("the trigger admitted a revision naming", name)
		}
	}
	// Twin: with the plan's head restored, the same revision extends the chain.
	for _, statement := range [][]any{{`ALTER TABLE repository_home_plans DISABLE TRIGGER repository_home_plan_transition`},
		{`UPDATE repository_home_plans SET head_digest=$1 WHERE plan_digest=$2`, head.Digest, plan},
		{`ALTER TABLE repository_home_plans ENABLE TRIGGER repository_home_plan_transition`}} {
		if _, err := f.admin.Pool.Exec(statement[0].(string), statement[1:]...); err != nil {
			t.Fatal(err)
		}
	}
	revision.PreviousDigest = head.Digest
	if err := f.insertRevision(revision); err != nil {
		t.Fatal("twin: the anchored revision was refused", err)
	}
}
