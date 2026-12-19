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

func (*fakeCluster) FillRunning(context.Context, string, string) (bool, error) { return false, nil }

type warmingCluster struct {
	*fakeCluster
	checks   int
	active   int
	failure  error
	firstRun time.Time
}

func (c *warmingCluster) FillRunning(ctx context.Context, repo, revision string) (bool, error) {
	c.checks++
	if repo != "example-org/project" || revision != base || len(c.objects) > 0 {
		return false, errors.New("unexpected fill query")
	}
	return c.checks <= c.active, c.failure
}

func (c *warmingCluster) Create(ctx context.Context, obj map[string]any) (string, string, error) {
	if c.firstRun.IsZero() {
		c.firstRun = time.Now()
	}
	return c.fakeCluster.Create(ctx, obj)
}

func TestRunnerWaitsForCacheFill(t *testing.T) {
	for _, tc := range []struct {
		name    string
		active  int
		wait    time.Duration
		failure error
	}{
		{"idle", 0, 0, nil},
		{"running", 2, 20 * time.Second, nil},
		{"expired", 100, 4 * time.Minute, nil},
		// A list failure ends the wait: the runs proceed as without it.
		{"unavailable", 0, 0, errors.New("list failed")},
		{"unavailable while running", 100, 0, errors.New("list failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				missing := summary(t, tektontasks.MavenSummary{Module: "rest-heroes", MavenExitCode: 1, MissingDependencies: true})
				c := &warmingCluster{fakeCluster: &fakeCluster{summaries: slices.Repeat([]string{missing}, 4)}, active: tc.active, failure: tc.failure}
				j := &fakeJournal{claim: store.ReadinessClaim{Repository: "example-org/project", BaseRevision: base, Attempt: 1}}
				r := runner(j, c)
				r.Poll = 10 * time.Second
				start := time.Now()
				report, ran, err := r.Step(context.Background())
				if err != nil || !ran || len(j.finished) != 1 || c.checks == 0 {
					t.Fatal(report, ran, err, c.checks)
				}
				if c.firstRun.Sub(start) != tc.wait || len(c.objects) != 4 || report.Cause != store.CauseCacheIncomplete {
					t.Fatal(c.firstRun.Sub(start), len(c.objects), report)
				}
			})
		})
	}
}

func TestRunnerStopsDuringFillWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &warmingCluster{fakeCluster: &fakeCluster{}, active: 100}
		j := &fakeJournal{claim: store.ReadinessClaim{Repository: "example-org/project", BaseRevision: base, Attempt: 1}}
		r := runner(j, c)
		r.Poll = 10 * time.Second
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, ran, err := r.Step(ctx)
		if !ran || !errors.Is(err, ErrRunner) || c.checks != 1 || len(c.objects) != 0 || len(j.finished) != 0 {
			t.Fatal(ran, err, c.checks, len(c.objects), len(j.finished))
		}
	})
}
