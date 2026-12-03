package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

// A merged record of a manifest-installed repository verifies only when the
// process's project scope names that repository (project.Supported). The
// first live delivery of such a repository was refused as unverified because
// the controller loaded the manifest without installing it.
func TestLoadScopeInstallsTheBoundManifestAndClearsItOnRefusal(t *testing.T) {
	t.Cleanup(func() { project.SetInstalled(nil) })
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "examples", "quarkus-super-heroes-rest-villains.project.json"))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := project.ParseManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	material, err := authority.Bootstrap(manifest.Repository, "ai-sdlc-production")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	manifestPath, policyPath := filepath.Join(dir, "manifest.json"), filepath.Join(dir, "policy.json")
	if err := os.WriteFile(manifestPath, manifest.Canonical(), 0600); err != nil {
		t.Fatal(err)
	}
	write := func(p authority.Policy) {
		t.Helper()
		encoded, _ := json.Marshal(p)
		if err := os.WriteFile(policyPath, encoded, 0600); err != nil {
			t.Fatal(err)
		}
	}
	policy := material.Policy
	policy.ProjectSHA256 = manifest.Digest()
	write(policy)
	project.SetInstalled(nil)
	if project.Supported(manifest.Repository) {
		t.Fatal("fixture: the repository must not be a built-in reference")
	}
	installed, err := loadScope(policyPath, manifestPath)
	if err != nil || installed.Repository != manifest.Repository || len(installed.Delivery.Modules) == 0 {
		t.Fatalf("bound scope refused: %v %+v", err, installed)
	}
	if !project.Supported(manifest.Repository) {
		t.Fatal("the bound manifest was not installed as the project scope")
	}
	// A policy that binds another manifest is refused and clears the scope.
	policy.ProjectSHA256 = "a" + manifest.Digest()[1:]
	if manifest.Digest()[0] == 'a' {
		policy.ProjectSHA256 = "b" + manifest.Digest()[1:]
	}
	write(policy)
	if _, err := loadScope(policyPath, manifestPath); err == nil {
		t.Fatal("a manifest with another digest was accepted")
	}
	if project.Supported(manifest.Repository) {
		t.Fatal("a refused reload left the previous scope installed")
	}
}
