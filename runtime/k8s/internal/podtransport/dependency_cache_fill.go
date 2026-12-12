package podtransport

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
)

// The automated refresh and seal of a base dependency cache (issue #1057,
// docs/operations/dependency-cache.md#automated-refresh-and-seal). When a
// verification finds no sealed deps-<key> for its base key, the verifier
// only requests the fill: it creates one PipelineRun of the reviewed catalog
// pipeline in the CI namespace and reads that run back. The run checks out
// the verification's pinned base revision, fills the work claim deps-<key>
// for the manifest's tekton.modules through the repository manager (no-tests
// resolution, flat layout), and its sealer tasks, under their own account,
// hand the filled volume over to the verifier namespace as the sealed cache.
// The chart's admission policy ai-sdlc-verifier-dependency-cache-runs admits
// exactly the shape built here.
const (
	DependencyCachePipeline      = "ai-sdlc-maven-dependency-cache"
	DependencyCacheSealerAccount = "ai-sdlc-ci-cache-sealer"
	// DependencyCacheRunSeconds bounds one fill run (Tekton's pipeline
	// timeout): several modules, each resolved through the repository
	// manager. It may outlast a verification's wait; the cache it seals then
	// serves the next verification of the key.
	DependencyCacheRunSeconds = 3600
	// MaxDependencyCacheModules is the number of module slots of the
	// pipeline (pipeline-maven-dependency-cache.yaml).
	MaxDependencyCacheModules = 8
	// dependencyCacheSourceSize is the fresh checkout claim of a run.
	dependencyCacheSourceSize = "4Gi"
)

// DependencyCacheModule is one manifest tekton.modules entry the fill
// covers, with its reviewed services and Maven arguments.
type DependencyCacheModule struct {
	Name      string
	Services  []string
	MavenArgs []string
	// Browser adds the fill in the browser image (the module's build-test
	// runs in the -browser pipelines).
	Browser bool
}

// DependencyCacheRequest is one base cache to fill and seal: its dependency
// key, the repository and the trusted revision to fill from (the
// verification's pinned base-branch head), the modules in name order, and
// the installation's work claim settings, which the admission policy pins.
type DependencyCacheRequest struct {
	Key          string
	Repository   string
	Revision     string
	Modules      []DependencyCacheModule
	Size         string
	StorageClass string
	AccessMode   string
}

var (
	cacheRunName    = regexp.MustCompile(`^deps-cache-[a-f0-9]{32}-[a-f0-9]{6}$`)
	cacheRepository = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	cacheRevision   = regexp.MustCompile(`^[a-f0-9]{40}$`)
	// The maven-dependencies Task's module rule: a relative directory.
	cacheModule = regexp.MustCompile(`^[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*$`)
)

func validCacheModule(m DependencyCacheModule) bool {
	if len(m.Name) > 200 || !cacheModule.MatchString(m.Name) || len(m.Services) == 0 ||
		!project.TektonServiceList(m.Services) || !project.TektonMavenArgs(m.MavenArgs) {
		return false
	}
	if m.Name == "." {
		return true
	}
	for _, segment := range strings.Split(m.Name, "/") {
		if segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

// Valid reports whether the request has the shape the admission policies
// admit: 1 to MaxDependencyCacheModules modules in strictly ascending name
// order (the chart renders the manifest's modules in that order).
func (r DependencyCacheRequest) Valid() bool {
	if !digest64.MatchString(r.Key) || !cacheRepository.MatchString(r.Repository) || !cacheRevision.MatchString(r.Revision) ||
		len(r.Modules) < 1 || len(r.Modules) > MaxDependencyCacheModules || !overlaySize.MatchString(r.Size) ||
		!overlayClassName.MatchString(r.StorageClass) || (r.AccessMode != "ReadWriteOnce" && r.AccessMode != "ReadWriteMany") {
		return false
	}
	for i, m := range r.Modules {
		if !validCacheModule(m) || (i > 0 && r.Modules[i-1].Name >= m.Name) {
			return false
		}
	}
	return true
}

// DependencyCacheRun builds the PipelineRun for a request under name, or nil
// for an invalid request or name. Slot n carries the n-th module; unused
// slots keep their pipeline defaults (skipped).
func DependencyCacheRun(r DependencyCacheRequest, name string) map[string]any {
	if !r.Valid() || !cacheRunName.MatchString(name) || name[len("deps-cache-"):len("deps-cache-")+32] != r.Key[:32] {
		return nil
	}
	sealer := func(task string) map[string]any {
		return map[string]any{"pipelineTaskName": task, "serviceAccountName": DependencyCacheSealerAccount,
			"podTemplate": map[string]any{"automountServiceAccountToken": true}}
	}
	param := func(name string, value any) map[string]any { return map[string]any{"name": name, "value": value} }
	params := []any{param("cache-key", r.Key), param("repository", r.Repository), param("revision", r.Revision),
		param("claim-size", r.Size), param("storage-class", r.StorageClass), param("access-mode", r.AccessMode)}
	for i, m := range r.Modules {
		slot := strconv.Itoa(i + 1)
		args := make([]any, len(m.MavenArgs))
		for j, arg := range m.MavenArgs {
			args[j] = arg
		}
		params = append(params, param("module-"+slot, m.Name), param("services-"+slot, strings.Join(m.Services, ",")),
			param("maven-args-"+slot, args), param("browser-"+slot, strconv.FormatBool(m.Browser)))
	}
	return map[string]any{
		"apiVersion": "tekton.dev/v1",
		"kind":       "PipelineRun",
		"metadata":   map[string]any{"name": name, "namespace": CINamespace},
		"spec": map[string]any{
			"pipelineRef": map[string]any{"name": DependencyCachePipeline},
			"params":      params,
			"timeouts":    map[string]any{"pipeline": (time.Duration(DependencyCacheRunSeconds) * time.Second).String()},
			// The catalog's restricted pod security, as every catalog run
			// sets it; the checkout and the fills run as the token-free
			// runner.
			"taskRunTemplate": map[string]any{"serviceAccountName": ciRunnerAccount,
				"podTemplate": map[string]any{"automountServiceAccountToken": false, "securityContext": tektontasks.PodSecurityContext()}},
			"taskRunSpecs": []any{sealer("prepare"), sealer("seal")},
			"workspaces": []any{
				map[string]any{"name": "source", "volumeClaimTemplate": tektontasks.WorkspaceClaimTemplate(dependencyCacheSourceSize)},
				map[string]any{"name": "maven-cache", "persistentVolumeClaim": map[string]any{"claimName": project.DependencyClaimName(r.Key)}},
			},
		},
	}
}

// RequestDependencyCache creates a fill run for the request and returns its
// name. A fresh random suffix names every request, so a failed earlier run of
// the same key never blocks a new one; the sealer reuses the key's work
// claim, and of overlapping runs of one key only the oldest fills.
func (client *Client) RequestDependencyCache(ctx context.Context, r DependencyCacheRequest) (string, error) {
	if client == nil || client.http == nil || client.config == nil || !r.Valid() {
		return "", ErrTransport
	}
	suffix := make([]byte, 3)
	if _, err := rand.Read(suffix); err != nil {
		return "", ErrTransport
	}
	name := "deps-cache-" + r.Key[:32] + "-" + hex.EncodeToString(suffix)
	body, err := json.Marshal(DependencyCacheRun(r, name))
	if err != nil {
		return "", ErrTransport
	}
	status, _, err := client.ciRequest(ctx, http.MethodPost, "", body)
	if err != nil {
		return "", err
	}
	if status != http.StatusCreated {
		return "", ErrTransport
	}
	return name, nil
}

// DependencyCacheRunState reads a fill run's state, like
// DependencyOverlayRunState: a run that no longer exists is failed, any
// other unreadable answer is pending.
func (client *Client) DependencyCacheRunState(ctx context.Context, name string) DependencyOverlayRunState {
	if client == nil || client.http == nil || client.config == nil || !cacheRunName.MatchString(name) {
		return OverlayRunFailed
	}
	return client.pipelineRunState(ctx, name)
}

// DependencyCacheRunRetryable reports whether a failed fill run may be
// requested again (issue #1178): only when Tekton reports reason "Failed",
// one of its tasks failed. That covers transient causes (a checkout's DNS
// or network failure, an unreachable repository manager) and also
// deterministic ones the run's state cannot tell apart (a Maven failure),
// which the caller's attempt bound limits. A run that no longer exists,
// timed out, was cancelled, or that Tekton refused before running a task (a
// missing pipeline or task, a validation, parameter or workspace failure) is
// not retried: a new run would fail the same way.
func (client *Client) DependencyCacheRunRetryable(ctx context.Context, name string) bool {
	if client == nil || client.http == nil || client.config == nil || !cacheRunName.MatchString(name) {
		return false
	}
	state, reason := client.pipelineRunCondition(ctx, name)
	return state == OverlayRunFailed && RetryableRunReason(reason)
}

// RetryableRunReason is the reason rule of DependencyCacheRunRetryable.
func RetryableRunReason(reason string) bool {
	return reason == "Failed"
}
