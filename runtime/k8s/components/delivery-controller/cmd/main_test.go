package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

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
	// Bootstrap material starts frozen; an activated runtime is not.
	policy.Freeze = false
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
	// The dependency refresh reads the manifest's tekton modules and keyGlobs
	// and is refused for a manifest that protects no POM.
	if !slices.Equal(installed.DependencyGlobs, manifest.DependencyKeyGlobs()) || len(installed.Tekton) != len(manifest.Tekton.Modules) ||
		installed.ProtectsPOMs != manifest.ProtectsPOMs() || !installed.ProtectsPOMs {
		t.Fatalf("refresh scope: %+v", installed)
	}
	if installed.Frozen {
		t.Fatal("an unfrozen policy loaded as frozen")
	}
	// The policy freeze reaches the controller, which then claims nothing.
	policy.Freeze = true
	write(policy)
	if installed, err = loadScope(policyPath, manifestPath); err != nil || !installed.Frozen {
		t.Fatalf("frozen policy: %v %+v", err, installed.Frozen)
	}
	policy.Freeze = false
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

func TestSettingsReadTheDependencyRefreshSwitch(t *testing.T) {
	t.Setenv("AI_SDLC_DELIVERY_REGISTRY", "registry.ai-sdlc-delivery.svc.cluster.local:5000")
	for value, want := range map[string]bool{"": false, "false": false, "true": true} {
		t.Setenv("AI_SDLC_DELIVERY_DEPENDENCY_REFRESH", value)
		s, err := settings()
		if err != nil || s.DependencyRefresh != want {
			t.Fatal(value, s.DependencyRefresh, err)
		}
	}
	for _, bad := range []string{"1", "yes", "TRUE"} {
		t.Setenv("AI_SDLC_DELIVERY_DEPENDENCY_REFRESH", bad)
		if _, err := settings(); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}

func TestSettingsReadTheApprovalGate(t *testing.T) {
	t.Setenv("AI_SDLC_DELIVERY_REGISTRY", "registry.ai-sdlc-delivery.svc.cluster.local:5000")
	// Off by default, with the default deadline (held runs still expire).
	s, err := settings()
	if err != nil || s.ApprovalRequired || s.ApprovalTimeout != 24*time.Hour {
		t.Fatal(s.ApprovalRequired, s.ApprovalTimeout, err)
	}
	t.Setenv("AI_SDLC_DELIVERY_APPROVAL", "true")
	t.Setenv("AI_SDLC_DELIVERY_APPROVAL_TIMEOUT", "4h")
	if s, err = settings(); err != nil || !s.ApprovalRequired || s.ApprovalTimeout != 4*time.Hour {
		t.Fatal(s.ApprovalRequired, s.ApprovalTimeout, err)
	}
	for _, bad := range []string{"30s", "169h", "soon"} {
		t.Setenv("AI_SDLC_DELIVERY_APPROVAL_TIMEOUT", bad)
		if _, err := settings(); err == nil {
			t.Fatal("accepted timeout", bad)
		}
	}
	t.Setenv("AI_SDLC_DELIVERY_APPROVAL_TIMEOUT", "")
	for _, bad := range []string{"1", "yes", "TRUE"} {
		t.Setenv("AI_SDLC_DELIVERY_APPROVAL", bad)
		if _, err := settings(); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}

func TestSettingsReadTheRegistryMode(t *testing.T) {
	const zot = "registry.ai-sdlc-delivery.svc.cluster.local:5000"
	const internal = project.OpenShiftRegistry + "/ai-sdlc-production"
	set := func(registry, mode, insecure, address string) {
		t.Setenv("AI_SDLC_DELIVERY_REGISTRY", registry)
		t.Setenv("AI_SDLC_DELIVERY_REGISTRY_MODE", mode)
		t.Setenv("AI_SDLC_DELIVERY_REGISTRY_INSECURE", insecure)
		t.Setenv("AI_SDLC_DELIVERY_REGISTRY_ADDRESS", address)
	}
	for _, c := range []struct {
		registry, mode, insecure, address string
		want                              project.RegistryMode
		wantInsecure                      bool
	}{
		// zot is the zero mode, as before the mode existed.
		{zot, "", "", "", "", false},
		{zot, "zot", "false", "10.96.200.50:5000", "", false},
		{internal, "internal", "", "", project.RegistryInternal, false},
		{"registry.example.net/delivery", "external", "", "", project.RegistryExternal, false},
		{"registry.example.net:8443/delivery", "external", "true", "", project.RegistryExternal, true},
	} {
		set(c.registry, c.mode, c.insecure, c.address)
		s, err := settings()
		if err != nil || s.RegistryMode != c.want || s.RegistryInsecure != c.wantInsecure || s.Registry != c.registry {
			t.Error(c, s.RegistryMode, s.RegistryInsecure, err)
		}
		r := imageRegistry(s)
		if r.Registry != c.registry || r.Mode != c.want || r.Insecure != c.wantInsecure ||
			(r.CAFile != "") != (c.want == project.RegistryInternal) || (r.TokenFile != "") != (c.want == project.RegistryInternal) {
			t.Error("image registry reader", c, r)
		}
	}
	for _, c := range [][4]string{
		{zot, "local", "", ""},
		{zot, "ZOT", "", ""},
		// Each mode's registry only.
		{internal, "", "", ""},
		{internal, "external", "", ""},
		{zot, "internal", "", ""},
		{zot, "external", "", ""},
		{"registry.example.net/delivery", "", "", ""},
		{"registry.example.net/delivery", "internal", "", ""},
		{project.OpenShiftRegistry + "/kube-system", "internal", "", ""},
		// Insecure: external only, explicit port only, a boolean.
		{zot, "", "true", ""},
		{internal, "internal", "true", ""},
		{"registry.example.net/delivery", "external", "true", ""},
		{"registry.example.net:8443", "external", "yes", ""},
		// An address is zot's only, an IPv4 address and port.
		{internal, "internal", "", "10.96.200.50:5000"},
		{"registry.example.net:8443", "external", "", "registry.example.net:8443"},
		{zot, "", "", "registry.ai-sdlc-delivery.svc.cluster.local:5000"},
	} {
		set(c[0], c[1], c[2], c[3])
		if _, err := settings(); err == nil {
			t.Error("accepted", c)
		}
	}
}
