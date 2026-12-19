package readiness

import (
	"cmp"
	"slices"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
)

// The CI cache fill of the base revision (issues #1487 and #1511,
// docs/operations/repository-readiness.md). An attempt never records
// cache-incomplete while the fill of its base revision is still in progress,
// and a cache-incomplete result is re-checked once the fill completes after
// the attempt that recorded it. Both read the fill's own record for the
// revision: the runs it is expected to have (one maven-dependencies run per
// tekton.modules entry, the -browser variant for a browser module, into the
// shared CI cache claim at the revision) and the chain's head (the
// install-time deps-cache run of the revision), finished ones included, not
// only the runs that happen to be running.
const (
	// fillLinkGap is how long after a run of the chain finished the next
	// link is still expected while not every module was filled: the warm
	// installer requests the next run within one poll (10 s), or after a
	// failed deps-cache run's 30 to 60 s backoff.
	fillLinkGap = 3 * time.Minute
	// maxFillAge ignores an unfinished run created longer ago: every fill
	// PipelineRun is bounded to one hour by Tekton, so an older one is stuck
	// and never holds readiness.
	maxFillAge = 2 * time.Hour
	// fillDeferral is when a deferred attempt is due again.
	fillDeferral = time.Minute
	// FillRecheckWindow bounds how long after a cache-incomplete result the
	// worker watches for the fill's completion: the installer's CI fill
	// wait (one hour) plus its runs' own one-hour bound.
	FillRecheckWindow = 3 * time.Hour
)

// Fill states of a base revision.
const (
	// fillNone: no run of the chain at the revision exists.
	fillNone = "none"
	// fillActive: a run of the chain is unfinished, or one finished within
	// fillLinkGap while a module is not filled yet (the next link is due).
	fillActive = "active"
	// fillFilled: the newest run of every expected module succeeded, as one
	// chain (fillStateOf).
	fillFilled = "filled"
	// fillEnded: the chain ended without filling every module (a failed
	// run, or a partial fill).
	fillEnded = "ended"
)

// fillState is the fill of a base revision at now, and when it completed
// (fillFilled only: the latest completion of the expected module runs).
type fillState struct {
	State     string
	Completed time.Time
}

type fillTarget struct{ pipeline, module string }

// fillTargets are the module runs the fill of m is expected to have, as the
// warm installer renders them (tools/dependency_cache_warm_install.py
// ci_runs).
func fillTargets(m project.Manifest) []fillTarget {
	if m.Tekton == nil {
		return nil
	}
	var targets []fillTarget
	for name, module := range m.Tekton.Modules {
		targets = append(targets, fillTarget{"ai-sdlc-maven-dependencies", name})
		if module.Browser {
			targets = append(targets, fillTarget{"ai-sdlc-maven-dependencies-browser", name})
		}
	}
	slices.SortFunc(targets, func(a, b fillTarget) int {
		if a.module != b.module {
			return cmp.Compare(a.module, b.module)
		}
		return cmp.Compare(a.pipeline, b.pipeline)
	})
	return targets
}

// fillStateOf decides the fill state from the observed runs. Only one fill
// counts as filled: for every expected module the newest run (by creation;
// a failure wins a tie) succeeded, none of them predates the newest
// deps-cache head of the revision (a later chain started there), and they
// ran as one chain, each created at most fillLinkGap after the previous one
// completed. The CI claim can be deleted and recreated between fills, and
// the worker cannot read the claim itself, so a success left by an earlier
// fill (an earlier claim) never combines with a later fill's runs, and a
// newer failure always wins over an older success. Such an ambiguous history
// is not filled: it neither skips the wait nor triggers a re-check.
func fillStateOf(runs []tektontasks.FillRun, targets []fillTarget, now time.Time) fillState {
	if len(runs) == 0 {
		return fillState{State: fillNone}
	}
	var lastFinished, headFloor time.Time
	for _, run := range runs {
		if run.Head && run.Created.After(headFloor) {
			headFloor = run.Created
		}
		if run.State == tektontasks.FillPending {
			if !run.Created.IsZero() && now.Sub(run.Created) < maxFillAge {
				return fillState{State: fillActive}
			}
			continue
		}
		if run.Completed.After(lastFinished) {
			lastFinished = run.Completed
		}
	}
	if filled, completed := oneFill(runs, targets, headFloor); filled {
		return fillState{State: fillFilled, Completed: completed}
	}
	if !lastFinished.IsZero() && now.Sub(lastFinished) < fillLinkGap {
		return fillState{State: fillActive}
	}
	return fillState{State: fillEnded}
}

// oneFill reports whether the newest run of every target succeeded as part of
// one chain started at or after headFloor, and its latest completion.
func oneFill(runs []tektontasks.FillRun, targets []fillTarget, headFloor time.Time) (bool, time.Time) {
	if len(targets) == 0 {
		return false, time.Time{}
	}
	newest := map[fillTarget]tektontasks.FillRun{}
	for _, run := range runs {
		if run.Head {
			continue
		}
		target := fillTarget{run.Pipeline, run.Target}
		current, ok := newest[target]
		if !ok || run.Created.After(current.Created) || (run.Created.Equal(current.Created) && run.State != tektontasks.FillSucceeded) {
			newest[target] = run
		}
	}
	chain := make([]tektontasks.FillRun, 0, len(targets))
	for _, target := range targets {
		run, ok := newest[target]
		if !ok || run.State != tektontasks.FillSucceeded || run.Created.IsZero() || run.Completed.IsZero() || run.Created.Before(headFloor) {
			return false, time.Time{}
		}
		chain = append(chain, run)
	}
	slices.SortFunc(chain, func(a, b tektontasks.FillRun) int { return a.Created.Compare(b.Created) })
	completed := chain[0].Completed
	for i := 1; i < len(chain); i++ {
		if chain[i].Created.Sub(chain[i-1].Completed) > fillLinkGap {
			return false, time.Time{}
		}
		if chain[i].Completed.After(completed) {
			completed = chain[i].Completed
		}
	}
	return true, completed
}
