package readiness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
)

const base = "0123456789abcdef0123456789abcdef01234567"

func manifest() project.Manifest {
	return project.Manifest{Repository: "example-org/project", Verification: &project.Verification{TimeoutSeconds: 600},
		Tekton: &project.Tekton{Modules: map[string]project.TektonModule{"rest-heroes": {Services: []string{"none"}}, "rest-villains": {Services: []string{"postgres"}}},
			Tools: []project.TektonTool{{Name: "build_test", Pipeline: project.TektonMavenBuildTest}}}}
}

func passed(module string, run int) RunResult {
	return RunResult{Module: module, Run: run, PipelineRun: fmt.Sprintf("maven-build-test-%s-%d", strings.ReplaceAll(module, "-", ""), run),
		Summary: tektontasks.MavenSummary{Module: module, Reports: 3, Tests: 12, FailingTests: []string{}, CompilerErrors: []string{}}}
}

func failing(module string, run int, tests ...string) RunResult {
	r := passed(module, run)
	r.Summary.MavenExitCode, r.Summary.Failures, r.Summary.FailingTests = 1, len(tests), tests
	return r
}

// Readiness applies only to a manifest whose catalog can check the base
// revision: a repository-tests verification, a maven-build-test tool and at
// least one module. The plan is sorted and bounded.
func TestPlanOfAppliesOnlyToCheckableManifests(t *testing.T) {
	plan, ok := PlanOf(manifest())
	if !ok || plan.Tool != "build_test" || !slices.Equal(plan.Modules, []string{"rest-heroes", "rest-villains"}) {
		t.Fatal(plan, ok)
	}
	for name, change := range map[string]func(*project.Manifest){
		"no verification": func(m *project.Manifest) { m.Verification = nil },
		"no tekton":       func(m *project.Manifest) { m.Tekton = nil },
		"no modules":      func(m *project.Manifest) { m.Tekton.Modules = nil },
		"npm tool only": func(m *project.Manifest) {
			m.Tekton.Tools = []project.TektonTool{{Name: "npm", Pipeline: project.TektonNpmLockUpdate}}
		},
	} {
		m := manifest()
		change(&m)
		if Applies(m) {
			t.Error("applies:", name)
		}
	}
	m := manifest()
	for i := 0; i < 9; i++ {
		m.Tekton.Modules[fmt.Sprintf("m%d", i)] = project.TektonModule{}
	}
	if plan, _ := PlanOf(m); len(plan.Modules) != MaxModules || plan.Modules[0] != "m0" {
		t.Fatal("unbounded plan", plan)
	}
}

// Each named result, from the two runs per module.
func TestDecideNamesEachResult(t *testing.T) {
	missing := failing("rest-heroes", 2)
	missing.Summary.MissingDependencies, missing.Summary.Reports = true, 0
	unrunnable := func(run int) RunResult {
		r := passed("rest-heroes", run)
		r.Summary.MavenExitCode, r.Summary.Reports, r.Summary.Tests = 1, 0, 0
		return r
	}
	// A verify-phase check fails after green test reports: Maven exits
	// non-zero with reports, no failing test and no compiler error.
	verifyFailed := func(run int) RunResult {
		r := passed("rest-heroes", run)
		r.Summary.MavenExitCode = 1
		return r
	}
	compile := failing("rest-heroes", 1)
	compile.Summary.CompilerErrors = []string{"src/main/java/A.java:3:1"}
	for _, tc := range []struct {
		name  string
		runs  []RunResult
		state string
		cause string
		flaky []string
	}{
		{"ready", []RunResult{passed("rest-heroes", 1), passed("rest-heroes", 2), passed("rest-villains", 1), passed("rest-villains", 2)}, store.ReadinessReady, "", nil},
		{"baseline red: the same tests fail twice", []RunResult{failing("rest-heroes", 1, "a.B.c"), failing("rest-heroes", 2, "a.B.c"), passed("rest-villains", 1), passed("rest-villains", 2)},
			store.ReadinessNotReady, store.CauseBaselineRed, nil},
		{"baseline red: the base does not compile", []RunResult{compile, func() RunResult { r := compile; r.Run = 2; return r }()}, store.ReadinessNotReady, store.CauseBaselineRed, nil},
		{"baseline red with a flaky test besides", []RunResult{failing("rest-heroes", 1, "a.B.c", "a.B.d"), failing("rest-heroes", 2, "a.B.c")},
			store.ReadinessNotReady, store.CauseBaselineRed, []string{"a.B.d"}},
		{"ready on each module's first run", []RunResult{passed("rest-heroes", 1), passed("rest-villains", 1)}, store.ReadinessReady, "", nil},
		{"flaky is ready with known-flaky tests: passes then fails", []RunResult{passed("rest-heroes", 1), failing("rest-heroes", 2, "x.Y.flaky")}, store.ReadinessReady, "", []string{"x.Y.flaky"}},
		{"flaky is ready with known-flaky tests: fails then passes", []RunResult{failing("rest-heroes", 1, "x.Y.flaky"), passed("rest-heroes", 2)}, store.ReadinessReady, "", []string{"x.Y.flaky"}},
		{"flaky failing tests that differ, both runs red: red", []RunResult{failing("rest-heroes", 1, "x.Y.a"), failing("rest-heroes", 2, "x.Y.b")}, store.ReadinessNotReady, store.CauseBaselineRed, []string{"x.Y.a", "x.Y.b"}},
		{"cache incomplete", []RunResult{passed("rest-heroes", 1), missing}, store.ReadinessNotReady, store.CauseCacheIncomplete, nil},
		{"verification unrunnable", []RunResult{unrunnable(1), unrunnable(2)}, store.ReadinessNotReady, store.CauseVerificationUnrunnable, nil},
		{"a build step fails in both runs without a failing test: red", []RunResult{verifyFailed(1), verifyFailed(2)}, store.ReadinessNotReady, store.CauseBaselineRed, nil},
		{"a build step fails once, a test fails once: red", []RunResult{verifyFailed(1), failing("rest-heroes", 2, "a.B.c")}, store.ReadinessNotReady, store.CauseBaselineRed, []string{"a.B.c"}},
		{"a build step fails once, then passes: ready", []RunResult{verifyFailed(1), passed("rest-heroes", 2)}, store.ReadinessReady, "", nil},
		{"unrunnable once, red once: red", []RunResult{unrunnable(1), failing("rest-heroes", 2, "a.B.c")}, store.ReadinessNotReady, store.CauseBaselineRed, []string{"a.B.c"}},
		{"cache incomplete wins over red", []RunResult{failing("rest-villains", 1, "a.B.c"), failing("rest-villains", 2, "a.B.c"), passed("rest-heroes", 1), missing},
			store.ReadinessNotReady, store.CauseCacheIncomplete, nil},
		{"infrastructure", []RunResult{passed("rest-heroes", 1), {Module: "rest-heroes", Run: 2, Infrastructure: true}}, store.ReadinessError, store.CauseInfrastructure, nil},
		{"timeout is infrastructure", []RunResult{passed("rest-heroes", 1), {Module: "rest-heroes", Run: 2, Infrastructure: true, TimedOut: true}}, store.ReadinessError, store.CauseInfrastructure, nil},
		{"a module failing its only run is infrastructure", []RunResult{failing("rest-heroes", 1, "a.B.c")}, store.ReadinessError, store.CauseInfrastructure, nil},
		{"a module with only a second run is infrastructure", []RunResult{passed("rest-heroes", 2)}, store.ReadinessError, store.CauseInfrastructure, nil},
		{"no run is infrastructure", nil, store.ReadinessError, store.CauseInfrastructure, nil},
	} {
		got := Decide(tc.runs)
		if got.Outcome.State != tc.state || got.Outcome.Cause != tc.cause || !slices.Equal(got.Outcome.FlakyTests, tc.flaky) && !(len(tc.flaky) == 0 && len(got.Outcome.FlakyTests) == 0) {
			t.Errorf("%s: %+v", tc.name, got.Outcome)
		}
		for _, r := range got.Outcome.Runs {
			if r.Pipeline != project.TektonMavenBuildTest || (r.Run != 1 && r.Run != 2) || r.State == "" {
				t.Errorf("%s: run %+v", tc.name, r)
			}
		}
	}
}

// Known-flaky names are kept only within the charset and the bound; others
// are counted as dropped, never stored.
// A red module with more failures than the journal keeps is still
// recorded red: the count is capped, never the verdict.
func TestDecideCapsTheFailingTestCount(t *testing.T) {
	huge := func(run int) RunResult {
		r := failing("rest-heroes", run, "a.B.c")
		r.Summary.Failures = store.MaxReadinessFailingTests + 1
		return r
	}
	got := Decide([]RunResult{huge(1), huge(2)})
	if got.Outcome.State != store.ReadinessNotReady || got.Outcome.Cause != store.CauseBaselineRed || got.Outcome.FailingTests != store.MaxReadinessFailingTests {
		t.Fatalf("%+v", got.Outcome)
	}
}

// A test missing from a failing test list that was cut (the catalog keeps the
// first tektontasks.MaxFailingTests names, or trims the summary) is not
// known-flaky: it may have failed in that run too. A complete list, or a
// passed run, still shows what differs.
func TestDecideNeverCallsATestFlakyFromACutList(t *testing.T) {
	names := func(from, to int) []string {
		var out []string
		for i := from; i <= to; i++ {
			out = append(out, fmt.Sprintf("p.T.case%02d", i))
		}
		return out
	}
	// Both runs fail case01..case10; the second also fails case00, so its
	// list (the first ten, sorted) drops case10.
	first, second := failing("rest-heroes", 1, names(1, 10)...), failing("rest-heroes", 2, names(0, 9)...)
	second.Summary.Failures = 11
	if got := Decide([]RunResult{first, second}); got.Outcome.Cause != store.CauseBaselineRed || len(got.Outcome.FlakyTests) != 0 {
		t.Fatalf("flaky from a cut list %+v", got.Outcome)
	}
	trimmed := failing("rest-heroes", 2, "a.B.c")
	trimmed.Summary.Truncated = true
	if got := Decide([]RunResult{failing("rest-heroes", 1, "a.B.c", "a.B.d"), trimmed}); len(got.Outcome.FlakyTests) != 0 {
		t.Fatalf("flaky from a trimmed summary %+v", got.Outcome)
	}
	// Complete lists and a passed run still name what differs.
	if got := Decide([]RunResult{failing("rest-heroes", 1, "a.B.c", "a.B.d"), failing("rest-heroes", 2, "a.B.c")}); !slices.Equal(got.Outcome.FlakyTests, []string{"a.B.d"}) {
		t.Fatalf("%+v", got.Outcome)
	}
	if got := Decide([]RunResult{failing("rest-heroes", 1, names(1, 10)...), passed("rest-heroes", 2)}); len(got.Outcome.FlakyTests) != 10 || got.Outcome.State != store.ReadinessReady {
		t.Fatalf("%+v", got.Outcome)
	}
}

func TestDecideBoundsKnownFlakyNames(t *testing.T) {
	var names []string
	for i := 0; i < 12; i++ {
		names = append(names, fmt.Sprintf("p.T.case%02d", i))
	}
	names = append(names, "p.T.with space", "p.T.<script>")
	got := Decide([]RunResult{passed("rest-heroes", 1), failing("rest-heroes", 2, names...)})
	if len(got.Outcome.FlakyTests) != store.MaxReadinessFlakyTests || got.Dropped != 4 || got.Outcome.State != store.ReadinessReady || got.Outcome.Cause != "" {
		t.Fatal(got)
	}
	for _, name := range got.Outcome.FlakyTests {
		if !store.ReadinessTestName.MatchString(name) {
			t.Fatal(name)
		}
	}
}

// The gate: ready dispatches, not-ready holds with its cause, a pending or
// running record holds as checking within its bounds, and an error, an
// unclaimed or an overdue record fails open with a warning.
func TestGateDecidesEachState(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	started := now.Add(-time.Minute)
	for _, tc := range []struct {
		name   string
		record store.Readiness
		want   Decision
	}{
		{"ready", store.Readiness{State: store.ReadinessReady}, Decision{Action: Dispatch}},
		{"not ready", store.Readiness{State: store.ReadinessNotReady, Cause: store.CauseBaselineRed, EffectiveResult: store.CauseBaselineRed}, Decision{Action: Hold, Cause: store.CauseBaselineRed}},
		{"pending fresh", store.Readiness{State: store.ReadinessPending, RequestedAt: now.Add(-time.Minute)}, Decision{Action: Hold, Cause: store.HoldCauseChecking}},
		{"pending unclaimed", store.Readiness{State: store.ReadinessPending, RequestedAt: now.Add(-ClaimHorizon - time.Second)}, Decision{Action: Warn, Warning: WarnUnclaimed}},
		{"pending behind another base's attempt", store.Readiness{State: store.ReadinessPending, RequestedAt: now.Add(-ClaimHorizon - time.Second), RepositoryRunning: true},
			Decision{Action: Hold, Cause: store.HoldCauseChecking}},
		{"pending for a retry", store.Readiness{State: store.ReadinessPending, Attempts: 1, StartedAt: &started, RequestedAt: now.Add(-time.Hour)}, Decision{Action: Hold, Cause: store.HoldCauseChecking}},
		{"running", store.Readiness{State: store.ReadinessRunning, Attempts: 1, StartedAt: &started, RequestedAt: now.Add(-time.Hour)}, Decision{Action: Hold, Cause: store.HoldCauseChecking}},
		{"running overdue", store.Readiness{State: store.ReadinessRunning, Attempts: 3, StartedAt: &started, RequestedAt: now.Add(-HoldMaxFor(manifest()) - time.Second)}, Decision{Action: Warn, Warning: WarnOverdue}},
		{"error fails open", store.Readiness{State: store.ReadinessError, Cause: store.CauseInfrastructure, EffectiveResult: store.CauseInfrastructure}, Decision{Action: Warn, Warning: WarnError}},
		{"error after a red result holds", store.Readiness{State: store.ReadinessError, Cause: store.CauseInfrastructure, EffectiveResult: store.CauseBaselineRed}, Decision{Action: Hold, Cause: store.CauseBaselineRed}},
	} {
		if got := Gate(tc.record, now, BoundsFor(manifest()), time.Time{}); got != tc.want {
			t.Errorf("%s: %+v", tc.name, got)
		}
	}
}

// A held issue moves to every new base revision, and each record's bounds
// restart with it; the issue's own continuous checking period is bounded
// too, so a base branch that moves faster than one attempt never holds an
// issue forever (it fails open as overdue). A definitive cause is not
// bounded by it: it holds until the record changes.
func TestGateBoundsAnIssueCheckingAcrossBaseRevisions(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	b := BoundsFor(manifest())
	holdMax := b.HoldMax
	fresh := store.Readiness{State: store.ReadinessPending, RequestedAt: now.Add(-time.Minute)}
	if got := Gate(fresh, now, b, now.Add(-holdMax+time.Minute)); got != (Decision{Action: Hold, Cause: store.HoldCauseChecking}) {
		t.Fatal("within the bound", got)
	}
	if got := Gate(fresh, now, b, now.Add(-holdMax-time.Second)); got != (Decision{Action: Warn, Warning: WarnOverdue}) {
		t.Fatal("past the bound", got)
	}
	superseded := store.Readiness{State: store.ReadinessSuperseded, RequestedAt: now.Add(-time.Minute)}
	if got := Gate(superseded, now, b, now.Add(-holdMax-time.Second)); got.Action != Warn {
		t.Fatal("superseded past the bound", got)
	}
	red := store.Readiness{State: store.ReadinessNotReady, Cause: store.CauseBaselineRed, EffectiveResult: store.CauseBaselineRed}
	if got := Gate(red, now, b, now.Add(-holdMax-time.Hour)); got != (Decision{Action: Hold, Cause: store.CauseBaselineRed}) {
		t.Fatal("definitive cause", got)
	}
}

// The attempt bound follows the plan (every module run twice in the worst
// case), and the hold bound covers every attempt with its backoff: a
// four-module repository at the largest run bound neither times out by
// construction nor fails open while its attempts are still within bounds.
func TestBoundsFollowThePlan(t *testing.T) {
	if AttemptBoundFor(4, MaxRunBound) < 4*Runs*MaxRunBound || AttemptBoundFor(1, MinRunBound) < Runs*MinRunBound {
		t.Fatal(AttemptBoundFor(4, MaxRunBound), AttemptBoundFor(1, MinRunBound))
	}
	m := manifest()
	m.Verification.TimeoutSeconds = 7200
	for i := 0; i < 2; i++ {
		m.Tekton.Modules[fmt.Sprintf("m%d", i)] = project.TektonModule{}
	}
	attempt := AttemptBoundFor(4, MaxRunBound)
	backoff := store.ReadinessBackoff(1) + store.ReadinessBackoff(2)
	if got := HoldMaxFor(m); got < store.ReadinessMaxAttempts*attempt+backoff {
		t.Fatal("hold bound below the attempts", got)
	}
	if HoldMaxFor(manifest()) >= HoldMaxFor(m) {
		t.Fatal("the hold bound does not follow the plan", HoldMaxFor(manifest()), HoldMaxFor(m))
	}
	m.Tekton = nil
	if HoldMaxFor(m) != 0 {
		t.Fatal("not applicable")
	}
}

// fakeJournal records the runner's journal calls.
type fakeJournal struct {
	mu       sync.Mutex
	claim    store.ReadinessClaim
	claimed  bool
	renewErr error
	renewals int
	finished []store.ReadinessOutcome
	recorded string
	// effective is the effective result FinishReadiness returns.
	effective string
	// yieldAfter yields at the n-th yield check (0: never).
	yieldAfter int
	yields     int
	// The record as the fill re-check reads it: when the attempt was
	// claimed, the current cache-incomplete result, deferrals and re-checks.
	claimedAt  time.Time
	incomplete *store.CacheIncompleteAttempt
	deferred   int
	rechecks   int
}

func (f *fakeJournal) DeferReadiness(ctx context.Context, claim store.ReadinessClaim, delay time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if delay != fillDeferral {
		return false, errors.New("unexpected deferral")
	}
	f.deferred++
	f.claimed = false
	return true, nil
}

func (f *fakeJournal) CacheIncompleteReadiness(ctx context.Context, repository string, window time.Duration) (store.CacheIncompleteAttempt, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.incomplete == nil || window != FillRecheckWindow {
		return store.CacheIncompleteAttempt{}, false, nil
	}
	return *f.incomplete, true, nil
}

// RecheckReadinessAfterFill models the store's guard: the attempt that
// recorded cache-incomplete was claimed before the fill completed.
func (f *fakeJournal) RecheckReadinessAfterFill(ctx context.Context, repository, base string, completed time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.incomplete == nil || f.incomplete.BaseRevision != base || !f.incomplete.StartedAt.Before(completed) {
		return false, nil
	}
	f.rechecks++
	f.incomplete = nil
	f.claimed = false
	return true, nil
}

func (f *fakeJournal) YieldReadiness(ctx context.Context, claim store.ReadinessClaim) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.yields++
	return f.yieldAfter > 0 && f.yields >= f.yieldAfter, nil
}

func (f *fakeJournal) ClaimReadiness(ctx context.Context, repository string, lease time.Duration) (store.ReadinessClaim, bool, error) {
	if f.claimed {
		return store.ReadinessClaim{}, false, nil
	}
	f.claimed = true
	f.claimedAt = time.Now()
	return f.claim, true, nil
}

func (f *fakeJournal) RenewReadiness(ctx context.Context, claim store.ReadinessClaim, lease time.Duration) (store.ReadinessClaim, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renewals++
	return claim, f.renewErr
}

func (f *fakeJournal) FinishReadiness(ctx context.Context, claim store.ReadinessClaim, o store.ReadinessOutcome) (string, string, error) {
	f.finished = append(f.finished, o)
	if o.State == store.ReadinessNotReady && o.Cause == store.CauseCacheIncomplete {
		f.incomplete = &store.CacheIncompleteAttempt{BaseRevision: claim.BaseRevision, StartedAt: f.claimedAt, FinishedAt: time.Now()}
	}
	if f.recorded != "" {
		return f.recorded, f.effective, nil
	}
	return o.State, f.effective, nil
}

// fakeCluster finishes every PipelineRun at once with the next scripted
// summary, and records what it was asked to create.
type fakeCluster struct {
	mu        sync.Mutex
	summaries []string
	objects   []map[string]any
	runs      map[string]string
	commit    string
	createErr error
}

func (c *fakeCluster) Create(ctx context.Context, object map[string]any) (string, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.createErr != nil {
		return "", "", c.createErr
	}
	c.objects = append(c.objects, object)
	name := fmt.Sprintf("maven-build-test-r%d", len(c.objects))
	if c.runs == nil {
		c.runs = map[string]string{}
	}
	c.runs[name] = c.summaries[0]
	c.summaries = c.summaries[1:]
	return name, "uid-" + name, nil
}

func (c *fakeCluster) Get(ctx context.Context, name string) (map[string]any, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	commit := c.commit
	if commit == "" {
		commit = base
	}
	return map[string]any{"metadata": map[string]any{"name": name, "uid": "uid-" + name},
		"status": map[string]any{"conditions": []any{map[string]any{"type": "Succeeded", "status": "True", "reason": "Succeeded"}},
			"results": []any{map[string]any{"name": "commit", "value": commit}, map[string]any{"name": "summary", "value": c.runs[name]}}}}, nil
}

func (c *fakeCluster) Cancel(context.Context, string) error { return nil }
func (c *fakeCluster) CreateConfigMap(context.Context, map[string]any) error {
	return errors.New("no candidate")
}
func (c *fakeCluster) OwnConfigMap(context.Context, string, string, string) error {
	return errors.New("no candidate")
}
func (c *fakeCluster) DeleteConfigMap(context.Context, string, string, string) error { return nil }
func (c *fakeCluster) ListCandidateConfigMaps(context.Context) ([]map[string]any, error) {
	return nil, nil
}

func summary(t *testing.T, s tektontasks.MavenSummary) string {
	t.Helper()
	if s.FailingTests == nil {
		s.FailingTests = []string{}
	}
	if s.CompilerErrors == nil {
		s.CompilerErrors = []string{}
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func runner(journal *fakeJournal, cluster Cluster) Runner {
	return Runner{Journal: journal, Repository: "example-org/project", Manifest: manifest(), RuntimeClass: "ai-sdlc-offline", Poll: time.Millisecond,
		Cluster: func() (Cluster, error) { return cluster, nil }, Authorized: func(context.Context) error { return nil }}
}

// An attempt runs maven-build-test once per module on the base revision,
// and a second time for a module whose first run did not pass, without a
// candidate, under the sandbox class, and records the named result with its
// runs and known-flaky tests: a flaky module is ready with a warning.
func TestRunnerRunsTheCatalogPerModuleAndRecordsTheResult(t *testing.T) {
	green := summary(t, tektontasks.MavenSummary{Module: "rest-heroes", Reports: 2, Tests: 8})
	flaky := summary(t, tektontasks.MavenSummary{Module: "rest-villains", MavenExitCode: 1, Reports: 2, Tests: 8, Failures: 1, FailingTests: []string{"io.quarkus.Villains.flaky"}})
	cluster := &fakeCluster{summaries: []string{green, flaky, green}}
	journal := &fakeJournal{claim: store.ReadinessClaim{Repository: "example-org/project", BaseRevision: base, Attempt: 1, Token: "t"}}
	report, ran, err := runner(journal, cluster).Step(context.Background())
	if err != nil || !ran || len(journal.finished) != 1 {
		t.Fatal(report, ran, err)
	}
	o := journal.finished[0]
	if o.State != store.ReadinessReady || o.Cause != "" || !slices.Equal(o.FlakyTests, []string{"io.quarkus.Villains.flaky"}) || len(o.Runs) != 3 || journal.renewals != 3 {
		t.Fatalf("%+v renewals %d", o, journal.renewals)
	}
	if len(cluster.objects) != 3 {
		t.Fatal("runs", len(cluster.objects))
	}
	for i, object := range cluster.objects {
		spec := object["spec"].(map[string]any)
		raw, _ := json.Marshal(spec)
		if strings.Contains(string(raw), `"candidate"`) || !strings.Contains(string(raw), base) || !strings.Contains(string(raw), "ai-sdlc-offline") {
			t.Fatalf("run %d is not a sandboxed baseline run: %s", i, raw)
		}
		modules := []string{"rest-heroes", "rest-villains", "rest-villains"}
		if !strings.Contains(string(raw), `"value":"`+modules[i]+`"`) {
			t.Fatalf("run %d module: %s", i, raw)
		}
	}
	line := report.Line()
	if line != "repository readiness example-org/project "+base+": ready attempt=1/3 failingTests=1 flakyTests=1 flaky=io.quarkus.Villains.flaky" {
		t.Fatal(line)
	}
	// Nothing is due any more: the next step claims nothing and runs nothing.
	if _, ran, err := runner(journal, cluster).Step(context.Background()); ran || err != nil {
		t.Fatal("second step", ran, err)
	}
}

// A run that cannot be created is an infrastructure error: the attempt stops
// at once and the journal records it for a retry (or error on the last
// attempt); a checkout of another revision is one too.
func TestRunnerRecordsInfrastructureErrorsForRetry(t *testing.T) {
	journal := &fakeJournal{claim: store.ReadinessClaim{Repository: "example-org/project", BaseRevision: base, Attempt: 1, Token: "t"}, recorded: store.ReadinessPending}
	cluster := &fakeCluster{createErr: errors.New("tekton unavailable")}
	report, ran, err := runner(journal, cluster).Step(context.Background())
	if err != nil || !ran || len(journal.finished) != 1 || journal.finished[0].State != store.ReadinessError || journal.finished[0].Cause != store.CauseInfrastructure {
		t.Fatal(report, ran, err, journal.finished)
	}
	if len(journal.finished[0].Runs) != 1 || journal.finished[0].Runs[0].State != "error" || report.Line() != "repository readiness example-org/project "+base+": retrying attempt=1/3 cause=infrastructure" {
		t.Fatal(journal.finished[0].Runs, report.Line())
	}
	green := summary(t, tektontasks.MavenSummary{Module: "rest-heroes", Reports: 2, Tests: 8})
	journal = &fakeJournal{claim: store.ReadinessClaim{Repository: "example-org/project", BaseRevision: base, Attempt: 3, Token: "t"}}
	cluster = &fakeCluster{summaries: []string{green, green, green, green}, commit: strings.Repeat("f", 40)}
	report, _, err = runner(journal, cluster).Step(context.Background())
	if err != nil || journal.finished[0].State != store.ReadinessError || report.Line() != "repository readiness example-org/project "+base+": error attempt=3/3 cause=infrastructure" {
		t.Fatal(report.Line(), err)
	}
	// An error that kept an earlier not-ready cause names it: issues stay
	// held under it (the doctor reads it).
	journal = &fakeJournal{claim: store.ReadinessClaim{Repository: "example-org/project", BaseRevision: base, Attempt: 3, Token: "t"}, effective: store.CauseBaselineRed}
	cluster = &fakeCluster{summaries: []string{green, green, green, green}, commit: strings.Repeat("f", 40)}
	report, _, err = runner(journal, cluster).Step(context.Background())
	if err != nil || report.Line() != "repository readiness example-org/project "+base+": error attempt=3/3 cause=infrastructure effective=baseline-red" {
		t.Fatal(report.Line(), err)
	}
}

// A lost lease or authority stops the attempt without recording a result:
// the lease lapses and a later attempt claims it again.
func TestRunnerStopsWithoutAResultWhenTheLeaseOrAuthorityIsLost(t *testing.T) {
	green := summary(t, tektontasks.MavenSummary{Module: "rest-heroes", Reports: 2, Tests: 8})
	journal := &fakeJournal{claim: store.ReadinessClaim{Repository: "example-org/project", BaseRevision: base, Attempt: 1, Token: "t"}, renewErr: store.ErrReadiness}
	cluster := &fakeCluster{summaries: []string{green, green, green, green}}
	if _, ran, err := runner(journal, cluster).Step(context.Background()); !ran || !errors.Is(err, ErrRunner) || len(journal.finished) != 0 || len(cluster.objects) != 0 {
		t.Fatal("lease", ran, err, journal.finished)
	}
	journal = &fakeJournal{claim: store.ReadinessClaim{Repository: "example-org/project", BaseRevision: base, Attempt: 1, Token: "t"}}
	r := runner(journal, cluster)
	calls := 0
	r.Authorized = func(context.Context) error {
		calls++
		if calls > 1 {
			return errors.New("frozen")
		}
		return nil
	}
	if _, ran, err := r.Step(context.Background()); !ran || !errors.Is(err, ErrRunner) || len(journal.finished) != 0 {
		t.Fatal("authority", ran, err)
	}
	// A manifest readiness does not apply to claims nothing.
	journal = &fakeJournal{claim: store.ReadinessClaim{Repository: "example-org/project", BaseRevision: base, Attempt: 1, Token: "t"}}
	r = runner(journal, cluster)
	r.Manifest.Tekton = nil
	if _, ran, err := r.Step(context.Background()); ran || err != nil || journal.claimed {
		t.Fatal("not applicable", ran, err)
	}
}

func TestRunBoundIsClamped(t *testing.T) {
	if RunBoundFor(0) != MinRunBound || RunBoundFor(600) != 20*time.Minute || RunBoundFor(7200) != MaxRunBound {
		t.Fatal(RunBoundFor(0), RunBoundFor(600), RunBoundFor(7200))
	}
}

// slowCluster finishes each PipelineRun only after delay, with a failing
// summary (the worst case: every module runs twice).
type slowCluster struct {
	fakeCluster
	delay   time.Duration
	created map[string]time.Time
}

func (c *slowCluster) Create(ctx context.Context, object map[string]any) (string, string, error) {
	name, uid, err := c.fakeCluster.Create(ctx, object)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.created == nil {
		c.created = map[string]time.Time{}
	}
	c.created[name] = time.Now()
	return name, uid, err
}

func (c *slowCluster) Get(ctx context.Context, name string) (map[string]any, error) {
	c.mu.Lock()
	started := c.created[name]
	c.mu.Unlock()
	if time.Since(started) < c.delay {
		return nil, errors.New("still running")
	}
	return c.fakeCluster.Get(ctx, name)
}

// A four-module repository whose every first run fails runs eight runs in
// sequence: the attempt is bounded by its plan, not by a fixed bound sized
// for fewer runs, so it completes and records the named result instead of
// timing out into an infrastructure error. The runs here are slower than a
// fixed bound of two and a half run bounds (the former 75 minutes against
// 30-minute runs) would allow.
func TestRunnerBoundsAnAttemptByItsPlan(t *testing.T) {
	m := manifest()
	m.Tekton.Modules["rest-fights"] = project.TektonModule{Services: []string{"none"}}
	m.Tekton.Modules["rest-narration"] = project.TektonModule{Services: []string{"none"}}
	red := summary(t, tektontasks.MavenSummary{Module: "m", MavenExitCode: 1, Reports: 2, Tests: 8, Failures: 1, FailingTests: []string{"a.B.c"}})
	cluster := &slowCluster{fakeCluster: fakeCluster{summaries: slices.Repeat([]string{red}, 8)}, delay: 80 * time.Millisecond}
	journal := &fakeJournal{claim: store.ReadinessClaim{Repository: "example-org/project", BaseRevision: base, Attempt: 1, Token: "t"}}
	r := runner(journal, cluster)
	r.Manifest = m
	r.runBound = 200 * time.Millisecond
	// The deadline the attempt's runs see is the plan's attempt bound (a
	// regression to a fixed bound fails here).
	var deadline time.Time
	var mu sync.Mutex
	r.Authorized = func(ctx context.Context) error {
		if d, ok := ctx.Deadline(); ok {
			mu.Lock()
			if deadline.IsZero() {
				deadline = d
			}
			mu.Unlock()
		}
		return nil
	}
	started := time.Now()
	report, ran, err := r.Step(context.Background())
	if err != nil || !ran || len(journal.finished) != 1 {
		t.Fatal(report, ran, err)
	}
	want := started.Add(AttemptBoundFor(4, r.runBound))
	if deadline.IsZero() || deadline.Before(want.Add(-time.Second)) || deadline.After(want.Add(time.Second)) {
		t.Fatalf("attempt deadline %v, want %v (AttemptBoundFor the four-module plan)", deadline.Sub(started), want.Sub(started))
	}
	if elapsed := time.Since(started); elapsed < 5*r.runBound/2 {
		t.Fatalf("the runs were not slower than the former fixed share: %v", elapsed)
	}
	o := journal.finished[0]
	if o.State != store.ReadinessNotReady || o.Cause != store.CauseBaselineRed || len(o.Runs) != 8 || len(cluster.objects) != 8 {
		t.Fatalf("%+v runs %d", o, len(cluster.objects))
	}
	for _, run := range o.Runs {
		if run.State != "failed" {
			t.Fatalf("run %+v", run)
		}
	}
}

// Once a newer base revision is requested, the running attempt yields
// before its next run: nothing is recorded as its result, no further run is
// created, and the worker's line is not a result the doctor reads.
func TestRunnerYieldsToANewerBaseRevision(t *testing.T) {
	red := summary(t, tektontasks.MavenSummary{Module: "rest-heroes", MavenExitCode: 1, Reports: 2, Tests: 8, Failures: 1, FailingTests: []string{"a.B.c"}})
	cluster := &fakeCluster{summaries: []string{red, red, red, red}}
	journal := &fakeJournal{claim: store.ReadinessClaim{Repository: "example-org/project", BaseRevision: base, Attempt: 1, Token: "t"}, yieldAfter: 2}
	report, ran, err := runner(journal, cluster).Step(context.Background())
	if err != nil || !ran || len(journal.finished) != 0 || len(cluster.objects) != 1 || report.Recorded != store.ReadinessSuperseded {
		t.Fatal(report, ran, err, len(cluster.objects))
	}
	if line := report.Line(); strings.Contains(line, "attempt=") || !strings.Contains(line, "superseded") {
		t.Fatal(line)
	}
}

// While the current base revision has no effective result and was first
// requested within one attempt bound, a ready result of the most recent
// earlier record with an effective result, still ready and recorded within
// the hold bound, is inherited (dispatch with a note); a not-ready or
// infrastructure one never is, nor after either bound. A revision
// with an effective result decides by itself: a not-ready one holds in every
// state.
func TestGateInheritsOnlyARecentReadyResult(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	b := BoundsFor(manifest())
	if b.Inherit != AttemptBoundFor(2, RunBoundFor(600)) || b.Inherit >= b.HoldMax {
		t.Fatal("inherit bound", b)
	}
	readyAt := now.Add(-b.Inherit)
	previous := func(result string) *store.PreviousReadiness {
		return &store.PreviousReadiness{BaseRevision: base, EffectiveResult: result, ReadyAt: &readyAt}
	}
	longAgo := now.Add(-b.HoldMax - time.Second)
	edge := now.Add(-b.HoldMax)
	head := func(state string, first time.Duration, effective string, p *store.PreviousReadiness) store.Readiness {
		return store.Readiness{State: state, RequestedAt: now, FirstRequestedAt: now.Add(-first), EffectiveResult: effective, Previous: p}
	}
	checking := Decision{Action: Hold, Cause: store.HoldCauseChecking}
	inherited := Decision{Action: Dispatch, Note: NoteInherited, Inherited: base}
	red := head(store.ReadinessNotReady, time.Minute, store.CauseBaselineRed, previous(store.ReadinessReady))
	red.Cause = store.CauseBaselineRed
	failed := head(store.ReadinessError, time.Minute, store.CauseInfrastructure, previous(store.ReadinessReady))
	failed.Cause = store.CauseInfrastructure
	failedAfterRed := head(store.ReadinessError, time.Minute, store.CauseBaselineRed, previous(store.ReadinessReady))
	failedAfterRed.Cause = store.CauseInfrastructure
	for _, tc := range []struct {
		name   string
		record store.Readiness
		want   Decision
	}{
		{"pending inherits", head(store.ReadinessPending, time.Minute, "", previous(store.ReadinessReady)), inherited},
		{"running inherits at the end of the window", head(store.ReadinessRunning, b.Inherit, "", previous(store.ReadinessReady)), inherited},
		{"past the window from the head's first request", head(store.ReadinessPending, b.Inherit+time.Second, "", previous(store.ReadinessReady)), checking},
		{"previous ready longer ago than one attempt, within the hold bound", head(store.ReadinessPending, time.Minute, "",
			&store.PreviousReadiness{BaseRevision: base, EffectiveResult: store.ReadinessReady, ReadyAt: &edge}), inherited},
		{"previous ready past the hold bound: the chain expired", head(store.ReadinessPending, time.Minute, "",
			&store.PreviousReadiness{BaseRevision: base, EffectiveResult: store.ReadinessReady, ReadyAt: &longAgo}), checking},
		{"previous ready without a recorded time (re-checked or superseded)", head(store.ReadinessPending, time.Minute, "",
			&store.PreviousReadiness{BaseRevision: base, EffectiveResult: store.ReadinessReady}), checking},
		{"previous not ready", head(store.ReadinessPending, time.Minute, "", previous(store.CauseBaselineRed)), checking},
		{"previous error", head(store.ReadinessPending, time.Minute, "", previous(store.CauseInfrastructure)), checking},
		{"no previous", head(store.ReadinessPending, time.Minute, "", nil), checking},
		{"re-checked after cache-incomplete holds under it", head(store.ReadinessPending, time.Minute, store.CauseCacheIncomplete, previous(store.ReadinessReady)),
			Decision{Action: Hold, Cause: store.CauseCacheIncomplete}},
		{"re-checked after red holds under it while running", head(store.ReadinessRunning, time.Minute, store.CauseBaselineRed, previous(store.ReadinessReady)),
			Decision{Action: Hold, Cause: store.CauseBaselineRed}},
		{"re-checked after ready never inherits", head(store.ReadinessPending, time.Minute, store.ReadinessReady, previous(store.ReadinessReady)), checking},
		{"re-checked after error never inherits", head(store.ReadinessPending, time.Minute, store.CauseInfrastructure, previous(store.ReadinessReady)), checking},
		{"current not ready decides", red, Decision{Action: Hold, Cause: store.CauseBaselineRed}},
		{"current error decides", failed, Decision{Action: Warn, Warning: WarnError}},
		{"error after a re-check of a red base holds", failedAfterRed, Decision{Action: Hold, Cause: store.CauseBaselineRed}},
	} {
		if got := Gate(tc.record, now, b, time.Time{}); got != tc.want {
			t.Errorf("%s: %+v", tc.name, got)
		}
	}
}

func (*fakeCluster) FillRuns(context.Context, string, string) ([]tektontasks.FillRun, error) {
	return nil, nil
}

// fillCluster scripts the fill of the base revision: fill returns the runs
// of the n-th observation (from 1), relative to the bubble's clock.
type fillCluster struct {
	*fakeCluster
	checks   int
	fill     func(n int, now time.Time) ([]tektontasks.FillRun, error)
	firstRun time.Time
}

func (c *fillCluster) FillRuns(ctx context.Context, repo, revision string) ([]tektontasks.FillRun, error) {
	c.mu.Lock()
	c.checks++
	n := c.checks
	c.mu.Unlock()
	if repo != "example-org/project" || revision != base {
		return nil, errors.New("unexpected fill query")
	}
	return c.fill(n, time.Now())
}

func (c *fillCluster) Create(ctx context.Context, obj map[string]any) (string, string, error) {
	if c.firstRun.IsZero() {
		c.firstRun = time.Now()
	}
	return c.fakeCluster.Create(ctx, obj)
}

// The fill chain of manifest() as the warm installer runs it.
func headRun(state string, created, completed time.Time) tektontasks.FillRun {
	return tektontasks.FillRun{Name: "deps-cache-x", Head: true, State: state, Created: created, Completed: completed}
}

func moduleRun(module, state string, created, completed time.Time) tektontasks.FillRun {
	return tektontasks.FillRun{Name: "maven-dependencies-" + module, Pipeline: "ai-sdlc-maven-dependencies", Target: module, State: state, Created: created, Completed: completed}
}

// Fill chain identities the warm installer stamps on one fill's runs.
const (
	chainA = "aaaaaaaaaaaaaaaa"
	chainB = "bbbbbbbbbbbbbbbb"
)

func chained(chain string, runs ...tektontasks.FillRun) []tektontasks.FillRun {
	out := make([]tektontasks.FillRun, 0, len(runs))
	for _, run := range runs {
		if !run.Head {
			run.Chain = chain
		}
		out = append(out, run)
	}
	return out
}

// filledRuns is one complete fill of chain A completed at completed.
func filledRuns(completed time.Time) []tektontasks.FillRun {
	return chained(chainA, headRun(tektontasks.FillSucceeded, completed.Add(-20*time.Minute), completed.Add(-10*time.Minute)),
		moduleRun("rest-heroes", tektontasks.FillSucceeded, completed.Add(-10*time.Minute), completed.Add(-5*time.Minute)),
		moduleRun("rest-villains", tektontasks.FillSucceeded, completed.Add(-5*time.Minute), completed))
}

// The fill state reads the fill's own record of the revision: the expected
// module runs (the -browser variant too for a browser module) and the
// chain's head, finished runs included.
func TestFillStateReadsTheExpectedRunsOfTheRevision(t *testing.T) {
	now := time.Date(2026, 12, 19, 16, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	targets := fillTargets(manifest())
	browser := manifest()
	browser.Tekton.Modules["rest-heroes"] = project.TektonModule{Services: []string{"none"}, Browser: true}
	if len(targets) != 2 || len(fillTargets(browser)) != 3 {
		t.Fatal(targets, fillTargets(browser))
	}
	for _, tc := range []struct {
		name    string
		targets []fillTarget
		runs    []tektontasks.FillRun
		want    fillState
	}{
		{"not yet created", targets, nil, fillState{State: fillNone}},
		{"head running", targets, []tektontasks.FillRun{headRun(tektontasks.FillPending, ago(time.Minute), time.Time{})}, fillState{State: fillActive}},
		{"head done, module runs not created yet", targets, []tektontasks.FillRun{headRun(tektontasks.FillSucceeded, ago(6*time.Minute), ago(time.Minute))}, fillState{State: fillActive}},
		{"head done long ago, no module run followed", targets, []tektontasks.FillRun{headRun(tektontasks.FillSucceeded, ago(time.Hour), ago(50*time.Minute))}, fillState{State: fillEnded}},
		{"between module runs", targets, []tektontasks.FillRun{moduleRun("rest-heroes", tektontasks.FillSucceeded, ago(5*time.Minute), ago(time.Minute))}, fillState{State: fillActive}},
		{"module running", targets, []tektontasks.FillRun{moduleRun("rest-heroes", tektontasks.FillSucceeded, ago(5*time.Minute), ago(3*time.Minute)),
			moduleRun("rest-villains", tektontasks.FillPending, ago(3*time.Minute), time.Time{})}, fillState{State: fillActive}},
		{"filled", targets, filledRuns(ago(30 * time.Minute)), fillState{State: fillFilled, Completed: ago(30 * time.Minute)}},
		{"filled, a browser variant missing", fillTargets(browser), filledRuns(ago(30 * time.Minute)), fillState{State: fillEnded}},
		{"module failed", targets, []tektontasks.FillRun{moduleRun("rest-heroes", tektontasks.FillSucceeded, ago(time.Hour), ago(55*time.Minute)),
			moduleRun("rest-villains", tektontasks.FillFailed, ago(55*time.Minute), ago(50*time.Minute))}, fillState{State: fillEnded}},
		{"a failed run then a successful rerun", targets, append(filledRuns(ago(10*time.Minute)), moduleRun("rest-villains", tektontasks.FillFailed, ago(time.Hour), ago(50*time.Minute))),
			fillState{State: fillFilled, Completed: ago(10 * time.Minute)}},
		{"a stale success with the next fill's first run", targets, []tektontasks.FillRun{
			moduleRun("rest-villains", tektontasks.FillSucceeded, ago(time.Hour), ago(55*time.Minute)),
			moduleRun("rest-heroes", tektontasks.FillSucceeded, ago(5*time.Minute), ago(10*time.Second))}, fillState{State: fillActive}},
		{"a stale success, the next fill's first run long done", targets, []tektontasks.FillRun{
			moduleRun("rest-villains", tektontasks.FillSucceeded, ago(time.Hour), ago(55*time.Minute)),
			moduleRun("rest-heroes", tektontasks.FillSucceeded, ago(15*time.Minute), ago(10*time.Minute))}, fillState{State: fillEnded}},
		{"a newer failure wins over an older success", targets, append(filledRuns(ago(time.Hour)),
			moduleRun("rest-villains", tektontasks.FillFailed, ago(20*time.Minute), ago(15*time.Minute))), fillState{State: fillEnded}},
		{"module runs before the newest head belong to an earlier chain", targets, append(filledRuns(ago(time.Hour)),
			headRun(tektontasks.FillSucceeded, ago(30*time.Minute), ago(25*time.Minute))), fillState{State: fillEnded}},
		{"a success without a completion time is ambiguous", targets, chained(chainA,
			moduleRun("rest-heroes", tektontasks.FillSucceeded, ago(time.Hour), ago(55*time.Minute)),
			moduleRun("rest-villains", tektontasks.FillSucceeded, ago(55*time.Minute), time.Time{})), fillState{State: fillEnded}},
		// Round-2 audit probe: the previous fill's last module and the next
		// fill's first module within a few minutes, the claim recreated in
		// between and no new head. Never filled: awaiting rest-villains.
		{"the previous fill's last module then the next fill's first (no identity)", targets, append(filledRuns(ago(310*time.Second)),
			moduleRun("rest-heroes", tektontasks.FillSucceeded, ago(250*time.Second), ago(10*time.Second))), fillState{State: fillActive}},
		{"the previous fill's last module then the next fill's first (next chain)", targets, append(filledRuns(ago(310*time.Second)),
			chained(chainB, moduleRun("rest-heroes", tektontasks.FillSucceeded, ago(250*time.Second), ago(10*time.Second)))...), fillState{State: fillActive}},
		{"the same, once the link gap passed", targets, append(filledRuns(ago(10*time.Minute)),
			chained(chainB, moduleRun("rest-heroes", tektontasks.FillSucceeded, ago(9*time.Minute), ago(5*time.Minute)))...), fillState{State: fillEnded}},
		{"a complete fill without an identity is never filled", targets, []tektontasks.FillRun{
			moduleRun("rest-heroes", tektontasks.FillSucceeded, ago(time.Hour), ago(55*time.Minute)),
			moduleRun("rest-villains", tektontasks.FillSucceeded, ago(55*time.Minute), ago(50*time.Minute))}, fillState{State: fillEnded}},
		{"a fill created out of the installer's target order", targets, chained(chainA,
			moduleRun("rest-villains", tektontasks.FillSucceeded, ago(time.Hour), ago(55*time.Minute)),
			moduleRun("rest-heroes", tektontasks.FillSucceeded, ago(55*time.Minute), ago(50*time.Minute))), fillState{State: fillEnded}},
		{"two fills mixed", targets, append(chained(chainA, moduleRun("rest-heroes", tektontasks.FillSucceeded, ago(time.Hour), ago(55*time.Minute))),
			chained(chainB, moduleRun("rest-villains", tektontasks.FillSucceeded, ago(55*time.Minute), ago(50*time.Minute)))...), fillState{State: fillEnded}},
		{"a rerun of the same fill", targets, append(filledRuns(ago(time.Hour)),
			chained(chainA, moduleRun("rest-villains", tektontasks.FillSucceeded, ago(30*time.Minute), ago(25*time.Minute)))...),
			fillState{State: fillFilled, Completed: ago(25 * time.Minute)}},
		{"a stuck run never holds", targets, []tektontasks.FillRun{headRun(tektontasks.FillPending, ago(maxFillAge), time.Time{})}, fillState{State: fillEnded}},
		{"a rerun of a filled revision", targets, append(filledRuns(ago(time.Hour)), headRun(tektontasks.FillPending, ago(time.Minute), time.Time{})), fillState{State: fillActive}},
	} {
		if got := fillStateOf(tc.runs, tc.targets, now); got != tc.want {
			t.Errorf("%s: %+v", tc.name, got)
		}
	}
}

func missingRunner(t *testing.T, c *fillCluster, j *fakeJournal) Runner {
	t.Helper()
	r := runner(j, c)
	r.Poll = 10 * time.Second
	return r
}

// While the fill of the base revision runs, also before its module runs are
// created (only the deps-cache head exists, or it just finished), the
// attempt waits within the attempt margin; a fill still in progress then
// defers the attempt (not counted, nothing recorded) instead of recording
// cache-incomplete. A fill that finishes within the wait lets the runs
// proceed.
func TestRunnerNeverRecordsCacheIncompleteWhileTheFillRuns(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fill     func(n int, now time.Time) ([]tektontasks.FillRun, error)
		wait     time.Duration
		deferred bool
	}{
		{"head running for the whole wait", func(n int, now time.Time) ([]tektontasks.FillRun, error) {
			return []tektontasks.FillRun{headRun(tektontasks.FillPending, now.Add(-time.Minute), time.Time{})}, nil
		}, 0, true},
		{"head done, module runs not created yet", func(n int, now time.Time) ([]tektontasks.FillRun, error) {
			if n == 1 {
				return []tektontasks.FillRun{headRun(tektontasks.FillSucceeded, now.Add(-5*time.Minute), now.Add(-10*time.Second))}, nil
			}
			return []tektontasks.FillRun{headRun(tektontasks.FillSucceeded, now.Add(-6*time.Minute), now.Add(-time.Minute)),
				moduleRun("rest-heroes", tektontasks.FillPending, now.Add(-30*time.Second), time.Time{})}, nil
		}, 0, true},
		{"fill finishes within the wait", func(n int, now time.Time) ([]tektontasks.FillRun, error) {
			if n <= 2 {
				return []tektontasks.FillRun{moduleRun("rest-villains", tektontasks.FillPending, now.Add(-time.Minute), time.Time{})}, nil
			}
			return filledRuns(now.Add(-time.Second)), nil
		}, 20 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				missing := summary(t, tektontasks.MavenSummary{Module: "rest-heroes", MavenExitCode: 1, MissingDependencies: true})
				c := &fillCluster{fakeCluster: &fakeCluster{summaries: slices.Repeat([]string{missing}, 4)}, fill: tc.fill}
				j := &fakeJournal{claim: store.ReadinessClaim{Repository: "example-org/project", BaseRevision: base, Attempt: 1, Token: "t"}}
				start := time.Now()
				report, ran, err := missingRunner(t, c, j).Step(context.Background())
				if err != nil || !ran {
					t.Fatal(report, ran, err)
				}
				if tc.deferred {
					if j.deferred != 1 || len(j.finished) != 0 || len(c.objects) != 0 || report.Recorded != Deferred || time.Since(start) != attemptMargin-time.Minute {
						t.Fatal(j.deferred, j.finished, len(c.objects), report, time.Since(start))
					}
					if line := report.Line(); strings.Contains(line, "attempt=") || !strings.Contains(line, "deferred") {
						t.Fatal(line)
					}
					return
				}
				if j.deferred != 0 || c.firstRun.Sub(start) != tc.wait || len(j.finished) != 1 || report.Cause != store.CauseCacheIncomplete {
					t.Fatal(j.deferred, c.firstRun.Sub(start), j.finished, report)
				}
			})
		})
	}
}

// A fill that starts while the runs read the cache defers the attempt
// rather than recording cache-incomplete.
func TestRunnerDefersWhenTheFillStartsDuringTheRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		missing := summary(t, tektontasks.MavenSummary{Module: "rest-heroes", MavenExitCode: 1, MissingDependencies: true})
		c := &fillCluster{fakeCluster: &fakeCluster{summaries: slices.Repeat([]string{missing}, 4)}}
		c.fill = func(n int, now time.Time) ([]tektontasks.FillRun, error) {
			c.mu.Lock()
			created := len(c.objects)
			c.mu.Unlock()
			if created == 0 {
				return nil, nil
			}
			return []tektontasks.FillRun{headRun(tektontasks.FillPending, now, time.Time{})}, nil
		}
		j := &fakeJournal{claim: store.ReadinessClaim{Repository: "example-org/project", BaseRevision: base, Attempt: 1, Token: "t"}}
		report, ran, err := missingRunner(t, c, j).Step(context.Background())
		if err != nil || !ran || j.deferred != 1 || len(j.finished) != 0 || len(c.objects) != 4 || report.Recorded != Deferred {
			t.Fatal(report, ran, err, j.deferred, j.finished, len(c.objects))
		}
	})
}

// With no fill of the base revision created yet, nothing is waited for (a
// repository without an install-time fill is never blocked) and the
// attempt records cache-incomplete. Once the fill is created nothing is
// re-checked while it runs; once it completes, the result is re-checked
// automatically, exactly once for that completion: the re-check's own
// attempt started after the completion, so later idle steps re-check
// nothing even when the re-check found the cache incomplete again. A later
// completion of the revision's fill re-checks once more.
func TestRunnerRechecksOnceAfterTheFillCompletes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		missing := summary(t, tektontasks.MavenSummary{Module: "rest-heroes", MavenExitCode: 1, MissingDependencies: true})
		var phase string
		var completed, t0 time.Time
		c := &fillCluster{fakeCluster: &fakeCluster{summaries: slices.Repeat([]string{missing}, 12)}}
		c.fill = func(n int, now time.Time) ([]tektontasks.FillRun, error) {
			// The claim was recreated after a fill of the same revision: an
			// earlier claim's rest-villains success must never combine with
			// the new fill's runs, and a newer failure wins over it.
			stale := moduleRun("rest-villains", tektontasks.FillSucceeded, t0.Add(-35*time.Minute), t0.Add(-30*time.Minute))
			heroes := moduleRun("rest-heroes", tektontasks.FillSucceeded, t0.Add(4*time.Minute), t0.Add(9*time.Minute))
			switch phase {
			case "stale-gap":
				return []tektontasks.FillRun{stale, heroes}, nil
			case "stale-failed":
				return []tektontasks.FillRun{stale, heroes, moduleRun("rest-villains", tektontasks.FillFailed, t0.Add(10*time.Minute), t0.Add(14*time.Minute))}, nil
			case "running":
				return []tektontasks.FillRun{headRun(tektontasks.FillPending, now.Add(-time.Minute), time.Time{})}, nil
			case "filled":
				return filledRuns(completed), nil
			}
			return nil, nil
		}
		j := &fakeJournal{claim: store.ReadinessClaim{Repository: "example-org/project", BaseRevision: base, Attempt: 1, Token: "t"}}
		r := missingRunner(t, c, j)
		step := func() Report {
			t.Helper()
			report, _, err := r.Step(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			return report
		}
		start := time.Now()
		if report := step(); report.Cause != store.CauseCacheIncomplete || c.firstRun != start || j.incomplete == nil {
			t.Fatal("not yet created", report, c.firstRun.Sub(start))
		}
		t0 = start
		time.Sleep(9*time.Minute + 10*time.Second)
		phase = "stale-gap"
		if report := step(); report.Recorded != "" || j.rechecks != 0 {
			t.Fatal("a stale success combined with the new fill's first run", report)
		}
		time.Sleep(10 * time.Minute)
		phase = "stale-failed"
		if report := step(); report.Recorded != "" || j.rechecks != 0 {
			t.Fatal("re-checked after a failed fill", report)
		}
		time.Sleep(time.Minute)
		phase = "running"
		for range 3 {
			if report := step(); report.Recorded != "" || j.rechecks != 0 {
				t.Fatal("re-checked while the fill runs", report)
			}
			time.Sleep(30 * time.Second)
		}
		phase, completed = "filled", time.Now()
		time.Sleep(30 * time.Second)
		report := step()
		if report.Recorded != Rechecked || j.rechecks != 1 || report.BaseRevision != base {
			t.Fatal("no re-check after the fill completed", report, j.rechecks)
		}
		if line := report.Line(); strings.Contains(line, "attempt=") || !strings.Contains(line, "re-checking") {
			t.Fatal(line)
		}
		// The re-check runs (the fill is filled: no wait) and finds the
		// cache incomplete again.
		if report := step(); report.Cause != store.CauseCacheIncomplete || len(j.finished) != 2 || j.deferred != 0 {
			t.Fatal("re-check attempt", report, len(j.finished))
		}
		for range 5 {
			time.Sleep(30 * time.Second)
			if report := step(); report.Recorded != "" || j.rechecks != 1 {
				t.Fatal("re-checked twice for one fill completion", report, j.rechecks)
			}
		}
		completed = time.Now()
		time.Sleep(30 * time.Second)
		if report := step(); report.Recorded != Rechecked || j.rechecks != 2 {
			t.Fatal("a later fill completion re-checks once more", report, j.rechecks)
		}
	})
}

// A fill that ended without filling every module (a failed run) neither
// holds the attempt nor re-checks the cache-incomplete result: no loop.
func TestRunnerNeverLoopsOnAFailedFill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		missing := summary(t, tektontasks.MavenSummary{Module: "rest-heroes", MavenExitCode: 1, MissingDependencies: true})
		c := &fillCluster{fakeCluster: &fakeCluster{summaries: slices.Repeat([]string{missing}, 4)}}
		c.fill = func(n int, now time.Time) ([]tektontasks.FillRun, error) {
			return []tektontasks.FillRun{headRun(tektontasks.FillSucceeded, now.Add(-time.Hour), now.Add(-50*time.Minute)),
				moduleRun("rest-heroes", tektontasks.FillSucceeded, now.Add(-50*time.Minute), now.Add(-45*time.Minute)),
				moduleRun("rest-villains", tektontasks.FillFailed, now.Add(-45*time.Minute), now.Add(-40*time.Minute))}, nil
		}
		j := &fakeJournal{claim: store.ReadinessClaim{Repository: "example-org/project", BaseRevision: base, Attempt: 1, Token: "t"}}
		r := missingRunner(t, c, j)
		start := time.Now()
		report, ran, err := r.Step(context.Background())
		if err != nil || !ran || c.firstRun != start || report.Cause != store.CauseCacheIncomplete || j.deferred != 0 {
			t.Fatal(report, ran, err, c.firstRun.Sub(start))
		}
		for range 10 {
			time.Sleep(30 * time.Second)
			if report, ran, err := r.Step(context.Background()); ran || err != nil || j.rechecks != 0 || len(j.finished) != 1 {
				t.Fatal("re-checked after a failed fill", report, ran, err)
			}
		}
	})
}

// The fill observation is best effort (#1492): a list failure ends the wait
// and the runs proceed as without it, and it never re-checks nor stops an
// idle step.
func TestRunnerTreatsFillListFailuresAsBestEffort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		missing := summary(t, tektontasks.MavenSummary{Module: "rest-heroes", MavenExitCode: 1, MissingDependencies: true})
		c := &fillCluster{fakeCluster: &fakeCluster{summaries: slices.Repeat([]string{missing}, 4)}}
		c.fill = func(n int, now time.Time) ([]tektontasks.FillRun, error) {
			return nil, errors.New("list failed")
		}
		j := &fakeJournal{claim: store.ReadinessClaim{Repository: "example-org/project", BaseRevision: base, Attempt: 1, Token: "t"}}
		r := missingRunner(t, c, j)
		start := time.Now()
		report, ran, err := r.Step(context.Background())
		if err != nil || !ran || c.firstRun != start || len(j.finished) != 1 || report.Cause != store.CauseCacheIncomplete || j.deferred != 0 {
			t.Fatal(report, ran, err)
		}
		if report, ran, err := r.Step(context.Background()); ran || err != nil || j.rechecks != 0 {
			t.Fatal(report, ran, err)
		}
	})
}

func TestRunnerStopsDuringFillWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &fillCluster{fakeCluster: &fakeCluster{}, fill: func(n int, now time.Time) ([]tektontasks.FillRun, error) {
			return []tektontasks.FillRun{headRun(tektontasks.FillPending, now, time.Time{})}, nil
		}}
		j := &fakeJournal{claim: store.ReadinessClaim{Repository: "example-org/project", BaseRevision: base, Attempt: 1}}
		r := missingRunner(t, c, j)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, ran, err := r.Step(ctx)
		if !ran || !errors.Is(err, ErrRunner) || c.checks != 1 || len(c.objects) != 0 || len(j.finished) != 0 || j.deferred != 0 {
			t.Fatal(ran, err, c.checks, len(c.objects), len(j.finished), j.deferred)
		}
	})
}

// Round-2 audit: the re-check is decided on the fill's identity, never on
// timing. After a cache-incomplete result, the previous fill (chain A, its
// last module done just before the attempt) followed within minutes by the
// next fill's first module (chain B, the claim recreated, no new head) is
// not filled; a chain B whose runs were created out of the installer's
// target order is not filled either. Only chain B complete, in order,
// re-checks, once.
func TestRunnerRechecksOnlyOneFillChainInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		missing := summary(t, tektontasks.MavenSummary{Module: "rest-heroes", MavenExitCode: 1, MissingDependencies: true})
		var runs []tektontasks.FillRun
		c := &fillCluster{fakeCluster: &fakeCluster{summaries: slices.Repeat([]string{missing}, 8)}}
		c.fill = func(n int, now time.Time) ([]tektontasks.FillRun, error) { return runs, nil }
		j := &fakeJournal{claim: store.ReadinessClaim{Repository: "example-org/project", BaseRevision: base, Attempt: 1, Token: "t"}}
		r := missingRunner(t, c, j)
		t0 := time.Now()
		at := func(d time.Duration) time.Time { return t0.Add(d) }
		// Chain A finished just before the attempt: filled, so the attempt
		// runs at once and records cache-incomplete.
		runs = filledRuns(at(-10 * time.Second))
		if report, _, err := r.Step(context.Background()); err != nil || report.Cause != store.CauseCacheIncomplete || j.incomplete == nil {
			t.Fatal(report, err)
		}
		step := func(name string) {
			t.Helper()
			if report, _, err := r.Step(context.Background()); err != nil || report.Recorded != "" || j.rechecks != 0 {
				t.Fatal(name, report, err, j.rechecks)
			}
		}
		time.Sleep(5 * time.Minute)
		runs = append(filledRuns(at(-10*time.Second)), chained(chainB, moduleRun("rest-heroes", tektontasks.FillSucceeded, at(50*time.Second), at(4*time.Minute+50*time.Second)))...)
		step("the next fill's first module with the previous fill's last")
		time.Sleep(10 * time.Minute)
		runs = append(runs, chained(chainB, moduleRun("rest-villains", tektontasks.FillSucceeded, at(6*time.Minute), at(8*time.Minute)),
			moduleRun("rest-heroes", tektontasks.FillSucceeded, at(8*time.Minute), at(9*time.Minute)))...)
		step("a fill out of the installer's target order")
		time.Sleep(5 * time.Minute)
		runs = append(runs, chained(chainB, moduleRun("rest-villains", tektontasks.FillSucceeded, at(16*time.Minute), at(18*time.Minute)))...)
		time.Sleep(time.Minute)
		if report, _, err := r.Step(context.Background()); err != nil || report.Recorded != Rechecked || j.rechecks != 1 {
			t.Fatal("one complete fill in order did not re-check", report, err)
		}
	})
}
