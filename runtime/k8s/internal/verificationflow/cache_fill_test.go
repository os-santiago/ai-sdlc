package verificationflow

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

func cacheFillFixture() *CacheFill {
	return &CacheFill{Size: "8Gi", AccessMode: "ReadWriteOnce", Wait: 20 * time.Minute}
}

func cacheManifest() project.Manifest {
	return project.Manifest{Tekton: &project.Tekton{Modules: map[string]project.TektonModule{
		"rest-villains": {Services: []string{"postgres"}, MavenArgs: []string{"-Dtest=!*IT"}, Browser: true},
		"rest-heroes":   {Services: []string{"none"}},
	}}}
}

func cacheBase() workspacebundle.Bundle {
	return workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("c", 40),
		Files: []workspacebundle.File{{Path: "pom.xml", Mode: 0o644, Data: []byte(overlayBasePOM)}}}
}

// The fill covers the manifest's modules in name order (the order the chart
// pins), from the verification's pinned revision, for the base tree's key.
func TestCacheRequestFillsTheManifestModulesAtTheBaseRevision(t *testing.T) {
	v := dependencyVerification()
	base := cacheBase()
	key, _ := treeDependencyKey(v, base)
	request, ok := cacheRequest(cacheFillFixture(), cacheManifest(), v, base, "os-santiago/quarkus-super-heroes", strings.Repeat("c", 40))
	want := podtransport.DependencyCacheRequest{Key: key, Repository: "os-santiago/quarkus-super-heroes", Revision: strings.Repeat("c", 40),
		Modules: []podtransport.DependencyCacheModule{
			{Name: "rest-heroes", Services: []string{"none"}},
			{Name: "rest-villains", Services: []string{"postgres"}, MavenArgs: []string{"-Dtest=!*IT"}, Browser: true}},
		Size: "8Gi", AccessMode: "ReadWriteOnce"}
	if !ok || !reflect.DeepEqual(request, want) {
		t.Fatal(ok, request)
	}
	tooMany := project.Manifest{Tekton: &project.Tekton{Modules: map[string]project.TektonModule{}}}
	for i := 0; i <= podtransport.MaxDependencyCacheModules; i++ {
		tooMany.Tekton.Modules[string(rune('a'+i))] = project.TektonModule{Services: []string{"none"}}
	}
	noDeps := dependencyVerification()
	noDeps.Dependencies = nil
	for label, c := range map[string]struct {
		f        *CacheFill
		m        project.Manifest
		v        project.Verification
		revision string
	}{
		"off":          {nil, cacheManifest(), v, strings.Repeat("c", 40)},
		"no tekton":    {cacheFillFixture(), project.Manifest{}, v, strings.Repeat("c", 40)},
		"no modules":   {cacheFillFixture(), project.Manifest{Tekton: &project.Tekton{}}, v, strings.Repeat("c", 40)},
		"too many":     {cacheFillFixture(), tooMany, v, strings.Repeat("c", 40)},
		"no deps":      {cacheFillFixture(), cacheManifest(), noDeps, strings.Repeat("c", 40)},
		"bad revision": {cacheFillFixture(), cacheManifest(), v, "main"},
	} {
		if _, ok := cacheRequest(c.f, c.m, c.v, base, "os-santiago/quarkus-super-heroes", c.revision); ok {
			t.Error("requested", label)
		}
	}
}

func TestCacheBudgetLeavesTheRunsTheirDeadline(t *testing.T) {
	v := dependencyVerification()
	now := time.Now()
	f := cacheFillFixture()
	if got := cacheBudget(f, v, now.Add(3*time.Hour), now); got != f.Wait {
		t.Fatal("configured wait", got)
	}
	expires := now.Add(f.Wait)
	if got := cacheBudget(f, v, expires, now); got != runsBudget(v, expires, now) || got >= f.Wait {
		t.Fatal("expiry", got)
	}
	if cacheBudget(nil, v, now.Add(time.Hour), now) != 0 {
		t.Fatal("off")
	}
}

type fakeCacheAPI struct {
	sealedAfter int // checks before the claim reads sealed; -1 never
	checks      int
	requests    []podtransport.DependencyCacheRequest
	requestErr  error
	states      []podtransport.DependencyOverlayRunState
	polls       int
}

func (f *fakeCacheAPI) CheckDependencyCache(context.Context, string) error {
	f.checks++
	if f.sealedAfter >= 0 && f.checks > f.sealedAfter {
		return nil
	}
	return podtransport.ErrTransport
}

func (f *fakeCacheAPI) RequestDependencyCache(_ context.Context, r podtransport.DependencyCacheRequest) (string, error) {
	f.requests = append(f.requests, r)
	return "deps-cache-" + r.Key[:32] + "-000000", f.requestErr
}

func (f *fakeCacheAPI) DependencyCacheRunState(context.Context, string) podtransport.DependencyOverlayRunState {
	f.polls++
	if len(f.states) == 0 {
		return podtransport.OverlayRunPending
	}
	state := f.states[0]
	if len(f.states) > 1 {
		f.states = f.states[1:]
	}
	return state
}

// The verifier waits (bounded) for the fill instead of stopping at once, and
// keeps the dependencies-unavailable stop on a failure or timeout.
func TestFillDependencyCacheWaitsBoundedAndFailsSafe(t *testing.T) {
	defer func(poll time.Duration) { overlayPoll = poll }(overlayPoll)
	overlayPoll = time.Millisecond
	request, _ := cacheRequest(cacheFillFixture(), cacheManifest(), dependencyVerification(), cacheBase(), "a/b", strings.Repeat("c", 40))
	ok := func() error { return nil }
	stopped := func() error { return errors.New("stopped") }
	succeeded := podtransport.OverlayRunSucceeded
	for label, c := range map[string]struct {
		api           *fakeCacheAPI
		budget        time.Duration
		fence, renew  func() error
		want          bool
		wantRequested bool
	}{
		// Sealed meanwhile (another verification's run): no new run.
		"sealed":       {&fakeCacheAPI{sealedAfter: 0}, time.Minute, ok, ok, true, false},
		"sealed later": {&fakeCacheAPI{sealedAfter: 3}, time.Minute, ok, ok, true, true},
		"run failed":   {&fakeCacheAPI{sealedAfter: -1, states: []podtransport.DependencyOverlayRunState{podtransport.OverlayRunPending, podtransport.OverlayRunFailed}}, time.Minute, ok, ok, false, true},
		// A run that yielded to an older run of the key succeeds without
		// sealing: the wait goes on for the older run's seal.
		"busy then sealed": {&fakeCacheAPI{sealedAfter: 6, states: []podtransport.DependencyOverlayRunState{succeeded}}, time.Minute, ok, ok, true, true},
		"busy unsealed":    {&fakeCacheAPI{sealedAfter: -1, states: []podtransport.DependencyOverlayRunState{succeeded}}, 50 * time.Millisecond, ok, ok, false, true},
		"timeout":          {&fakeCacheAPI{sealedAfter: -1}, 50 * time.Millisecond, ok, ok, false, true},
		"no budget":        {&fakeCacheAPI{sealedAfter: -1}, 0, ok, ok, false, false},
		"refused":          {&fakeCacheAPI{sealedAfter: -1, requestErr: podtransport.ErrPermission}, time.Minute, ok, ok, false, true},
		"fence":            {&fakeCacheAPI{sealedAfter: -1}, time.Minute, stopped, ok, false, false},
		"renewal":          {&fakeCacheAPI{sealedAfter: 5}, time.Minute, ok, stopped, false, true},
	} {
		started := time.Now()
		got := fillDependencyCache(context.Background(), c.api, request, c.budget, c.fence, c.renew)
		if got != c.want || (len(c.api.requests) == 1) != c.wantRequested || len(c.api.requests) > 1 {
			t.Errorf("%s: sealed %v, requests %d", label, got, len(c.api.requests))
		}
		if c.wantRequested && !reflect.DeepEqual(c.api.requests[0], request) {
			t.Error(label, "request changed", c.api.requests[0])
		}
		if label == "busy then sealed" && c.api.polls != 1 {
			t.Error(label, "the run was read again after it finished", c.api.polls)
		}
		if time.Since(started) > 10*time.Second {
			t.Error(label, "unbounded")
		}
	}
	api := &fakeCacheAPI{sealedAfter: -1}
	bad := request
	bad.Revision = "main"
	if fillDependencyCache(context.Background(), api, bad, time.Minute, ok, ok) || api.checks+len(api.requests) != 0 {
		t.Fatal("invalid request used")
	}
}

func TestParseCacheFill(t *testing.T) {
	env := func(values map[string]string) func(string) string {
		return func(k string) string { return values[k] }
	}
	enabled := map[string]string{"AI_SDLC_DEPENDENCY_CACHE_AUTO": "fill", "AI_SDLC_DEPENDENCY_CACHE_AUTO_SIZE": "8Gi",
		"AI_SDLC_DEPENDENCY_CACHE_AUTO_ACCESS_MODE": "ReadWriteOnce", "AI_SDLC_DEPENDENCY_CACHE_AUTO_WAIT_SECONDS": "1200"}
	f, err := ParseCacheFill(env(enabled))
	if err != nil || *f != (CacheFill{Size: "8Gi", AccessMode: "ReadWriteOnce", Wait: 20 * time.Minute}) {
		t.Fatal(f, err)
	}
	for _, off := range []string{"", "false"} {
		if f, err := ParseCacheFill(env(map[string]string{"AI_SDLC_DEPENDENCY_CACHE_AUTO": off})); f != nil || err != nil {
			t.Fatal("off", off, f, err)
		}
	}
	for key, bad := range map[string]string{"AI_SDLC_DEPENDENCY_CACHE_AUTO": "true", "AI_SDLC_DEPENDENCY_CACHE_AUTO_SIZE": "1024Mi",
		"AI_SDLC_DEPENDENCY_CACHE_AUTO_ACCESS_MODE": "ReadWriteOncePod", "AI_SDLC_DEPENDENCY_CACHE_AUTO_STORAGE_CLASS": "Bad",
		"AI_SDLC_DEPENDENCY_CACHE_AUTO_WAIT_SECONDS": "3601"} {
		values := map[string]string{}
		for k, v := range enabled {
			values[k] = v
		}
		values[key] = bad
		if f, err := ParseCacheFill(env(values)); f != nil || err == nil {
			t.Error("accepted", key, bad)
		}
	}
	for _, seconds := range []string{"", "59", "x", "18446744074", "-600"} {
		values := map[string]string{}
		for k, v := range enabled {
			values[k] = v
		}
		values["AI_SDLC_DEPENDENCY_CACHE_AUTO_WAIT_SECONDS"] = seconds
		if _, err := ParseCacheFill(env(values)); err == nil {
			t.Error("accepted wait", seconds)
		}
	}
}
