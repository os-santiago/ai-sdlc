package verificationflow

import (
	"context"
	"errors"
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

// fillDependencyCache requests the automated fill of the base cache and
// waits, at most budget, until its claim is sealed. It reports whether the
// cache is sealed; on false (the run failed, the wait ended, the request was
// refused or an effect is no longer authorized) the verification keeps
// today's dependencies-unavailable stop. fence is checked before the
// request; renew keeps the verification claim while waiting and stops the
// wait when it fails.
//
// The run is not a verification effect: it writes nothing the verification
// owns, its cache serves every later verification of the same base key, it
// may outlast this wait and seal for the next one, and the sealer's
// collection removes superseded caches and old runs.
func fillDependencyCache(ctx context.Context, api cacheAPI, request podtransport.DependencyCacheRequest, budget time.Duration, fence, renew func() error) bool {
	if !request.Valid() {
		return false
	}
	return awaitSealed(ctx, budget, fence, renew,
		func(ctx context.Context) bool { return api.CheckDependencyCache(ctx, request.Key) == nil },
		func(ctx context.Context) (string, error) { return api.RequestDependencyCache(ctx, request) },
		api.DependencyCacheRunState)
}

// awaitSealed is the bounded request-and-wait both trusted stages share:
// when the claim is not sealed yet, it requests one run under current
// authority and polls every overlayPoll, renewing the verification claim,
// until the claim is sealed (true), the run failed or no longer exists, the
// budget ends or the claim cannot be renewed (false). A run that succeeded
// without sealing (it yielded to an older run of the key, which holds the
// work claim) does not end the wait.
func awaitSealed(ctx context.Context, budget time.Duration, fence, renew func() error, sealed func(context.Context) bool,
	request func(context.Context) (string, error), state func(context.Context, string) podtransport.DependencyOverlayRunState) bool {
	if budget < overlayPoll {
		return false
	}
	if sealed(ctx) {
		return true
	}
	if fence() != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	name, err := request(ctx)
	if err != nil {
		return false
	}
	ticker := time.NewTicker(overlayPoll)
	defer ticker.Stop()
	finished := false
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
		if renew() != nil {
			return false
		}
		if sealed(ctx) {
			return true
		}
		if finished {
			continue
		}
		switch state(ctx, name) {
		case podtransport.OverlayRunFailed:
			return false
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
