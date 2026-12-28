package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

func TestProjectInstallationCompilerBindsOnlyTheInstallationRepository(t *testing.T) {
	m, err := authority.Bootstrap("example/service", "ai-sdlc-production")
	if err != nil {
		t.Fatal(err)
	}
	manifest := map[string]any{"version": project.ManifestVersion, "repository": "example/service", "baseBranch": "main",
		"verification": map[string]any{"image": "registry.example/go@sha256:" + strings.Repeat("a", 64), "command": []string{"sh", "-c", "go vet ./... && go test ./... > <report>"},
			"timeoutSeconds": 300, "cpu": "2", "memory": "2Gi", "ephemeralStorage": "1Gi", "network": "none",
			"result": map[string]any{"exitCode": true}, "repeat": 1, "testGlobs": []string{"**/*_test.go"}},
		"publication": map[string]any{"allow": []string{"**/*.go"}, "maxChangedFiles": 5, "maxChangedBytes": 65536, "maxFileBytes": 32768},
		"merge":       map[string]any{"rulesetID": 1, "required": []any{map[string]any{"context": "ci", "appID": 1}}, "strictChecks": true, "resolveThreads": true, "humanApprovals": 0}}
	raw, _ := json.Marshal(map[string]any{"policy": m.Policy, "manifest": manifest})
	var out bytes.Buffer
	if err := compileProjectInstallation(bytes.NewReader(raw), &out); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Version, ManifestJSON, ManifestSHA256 string
	}
	if json.Unmarshal(out.Bytes(), &result) != nil || result.Version != "ai-sdlc.project-installation/v1" {
		t.Fatal("output", out.String())
	}
	parsed, err := project.ParseManifest([]byte(result.ManifestJSON))
	if err != nil || parsed.Digest() != result.ManifestSHA256 || strings.Contains(out.String(), `\u00`) {
		t.Fatal("canonical manifest with shell metacharacters must round-trip", err, out.String())
	}
	// A toolchain variable naming the generator's writable volumes is refused with a clear error.
	manifest["generation"] = map[string]any{"toolchain": map[string]any{"root": "/usr/local/go", "path": []string{"bin"}}}
	manifest["verification"].(map[string]any)["env"] = map[string]string{"GOCACHE": "/workspaces/cache"}
	raw, _ = json.Marshal(map[string]any{"policy": m.Policy, "manifest": manifest})
	if err := compileProjectInstallation(bytes.NewReader(raw), &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "/workspaces or /scratch") {
		t.Fatal("writable toolchain value not named", err)
	}
	// So is one that outgrows its bound once relocated to the worker's copy.
	manifest["generation"] = map[string]any{"toolchain": map[string]any{"root": "/go", "path": []string{"bin"}}}
	manifest["verification"].(map[string]any)["env"] = map[string]string{"GOPATH": strings.TrimSuffix(strings.Repeat("/go/x:", 170), ":")}
	raw, _ = json.Marshal(map[string]any{"policy": m.Policy, "manifest": manifest})
	if err := compileProjectInstallation(bytes.NewReader(raw), &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "once the toolchain root is relocated") {
		t.Fatal("relocated length not named", err)
	}
	delete(manifest, "generation")
	delete(manifest["verification"].(map[string]any), "env")
	// A reactor selection with a per-module dependency cache is refused with
	// the per-module form named, so the installer can show it.
	verification := manifest["verification"].(map[string]any)
	command := verification["command"]
	verification["command"] = []string{"mvn", "-o", "-pl", "rest-villains", "test"}
	verification["dependencies"] = map[string]any{"cachePath": "/deps", "keyGlobs": []string{"**/pom.xml"}}
	raw, _ = json.Marshal(map[string]any{"policy": m.Policy, "manifest": manifest})
	if err := compileProjectInstallation(bytes.NewReader(raw), &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "-f <module>/pom.xml") {
		t.Fatal("reactor selection not named", err)
	}
	verification["command"] = command
	delete(verification, "dependencies")
	manifest["repository"] = "example/other"
	raw, _ = json.Marshal(map[string]any{"policy": m.Policy, "manifest": manifest})
	if compileProjectInstallation(bytes.NewReader(raw), &bytes.Buffer{}) == nil {
		t.Fatal("manifest for another repository compiled")
	}
	raw, _ = json.Marshal(map[string]any{"policy": m.Policy, "manifest": manifest, "extra": true})
	if compileProjectInstallation(bytes.NewReader(raw), &bytes.Buffer{}) == nil {
		t.Fatal("unknown request field accepted")
	}
}

func TestProjectInstallationCompilerRefusesReferenceRepositories(t *testing.T) {
	m, err := authority.Bootstrap(project.Saferus, "ai-sdlc-production")
	if err != nil {
		t.Fatal(err)
	}
	reference, _ := project.Builtin(project.Saferus)
	raw, _ := json.Marshal(map[string]any{"policy": m.Policy, "manifest": reference})
	if compileProjectInstallation(bytes.NewReader(raw), &bytes.Buffer{}) == nil {
		t.Fatal("a manifest for a reference repository compiled")
	}
}

func TestVerifierQuotaCoversThreeConcurrentRuns(t *testing.T) {
	m := project.Manifest{Verification: &project.Verification{CPU: "500m", Memory: "512Mi"}}
	quota, err := verifierQuota(m)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"requests.cpu": "1560m", "requests.memory": "1632Mi", "limits.cpu": "2100m", "limits.memory": "1728Mi"}
	for k, v := range want {
		if quota[k] != v {
			t.Fatal(k, quota[k], v)
		}
	}
	// Each run's pod also requests and limits every manifest service.
	m.Verification.Services = []project.Service{{CPU: "250m", Memory: "256Mi"}, {CPU: "1", Memory: "1Gi"}}
	quota, err = verifierQuota(m)
	if err != nil {
		t.Fatal(err)
	}
	want = map[string]string{"requests.cpu": "5310m", "requests.memory": "5472Mi", "limits.cpu": "5850m", "limits.memory": "5568Mi"}
	for k, v := range want {
		if quota[k] != v {
			t.Fatal("with services", k, quota[k], v)
		}
	}
	if q, err := verifierQuota(project.Manifest{}); err != nil || q != nil {
		t.Fatal("a manifest without verification needs no quota")
	}
}

// A refused manifest names the field and its bound, so the installer can show
// the operator why (issue #1839), and never quotes a manifest string value.
func TestProjectInstallationCompilerNamesTheRefusedField(t *testing.T) {
	m, err := authority.Bootstrap("example/service", "ai-sdlc-production")
	if err != nil {
		t.Fatal(err)
	}
	verification := map[string]any{"image": "registry.example/go@sha256:" + strings.Repeat("a", 64), "command": []string{"go", "test", "./..."},
		"timeoutSeconds": 1200, "cpu": "2", "memory": "2Gi", "ephemeralStorage": "1Gi", "network": "none",
		"result": map[string]any{"exitCode": true}, "repeat": 1, "testGlobs": []string{"**/*_test.go"}}
	manifest := map[string]any{"version": project.ManifestVersion, "repository": "example/service", "baseBranch": "main",
		"verification": verification,
		"publication":  map[string]any{"allow": []string{"**/*.go"}, "maxChangedFiles": 5, "maxChangedBytes": 65536, "maxFileBytes": 32768},
		"merge":        map[string]any{"rulesetID": 1, "required": []any{map[string]any{"context": "ci", "appID": 1}}, "strictChecks": true, "resolveThreads": true, "humanApprovals": 0}}
	compile := func() error {
		raw, _ := json.Marshal(map[string]any{"policy": m.Policy, "manifest": manifest})
		return compileProjectInstallation(bytes.NewReader(raw), &bytes.Buffer{})
	}
	if err := compile(); err == nil || err.Error() != "invalid project manifest: verification.timeoutSeconds 1200 is outside 30..600" {
		t.Fatal("timeout refusal not named", err)
	}
	verification["timeoutSeconds"] = 600
	secret := "ghp_" + strings.Repeat("S", 36)
	verification["env"] = map[string]string{"API_TOKEN": secret + "\x01"}
	if err := compile(); err == nil || !strings.Contains(err.Error(), "verification.env.API_TOKEN holds a control or format character") ||
		strings.Contains(err.Error(), secret) {
		t.Fatal("env refusal not named, or the value echoed", err)
	}
	delete(verification, "env")
	manifest["repository"] = "example/other"
	if err := compile(); err == nil || err.Error() != "project manifest does not match the installation repository" {
		t.Fatal("repository mismatch message changed", err)
	}
}
