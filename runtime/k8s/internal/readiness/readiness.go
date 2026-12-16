// Package readiness decides whether a repository's base revision is ready to
// receive work (docs/operations/repository-readiness.md, issues #1339 and
// #1332), with deterministic rules only: no model is called.
//
// A readiness attempt runs the reviewed Tekton catalog's maven-build-test
// (the generator's build_test tool) twice per declared module on the base
// revision, offline and without a candidate, against the repository's CI
// dependency cache. Decide names the result from the two bounded run
// summaries per module; Gate turns a record into the intake's hold or
// dispatch decision. The rules never read test output beyond the catalog's
// bounded summary (exit code, counts, failing test names, compiler error
// locations, missingDependencies).
package readiness

import (
	"slices"
	"sort"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
)

// Runs is how many times an attempt runs each module on the base revision:
// a test whose result differs between the two runs is flaky.
const Runs = 2

// MaxModules bounds the modules one attempt runs (the manifest allows up to
// project.MaxTektonModules): the first ones in sorted order. With Runs and
// RunBound it bounds an attempt's cost (AttemptBound).
const MaxModules = 4

// Plan is what an attempt runs: the build_test tool name and the modules, in
// a fixed (sorted) order.
type Plan struct {
	Tool    string
	Modules []string
}

// PlanOf returns the attempt plan of a manifest, or false when readiness does
// not apply to it: the manifest has no repository-tests verification, no
// maven-build-test tool or no Tekton module. Such a repository is never held
// for readiness (the gate does not run), since there is nothing the catalog
// could check before dispatch.
func PlanOf(m project.Manifest) (Plan, bool) {
	if m.Verification == nil || m.Tekton == nil || len(m.Tekton.Modules) == 0 {
		return Plan{}, false
	}
	tool := ""
	for _, t := range m.Tekton.Tools {
		if t.Pipeline == project.TektonMavenBuildTest {
			tool = t.Name
			break
		}
	}
	if tool == "" {
		return Plan{}, false
	}
	modules := make([]string, 0, len(m.Tekton.Modules))
	for name := range m.Tekton.Modules {
		modules = append(modules, name)
	}
	sort.Strings(modules)
	if len(modules) > MaxModules {
		modules = modules[:MaxModules]
	}
	return Plan{Tool: tool, Modules: modules}, true
}

// Applies reports whether the gate runs for the manifest (PlanOf).
func Applies(m project.Manifest) bool {
	_, ok := PlanOf(m)
	return ok
}

// RunResult is one maven-build-test run of a module on the base revision:
// either a parsed bounded summary, or an infrastructure failure (the run
// could not be created, observed or parsed, or did not finish within its
// bound), which decides nothing.
type RunResult struct {
	Module         string
	Run            int
	PipelineRun    string
	Summary        tektontasks.MavenSummary
	Infrastructure bool
	TimedOut       bool
}

// state is the run's journal state.
func (r RunResult) state() string {
	switch {
	case r.TimedOut:
		return "timeout"
	case r.Infrastructure:
		return "error"
	case r.Summary.Passed():
		return "passed"
	}
	return "failed"
}

// unrunnable reports a run whose build failed before any test or compiler
// diagnostic and not at dependency resolution: Maven exited non-zero with no
// failing test, no compiler error, no report and no missing dependency. The
// build cannot run offline in the sandbox for another reason (a plugin, a
// toolchain or a service the build needs), so verification cannot run
// either.
func (r RunResult) unrunnable() bool {
	s := r.Summary
	return !r.Infrastructure && !s.Passed() && !s.MissingDependencies && len(s.FailingTests) == 0 && len(s.CompilerErrors) == 0 &&
		s.Failures == 0 && s.Errors == 0 && s.Reports == 0
}

// red reports a run whose build or tests failed on the base code: a
// compiler error or a failing test.
func (r RunResult) red() bool {
	s := r.Summary
	return !r.Infrastructure && !s.Passed() && !s.MissingDependencies && (len(s.CompilerErrors) > 0 || len(s.FailingTests) > 0 || s.Failures > 0 || s.Errors > 0)
}

// Result is a decided attempt, as the journal records it.
type Result struct {
	Outcome store.ReadinessOutcome
	// Dropped counts known-flaky test names not kept (over the bound or
	// outside store.ReadinessTestName).
	Dropped int
}

// Decide names an attempt's result from its runs (Runs per module). The
// rules, in order:
//
//  1. any run that is an infrastructure failure: error (cause
//     infrastructure), retried by the journal; nothing else is decided on
//     partial evidence;
//  2. any run that stopped at dependency resolution (missingDependencies):
//     cache-incomplete. The CI cache is filled from the base revision, so a
//     base revision that cannot resolve its own dependencies offline means
//     the cache is incomplete, and every build_test and verification would
//     fail for that reason (#1332);
//  3. any module whose runs both failed without a test or compiler result
//     (unrunnable): verification-unrunnable;
//  4. any module whose runs both failed on the base code (red, or one red
//     and one unrunnable): baseline-red;
//  5. any module whose runs disagree (one passed, the other did not, or the
//     failing tests differ): baseline-flaky;
//  6. otherwise ready.
//
// A module failing in both runs with different failing tests is red, and
// its differing tests are reported as known-flaky too. Known-flaky tests are
// those whose result differs between the two runs of the same base code
// (the premise of decide/v10's baseline noise rule, repositorytests.Decide),
// as "class.name", sorted, at most store.MaxReadinessFlakyTests.
func Decide(runs []RunResult) Result {
	out := Result{Outcome: store.ReadinessOutcome{State: store.ReadinessReady}}
	byModule := map[string][]RunResult{}
	var modules []string
	for _, r := range runs {
		out.Outcome.Runs = append(out.Outcome.Runs, store.ReadinessRun{Pipeline: project.TektonMavenBuildTest, Module: r.Module, Run: r.Run, PipelineRun: r.PipelineRun, State: r.state()})
		if byModule[r.Module] == nil {
			modules = append(modules, r.Module)
		}
		byModule[r.Module] = append(byModule[r.Module], r)
	}
	if len(out.Outcome.Runs) > store.MaxReadinessRuns {
		out.Outcome.Runs = out.Outcome.Runs[:store.MaxReadinessRuns]
	}
	infrastructure := len(runs) == 0
	causes := map[string]bool{}
	flaky := map[string]bool{}
	for _, module := range modules {
		pair := byModule[module]
		if len(pair) != Runs {
			infrastructure = true
			continue
		}
		a, b := pair[0], pair[1]
		if a.Infrastructure || b.Infrastructure {
			infrastructure = true
			continue
		}
		out.Outcome.FailingTests += max(len(a.Summary.FailingTests), a.Summary.Failures+a.Summary.Errors)
		for _, name := range differing(a.Summary, b.Summary) {
			flaky[name] = true
		}
		switch {
		case a.Summary.MissingDependencies || b.Summary.MissingDependencies:
			causes[store.CauseCacheIncomplete] = true
		case a.unrunnable() && b.unrunnable():
			causes[store.CauseVerificationUnrunnable] = true
		case (a.red() || a.unrunnable()) && (b.red() || b.unrunnable()):
			causes[store.CauseBaselineRed] = true
		case a.Summary.Passed() != b.Summary.Passed() || len(differing(a.Summary, b.Summary)) > 0:
			causes[store.CauseBaselineFlaky] = true
		}
	}
	names := make([]string, 0, len(flaky))
	for name := range flaky {
		if store.ReadinessTestName.MatchString(name) {
			names = append(names, name)
		} else {
			out.Dropped++
		}
	}
	sort.Strings(names)
	if len(names) > store.MaxReadinessFlakyTests {
		out.Dropped += len(names) - store.MaxReadinessFlakyTests
		names = names[:store.MaxReadinessFlakyTests]
	}
	out.Outcome.FlakyTests = names
	if infrastructure {
		out.Outcome.State, out.Outcome.Cause = store.ReadinessError, store.CauseInfrastructure
		return out
	}
	for _, cause := range store.ReadinessCauses {
		if causes[cause] {
			out.Outcome.State, out.Outcome.Cause = store.ReadinessNotReady, cause
			return out
		}
	}
	return out
}

// differing returns the tests whose result differs between two runs of the
// same module: failing in one and not in the other. When one run passed, its
// tests all passed, so every failing test of the other run differs. A run
// whose failing test list was truncated by the catalog (at most 10 names)
// can miss names; only listed names are compared.
func differing(a, b tektontasks.MavenSummary) []string {
	var out []string
	for _, name := range a.FailingTests {
		if !slices.Contains(b.FailingTests, name) {
			out = append(out, name)
		}
	}
	for _, name := range b.FailingTests {
		if !slices.Contains(a.FailingTests, name) {
			out = append(out, name)
		}
	}
	return out
}

// Gate decisions for an eligible issue about to be recorded.
const (
	// Dispatch: record the issue (ready, or the gate does not apply).
	Dispatch = "dispatch"
	// Hold: hold the issue with Cause (checking or a definitive cause).
	Hold = "hold"
	// Warn: record the issue with a warning (fail open): the readiness
	// attempts ended in an infrastructure error, or no attempt was claimed
	// or finished within its bound.
	Warn = "warn"
)

// Warnings of a Warn decision.
const (
	WarnError     = "readiness-error"
	WarnUnclaimed = "readiness-unclaimed"
	WarnOverdue   = "readiness-overdue"
)

// ClaimHorizon bounds how long a pending record may wait for its first
// claim before the gate stops holding for it: a worker that does not run
// readiness (an installation without candidate mode, or a worker older than
// the intake) never claims it.
const ClaimHorizon = 10 * time.Minute

// HoldMax bounds how long the gate holds for one record that is pending or
// running since its request: every attempt is bounded (store.ReadinessMaxAttempts
// attempts of at most AttemptBound plus their backoff, about 4 hours), so a
// record still unfinished past it means the readiness machinery itself is
// stuck.
const HoldMax = 4*time.Hour + 30*time.Minute

// Decision is the gate's decision for one issue.
type Decision struct {
	Action  string
	Cause   string // Hold: store.HoldCauseChecking or a definitive cause
	Warning string // Warn: WarnError, WarnUnclaimed or WarnOverdue
}

// Gate decides from the base revision's record, read at now:
//
//   - ready: dispatch;
//   - not-ready: hold with its cause, until the record changes (a new base
//     revision, or an operator re-check);
//   - pending or running: hold as checking, unless no attempt claimed it
//     within ClaimHorizon of its request (warn: unclaimed) or it is still
//     unfinished HoldMax after its request (warn: overdue). A record that
//     waits while another base revision's attempt of the repository runs is
//     not unclaimed: attempts of one repository run one at a time;
//   - error: warn (fail open after bounded retries);
//   - superseded (never returned for the base revision being recorded, which
//     the intake requests again first): hold as checking.
func Gate(r store.Readiness, now time.Time) Decision {
	switch r.State {
	case store.ReadinessReady:
		return Decision{Action: Dispatch}
	case store.ReadinessNotReady:
		return Decision{Action: Hold, Cause: r.Cause}
	case store.ReadinessError:
		return Decision{Action: Warn, Warning: WarnError}
	case store.ReadinessPending, store.ReadinessRunning:
		age := now.Sub(r.RequestedAt)
		if r.StartedAt == nil && r.Attempts == 0 && !r.RepositoryRunning && age > ClaimHorizon {
			return Decision{Action: Warn, Warning: WarnUnclaimed}
		}
		if age > HoldMax {
			return Decision{Action: Warn, Warning: WarnOverdue}
		}
	}
	return Decision{Action: Hold, Cause: store.HoldCauseChecking}
}
