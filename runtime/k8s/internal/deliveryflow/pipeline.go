package deliveryflow

import (
	"errors"
	"net/netip"
	"regexp"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
)

// The reviewed image pipeline (runtime/k8s/deploy/tekton-ci/ci,
// pipeline-maven-image.yaml) and its interface. This adapter is the only
// place that knows its parameter and result names; it mirrors
// tools/tekton_ci_run.py maven_image.
const (
	ImagePipeline     = "ai-sdlc-maven-image"
	sandboxedTask     = "build-test"
	paramRepository   = "repository"
	paramRevision     = "revision"
	paramModule       = "module"
	paramPath         = "path"
	paramBaseImage    = "base-image"
	paramRegistry     = "registry-address"
	resultCommit      = "commit"
	resultSummary     = "summary"
	resultImage       = "image"
	pipelineTimeout   = "1h0m0s"
	sourceClaimSize   = "4Gi"
	revisionLabelName = "org.opencontainers.image.revision"
)

// ErrPipeline refuses a run request or outcome outside the reviewed shape.
var ErrPipeline = errors.New("image pipeline request or outcome outside the reviewed shape")

var (
	sha40       = regexp.MustCompile(`^[0-9a-f]{40}$`)
	sha256Hex   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	repoPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	dnsLabel    = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
)

// ImageRequest is one build of one module at one merged revision.
type ImageRequest struct {
	// Name is the PipelineRun name, derived from the delivery run, so the
	// journal names the object before it exists.
	Name       string
	RunID      string
	Repository string
	Revision   string
	// Module names the image repository (a DNS label).
	Module string
	// Path is the module directory the pipeline builds: a tekton.modules
	// key, "." for a root module (project.DeliveryModule.Source). Empty:
	// Module.
	Path string
	// BaseImage is the manifest's runtime base, pinned by digest in Registry.
	BaseImage string
	// Registry is the pinned delivery registry (host:port, cluster DNS, for
	// zot; host[:port][/path] for internal and external).
	Registry string
	// RegistryMode is the registry's mode (zero value: zot).
	RegistryMode project.RegistryMode
	// RegistryAddress is, for zot, the registry Service's cluster IP and
	// port: CI pods have no DNS for it, so the push task dials it directly.
	// For internal and external it is the registry's host[:port] itself,
	// which the rewritten push task requires exactly
	// (tools/delivery_registry.py tekton_params).
	RegistryAddress string
	// RuntimeClass is the sandbox class of the offline build-test task.
	RuntimeClass string
}

// PipelineRunName derives the PipelineRun name of a delivery run.
func PipelineRunName(runID string) string {
	return "delivery-" + strings.TrimPrefix(runID, "delivery-")[:24]
}

// directory is the module directory the pipeline builds.
func (r ImageRequest) directory() string {
	if r.Path != "" {
		return r.Path
	}
	return r.Module
}

func (r ImageRequest) validate() error {
	if !dnsLabel.MatchString(r.Name) || len(r.Name) > 40 || !strings.HasPrefix(r.RunID, "delivery-") || !repoPattern.MatchString(r.Repository) ||
		!sha40.MatchString(r.Revision) || !dnsLabel.MatchString(r.Module) || !project.TektonTargetPath(r.directory(), true) || r.Registry == "" || !strings.HasPrefix(r.BaseImage, r.Registry+"/") ||
		!strings.Contains(r.BaseImage, "@sha256:") || !r.validAddress() || !executor.ValidRuntimeClass(r.RuntimeClass) {
		return ErrPipeline
	}
	return nil
}

// validAddress: zot dials an IPv4 address and port; internal and external
// name the registry host of their valid pinned registry.
func (r ImageRequest) validAddress() bool {
	switch r.RegistryMode {
	case "", project.RegistryZot:
		address, err := netip.ParseAddrPort(r.RegistryAddress)
		return err == nil && address.Addr().Is4() && address.Port() != 0
	case project.RegistryInternal, project.RegistryExternal:
		return project.ValidRegistryFor(r.RegistryMode, r.Registry) && r.RegistryAddress == project.RegistryHost(r.Registry)
	}
	return false
}

// PipelineRun renders the request: the reviewed pipeline by reference,
// the token-free runner account, restricted pods, the offline sandbox (no name resolution) and
// the candidate quota class on build-test, a fresh source claim and the
// repository's own Maven cache read-only. Admission in ai-sdlc-ci refuses
// any other shape.
func (r ImageRequest) PipelineRun() (map[string]any, error) {
	if r.validate() != nil {
		return nil, ErrPipeline
	}
	pod := map[string]any{"automountServiceAccountToken": false, "securityContext": tektontasks.PodSecurityContext()}
	sandboxed := tektontasks.SandboxedPodTemplate(r.RuntimeClass, pod)
	param := func(name, value string) map[string]any { return map[string]any{"name": name, "value": value} }
	label := strings.Trim(strings.ReplaceAll(strings.ToLower(r.Repository), "/", "."), "._-")
	if len(label) > 63 {
		label = strings.Trim(label[:63], "._-")
	}
	return map[string]any{
		"apiVersion": "tekton.dev/v1", "kind": "PipelineRun",
		"metadata": map[string]any{
			"name": r.Name, "namespace": tektontasks.Namespace,
			"labels": map[string]any{"app.kubernetes.io/part-of": "ai-sdlc", "ai-sdlc.io/pipeline": ImagePipeline,
				"ai-sdlc.io/repository": label, "ai-sdlc.io/revision": r.Revision, "ai-sdlc.io/target": r.Module,
				"ai-sdlc.io/delivery-run": strings.TrimPrefix(r.RunID, "delivery-")[:40]},
			"annotations": map[string]any{"ai-sdlc.io/repository": r.Repository, "ai-sdlc.io/target": r.Module},
		},
		"spec": map[string]any{
			"pipelineRef": map[string]any{"name": ImagePipeline},
			"params": []any{param(paramRepository, r.Repository), param(paramRevision, r.Revision), param(paramModule, r.Module),
				param(paramPath, r.directory()), param(paramBaseImage, r.BaseImage), param(paramRegistry, r.RegistryAddress)},
			"timeouts":        map[string]any{"pipeline": pipelineTimeout},
			"taskRunTemplate": map[string]any{"serviceAccountName": tektontasks.ServiceAccount, "podTemplate": pod},
			"taskRunSpecs":    []any{map[string]any{"pipelineTaskName": sandboxedTask, "podTemplate": sandboxed}},
			"workspaces": []any{
				map[string]any{"name": "source", "volumeClaimTemplate": tektontasks.WorkspaceClaimTemplate(sourceClaimSize)},
				map[string]any{"name": "maven-cache", "persistentVolumeClaim": map[string]any{
					"claimName": tektontasks.CacheClaim(strings.ToLower(r.Repository)), "readOnly": true}},
			},
		},
	}, nil
}

// ImageOutcome is a finished image run.
type ImageOutcome struct {
	Name, UID string
	Succeeded bool
	Commit    string
	Image     string
	// Passed is the build's own verdict (Maven exit code 0).
	Passed bool
}

// ObserveImageRun reads a PipelineRun: (false, nil) while it runs, the
// bounded outcome once it finished, ErrPipeline for any other shape.
func ObserveImageRun(object map[string]any) (ImageOutcome, bool, error) {
	run := unstructured.Unstructured{Object: object}
	conditions, _, _ := unstructured.NestedSlice(object, "status", "conditions")
	status := ""
	for _, entry := range conditions {
		if condition, ok := entry.(map[string]any); ok && condition["type"] == "Succeeded" {
			status, _ = condition["status"].(string)
		}
	}
	if status != "True" && status != "False" {
		return ImageOutcome{}, false, nil
	}
	outcome := ImageOutcome{Name: run.GetName(), UID: string(run.GetUID()), Succeeded: status == "True"}
	results, _, _ := unstructured.NestedSlice(object, "status", "results")
	var summary string
	for _, entry := range results {
		result, _ := entry.(map[string]any)
		value, ok := result["value"].(string)
		if !ok || len(value) > tektontasks.MaxResultBytes {
			return ImageOutcome{}, true, ErrPipeline
		}
		switch result["name"] {
		case resultCommit:
			outcome.Commit = value
		case resultImage:
			outcome.Image = value
		case resultSummary:
			summary = value
		}
	}
	if summary != "" {
		parsed, err := tektontasks.ParseMavenSummary(summary)
		if err != nil {
			return ImageOutcome{}, true, ErrPipeline
		}
		outcome.Passed = parsed.Passed()
	}
	return outcome, true, nil
}

// ImageDigest returns the hex digest of a reference pinned by digest in
// repository (registry/module), or "" when image is anything else.
func ImageDigest(image, repository string) string {
	prefix := repository + "@sha256:"
	if !strings.HasPrefix(image, prefix) || !sha256Hex.MatchString(strings.TrimPrefix(image, prefix)) {
		return ""
	}
	return strings.TrimPrefix(image, prefix)
}

// digestOf returns the sha256 hex of any image reference or image ID that
// ends in sha256:<hex>, or "".
func digestOf(reference string) string {
	i := strings.LastIndex(reference, "sha256:")
	if i < 0 || !sha256Hex.MatchString(reference[i+len("sha256:"):]) {
		return ""
	}
	return reference[i+len("sha256:"):]
}

// validPort reports a TCP port.
func validPort(port string) bool {
	n, err := strconv.Atoi(port)
	return err == nil && n > 0 && n < 65536 && strconv.Itoa(n) == port
}
