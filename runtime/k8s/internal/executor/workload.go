package executor

import (
	"encoding/json"
	"fmt"
	"regexp"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

var namespacePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
var imagePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9./:_-]*@sha256:[a-f0-9]{64}$`)
var runtimeClassPattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

// DefaultRuntimeClass is the sandbox RuntimeClass the local kind installer
// provides. Other platforms configure their standard sandbox class instead
// (for example gvisor or kata); there is no unsandboxed alternative.
const DefaultRuntimeClass = "ai-sdlc-offline"

// ValidRuntimeClass accepts a Kubernetes RuntimeClass name (DNS-1123
// subdomain). The name is installation configuration, never request or model
// content; an empty name is rejected rather than meaning "no sandbox".
func ValidRuntimeClass(name string) bool {
	return len(name) <= 253 && runtimeClassPattern.MatchString(name)
}

// Workload is a pure compiler output. No API client, admission decision, RBAC or
// provider authority is created here. A trusted controller must bind this exact
// template, resulting Pod UID and immutable inputs to its durable assignment.
type Workload struct {
	ConfigMap map[string]any `json:"configMap"`
	Pod       map[string]any `json:"pod"`
}

// ValidatePlacement rejects mutable image references and malformed scope.
func ValidatePlacement(namespace, workerImage, mailboxImage string) error {
	if !namespacePattern.MatchString(namespace) || len(workerImage) > 512 || len(mailboxImage) > 512 || !imagePattern.MatchString(workerImage) || !imagePattern.MatchString(mailboxImage) {
		return ErrInvalid
	}
	return nil
}

// Compile renders the executor workload in the installation's sandbox
// RuntimeClass; the trusted controller supplies runtimeClass from its loaded
// installation configuration.
func Compile(namespace, workerImage, mailboxImage, runtimeClass string, assignmentRaw, profileRaw, adevRaw []byte, now time.Time) (Workload, error) {
	if ValidatePlacement(namespace, workerImage, mailboxImage) != nil || !ValidRuntimeClass(runtimeClass) {
		return Workload{}, ErrInvalid
	}
	digest := workspacebundle.Digest(assignmentRaw)
	a, err := ParseAssignment(assignmentRaw, digest, now)
	if err != nil {
		return Workload{}, err
	}
	p, err := parseWorkloadProfile(profileRaw, a.ProfileSHA256)
	if err != nil {
		return Workload{}, err
	}
	if a.Repair != nil && !RepairAllowed(a, p) {
		return Workload{}, ErrInvalid
	}
	// A reviewer never runs the repository's tests.
	if a.Toolchain != nil && p.Version != ProfileVersion {
		return Workload{}, ErrInvalid
	}
	if len(adevRaw) == 0 || len(adevRaw) > 64*1024 || workspacebundle.Digest(adevRaw) != p.ADevSHA256 {
		return Workload{}, ErrInvalid
	}
	name := fmt.Sprintf("executor-%s-%d", a.WorkItemID, a.Attempt)
	configName := "assignment-" + digest[:32]
	labels := map[string]any{"app.kubernetes.io/part-of": "ai-sdlc", "ai-sdlc.io/component": "executor", "ai-sdlc.io/work-item": a.WorkItemID}
	metadata := func(n string) map[string]any {
		return map[string]any{"name": n, "namespace": namespace, "labels": labels, "annotations": map[string]any{"ai-sdlc.io/assignment-sha256": digest, "ai-sdlc.io/authority-revision": a.AuthorityRevision}}
	}
	config := map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": metadata(configName), "immutable": true, "data": map[string]any{
		"assignment.json": string(assignmentRaw), "profile.json": string(profileRaw), "adev-profile.yaml": string(adevRaw), "scc-config.json": string(SCCToolConfiguration(p, a.Toolchain, a.Tools)),
	}}
	security := map[string]any{"runAsNonRoot": true, "runAsUser": 1000, "runAsGroup": 1000, "readOnlyRootFilesystem": true, "allowPrivilegeEscalation": false, "capabilities": map[string]any{"drop": []string{"ALL"}}}
	workspace := map[string]any{"name": "workspace", "mountPath": "/workspaces"}
	bridge := map[string]any{"name": "bridge", "mountPath": "/bridge"}
	identity := map[string]any{"name": "pod-identity", "mountPath": "/var/run/ai-sdlc/pod", "readOnly": true}
	assignment := map[string]any{"name": "assignment", "mountPath": InputDirectory, "readOnly": true}
	worker := map[string]any{"name": "worker", "image": workerImage, "imagePullPolicy": "IfNotPresent", "command": []string{"/executor", "--assignment-sha256", digest}, "securityContext": security,
		"resources":    map[string]any{"requests": map[string]any{"cpu": "100m", "memory": "128Mi"}, "limits": map[string]any{"cpu": "1", "memory": "768Mi", "ephemeral-storage": workerStorage}},
		"volumeMounts": []any{workspace, assignment, identity},
	}
	mailbox := map[string]any{"name": "mailbox", "image": mailboxImage, "imagePullPolicy": "IfNotPresent", "command": []string{"/model-mailbox", "serve", "--attempt", fmt.Sprintf("%s-%d", a.WorkItemID, a.Attempt), "--pod-uid", "$(POD_UID)", "--model", p.Model, "--max-tokens", fmt.Sprint(p.MaxTokens)}, "securityContext": security,
		"env":          []any{map[string]any{"name": "POD_UID", "valueFrom": map[string]any{"fieldRef": map[string]any{"fieldPath": "metadata.uid"}}}},
		"resources":    map[string]any{"requests": map[string]any{"cpu": "20m", "memory": "32Mi"}, "limits": map[string]any{"cpu": "500m", "memory": "256Mi", "ephemeral-storage": "128Mi"}},
		"volumeMounts": []any{workspace, bridge, assignment, identity},
	}
	if p.CallSeconds != 0 {
		mailbox["command"] = append(mailbox["command"].([]string), "--wait-seconds", fmt.Sprint(p.CallSeconds))
	}
	if ToolsEnabled(p, a.Tools) {
		mailbox["command"] = append(mailbox["command"].([]string), "--tool-calls", fmt.Sprint(p.Tools.Calls),
			"--tool-wait-seconds", fmt.Sprint(p.Tools.Seconds))
	}
	if calls := CallLimit(a); calls > 0 && p.Version == ProfileVersion {
		// The generation's call allocation (CallLimit): the mailbox ends
		// the generation on its step budget instead of sending one more.
		mailbox["command"] = append(mailbox["command"].([]string), "--model-calls", fmt.Sprint(calls))
	}
	if surface := ToolSurface(p, a.Toolchain, a.Tools); surface != "" {
		// SCC offers every tool it registers; the mailbox removes every tool
		// outside the surface from each model request.
		mailbox["command"] = append(mailbox["command"].([]string), "--tool-surface", surface)
	}
	pod := map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": metadata(name), "spec": map[string]any{
		"runtimeClassName": runtimeClass, "automountServiceAccountToken": false, "enableServiceLinks": false, "restartPolicy": "Never", "activeDeadlineSeconds": PodDeadlineSeconds(p), "terminationGracePeriodSeconds": 1,
		"hostNetwork": false, "hostPID": false, "hostIPC": false, "shareProcessNamespace": false,
		"securityContext": map[string]any{"runAsNonRoot": true, "runAsUser": 1000, "runAsGroup": 1000, "fsGroup": 1000, "seccompProfile": map[string]any{"type": "RuntimeDefault"}},
		"volumes": []any{
			// Disk-backed: the imported repository (up to the bundle's 128 MiB of
			// content) and the agent's changes are not charged to memory.
			map[string]any{"name": "workspace", "emptyDir": map[string]any{"sizeLimit": WorkspaceVolume}},
			map[string]any{"name": "bridge", "emptyDir": map[string]any{"medium": "Memory", "sizeLimit": "4Mi"}},
			map[string]any{"name": "assignment", "configMap": map[string]any{"name": configName, "defaultMode": 0444}},
			map[string]any{"name": "pod-identity", "downwardAPI": map[string]any{"items": []any{map[string]any{"path": "uid", "fieldRef": map[string]any{"fieldPath": "metadata.uid"}}}}},
		}, "containers": []any{worker, mailbox},
	}}
	if p.Version == ReviewProfileVersion {
		// The reviewer cannot mutate source even if its tool policy fails.
		worker["volumeMounts"] = []any{
			map[string]any{"name": "workspace", "mountPath": "/workspaces", "readOnly": true},
			map[string]any{"name": "review-state", "mountPath": "/review-state"}, assignment, identity,
		}
		mailbox["volumeMounts"] = []any{workspace, bridge, assignment, identity,
			map[string]any{"name": "review-state", "mountPath": "/review-state", "readOnly": true},
		}
		spec := pod["spec"].(map[string]any)
		spec["volumes"] = append(spec["volumes"].([]any), map[string]any{"name": "review-state", "emptyDir": map[string]any{"medium": "Memory", "sizeLimit": "16Mi"}})
	}
	if a.Toolchain != nil {
		// The toolchain is copied before the worker starts and mounted
		// read-only; the scratch volume holds TMPDIR and build caches. The
		// worker's disk limit covers the pod's disk volumes, so the pod is
		// evicted predictably when their sum is exceeded.
		worker["resources"] = map[string]any{"requests": map[string]any{"cpu": "100m", "memory": "128Mi"}, "limits": map[string]any{"cpu": "1", "memory": toolchainMemory, "ephemeral-storage": toolchainStorage}}
		worker["volumeMounts"] = append(worker["volumeMounts"].([]any),
			map[string]any{"name": "toolchain", "mountPath": ToolchainMount, "readOnly": true},
			map[string]any{"name": "scratch", "mountPath": ScratchDirectory})
		spec := pod["spec"].(map[string]any)
		spec["volumes"] = append(spec["volumes"].([]any), toolchainVolumes()...)
		spec["initContainers"] = toolchainInitContainers(a.Toolchain, mailboxImage, security)
		spec["activeDeadlineSeconds"] = PodDeadlineSeconds(p) + ToolchainStartSeconds
	}
	// JSON round-trip also gives independent objects; callers cannot accidentally
	// mutate shared nested maps through a sibling container/config-map object.
	raw, err := json.Marshal(Workload{config, pod})
	if err != nil {
		return Workload{}, ErrInvalid
	}
	var result Workload
	if json.Unmarshal(raw, &result) != nil {
		return Workload{}, ErrInvalid
	}
	return result, nil
}

// CallLimit is the model call allocation the model mailbox enforces for a
// generation (#957): a first attempt's Assignment.ModelCalls (a work item
// budget that keeps a repair reserve, #955) or a repair child's signed
// Repair.RemainingCalls, and 0 for any other generation, which keeps its
// profile unchanged. The mailbox serves at most that many calls and then
// publishes a CallBudget marker instead of the next request, so the
// generation ends on its step budget, exported and captured, before the
// controller's call ledger refuses a call (which would end it without a
// candidate). SCC keeps the profile's step budget: it counts every tool as a
// step, and an agent that requests several tools per model turn (2-3 on
// average for the bundled Codex adapter and the hosted upstreams) would
// otherwise stop on a step budget clamped to one tool per call while most of
// its calls were left. An external review round keeps its own allowance and
// no limit here.
func CallLimit(a Assignment) int {
	if a.ExternalReview != nil {
		return 0
	}
	if a.Repair != nil {
		return a.Repair.RemainingCalls
	}
	return a.ModelCalls
}

// RepairAllowed reports whether a repair assignment may run under a
// generation profile: review repair's maxRepairs 1 (attempt 2 only) or the
// per-kind budget's maxRepairs 2 (attempt 2 or 3), plus the
// verificationRepair opt-in and a fenceable failure summary for a
// verification repair. The workload compiler and the launcher both apply it,
// so a verification repair never starts without its prompt block.
func RepairAllowed(a Assignment, p Profile) bool {
	if a.Repair == nil || p.Version != ProfileVersion || !p.RepairAllowed() || a.Attempt < 2 || a.Attempt > p.MaxRepairAttempt() {
		return false
	}
	if !a.Repair.Reference.Verification() {
		return true
	}
	if !p.VerificationRepair {
		return false
	}
	if a.Repair.Refusal != "" {
		_, err := RepairRefusalSection(a)
		return err == nil && a.Repair.VerificationFailure == nil
	}
	if a.Repair.VerificationFailure == nil {
		return false
	}
	_, err := VerificationFailureSection(*a.Repair.VerificationFailure)
	return err == nil
}
