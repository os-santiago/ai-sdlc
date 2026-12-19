package readiness

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
)

// Journal is the readiness record as the worker uses it (*store.DB).
type Journal interface {
	ClaimReadiness(ctx context.Context, repository string, lease time.Duration) (store.ReadinessClaim, bool, error)
	RenewReadiness(ctx context.Context, claim store.ReadinessClaim, lease time.Duration) (store.ReadinessClaim, error)
	FinishReadiness(ctx context.Context, claim store.ReadinessClaim, o store.ReadinessOutcome) (string, string, error)
	YieldReadiness(ctx context.Context, claim store.ReadinessClaim) (bool, error)
}

// attemptMargin is added to the runs' bounds in AttemptBoundFor: the
// initial fill wait, journal calls and PipelineRun creation.
const attemptMargin = 5 * time.Minute

// AttemptBoundFor bounds one attempt of a plan of modules, from its claim to
// its last run: every module run Runs times, each within run. It is the
// worst case (every first run failed); a run still going when it passes is
// cancelled and the attempt is an infrastructure error (retried, then failed
// open). The manifest caps the verification timeout at 600 s, so the run
// bound is at most 20 minutes and an attempt at most 2 h 45 min (MaxModules
// modules).
func AttemptBoundFor(modules int, run time.Duration) time.Duration {
	return time.Duration(Runs*max(modules, 1))*run + attemptMargin
}

// RunBound is the bound of one maven-build-test run: the verification
// timeout plus RunOverhead for scheduling, checkout and the sandbox start,
// between MinRunBound and MaxRunBound (below the catalog PipelineRun's own
// one-hour timeout).
const (
	RunOverhead = 10 * time.Minute
	MinRunBound = 10 * time.Minute
	MaxRunBound = 30 * time.Minute
)

// RunBoundFor is RunBound for a verification timeout in seconds.
func RunBoundFor(verificationSeconds int) time.Duration {
	bound := time.Duration(verificationSeconds)*time.Second + RunOverhead
	return min(max(bound, MinRunBound), MaxRunBound)
}

// leaseMargin is added to a run's bound for the lease that covers it.
const leaseMargin = 5 * time.Minute

// ErrRunner is the single error of a step: authority lost, the lease lost,
// or the journal unavailable. The attempt is then not finished; its lease
// lapses and a later step claims it again (it counts as an attempt).
var ErrRunner = errors.New("repository readiness attempt stopped")

// Cluster extends the tool client only for the readiness worker.
type Cluster interface {
	tektontasks.Cluster
	FillRunning(ctx context.Context, repo, base string) (bool, error)
}

// Runner runs one readiness attempt per step for the policy's repository.
type Runner struct {
	Journal    Journal
	Repository string
	Manifest   project.Manifest
	// Cluster returns the Tekton CI client (created only once a record is
	// claimed).
	Cluster      func() (Cluster, error)
	RuntimeClass string
	Poll         time.Duration
	// Authorized re-checks, before each run, that the authority under
	// which the step started still holds (not frozen, same policy).
	Authorized func(context.Context) error
	// runBound replaces RunBoundFor the manifest when set (tests only).
	runBound time.Duration
}

// Report is a step's bounded outcome: the record, the attempt and what the
// journal recorded (ready, not-ready, pending for a retry, or error).
type Report struct {
	Repository   string
	BaseRevision string
	Attempt      int
	Recorded     string
	Cause        string
	// Effective is the record's effective result after a retry or an
	// error: a not-ready cause the base revision had before (issues stay
	// held under it), or "".
	Effective    string
	FlakyTests   []string
	Dropped      int
	FailingTests int
}

// Line is the worker's log line of a step (the doctor's repository-readiness
// check reads the newest one; docs/operations/repository-readiness.md). It
// names the repository, the base revision, fixed result words and causes
// (effective=<cause> when a retry or an error kept an earlier not-ready
// cause), counts and known-flaky test names that passed
// store.ReadinessTestName.
func (r Report) Line() string {
	result := r.Recorded
	switch r.Recorded {
	case store.ReadinessNotReady:
		result = store.LaneHoldNotReady
	case store.ReadinessPending:
		result = "retrying"
	case store.ReadinessSuperseded:
		// Not a result: the doctor's line pattern (attempt=n/m) skips it.
		return fmt.Sprintf("repository readiness %s %s: superseded by a newer base revision; the attempt yielded", r.Repository, r.BaseRevision)
	}
	line := fmt.Sprintf("repository readiness %s %s: %s attempt=%d/%d", r.Repository, r.BaseRevision, result, r.Attempt, store.ReadinessMaxAttempts)
	if r.Cause != "" {
		line += " cause=" + r.Cause
	}
	if r.Effective != "" {
		line += " effective=" + r.Effective
	}
	if r.FailingTests > 0 {
		line += fmt.Sprintf(" failingTests=%d", r.FailingTests)
	}
	if n := len(r.FlakyTests) + r.Dropped; n > 0 {
		line += fmt.Sprintf(" flakyTests=%d", n)
		if len(r.FlakyTests) > 0 {
			line += " flaky=" + strings.Join(r.FlakyTests, ",")
		}
	}
	return line
}

// Step claims the repository's newest due record, runs the plan on its base
// revision and records the result. Each module runs once, and once more only
// when its first run did not pass. Before each run the attempt yields when a
// newer base revision of the repository was requested (Report.Recorded
// store.ReadinessSuperseded, nothing recorded as a result). It returns false
// when readiness does not apply to the manifest or nothing is due.
func (r Runner) Step(ctx context.Context) (Report, bool, error) {
	plan, ok := PlanOf(r.Manifest)
	if !ok || r.Journal == nil || r.Cluster == nil || r.Authorized == nil || r.Manifest.Repository != r.Repository {
		return Report{}, false, nil
	}
	runBound := RunBoundFor(r.Manifest.Verification.TimeoutSeconds)
	if r.runBound > 0 {
		runBound = r.runBound
	}
	lease := runBound + leaseMargin
	if err := r.Authorized(ctx); err != nil {
		return Report{}, false, ErrRunner
	}
	claim, found, err := r.Journal.ClaimReadiness(ctx, r.Repository, lease)
	if err != nil {
		return Report{}, false, ErrRunner
	}
	if !found {
		return Report{}, false, nil
	}
	report := Report{Repository: claim.Repository, BaseRevision: claim.BaseRevision, Attempt: claim.Attempt}
	attemptCtx, cancel := context.WithTimeout(ctx, AttemptBoundFor(len(plan.Modules), runBound))
	defer cancel()
	var runs []RunResult
	cluster, err := r.Cluster()
	if err == nil {
		r.waitForFill(attemptCtx, cluster, claim.BaseRevision)
		if attemptCtx.Err() != nil {
			return report, true, ErrRunner
		}
	}
	if err != nil {
		// The CI client could not be built: an infrastructure error of this
		// attempt, retried with backoff.
		runs = append(runs, RunResult{Module: plan.Modules[0], Run: 1, Infrastructure: true})
	}
	for _, module := range plan.Modules {
		if err != nil {
			break
		}
		for run := 1; run <= Runs; run++ {
			if r.Authorized(attemptCtx) != nil {
				return report, true, ErrRunner
			}
			yielded, yerr := r.Journal.YieldReadiness(attemptCtx, claim)
			if yerr != nil {
				return report, true, ErrRunner
			}
			if yielded {
				report.Recorded = store.ReadinessSuperseded
				return report, true, nil
			}
			if claim, err = r.Journal.RenewReadiness(attemptCtx, claim, lease); err != nil {
				return report, true, ErrRunner
			}
			result := r.run(attemptCtx, cluster, plan.Tool, module, run, claim.BaseRevision, runBound)
			runs = append(runs, result)
			if result.Infrastructure {
				// Nothing is decided on partial evidence: stop the attempt.
				err = errors.New("infrastructure")
				break
			}
			if result.Summary.Passed() {
				// Green on this run: the module is ready, no second run.
				break
			}
		}
	}
	decided := Decide(runs)
	report.Cause, report.FlakyTests, report.Dropped, report.FailingTests = decided.Outcome.Cause, decided.Outcome.FlakyTests, decided.Dropped, decided.Outcome.FailingTests
	finish, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stop()
	recorded, effective, ferr := r.Journal.FinishReadiness(finish, claim, decided.Outcome)
	if ferr != nil {
		return report, true, ErrRunner
	}
	report.Recorded = recorded
	if recorded == store.ReadinessPending {
		report.Cause = store.CauseInfrastructure
	}
	if (recorded == store.ReadinessPending || recorded == store.ReadinessError) && slices.Contains(store.ReadinessCauses, effective) {
		report.Effective = effective
	}
	return report, true, nil
}

// run runs one module once on the base revision, without a candidate, and
// classifies the outcome. A run that cannot be created, observed or parsed,
// whose checkout is not the base revision, or that does not finish within
// bound, is an infrastructure failure.
func (r Runner) run(ctx context.Context, cluster tektontasks.Cluster, tool, module string, run int, base string, bound time.Duration) RunResult {
	result := RunResult{Module: module, Run: run}
	request, err := tektontasks.FromTool(r.Manifest, tool, module, nil, base)
	if err != nil {
		result.Infrastructure = true
		return result
	}
	runCtx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	outcome, err := tektontasks.RunReporting(runCtx, cluster, request, r.RuntimeClass, r.Poll, func(pipelineRun, _ string) error {
		if pipelineRun != "" {
			result.PipelineRun = pipelineRun
		}
		return nil
	})
	if outcome.Name != "" {
		result.PipelineRun = outcome.Name
	}
	if err != nil {
		result.Infrastructure = true
		result.TimedOut = errors.Is(err, tektontasks.ErrDeadline)
		return result
	}
	summary, err := tektontasks.ParseMavenSummary(outcome.Summary)
	if err != nil || (outcome.Commit != "" && outcome.Commit != base) {
		result.Infrastructure = true
		return result
	}
	result.Summary = summary
	return result
}

// Allow the shared cache to warm once per attempt. Leave a minute of the
// attempt margin for journal calls. The first run checks authority, yields
// to newer revisions and renews its lease after this wait. The observation
// only coordinates the wait: a list failure ends it and the runs proceed as
// without it, so an unobservable fill neither blocks a testable revision nor
// records a result that bypasses the yield to a newer one. The caller checks
// ctx afterwards.
func (r Runner) waitForFill(ctx context.Context, cluster Cluster, base string) {
	wait, cancel := context.WithTimeout(ctx, attemptMargin-time.Minute)
	defer cancel()
	for {
		running, err := cluster.FillRunning(wait, r.Repository, base)
		if wait.Err() != nil || err != nil || !running {
			return
		}
		select {
		case <-wait.Done():
			return
		case <-time.After(max(r.Poll, time.Second)):
		}
	}
}
