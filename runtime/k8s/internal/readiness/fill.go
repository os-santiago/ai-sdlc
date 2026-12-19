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
	// fillFilled: every expected module run succeeded.
	fillFilled = "filled"
	// fillEnded: the chain ended without filling every module (a failed
	// run, or a partial fill).
	fillEnded = "ended"
)

// fillState is the fill of a base revision at now, and when it completed
// (fillFilled only: the latest completion of the expected module runs, zero
// when unknown).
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

// fillStateOf decides the fill state from the observed runs.
func fillStateOf(runs []tektontasks.FillRun, targets []fillTarget, now time.Time) fillState {
	if len(runs) == 0 {
		return fillState{State: fillNone}
	}
	var lastFinished time.Time
	filled := map[fillTarget]time.Time{}
	for _, run := range runs {
		switch run.State {
		case tektontasks.FillPending:
			if !run.Created.IsZero() && now.Sub(run.Created) < maxFillAge {
				return fillState{State: fillActive}
			}
			continue
		case tektontasks.FillSucceeded:
			if !run.Head {
				target := fillTarget{run.Pipeline, run.Target}
				if at, ok := filled[target]; !ok || run.Completed.After(at) {
					filled[target] = run.Completed
				}
			}
		}
		if run.Completed.After(lastFinished) {
			lastFinished = run.Completed
		}
	}
	var completed time.Time
	all := len(targets) > 0
	for _, target := range targets {
		at, ok := filled[target]
		if !ok {
			all = false
			break
		}
		if at.After(completed) {
			completed = at
		}
	}
	if all {
		// A completion time Tekton did not write leaves Completed zero: the
		// fill is finished, but it triggers no re-check.
		return fillState{State: fillFilled, Completed: completed}
	}
	if !lastFinished.IsZero() && now.Sub(lastFinished) < fillLinkGap {
		return fillState{State: fillActive}
	}
	return fillState{State: fillEnded}
}
