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
		{"baseline flaky: passes then fails", []RunResult{passed("rest-heroes", 1), failing("rest-heroes", 2, "x.Y.flaky")}, store.ReadinessNotReady, store.CauseBaselineFlaky, []string{"x.Y.flaky"}},
		{"baseline flaky: fails then passes", []RunResult{failing("rest-heroes", 1, "x.Y.flaky"), passed("rest-heroes", 2)}, store.ReadinessNotReady, store.CauseBaselineFlaky, []string{"x.Y.flaky"}},
		{"cache incomplete", []RunResult{passed("rest-heroes", 1), missing}, store.ReadinessNotReady, store.CauseCacheIncomplete, nil},
		{"verification unrunnable", []RunResult{unrunnable(1), unrunnable(2)}, store.ReadinessNotReady, store.CauseVerificationUnrunnable, nil},
		{"unrunnable once, red once: red", []RunResult{unrunnable(1), failing("rest-heroes", 2, "a.B.c")}, store.ReadinessNotReady, store.CauseBaselineRed, []string{"a.B.c"}},
		{"cache incomplete wins over red", []RunResult{failing("rest-villains", 1, "a.B.c"), failing("rest-villains", 2, "a.B.c"), passed("rest-heroes", 1), missing},
			store.ReadinessNotReady, store.CauseCacheIncomplete, nil},
		{"infrastructure", []RunResult{passed("rest-heroes", 1), {Module: "rest-heroes", Run: 2, Infrastructure: true}}, store.ReadinessError, store.CauseInfrastructure, nil},
		{"timeout is infrastructure", []RunResult{passed("rest-heroes", 1), {Module: "rest-heroes", Run: 2, Infrastructure: true, TimedOut: true}}, store.ReadinessError, store.CauseInfrastructure, nil},
		{"a module with one run is infrastructure", []RunResult{passed("rest-heroes", 1)}, store.ReadinessError, store.CauseInfrastructure, nil},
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
func TestDecideBoundsKnownFlakyNames(t *testing.T) {
	var names []string
	for i := 0; i < 12; i++ {
		names = append(names, fmt.Sprintf("p.T.case%02d", i))
	}
	names = append(names, "p.T.with space", "p.T.<script>")
	got := Decide([]RunResult{passed("rest-heroes", 1), failing("rest-heroes", 2, names...)})
	if len(got.Outcome.FlakyTests) != store.MaxReadinessFlakyTests || got.Dropped != 4 || got.Outcome.Cause != store.CauseBaselineFlaky {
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
		{"not ready", store.Readiness{State: store.ReadinessNotReady, Cause: store.CauseBaselineRed}, Decision{Action: Hold, Cause: store.CauseBaselineRed}},
		{"pending fresh", store.Readiness{State: store.ReadinessPending, RequestedAt: now.Add(-time.Minute)}, Decision{Action: Hold, Cause: store.HoldCauseChecking}},
		{"pending unclaimed", store.Readiness{State: store.ReadinessPending, RequestedAt: now.Add(-ClaimHorizon - time.Second)}, Decision{Action: Warn, Warning: WarnUnclaimed}},
		{"pending behind another base's attempt", store.Readiness{State: store.ReadinessPending, RequestedAt: now.Add(-ClaimHorizon - time.Second), RepositoryRunning: true},
			Decision{Action: Hold, Cause: store.HoldCauseChecking}},
		{"pending for a retry", store.Readiness{State: store.ReadinessPending, Attempts: 1, StartedAt: &started, RequestedAt: now.Add(-time.Hour)}, Decision{Action: Hold, Cause: store.HoldCauseChecking}},
		{"running", store.Readiness{State: store.ReadinessRunning, Attempts: 1, StartedAt: &started, RequestedAt: now.Add(-time.Hour)}, Decision{Action: Hold, Cause: store.HoldCauseChecking}},
		{"running overdue", store.Readiness{State: store.ReadinessRunning, Attempts: 3, StartedAt: &started, RequestedAt: now.Add(-HoldMax - time.Second)}, Decision{Action: Warn, Warning: WarnOverdue}},
		{"error fails open", store.Readiness{State: store.ReadinessError, Cause: store.CauseInfrastructure}, Decision{Action: Warn, Warning: WarnError}},
	} {
		if got := Gate(tc.record, now); got != tc.want {
			t.Errorf("%s: %+v", tc.name, got)
		}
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

func (f *fakeJournal) FinishReadiness(ctx context.Context, claim store.ReadinessClaim, o store.ReadinessOutcome) (string, error) {
	f.finished = append(f.finished, o)
	if f.recorded != "" {
		return f.recorded, nil
	}
	return o.State, nil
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

func runner(journal *fakeJournal, cluster *fakeCluster) Runner {
	return Runner{Journal: journal, Repository: "example-org/project", Manifest: manifest(), RuntimeClass: "ai-sdlc-offline", Poll: time.Millisecond,
		Cluster: func() (tektontasks.Cluster, error) { return cluster, nil }, Authorized: func(context.Context) error { return nil }}
}

// An attempt runs maven-build-test twice per module on the base revision,
// without a candidate, under the sandbox class, and records the named
// result with its runs and known-flaky tests.
func TestRunnerRunsTheCatalogTwicePerModuleAndRecordsTheResult(t *testing.T) {
	green := summary(t, tektontasks.MavenSummary{Module: "rest-heroes", Reports: 2, Tests: 8})
	flaky := summary(t, tektontasks.MavenSummary{Module: "rest-villains", MavenExitCode: 1, Reports: 2, Tests: 8, Failures: 1, FailingTests: []string{"io.quarkus.Villains.flaky"}})
	cluster := &fakeCluster{summaries: []string{green, green, green, flaky}}
	journal := &fakeJournal{claim: store.ReadinessClaim{Repository: "example-org/project", BaseRevision: base, Attempt: 1, Token: "t"}}
	report, ran, err := runner(journal, cluster).Step(context.Background())
	if err != nil || !ran || len(journal.finished) != 1 {
		t.Fatal(report, ran, err)
	}
	o := journal.finished[0]
	if o.State != store.ReadinessNotReady || o.Cause != store.CauseBaselineFlaky || !slices.Equal(o.FlakyTests, []string{"io.quarkus.Villains.flaky"}) || len(o.Runs) != 4 || journal.renewals != 4 {
		t.Fatalf("%+v renewals %d", o, journal.renewals)
	}
	if len(cluster.objects) != 4 {
		t.Fatal("runs", len(cluster.objects))
	}
	for i, object := range cluster.objects {
		spec := object["spec"].(map[string]any)
		raw, _ := json.Marshal(spec)
		if strings.Contains(string(raw), `"candidate"`) || !strings.Contains(string(raw), base) || !strings.Contains(string(raw), "ai-sdlc-offline") {
			t.Fatalf("run %d is not a sandboxed baseline run: %s", i, raw)
		}
		modules := []string{"rest-heroes", "rest-heroes", "rest-villains", "rest-villains"}
		if !strings.Contains(string(raw), `"value":"`+modules[i]+`"`) {
			t.Fatalf("run %d module: %s", i, raw)
		}
	}
	line := report.Line()
	if line != "repository readiness example-org/project "+base+": repository-not-ready attempt=1/3 cause=baseline-flaky flakyTests=1 flaky=io.quarkus.Villains.flaky" {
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
