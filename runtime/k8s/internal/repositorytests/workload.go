package repositorytests

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
	"k8s.io/apimachinery/pkg/api/resource"
)

// Fixed layout of a repository-tests pod.
const (
	SettingsDirectory = "/etc/ai-sdlc/tests"
	RunnerPath        = "/runner/repository-tests"
	// ScratchDirectory is HOME and TMPDIR; it is /tmp because many tools
	// write there regardless of TMPDIR, and the root filesystem is read-only.
	ScratchDirectory = "/tmp"
	// PullSeconds bounds scheduling, image pulls and the runner install
	// before the runner starts waiting for its marker (ReadySeconds).
	PullSeconds = 300
	// WorkspaceVolume holds the imported tree (up to the bundle's 128 MiB
	// of content and 32,768 nodes) and the build output the tests write
	// next to the sources; a multi-module build needs several times the
	// tree.
	WorkspaceVolume = "1Gi"
	runnerVolume    = "128Mi"
	// TransferMemory is the transfer sidecar's memory limit, unchanged by
	// the larger bundle bounds: its streamed import and tree check hold the
	// paths and one file, never the tree (at most about 40 MiB of heap, for
	// 16,384 paths of 1 KiB and a 4 MiB file), and the helper sets a soft
	// Go memory limit below it. The verifier quota counts it per pod.
	TransferMemory = "64Mi"
	// DependencyVolume is the read-only dependency cache volume.
	DependencyVolume = "dependencies"
	// DependencyOverlayVolume is the read-only per-candidate dependency
	// overlay volume, rendered only with dependencies.overlayPath.
	DependencyOverlayVolume = "dependency-overlay"
	// emptyOverlayVolume bounds the empty directory mounted at the overlay
	// path when no overlay applies; it is mounted read-only.
	emptyOverlayVolume = "1Mi"
	// MarginSeconds covers tree verification, the report and termination.
	MarginSeconds = 60
	// OfflineNameserver is a run pod's only nameserver: loopback, where
	// nothing answers, so name lookups fail at once (see CompilePod).
	OfflineNameserver = "127.0.0.1"
)

var (
	ErrWorkload      = errors.New("invalid repository tests workload")
	namespacePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	imagePattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9./:_-]*@sha256:[a-f0-9]{64}$`)
	uuidPattern      = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
	verificationID   = regexp.MustCompile(`^verification-[a-f0-9]{64}$`)
	formatID         = regexp.MustCompile(`^format-[a-f0-9]{64}$`)
)

// Runs of one verification. Each is one pod; the candidate pod runs the
// command Repeat times, each time on a fresh copy of the verified tree.
const (
	RunBaseline  = "baseline"
	RunCross     = "cross"
	RunCandidate = "candidate"
)

// RunFormat is the format step's single run (issue #1512): the manifest's
// formatter on an exported candidate, before the candidate is captured. It
// is not one of the verification's RunNames; its pod is named by a FormatID,
// not a verification command.
const RunFormat = "format"

// RunNames lists the runs in order.
func RunNames() []string { return []string{RunBaseline, RunCross, RunCandidate} }

// LedgerKind is the verification effect kind (and resource name suffix) of a
// run's pod: the cross run executes the candidate's tests on the base code.
func LedgerKind(run string) string {
	switch run {
	case RunBaseline:
		return "baseline"
	case RunCross:
		return "tests"
	case RunCandidate:
		return "candidate"
	case RunFormat:
		return "format"
	}
	return ""
}

// Repetitions is how many times a run executes the command.
func Repetitions(run string, v project.Verification) int {
	if run == RunCandidate {
		return v.Repeat
	}
	return 1
}

// Pod is one run of the three-tree verification. Names derive from the
// signed verification command, so they fit the verifier's effect ledger.
type Pod struct {
	Namespace      string
	MailboxImage   string // provides the static runner (copied by an init container) and workspace-transfer
	RuntimeClass   string // installation sandbox RuntimeClass; required
	VerificationID string // verification-<sha256> of the signed command
	// FormatID (format-<sha256>) names the format run's pod instead of a
	// verification command: exactly one of the two is set, FormatID
	// exactly for RunFormat.
	FormatID     string
	WorkItemID   string
	Run          string // RunNames
	SourceSHA    string
	TreeSHA256   string
	Verification project.Verification
	// DependencyCache is the sealed dependency cache claim
	// (project.DependencyClaimName of the base tree's key) when the manifest
	// declares verification.dependencies, and empty otherwise.
	DependencyCache string
	// DependencyOverlay is the sealed overlay claim
	// (project.DependencyOverlayClaimName) the candidate run mounts at
	// verification.dependencies.overlayPath, or empty: then, and on every
	// other run, an empty read-only directory is mounted there.
	DependencyOverlay string
	// Summarize passes SummarizeArgument to the candidate run, for
	// installations that enable verification failure summaries. Off keeps
	// every pod byte-identical.
	Summarize bool
}

// Names returns the settings ConfigMap (shared by the runs of one
// verification) and the run's pod name.
func (p Pod) Names() (config, pod string) {
	if p.Run == RunFormat {
		if p.VerificationID != "" || !formatID.MatchString(p.FormatID) {
			return "", ""
		}
		prefix := "format-" + p.FormatID[7:39]
		return prefix + "-inputs", prefix
	}
	if p.FormatID != "" || !verificationID.MatchString(p.VerificationID) || LedgerKind(p.Run) == "" {
		return "", ""
	}
	prefix := "verify-" + p.VerificationID[13:45]
	return prefix + "-inputs", prefix + "-" + LedgerKind(p.Run)
}

// command is the ID the pod's annotations name: the verification command or
// the format run.
func (p Pod) command() string {
	if p.Run == RunFormat {
		return p.FormatID
	}
	return p.VerificationID
}

// Workload is a pure compiler output: an immutable settings ConfigMap and the
// Pod. A trusted controller creates them and binds the resulting Pod UID.
type Workload struct {
	ConfigMap map[string]any `json:"configMap"`
	Pod       map[string]any `json:"pod"`
}

func (p Pod) validate() error {
	if config, _ := p.Names(); config == "" || !namespacePattern.MatchString(p.Namespace) || len(p.MailboxImage) > 512 ||
		!imagePattern.MatchString(p.MailboxImage) || !executor.ValidRuntimeClass(p.RuntimeClass) ||
		!uuidPattern.MatchString(p.WorkItemID) ||
		!workspacebundle.ValidSourceSHA(p.SourceSHA) || !workspacebundle.ValidDigest(p.TreeSHA256) ||
		p.Verification.Validate() != nil || (p.Run == RunFormat && (p.Verification.Format == nil || p.Summarize)) ||
		(p.Verification.Dependencies == nil) != (p.DependencyCache == "") ||
		(p.DependencyCache != "" && !project.ValidDependencyClaimName(p.DependencyCache)) ||
		(p.DependencyOverlay != "" && (p.Run != RunCandidate || p.Verification.Dependencies == nil || p.Verification.Dependencies.OverlayPath == "" ||
			!project.ValidDependencyOverlayClaimName(p.DependencyOverlay))) {
		return ErrWorkload
	}
	return nil
}

// Settings is the canonical verification settings document the runner reads.
func Settings(v project.Verification) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if v.Validate() != nil || enc.Encode(v) != nil {
		return nil, ErrWorkload
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// AnalyzeArgument is the runner's optional last argument for a run that also
// executes the manifest's analysis commands.
const AnalyzeArgument = "analyze"

// DiagnoseArgument is the runner's optional last argument for a run whose
// failure refuses the candidate: only then does a failed run's result line
// carry an operator-only output excerpt (Run.Diagnostic). The cross run is
// expected to fail and runs the candidate's tests, so it never gets it: its
// result line, and so CrossResultSHA256, stays free of candidate-written
// text.
const DiagnoseArgument = "diagnose"

// Diagnoses reports whether a run keeps a failed command's output excerpt:
// the baseline and the candidate (the runs that also execute any analysis),
// never the cross run.
func Diagnoses(run string) bool { return run == RunBaseline || run == RunCandidate }

// Analyzes reports whether a run executes the manifest's analysis commands:
// the baseline and the candidate do, so only new findings refuse; the cross
// run (old code, new tests) does not.
func Analyzes(run string, v project.Verification) bool {
	return v.Analysis != nil && (run == RunBaseline || run == RunCandidate)
}

// AnalysisSeconds is the time a run's analysis commands may take, 0 without.
func AnalysisSeconds(run string, v project.Verification) int {
	if !Analyzes(run, v) {
		return 0
	}
	return len(v.Analysis.Commands) * v.Analysis.TimeoutSeconds
}

// DeadlineSeconds is the pod's hard deadline for a test timeout and, with
// analysis, the analysis timeouts, and, with services, the longest service
// readiness wait.
func DeadlineSeconds(run string, v project.Verification) int {
	if run == RunFormat {
		return FormatDeadlineSeconds(v)
	}
	return PullSeconds + ReadySeconds + v.ServiceReadySeconds() + Repetitions(run, v)*v.TimeoutSeconds + AnalysisSeconds(run, v) + MarginSeconds
}

// FormatDeadlineSeconds is the format pod's hard deadline: the pull, the
// ready wait, the formatter's two runs and the margin (project.FormatSeconds);
// 0 without a format section.
func FormatDeadlineSeconds(v project.Verification) int {
	return v.FormatSeconds()
}

// CompilePod renders one offline run. The repository's command is never in
// the pod spec: it reaches the runner only through the settings ConfigMap,
// so no Kubernetes variable expansion or argument splitting applies to it.
func CompilePod(p Pod) (Workload, error) {
	if p.validate() != nil {
		return Workload{}, ErrWorkload
	}
	settings, err := Settings(p.Verification)
	if err != nil {
		return Workload{}, ErrWorkload
	}
	settingsSHA := authority.Digest(settings)
	configName, name := p.Names()
	component := "repository-tests"
	if p.Run == RunFormat {
		component = "candidate-format"
	}
	labels := map[string]any{"app.kubernetes.io/part-of": "ai-sdlc", "ai-sdlc.io/component": component, "ai-sdlc.io/work-item": p.WorkItemID}
	common := map[string]any{"ai-sdlc.io/command": p.command(), "ai-sdlc.io/settings-sha256": settingsSHA}
	podAnnotations := map[string]any{"ai-sdlc.io/run": p.Run, "ai-sdlc.io/source-sha": p.SourceSHA, "ai-sdlc.io/tree-sha256": p.TreeSHA256}
	for k, v := range common {
		podAnnotations[k] = v
	}
	// The settings are the same for every run of one verification.
	config := map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": configName, "namespace": p.Namespace, "labels": labels, "annotations": common}, "immutable": true,
		"data": map[string]any{"verification.json": string(settings)}}
	security := map[string]any{"runAsNonRoot": true, "runAsUser": 1000, "runAsGroup": 1000, "readOnlyRootFilesystem": true, "allowPrivilegeEscalation": false, "capabilities": map[string]any{"drop": []string{"ALL"}}}
	workspace := map[string]any{"name": "workspace", "mountPath": "/workspaces"}
	identity := map[string]any{"name": "pod-identity", "mountPath": "/var/run/ai-sdlc/pod", "readOnly": true}
	small := map[string]any{"requests": map[string]any{"cpu": "20m", "memory": "32Mi"}, "limits": map[string]any{"cpu": "200m", "memory": TransferMemory, "ephemeral-storage": "64Mi"}}
	// The runner volume is disk-backed: a memory-backed copy would be charged
	// to the init container's small memory limit.
	copying := map[string]any{"requests": map[string]any{"cpu": "20m", "memory": "32Mi"}, "limits": map[string]any{"cpu": "200m", "memory": "64Mi", "ephemeral-storage": "128Mi"}}
	install := map[string]any{"name": InstallRunnerContainer, "image": p.MailboxImage, "imagePullPolicy": "IfNotPresent", "command": []string{"/repository-tests", "install", RunnerPath},
		"securityContext": security, "resources": copying, "volumeMounts": []any{map[string]any{"name": "runner", "mountPath": "/runner"}},
		// The runner writes only an enumerated failure code
		// (RunnerFailureCode) to its termination message file. The path and
		// policy are the API server defaults, stated so the contract is
		// visible: File, never FallbackToLogsOnError, which would copy
		// repository output. The tests container states the same.
		"terminationMessagePath": TerminationMessagePath, "terminationMessagePolicy": "File"}
	// transfer is a native sidecar: it starts before the tests container and
	// is stopped when it exits, so the pod completes with the tests.
	transfer := map[string]any{"name": "transfer", "image": p.MailboxImage, "imagePullPolicy": "IfNotPresent", "restartPolicy": "Always", "command": []string{"/workspace-transfer", "hold", "--pod-uid", "$(POD_UID)"},
		"env":             []any{map[string]any{"name": "POD_UID", "valueFrom": map[string]any{"fieldRef": map[string]any{"fieldPath": "metadata.uid"}}}},
		"securityContext": security, "resources": small, "volumeMounts": []any{workspace, identity}}
	// The pod is evicted when its disk use exceeds the sum of its container
	// limits, so the tests container's limit also covers the shared volumes.
	disk := resource.MustParse(p.Verification.EphemeralStorage)
	disk.Add(resource.MustParse(WorkspaceVolume))
	disk.Add(resource.MustParse(runnerVolume))
	quota := map[string]any{"cpu": p.Verification.CPU, "memory": p.Verification.Memory, "ephemeral-storage": disk.String()}
	command := []string{RunnerPath, "run", SettingsDirectory + "/verification.json", ScratchDirectory, p.SourceSHA, p.TreeSHA256, fmt.Sprint(Repetitions(p.Run, p.Verification))}
	if p.Run == RunFormat {
		// The format run takes no optional argument: it never analyzes,
		// diagnoses, summarizes or locates.
		command = []string{RunnerPath, "format", SettingsDirectory + "/verification.json", ScratchDirectory, p.SourceSHA, p.TreeSHA256}
	} else if Analyzes(p.Run, p.Verification) {
		// Only manifests with analysis add the argument, so every other pod
		// renders exactly as before.
		command = append(command, AnalyzeArgument)
	}
	if Diagnoses(p.Run) {
		command = append(command, DiagnoseArgument)
	}
	if p.Summarize && Summarizes(p.Run) {
		command = append(command, SummarizeArgument)
	}
	if Locates(p.Run) {
		command = append(command, LocateArgument)
	}
	mounts := []any{workspace, identity,
		map[string]any{"name": "scratch", "mountPath": ScratchDirectory},
		map[string]any{"name": "runner", "mountPath": "/runner", "readOnly": true},
		map[string]any{"name": "settings", "mountPath": SettingsDirectory, "readOnly": true}}
	volumes := []any{
		// The imported tree is bounded by the bundle limits; the rest is
		// room for build output the tests write next to the sources.
		map[string]any{"name": "workspace", "emptyDir": map[string]any{"sizeLimit": WorkspaceVolume}},
		map[string]any{"name": "scratch", "emptyDir": map[string]any{"sizeLimit": p.Verification.EphemeralStorage}},
		map[string]any{"name": "runner", "emptyDir": map[string]any{"sizeLimit": runnerVolume}},
		map[string]any{"name": "settings", "configMap": map[string]any{"name": configName, "defaultMode": 0o444}},
		map[string]any{"name": "pod-identity", "downwardAPI": map[string]any{"items": []any{map[string]any{"path": "uid", "fieldRef": map[string]any{"fieldPath": "metadata.uid"}}}}},
	}
	if p.DependencyCache != "" {
		// The sealed cache is read-only twice: the claim is attached
		// read-only and the mount is read-only, so repository code can
		// read the prefetched dependencies but never change them for a
		// later run. Only manifests with dependencies add it, so every
		// other pod renders exactly as before.
		mounts = append(mounts, map[string]any{"name": DependencyVolume, "mountPath": p.Verification.Dependencies.CachePath, "readOnly": true})
		volumes = append(volumes, map[string]any{"name": DependencyVolume, "persistentVolumeClaim": map[string]any{"claimName": p.DependencyCache, "readOnly": true}})
		if overlay := p.Verification.Dependencies.OverlayPath; overlay != "" {
			// The overlay path always exists, so a command naming it as a
			// second tail runs the same way on every run. Only the
			// candidate run with a sealed overlay mounts the claim, again
			// read-only twice; otherwise the directory is empty.
			mounts = append(mounts, map[string]any{"name": DependencyOverlayVolume, "mountPath": overlay, "readOnly": true})
			if p.DependencyOverlay != "" {
				volumes = append(volumes, map[string]any{"name": DependencyOverlayVolume, "persistentVolumeClaim": map[string]any{"claimName": p.DependencyOverlay, "readOnly": true}})
			} else {
				volumes = append(volumes, map[string]any{"name": DependencyOverlayVolume, "emptyDir": map[string]any{"sizeLimit": emptyOverlayVolume}})
			}
		}
	}
	tests := map[string]any{"name": TestsContainer, "image": p.Verification.Image, "imagePullPolicy": "IfNotPresent",
		"command":         command,
		"securityContext": security, "resources": map[string]any{"requests": quota, "limits": quota},
		"volumeMounts":           mounts,
		"terminationMessagePath": TerminationMessagePath, "terminationMessagePolicy": "File"}
	// Services follow the transfer sidecar, so the controller's exec target
	// is up first; only manifests with services add containers or volumes,
	// so every other pod renders exactly as before.
	services, serviceVolumes := serviceSidecars(p.Verification)
	if p.Run == RunFormat {
		// A formatter needs no backing service.
		services, serviceVolumes = nil, nil
	}
	pod := map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": name, "namespace": p.Namespace, "labels": labels, "annotations": podAnnotations}, "spec": map[string]any{
		"runtimeClassName": p.RuntimeClass, "automountServiceAccountToken": false, "enableServiceLinks": false, "restartPolicy": "Never",
		"activeDeadlineSeconds": DeadlineSeconds(p.Run, p.Verification), "terminationGracePeriodSeconds": 1,
		"hostNetwork": false, "hostPID": false, "hostIPC": false, "shareProcessNamespace": false,
		// Loopback-only name resolution (issue 1198): nothing listens on
		// 127.0.0.1:53, so every lookup fails at once, as it does under a
		// no-network sandbox. A sandbox with a pod network (Kata on
		// OpenShift) would otherwise keep the cluster resolver, which the
		// namespace's deny-all policy silently drops, and a browser test
		// page with a remote image would wait past its load timeout.
		"dnsPolicy": "None", "dnsConfig": map[string]any{"nameservers": []any{OfflineNameserver}},
		"securityContext": map[string]any{"runAsNonRoot": true, "runAsUser": 1000, "runAsGroup": 1000, "fsGroup": 1000, "seccompProfile": map[string]any{"type": "RuntimeDefault"}},
		"volumes":         append(volumes, serviceVolumes...),
		"initContainers":  append([]any{install, transfer}, services...),
		"containers":      []any{tests},
	}}
	raw, err := json.Marshal(Workload{config, pod})
	if err != nil {
		return Workload{}, ErrWorkload
	}
	var result Workload
	if json.Unmarshal(raw, &result) != nil {
		return Workload{}, ErrWorkload
	}
	return result, nil
}
