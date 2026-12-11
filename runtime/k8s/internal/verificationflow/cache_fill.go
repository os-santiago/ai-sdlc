package verificationflow

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// CacheFill configures the automated refresh and seal of the base dependency
// cache (AI_SDLC_DEPENDENCY_CACHE_AUTO, issue #1057,
// docs/operations/dependency-cache.md#automated-refresh-and-seal). Nil keeps
// the read-only check: a verification without a sealed deps-<key> for its
// base key stops with dependencies-unavailable until an operator fills and
// seals it.
type CacheFill struct {
	// Size, StorageClass and AccessMode are the work claim settings the
	// chart pins in the admission policy.
	Size, StorageClass, AccessMode string
	// Wait bounds how long a verification waits for the sealed cache.
	Wait time.Duration
}

// MaxCacheWait bounds CacheFill.Wait: one fill run
// (podtransport.DependencyCacheRunSeconds).
const MaxCacheWait = time.Duration(podtransport.DependencyCacheRunSeconds) * time.Second

// cacheAPI is what the automated fill needs of the Kubernetes API.
type cacheAPI interface {
	CheckDependencyCache(ctx context.Context, key string) error
	RequestDependencyCache(ctx context.Context, r podtransport.DependencyCacheRequest) (string, error)
	DependencyCacheRunState(ctx context.Context, name string) podtransport.DependencyOverlayRunState
	DependencyCacheRunRetryable(ctx context.Context, name string) bool
}

// cacheRequest returns the base cache fill for a verification, or ok false
// when none can be requested: the automation is off, the manifest has no
// dependencies section or no (or more than
// podtransport.MaxDependencyCacheModules) tekton.modules, or the key cannot
// be computed. The revision is the verification's pinned source revision,
// the base-branch head the signed command names (never candidate code: the
// candidate is a delta the verifier applies, not a commit the fill could
// check out), and the modules are the manifest's reviewed tekton.modules in
// name order, the same the chart pins in the admission policy.
func cacheRequest(f *CacheFill, m project.Manifest, v project.Verification, base workspacebundle.Bundle, repository, revision string) (podtransport.DependencyCacheRequest, bool) {
	if f == nil || v.Dependencies == nil || m.Tekton == nil || len(m.Tekton.Modules) == 0 ||
		len(m.Tekton.Modules) > podtransport.MaxDependencyCacheModules {
		return podtransport.DependencyCacheRequest{}, false
	}
	key, ok := treeDependencyKey(v, base)
	if !ok {
		return podtransport.DependencyCacheRequest{}, false
	}
	names := make([]string, 0, len(m.Tekton.Modules))
	for name := range m.Tekton.Modules {
		names = append(names, name)
	}
	sort.Strings(names)
	modules := make([]podtransport.DependencyCacheModule, 0, len(names))
	for _, name := range names {
		entry := m.Tekton.Modules[name]
		modules = append(modules, podtransport.DependencyCacheModule{Name: name, Services: entry.Services, MavenArgs: entry.MavenArgs, Browser: entry.Browser})
	}
	request := podtransport.DependencyCacheRequest{Key: key, Repository: repository, Revision: revision, Modules: modules,
		Size: f.Size, StorageClass: f.StorageClass, AccessMode: f.AccessMode}
	return request, request.Valid()
}

// cacheBudget is how long the verification may wait for the cache: the
// configured wait, but never so long that the runs that follow would outlive
// the command (the overlay's bound, overlayBudget).
func cacheBudget(f *CacheFill, v project.Verification, expires, now time.Time) time.Duration {
	if f == nil {
		return 0
	}
	return min(f.Wait, MaxCacheWait, runsBudget(v, expires, now))
}

// Retries of the automated fill within one verification (issue #1178): a
// fill run whose task failed (a transient checkout or repository manager
// failure; podtransport.Client.DependencyCacheRunRetryable) is requested
// again after a growing pause, at most cacheFillAttempts runs per
// verification and only while the wait's budget still covers the pause.
const cacheFillAttempts = 3

// cacheFillBackoff is the pause before attempt n+1 (a variable for tests):
// 30 s, then 60 s.
var cacheFillBackoff = func(n int) time.Duration { return 30 * time.Second << (n - 1) }

// cacheFillRequestTimeout bounds the request made without a wait.
const cacheFillRequestTimeout = 30 * time.Second

// cacheFillLog is where the fill's decisions are logged (a variable for
// tests): the key digest, run names, attempts and budgets only.
var cacheFillLog = func() *slog.Logger {
	return slog.Default().With("component", "verifier", "stage", "dependency-cache-fill")
}

// fillDependencyCache requests the automated fill of the base cache and
// waits, at most budget, until its claim is sealed. It reports whether the
// cache is sealed; on false (the runs failed, the wait ended, the request was
// refused or an effect is no longer authorized) the verification keeps
// today's dependencies-unavailable stop. fence is checked before each
// request; renew keeps the verification claim while waiting and stops the
// wait when it fails.
//
// Nothing remembers a failed fill: every verification that finds the cache
// unsealed requests a fresh run (RequestDependencyCache names each one
// anew). When the command leaves no time to wait (the earlier stages used
// its validity), the run is still requested, not waited for: it seals the
// cache for the next verification of the key instead of nothing being
// requested at all.
//
// The run is not a verification effect: it writes nothing the verification
// owns, its cache serves every later verification of the same base key, it
// may outlast this wait and seal for the next one, and the sealer's
// collection removes superseded caches and old runs. Of overlapping runs of
// one key only the oldest unfinished one fills; the others end at once.
func fillDependencyCache(ctx context.Context, api cacheAPI, request podtransport.DependencyCacheRequest, budget time.Duration, fence, renew func() error) bool {
	if !request.Valid() {
		return false
	}
	return awaitSealed(ctx, budget, fence, renew,
		func(ctx context.Context) bool { return api.CheckDependencyCache(ctx, request.Key) == nil },
		func(ctx context.Context) (string, error) { return api.RequestDependencyCache(ctx, request) },
		api.DependencyCacheRunState, sealRetry{attempts: cacheFillAttempts, backoff: cacheFillBackoff, requestWithoutWait: true,
			retryable: api.DependencyCacheRunRetryable, log: cacheFillLog().With("key", request.Key)})
}

// sealRetry is how awaitSealed retries. The zero value requests one run and
// requests nothing without a budget to wait.
type sealRetry struct {
	// attempts bounds the runs one wait requests (at least one).
	attempts int
	// backoff is the pause after the n-th failed run (n from 1).
	backoff func(n int) time.Duration
	// requestWithoutWait requests one run, not waited for, when the budget
	// is too short to wait.
	requestWithoutWait bool
	// retryable reports whether a failed run may be requested again (nil:
	// any failed run).
	retryable func(ctx context.Context, name string) bool
	// log records the decisions (nil: none).
	log *slog.Logger
}

func (r sealRetry) info(msg string, args ...any) {
	if r.log != nil {
		r.log.Info(msg, args...)
	}
}

// awaitSealed is the bounded request-and-wait both trusted stages share:
// when the claim is not sealed yet, it requests one run under current
// authority and polls every overlayPoll, renewing the verification claim,
// until the claim is sealed (true), the run failed or no longer exists, the
// budget ends or the claim cannot be renewed (false). A run that succeeded
// without sealing (it yielded to an older run of the key, which holds the
// work claim) does not end the wait. With retry.attempts above one, a failed
// run is requested again after retry.backoff, while the budget covers the
// pause; the claim is checked and renewed during the pause too.
func awaitSealed(ctx context.Context, budget time.Duration, fence, renew func() error, sealed func(context.Context) bool,
	request func(context.Context) (string, error), state func(context.Context, string) podtransport.DependencyOverlayRunState, retry sealRetry) bool {
	if budget < overlayPoll {
		if !retry.requestWithoutWait {
			return false
		}
		if sealed(ctx) {
			return true
		}
		if fence() != nil {
			retry.info("no time to wait for a fill; fence stopped the request", "budget", budget.String())
			return false
		}
		ctx, cancel := context.WithTimeout(ctx, cacheFillRequestTimeout)
		defer cancel()
		if name, err := request(ctx); err != nil {
			retry.info("no time to wait for a fill; the request was refused", "budget", budget.String(), "error", err.Error())
		} else {
			retry.info("no time to wait for a fill; requested, not awaited (it seals for the next verification)",
				"budget", budget.String(), "run", name)
		}
		return false
	}
	if sealed(ctx) {
		return true
	}
	if fence() != nil {
		retry.info("fence stopped the fill request")
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	name, err := request(ctx)
	if err != nil {
		retry.info("fill request refused", "error", err.Error())
		return false
	}
	retry.info("fill requested", "run", name, "attempt", 1, "budget", budget.String())
	ticker := time.NewTicker(overlayPoll)
	defer ticker.Stop()
	finished, attempt := false, 1
	var retryAt time.Time
	for {
		select {
		case <-ctx.Done():
			retry.info("the wait for the fill ended", "run", name, "attempt", attempt)
			return false
		case <-ticker.C:
		}
		if renew() != nil {
			return false
		}
		if sealed(ctx) {
			retry.info("cache sealed", "run", name, "attempt", attempt)
			return true
		}
		if !retryAt.IsZero() {
			if time.Now().Before(retryAt) {
				continue
			}
			if fence() != nil {
				retry.info("fence stopped the fill retry", "attempt", attempt+1)
				return false
			}
			if name, err = request(ctx); err != nil {
				retry.info("fill retry refused", "attempt", attempt+1, "error", err.Error())
				return false
			}
			attempt, retryAt = attempt+1, time.Time{}
			retry.info("fill requested", "run", name, "attempt", attempt)
			continue
		}
		if finished {
			continue
		}
		switch state(ctx, name) {
		case podtransport.OverlayRunFailed:
			if attempt >= max(retry.attempts, 1) || retry.backoff == nil {
				if retry.attempts > 1 {
					retry.info("fill failed; retries exhausted", "run", name, "attempts", attempt)
				}
				return false
			}
			if retry.retryable != nil && !retry.retryable(ctx, name) {
				retry.info("fill failed for a cause a new run would repeat; not retried", "run", name, "attempt", attempt)
				return false
			}
			pause := retry.backoff(attempt)
			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= pause+overlayPoll {
				retry.info("fill failed; no time left for a retry", "run", name, "attempt", attempt, "pause", pause.String())
				return false
			}
			retry.info("fill failed; retrying after a pause", "run", name, "attempt", attempt, "pause", pause.String())
			retryAt = time.Now().Add(pause)
		case podtransport.OverlayRunSucceeded:
			finished = true
		}
	}
}

// ParseCacheFill reads the automated cache settings the chart renders:
// AI_SDLC_DEPENDENCY_CACHE_AUTO is "fill" (enabled) or unset or "false"
// (nil, the read-only check), with AI_SDLC_DEPENDENCY_CACHE_AUTO_SIZE,
// _STORAGE_CLASS (empty: the default class), _ACCESS_MODE and _WAIT_SECONDS.
func ParseCacheFill(getenv func(string) string) (*CacheFill, error) {
	switch getenv("AI_SDLC_DEPENDENCY_CACHE_AUTO") {
	case "", "false":
		return nil, nil
	case "fill":
	default:
		return nil, ErrCacheFillConfiguration
	}
	seconds, err := strconv.Atoi(getenv("AI_SDLC_DEPENDENCY_CACHE_AUTO_WAIT_SECONDS"))
	// The range is checked on the seconds, before the conversion could
	// overflow.
	if err != nil || seconds < 60 || seconds > int(MaxCacheWait/time.Second) {
		return nil, ErrCacheFillConfiguration
	}
	f := &CacheFill{Size: getenv("AI_SDLC_DEPENDENCY_CACHE_AUTO_SIZE"), StorageClass: getenv("AI_SDLC_DEPENDENCY_CACHE_AUTO_STORAGE_CLASS"),
		AccessMode: getenv("AI_SDLC_DEPENDENCY_CACHE_AUTO_ACCESS_MODE"), Wait: time.Duration(seconds) * time.Second}
	probe := podtransport.DependencyCacheRequest{Key: strings.Repeat("0", 64), Repository: "a/b", Revision: strings.Repeat("0", 40),
		Modules: []podtransport.DependencyCacheModule{{Name: "m", Services: []string{"none"}}},
		Size:    f.Size, StorageClass: f.StorageClass, AccessMode: f.AccessMode}
	if !probe.Valid() {
		return nil, ErrCacheFillConfiguration
	}
	return f, nil
}

// ErrCacheFillConfiguration refuses an invalid automated cache setting.
var ErrCacheFillConfiguration = errors.New("invalid dependency cache automation configuration")
