// Package readiness decides whether a repository's base revision is ready to
// receive work (docs/operations/repository-readiness.md, issues #1339 and
// #1332), with deterministic rules only: no model is called.
//
// A readiness attempt runs the reviewed Tekton catalog's maven-build-test
// (the generator's build_test tool) per declared module on the base
// revision, offline and without a candidate, against the repository's CI
// dependency cache: once, and a second time only when the first run did not
// pass. Decide names the result from the bounded run summaries per module;
// Gate turns a record into the intake's hold or dispatch decision. The rules never read test output beyond the catalog's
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

// Runs is how many times at most an attempt runs each module on the base
// revision. A module whose first run passed is ready and not run again; a
// module whose first run did not pass is run once more, so a red build is
// told from a flaky one (a test whose result differs between the two runs
// is known-flaky).
const Runs = 2

// MaxModules bounds the modules one attempt runs (the manifest allows up to
// project.MaxTektonModules): the first ones in sorted order. With Runs and
// the run bound it bounds an attempt's cost (AttemptBoundFor).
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

// Decide names an attempt's result from its runs: one passed run of a
// module, or Runs runs of a module whose first run did not pass. The rules,
// in order:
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
//  4. any module whose runs both failed on the base code: baseline-red.
//     That is red (a compiler error or a failing test), one red and one
//     unrunnable, or both runs failed in a build step with no failing test
//     (for example a verify-phase check after green test reports): the base
//     fails build_test every time, so every candidate would fail
//     verification for a reason that is not its own;
//  5. otherwise ready, also when a module's first run failed and its second
//     passed: the tests that failed are recorded as known-flaky on the ready
//     record, a warning in the worker log and the doctor, never a hold
//     (issue #1339: report flaky tests, do not hold on them). Verification
//     discards a flaky test that fails on the base code in its own runs
//     (decide/v10's baseline and cross noise rules).
//
// A module failing in both runs with different failing tests is red, and
// its differing tests are reported as known-flaky too. Known-flaky tests are
// those whose result differs between the two runs of the same base code, as
// "class.name", sorted, at most store.MaxReadinessFlakyTests. A module whose
// first run passed is not run again, so a test that fails only in a second
// run is not seen here; verification's noise rule still applies to it.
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
		if len(pair) == 1 && pair[0].Run == 1 && !pair[0].Infrastructure && pair[0].Summary.Passed() {
			// Green on its first run: ready, not run again.
			continue
		}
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
		case !a.Summary.Passed() && !b.Summary.Passed():
			// Red, red and unrunnable, or a build step that failed in both
			// runs without a failing test: the base fails every time.
			causes[store.CauseBaselineRed] = true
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
	// The count is diagnostic: it is capped at the journal's bound so a huge
	// failure count never makes the result unrecordable.
	out.Outcome.FailingTests = min(out.Outcome.FailingTests, store.MaxReadinessFailingTests)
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
// whose failing test list may be cut (the catalog keeps at most
// tektontasks.MaxFailingTests names, sorted, or trims the summary to fit) can
// omit a test that failed in it too, so a name missing from it counts as
// differing only when that list is complete: the run passed, or its list is
// shorter than the bound and not trimmed.
func differing(a, b tektontasks.MavenSummary) []string {
	complete := func(s tektontasks.MavenSummary) bool {
		return s.Passed() || (!s.Truncated && len(s.FailingTests) < tektontasks.MaxFailingTests)
	}
	var out []string
	if complete(b) {
		for _, name := range a.FailingTests {
			if !slices.Contains(b.FailingTests, name) {
				out = append(out, name)
			}
		}
	}
	if complete(a) {
		for _, name := range b.FailingTests {
			if !slices.Contains(a.FailingTests, name) {
				out = append(out, name)
			}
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

// holdSlack is added to the attempts' bound in HoldMaxFor: the worker's
// claim poll, a lapsed lease's detection and the clock difference between
// the intake and the database.
const holdSlack = 30 * time.Minute

// HoldMaxFor bounds how long the gate holds for one record that is pending
// or running since its request, and how long it holds one issue as checking
// across base revisions: every attempt is bounded (store.ReadinessMaxAttempts
// attempts of at most AttemptBoundFor the manifest's plan, their backoff,
// one run bound for an attempt of an older base revision to yield, and
// holdSlack). A record or an issue still checking past it means the
// readiness machinery itself is stuck, or the base branch moves faster than
// one attempt: the gate then fails open (WarnOverdue). It is 0 when
// readiness does not apply to the manifest.
func HoldMaxFor(m project.Manifest) time.Duration {
	plan, ok := PlanOf(m)
	if !ok {
		return 0
	}
	run := RunBoundFor(m.Verification.TimeoutSeconds)
	bound := time.Duration(store.ReadinessMaxAttempts)*AttemptBoundFor(len(plan.Modules), run) + run + holdSlack
	for attempt := 1; attempt < store.ReadinessMaxAttempts; attempt++ {
		bound += store.ReadinessBackoff(attempt)
	}
	return bound
}

// Bounds are the gate's time bounds for one manifest (BoundsFor).
type Bounds struct {
	// HoldMax bounds a record pending or running since its request, an
	// issue held as checking across base revisions (HoldMaxFor), and the age
	// of a ready result the gate inherits (so inheritance ends on a base
	// branch that keeps moving before any attempt finishes).
	HoldMax time.Duration
	// Inherit bounds, from the current base revision's first request, how
	// long the gate may inherit an earlier base revision's ready effective
	// result while the current one has none (NoteInherited): one attempt
	// bound for the plan. With one lane per repository every delivery moves
	// the base branch, so without inheritance every next issue of a healthy
	// repository would wait a whole attempt. Anchored to the current
	// revision, a base revision that turns out not ready can receive issues
	// for at most about one attempt; its own result then gates every later
	// issue.
	Inherit time.Duration
}

// BoundsFor returns the gate's bounds for a manifest (zero when readiness
// does not apply to it).
func BoundsFor(m project.Manifest) Bounds {
	plan, ok := PlanOf(m)
	if !ok {
		return Bounds{}
	}
	return Bounds{HoldMax: HoldMaxFor(m), Inherit: AttemptBoundFor(len(plan.Modules), RunBoundFor(m.Verification.TimeoutSeconds))}
}

// NoteInherited marks a Dispatch decided on an earlier base revision's
// ready result while the current one is checked.
const NoteInherited = "readiness-inherited"

// Decision is the gate's decision for one issue.
type Decision struct {
	Action  string
	Cause   string // Hold: store.HoldCauseChecking or a definitive cause
	Warning string // Warn: WarnError, WarnUnclaimed or WarnOverdue
	// Note is NoteInherited on a Dispatch that inherited readiness, with
	// Inherited the earlier base revision.
	Note      string
	Inherited string
}

// inherits reports whether the gate may inherit for r: r has no effective
// result (it never finished), it was first requested within b.Inherit (one
// attempt bound: the exposure of each base revision), and the most recent
// earlier record with an effective result is still ready, recorded within
// b.HoldMax. The second bound ends a chain of revisions that each moved on
// before finishing: in total, issues are dispatched on inherited readiness
// for at most the hold bound after the last recorded ready result; then they
// hold as checking and fail open as overdue like any unfinished check.
func inherits(r store.Readiness, now time.Time, b Bounds) bool {
	p := r.Previous
	return r.EffectiveResult == "" && p != nil && p.EffectiveResult == store.ReadinessReady && p.ReadyAt != nil && now.Sub(*p.ReadyAt) <= b.HoldMax &&
		!r.FirstRequestedAt.IsZero() && now.Sub(r.FirstRequestedAt) <= b.Inherit
}

// Gate decides for one issue from the base revision's record, read at now,
// with b (BoundsFor the manifest) and checkingSince, the start of
// the issue's continuous checking hold across base revisions (zero when the
// issue is not held as checking; store.ReadinessCheckingSince). It reads the
// record's effective result (store.Readiness.EffectiveResult: the last
// recorded result, kept across re-checks and supersedes, and a not-ready
// cause kept by an error):
//
//   - ready (state): dispatch (known-flaky tests on the record are a warning
//     in the worker log and the doctor, never a hold);
//   - effective result a not-ready cause, in any state: hold with that cause,
//     until a new base revision or a re-check records another result (for
//     cache-incomplete also the bounded automatic re-check,
//     store.CacheRecheckAfter). So a re-check in flight, or one that ends in
//     error, never releases issues onto a base known not to be ready;
//   - error (state) otherwise: warn (fail open after bounded retries);
//   - no effective result, first requested within b.Inherit, while the most
//     recent earlier record with an effective result is ready, recorded
//     within b.HoldMax: dispatch with NoteInherited (the current record is
//     still checked; once it finishes, its own result gates later issues);
//   - pending or running otherwise (also a re-check after a ready or
//     infrastructure result): hold as checking, unless no attempt claimed it
//     within ClaimHorizon of its request (warn: unclaimed), it is still
//     unfinished b.HoldMax after its request, or the issue has been held as
//     checking for longer than b.HoldMax across base revisions (warn:
//     overdue). A record that waits while another base revision's attempt
//     of the repository runs is not unclaimed: attempts of one repository
//     run one at a time;
//   - superseded (never returned for the base revision being recorded, which
//     the intake requests again first): hold as checking, within the same
//     per-issue bound.
//
// So no hold as checking outlasts b.HoldMax, and a not-ready hold always has
// a named cause and a re-check trigger.
func Gate(r store.Readiness, now time.Time, b Bounds, checkingSince time.Time) Decision {
	holdMax := b.HoldMax
	switch {
	case r.State == store.ReadinessReady:
		return Decision{Action: Dispatch}
	case slices.Contains(store.ReadinessCauses, r.EffectiveResult):
		return Decision{Action: Hold, Cause: r.EffectiveResult}
	case r.State == store.ReadinessError:
		return Decision{Action: Warn, Warning: WarnError}
	case inherits(r, now, b):
		return Decision{Action: Dispatch, Note: NoteInherited, Inherited: r.Previous.BaseRevision}
	}
	switch r.State {
	case store.ReadinessPending, store.ReadinessRunning:
		age := now.Sub(r.RequestedAt)
		if r.StartedAt == nil && r.Attempts == 0 && !r.RepositoryRunning && age > ClaimHorizon {
			return Decision{Action: Warn, Warning: WarnUnclaimed}
		}
		if age > holdMax {
			return Decision{Action: Warn, Warning: WarnOverdue}
		}
	}
	if !checkingSince.IsZero() && now.Sub(checkingSince) > holdMax {
		return Decision{Action: Warn, Warning: WarnOverdue}
	}
	return Decision{Action: Hold, Cause: store.HoldCauseChecking}
}
