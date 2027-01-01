package repositorytests

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

func formatPod() Pod {
	p := testPod()
	p.Run, p.VerificationID, p.FormatID = RunFormat, "", "format-"+strings.Repeat("7", 64)
	p.Verification.Format = &project.Format{Command: []string{"gofmt", "-w", "."}, TimeoutSeconds: 60}
	p.Verification.Dependencies = &project.Dependencies{CachePath: "/deps", KeyGlobs: []string{"go.mod"}, OverlayPath: "/deps-overlay"}
	p.Verification.Services = []project.Service{postgres()}
	p.DependencyCache = project.DependencyClaimName(strings.Repeat("1", 64))
	return p
}

func TestFormatPodRunsTheFormatterOfflineWithTheVerificationBoundsAndCache(t *testing.T) {
	p := formatPod()
	if err := p.Verification.Validate(); err != nil {
		t.Fatal(err)
	}
	config, name := p.Names()
	if config != "format-"+strings.Repeat("7", 32)+"-inputs" || name != "format-"+strings.Repeat("7", 32) {
		t.Fatal("names", config, name)
	}
	w, err := CompilePod(p)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(w.Pod)
	if strings.Contains(string(raw), "gofmt") {
		t.Fatal("the formatter reached the pod spec")
	}
	meta := w.Pod["metadata"].(map[string]any)
	if meta["labels"].(map[string]any)["ai-sdlc.io/component"] != "candidate-format" || meta["annotations"].(map[string]any)["ai-sdlc.io/command"] != p.FormatID {
		t.Fatal("metadata", meta)
	}
	spec := w.Pod["spec"].(map[string]any)
	if spec["runtimeClassName"] != p.RuntimeClass || spec["hostNetwork"] != false || spec["automountServiceAccountToken"] != false ||
		spec["activeDeadlineSeconds"] != float64(project.RunOverheadSeconds+120) || spec["dnsPolicy"] != "None" {
		t.Fatal("spec", spec)
	}
	if inits := spec["initContainers"].([]any); len(inits) != 2 {
		t.Fatal("a format pod starts no service sidecar", len(inits))
	}
	tests := spec["containers"].([]any)[0].(map[string]any)
	command := tests["command"].([]any)
	if len(command) != 6 || command[1] != "format" || command[4] != p.SourceSHA || command[5] != p.TreeSHA256 {
		t.Fatal("runner command", command)
	}
	if tests["image"] != p.Verification.Image || tests["resources"].(map[string]any)["limits"].(map[string]any)["memory"] != p.Verification.Memory {
		t.Fatal("the formatter must run in the verification image and bounds", tests)
	}
	mounts, _ := json.Marshal(tests["volumeMounts"])
	volumes, _ := json.Marshal(spec["volumes"])
	if !strings.Contains(string(mounts), `"mountPath":"/deps","name":"dependencies","readOnly":true`) ||
		!strings.Contains(string(mounts), `"mountPath":"/deps-overlay","name":"dependency-overlay","readOnly":true`) ||
		!strings.Contains(string(volumes), `"claimName":"`+p.DependencyCache+`","readOnly":true`) ||
		!strings.Contains(string(volumes), `{"emptyDir":{"sizeLimit":"1Mi"},"name":"dependency-overlay"}`) {
		t.Fatal("dependency mounts", string(mounts), string(volumes))
	}
}

func TestFormatPodRefusesMismatchedIdentities(t *testing.T) {
	for name, change := range map[string]func(*Pod){
		"no formatter":       func(p *Pod) { p.Verification.Format = nil },
		"verification id":    func(p *Pod) { p.VerificationID = "verification-" + strings.Repeat("9", 64) },
		"bad format id":      func(p *Pod) { p.FormatID = "format-xyz" },
		"overlay claim":      func(p *Pod) { p.DependencyOverlay = project.DependencyOverlayClaimName(strings.Repeat("2", 64)) },
		"summarize":          func(p *Pod) { p.Summarize = true },
		"format id on a run": func(p *Pod) { p.Run = RunCandidate; p.VerificationID = "verification-" + strings.Repeat("9", 64) },
	} {
		p := formatPod()
		change(&p)
		if _, err := CompilePod(p); err == nil {
			t.Fatal("compiled", name)
		}
	}
	if DeadlineSeconds(RunFormat, formatPod().Verification) != project.RunOverheadSeconds+120 || LedgerKind(RunFormat) != "format" {
		t.Fatal("format deadline or kind")
	}
}
