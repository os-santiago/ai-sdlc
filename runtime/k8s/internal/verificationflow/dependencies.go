package verificationflow

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// dependencyStop names why a manifest with verification.dependencies could
// not use a cache. Both stop the verification before any effect.
type dependencyStop string

const (
	// The base tree's dependency key could not be computed.
	stopDependencyKey dependencyStop = "dependencies-key"
	// No sealed, bound cache claim exists for the key: fill and seal the
	// cache for the base revision (docs/operations/dependency-cache.md), or,
	// with the automated refresh (CacheFill), it was not sealed within the
	// bounded wait.
	stopDependencyUnavailable dependencyStop = "dependencies-unavailable"
)

func (s dependencyStop) Error() string { return string(s) }

// dependencyCache returns the sealed cache claim the runs mount, or "" for a
// manifest without dependencies. The key covers only the base tree: the
// cross tree adds test files, and the only key-file change a candidate can
// make without being refused as a harness change is a dependency version
// update of a pom.xml (repositorytests.Change.VersionOnly), whose new
// releases come from its overlay (dependencyOverlay) or not at all.
func dependencyCache(ctx context.Context, client *podtransport.Client, v project.Verification, base workspacebundle.Bundle) (string, error) {
	if v.Dependencies == nil {
		return "", nil
	}
	key, ok := treeDependencyKey(v, base)
	if !ok {
		return "", stopDependencyKey
	}
	if client.CheckDependencyCache(ctx, key) != nil {
		return "", stopDependencyUnavailable
	}
	return project.DependencyClaimName(key), nil
}

func treeDependencyKey(v project.Verification, tree workspacebundle.Bundle) (string, bool) {
	files := make([]project.DependencyFile, 0, len(tree.Files))
	for _, f := range tree.Files {
		files = append(files, project.DependencyFile{Path: f.Path, Data: f.Data})
	}
	return v.DependencyKey(files)
}

// dependencyOverlay returns the sealed overlay claim the candidate run mounts
// at dependencies.overlayPath, or "". It is the interface to the trusted
// resolution stage (epic #1035 step 2), which resolves a candidate's
// dependency version update through the repository manager without running
// candidate code and seals the releases it fetched as the claim
// project.DependencyOverlayClaimName(project.DependencyOverlayKey(base key,
// candidate key)) in the verifier namespace, labelled and annotated like a
// cache.
//
// An overlay is optional: without overlayPath, without a key-file change,
// or without a sealed, bound claim (also when the claim cannot be read), the
// candidate runs with the base cache only, so a release missing from it
// fails offline and the candidate is refused (candidate-failed). That is the
// safe side, so a missing overlay never stops the verification.
func dependencyOverlay(ctx context.Context, client *podtransport.Client, v project.Verification, base, candidate workspacebundle.Bundle) string {
	if v.Dependencies == nil || v.Dependencies.OverlayPath == "" {
		return ""
	}
	baseKey, ok := treeDependencyKey(v, base)
	if !ok {
		return ""
	}
	candidateKey, ok := treeDependencyKey(v, candidate)
	if !ok {
		return ""
	}
	key, ok := project.DependencyOverlayKey(baseKey, candidateKey)
	if !ok || client.CheckDependencyOverlay(ctx, key) != nil {
		return ""
	}
	return project.DependencyOverlayClaimName(key)
}

// OverlayResolution configures the trusted resolution of candidate overlays
// (AI_SDLC_DEPENDENCY_OVERLAY, docs/operations/dependency-cache.md#candidate-overlays).
// Nil keeps the read-only behaviour above: the verifier only mounts an
// overlay that already exists.
type OverlayResolution struct {
	// Size, StorageClass and AccessMode are the work claim settings the
	// chart pins in the admission policy.
	Size, StorageClass, AccessMode string
	// Wait bounds how long a verification waits for the sealed overlay.
	Wait time.Duration
}

// Bounds of the overlay wait.
const (
	// MaxOverlayWait bounds OverlayResolution.Wait. The chart's default
	// (1200 s) covers one resolution run (DependencyOverlayRunSeconds, 900
	// s) and its wait for the CI namespace's one fetch pod.
	MaxOverlayWait = 30 * time.Minute
	// overlayReserve is kept for the runs after the wait, on top of their
	// own deadlines.
	overlayReserve = 2 * time.Minute
)

// overlayPoll is the wait's polling interval (a variable for tests).
var overlayPoll = 5 * time.Second

// overlayAPI is what the resolution needs of the Kubernetes API.
type overlayAPI interface {
	CheckDependencyOverlay(ctx context.Context, key string) error
	RequestDependencyOverlay(ctx context.Context, r podtransport.DependencyOverlayRequest) (string, error)
	DependencyOverlayRunState(ctx context.Context, name string) podtransport.DependencyOverlayRunState
}

// overlayRequest returns the overlay a candidate needs resolved, or ok false
// when none is: no overlayPath, no key-file change, or no change to a new
// release of a literal coordinate (project.DependencyOverlayArtifacts). The
// coordinates come only from the dependency version changes the trees
// computed between the base POMs and the candidate's (each one a change that
// is nothing but a version update), never from the candidate's code. A BOM
// or platform move also carries that candidate POM's dependency list
// (platformDependencies).
func overlayRequest(r *OverlayResolution, v project.Verification, trees repositorytests.Trees) (podtransport.DependencyOverlayRequest, bool) {
	if r == nil || v.Dependencies == nil || v.Dependencies.OverlayPath == "" {
		return podtransport.DependencyOverlayRequest{}, false
	}
	var changes []project.DependencyVersionChange
	var platformPOMs []string
	for _, c := range trees.Changes {
		if c.VersionOnly {
			changes = append(changes, c.DependencyVersions...)
			if project.OverlayNeedsPOM(c.DependencyVersions) {
				platformPOMs = append(platformPOMs, c.Path)
			}
		}
	}
	artifacts, ok := project.DependencyOverlayArtifacts(changes)
	if !ok || len(artifacts) == 0 {
		return podtransport.DependencyOverlayRequest{}, false
	}
	baseKey, ok := treeDependencyKey(v, trees.Baseline)
	if !ok {
		return podtransport.DependencyOverlayRequest{}, false
	}
	candidateKey, ok := treeDependencyKey(v, trees.Candidate)
	if !ok {
		return podtransport.DependencyOverlayRequest{}, false
	}
	key, ok := project.DependencyOverlayKey(baseKey, candidateKey)
	if !ok {
		return podtransport.DependencyOverlayRequest{}, false
	}
	request := podtransport.DependencyOverlayRequest{Key: key, Artifacts: project.OverlayArtifactsParam(artifacts),
		Size: r.Size, StorageClass: r.StorageClass, AccessMode: r.AccessMode, PlatformDependencies: platformDependencies(trees.Candidate, platformPOMs)}
	return request, request.Valid()
}

// platformDependencies returns the PlatformDependencies parameter (issue
// #1499): the dependency list (project.PlatformDependencies) of the one
// candidate pom.xml whose accepted version changes move a BOM import or a
// platform plugin (project.OverlayNeedsPOM), or "" when no pom.xml or more
// than one does, or its list cannot be built. Without it the overlay holds
// only the coordinates, so a version only the BOM names is missing offline
// and the candidate fails (the safe side). Only coordinates leave the
// verifier: the overlay never reads the candidate POM, and no plugin the
// candidate selects runs there.
func platformDependencies(candidate workspacebundle.Bundle, paths []string) string {
	if len(paths) != 1 {
		return ""
	}
	for _, f := range candidate.Files {
		if f.Path == paths[0] {
			if list, ok := project.PlatformDependencies(f.Data); ok {
				return list
			}
		}
	}
	return ""
}

// overlayBudget is how long the verification may wait for an overlay: the
// configured wait, but never so long that the runs that follow (their
// deadline plus a reserve) would outlive the command.
func overlayBudget(r *OverlayResolution, v project.Verification, expires time.Time, now time.Time) time.Duration {
	if r == nil {
		return 0
	}
	return min(r.Wait, MaxOverlayWait, runsBudget(v, expires, now))
}

// runsBudget is the time left before the command expires once the runs'
// own deadline and a reserve are kept for them.
func runsBudget(v project.Verification, expires, now time.Time) time.Duration {
	runs := time.Duration(0)
	for _, run := range repositorytests.RunNames() {
		runs = max(runs, time.Duration(repositorytests.DeadlineSeconds(run, v))*time.Second)
	}
	return expires.Sub(now) - runs - overlayReserve
}

// resolveDependencyOverlay requests the trusted resolution of a candidate's
// overlay and waits, at most budget, until its claim is sealed. It returns
// the claim, or "" when the run fails, the wait ends, the request is refused
// or an effect is no longer authorized: the candidate then runs without an
// overlay, so a release missing from the base cache fails offline (the safe
// side). fence is checked before the request; renew keeps the verification
// claim while waiting and stops the wait when it fails.
//
// The run is not a verification effect: it writes nothing the verification
// owns, its overlay serves every later verification of the same base and
// candidate key files, and the sealer's collection removes old runs and
// overlays.
func resolveDependencyOverlay(ctx context.Context, api overlayAPI, request podtransport.DependencyOverlayRequest, budget time.Duration, fence, renew func() error) string {
	if !request.Valid() {
		return ""
	}
	sealed := awaitSealed(ctx, budget, fence, renew,
		func(ctx context.Context) bool { return api.CheckDependencyOverlay(ctx, request.Key) == nil },
		func(ctx context.Context) (string, error) { return api.RequestDependencyOverlay(ctx, request) },
		api.DependencyOverlayRunState, sealRetry{})
	if !sealed {
		return ""
	}
	return project.DependencyOverlayClaimName(request.Key)
}

// ErrOverlayConfiguration refuses an invalid overlay resolution setting.
var ErrOverlayConfiguration = errors.New("invalid dependency overlay resolution configuration")

// ParseOverlayResolution reads the overlay resolution settings the chart
// renders: AI_SDLC_DEPENDENCY_OVERLAY is "resolve" (enabled) or unset or
// "false" (nil, the read-only check), with AI_SDLC_DEPENDENCY_OVERLAY_SIZE,
// _STORAGE_CLASS (empty: the default class), _ACCESS_MODE and _WAIT_SECONDS.
func ParseOverlayResolution(getenv func(string) string) (*OverlayResolution, error) {
	switch getenv("AI_SDLC_DEPENDENCY_OVERLAY") {
	case "", "false":
		return nil, nil
	case "resolve":
	default:
		return nil, ErrOverlayConfiguration
	}
	seconds, err := strconv.Atoi(getenv("AI_SDLC_DEPENDENCY_OVERLAY_WAIT_SECONDS"))
	// The range is checked on the seconds, before the conversion could
	// overflow.
	if err != nil || seconds < 60 || seconds > int(MaxOverlayWait/time.Second) {
		return nil, ErrOverlayConfiguration
	}
	r := &OverlayResolution{Size: getenv("AI_SDLC_DEPENDENCY_OVERLAY_SIZE"), StorageClass: getenv("AI_SDLC_DEPENDENCY_OVERLAY_STORAGE_CLASS"),
		AccessMode: getenv("AI_SDLC_DEPENDENCY_OVERLAY_ACCESS_MODE"), Wait: time.Duration(seconds) * time.Second}
	probe := podtransport.DependencyOverlayRequest{Key: strings.Repeat("0", 64), Artifacts: "a:b:1:jar", Size: r.Size, StorageClass: r.StorageClass, AccessMode: r.AccessMode}
	if !probe.Valid() {
		return nil, ErrOverlayConfiguration
	}
	return r, nil
}
