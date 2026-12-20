package podtransport

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
)

// The trusted resolution stage of a candidate's dependency overlay (epic
// #1035 step 2, docs/operations/dependency-cache.md#candidate-overlays). The
// verifier only requests it: it creates one PipelineRun of the reviewed
// catalog pipeline in the CI namespace and reads that run back. The run
// resolves the given coordinates through the repository manager, and its
// sealer tasks, under their own account, hand the filled volume over to the
// verifier namespace as the sealed overlay claim. The chart's admission
// policy ai-sdlc-verifier-dependency-overlay-runs admits exactly the shape
// built here.
const (
	CINamespace                    = "ai-sdlc-ci"
	DependencyOverlayPipeline      = "ai-sdlc-maven-dependency-overlay"
	DependencyOverlaySealerAccount = "ai-sdlc-ci-overlay-sealer"
	ciRunnerAccount                = "ai-sdlc-ci-runner"
	// MavenSettingsConfigMap is the repository manager's consumer contract
	// (docs/operations/repository-manager.md).
	MavenSettingsConfigMap = "ai-sdlc-maven-settings"
	// DependencyOverlayRunSeconds bounds one resolution run (Tekton's
	// pipeline timeout).
	DependencyOverlayRunSeconds = 900
)

// DependencyOverlayRequest is one overlay to resolve: its key
// (project.DependencyOverlayKey), the artifacts parameter
// (project.OverlayArtifactsParam) and the installation's work claim settings,
// which the admission policy also pins.
type DependencyOverlayRequest struct {
	Key          string
	Artifacts    string
	Size         string
	StorageClass string
	AccessMode   string
	// PlatformDependencies is the dependency list of a BOM or platform
	// version move (project.PlatformDependencies), or "". The resolve task
	// writes its own minimal POM from it and resolves it with the pinned
	// dependency plugin only (issue #1499). The parameter is sent only when
	// set, so other runs keep their shape.
	PlatformDependencies string
}

// DependencyOverlayRunState is what the verifier reads back from a run.
type DependencyOverlayRunState int

const (
	// The run is still going, or could not be read this time.
	OverlayRunPending DependencyOverlayRunState = iota
	// The run finished without success, or no longer exists: no overlay
	// will come from it.
	OverlayRunFailed
	// The run succeeded: the overlay claim is sealed.
	OverlayRunSucceeded
)

var (
	overlayRunName = regexp.MustCompile(`^deps-overlay-[a-f0-9]{32}-[a-f0-9]{6}$`)
	// Gi only, 1-999: the canonical form Kubernetes serializes a quantity
	// in, so the admission policy's string comparison holds.
	overlaySize      = regexp.MustCompile(`^[1-9][0-9]{0,2}Gi$`)
	overlayClassName = regexp.MustCompile(`^([a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?)?$`)
	digest64         = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// Valid reports whether the request has the shape the admission policy
// admits.
func (r DependencyOverlayRequest) Valid() bool {
	return digest64.MatchString(r.Key) && project.ValidOverlayArtifactsParam(r.Artifacts) && overlaySize.MatchString(r.Size) &&
		overlayClassName.MatchString(r.StorageClass) && (r.AccessMode == "ReadWriteOnce" || r.AccessMode == "ReadWriteMany") &&
		project.ValidPlatformDependenciesParam(r.PlatformDependencies)
}

// DependencyOverlayRun builds the PipelineRun for a request under name, or
// nil for an invalid request or name.
func DependencyOverlayRun(r DependencyOverlayRequest, name string) map[string]any {
	if !r.Valid() || !overlayRunName.MatchString(name) || name[len("deps-overlay-"):len("deps-overlay-")+32] != r.Key[:32] {
		return nil
	}
	sealer := func(task string) map[string]any {
		return map[string]any{"pipelineTaskName": task, "serviceAccountName": DependencyOverlaySealerAccount,
			"podTemplate": map[string]any{"automountServiceAccountToken": true}}
	}
	param := func(name, value string) map[string]any { return map[string]any{"name": name, "value": value} }
	params := []any{param("overlay-key", r.Key), param("artifacts", r.Artifacts), param("claim-size", r.Size),
		param("storage-class", r.StorageClass), param("access-mode", r.AccessMode)}
	if r.PlatformDependencies != "" {
		params = append(params, param("platform-dependencies", r.PlatformDependencies))
	}
	return map[string]any{
		"apiVersion": "tekton.dev/v1",
		"kind":       "PipelineRun",
		"metadata":   map[string]any{"name": name, "namespace": CINamespace},
		"spec": map[string]any{
			"pipelineRef": map[string]any{"name": DependencyOverlayPipeline},
			"params":      params,
			"timeouts":    map[string]any{"pipeline": (time.Duration(DependencyOverlayRunSeconds) * time.Second).String()},
			// The catalog's restricted pod security, as every catalog run
			// sets it (fsGroup lets the non-root resolve step write the
			// claim on any storage; on OpenShift the SCC assigns it);
			// Tekton merges it into the sealer tasks' templates.
			"taskRunTemplate": map[string]any{"serviceAccountName": ciRunnerAccount,
				"podTemplate": map[string]any{"automountServiceAccountToken": false, "securityContext": tektontasks.PodSecurityContext()}},
			"taskRunSpecs": []any{sealer("prepare"), sealer("seal")},
			"workspaces": []any{
				map[string]any{"name": "overlay", "persistentVolumeClaim": map[string]any{"claimName": project.DependencyOverlayClaimName(r.Key)}},
				map[string]any{"name": "maven-settings", "configMap": map[string]any{"name": MavenSettingsConfigMap}},
			},
		},
	}
}

// RequestDependencyOverlay creates a resolution run for the request and
// returns its name. A fresh random suffix names every request, so a failed
// earlier run of the same key never blocks a new one; the sealer reuses the
// key's work claim.
func (client *Client) RequestDependencyOverlay(ctx context.Context, r DependencyOverlayRequest) (string, error) {
	if client == nil || client.http == nil || client.config == nil || !r.Valid() {
		return "", ErrTransport
	}
	suffix := make([]byte, 3)
	if _, err := rand.Read(suffix); err != nil {
		return "", ErrTransport
	}
	name := "deps-overlay-" + r.Key[:32] + "-" + hex.EncodeToString(suffix)
	body, err := json.Marshal(DependencyOverlayRun(r, name))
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

// DependencyOverlayRun reads a resolution run's state. A run that no longer
// exists is failed; any other unreadable answer is pending (the caller's
// bound decides).
func (client *Client) DependencyOverlayRunState(ctx context.Context, name string) DependencyOverlayRunState {
	if client == nil || client.http == nil || client.config == nil || !overlayRunName.MatchString(name) {
		return OverlayRunFailed
	}
	return client.pipelineRunState(ctx, name)
}

// pipelineRunState reads the Succeeded condition of a CI PipelineRun the
// caller named and validated.
func (client *Client) pipelineRunState(ctx context.Context, name string) DependencyOverlayRunState {
	state, _ := client.pipelineRunCondition(ctx, name)
	return state
}

// pipelineRunCondition reads a run's state and its Succeeded condition's
// reason ("" when absent, unreadable or the run no longer exists).
func (client *Client) pipelineRunCondition(ctx context.Context, name string) (DependencyOverlayRunState, string) {
	status, raw, err := client.ciRequest(ctx, http.MethodGet, name, nil)
	switch {
	case err != nil:
		return OverlayRunPending, ""
	case status == http.StatusNotFound:
		return OverlayRunFailed, ""
	case status != http.StatusOK:
		return OverlayRunPending, ""
	}
	var run struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Status struct {
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
				Reason string `json:"reason"`
			} `json:"conditions"`
		} `json:"status"`
	}
	if json.Unmarshal(raw, &run) != nil || run.Metadata.Name != name {
		return OverlayRunPending, ""
	}
	for _, c := range run.Status.Conditions {
		if c.Type != "Succeeded" {
			continue
		}
		switch c.Status {
		case "True":
			return OverlayRunSucceeded, c.Reason
		case "False":
			return OverlayRunFailed, c.Reason
		}
	}
	return OverlayRunPending, ""
}

// ciRequest is one bounded request for the CI namespace's PipelineRuns with
// the client's identity and no redirects.
func (client *Client) ciRequest(ctx context.Context, method, name string, body []byte) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	endpoint := client.base + "/apis/tekton.dev/v1/namespaces/" + CINamespace + "/pipelineruns"
	if name != "" {
		endpoint += "/" + name
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, nil, ErrTransport
	}
	req.Header.Set("Accept", "application/json")
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if client.config.BearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+client.config.BearerToken)
	}
	response, err := client.http.Do(req)
	if err != nil {
		return 0, nil, ErrTransport
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 256*1024+1))
	if err != nil || len(raw) > 256*1024 {
		return 0, nil, ErrTransport
	}
	if response.StatusCode == http.StatusForbidden {
		return response.StatusCode, nil, ErrPermission
	}
	return response.StatusCode, raw, nil
}
