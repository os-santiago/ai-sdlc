package podtransport

import (
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
)

func withCatalogOpenShift(t *testing.T, openShift bool) {
	t.Helper()
	previous := tektontasks.PlatformOpenShift
	tektontasks.PlatformOpenShift = openShift
	t.Cleanup(func() { tektontasks.PlatformOpenShift = previous })
}

func runTemplateSecurity(t *testing.T, run map[string]any) map[string]any {
	t.Helper()
	return runSpec(run)["taskRunTemplate"].(map[string]any)["podTemplate"].(map[string]any)["securityContext"].(map[string]any)
}

// On OpenShift the dependency cache fill and overlay runs leave the UID, GID
// and fsGroup to the restricted-v2 SCC, keep the restricted fields, and are
// still admitted by the catalog and the chart policies.
func TestDependencyRunsOnOpenShiftHaveNoFixedIdentity(t *testing.T) {
	withCatalogOpenShift(t, true)
	catalog := loadCatalogPolicy(t, "ai-sdlc-ci-pipelineruns")
	cache := loadCachePolicies(t, "8Gi", "", "ReadWriteOnce")["ai-sdlc-verifier-dependency-cache-runs"]
	overlay := loadOverlayPolicies(t, "2Gi", "", "ReadWriteOnce")["ai-sdlc-verifier-dependency-overlay-runs"]
	for name, c := range map[string]struct {
		run   map[string]any
		chart celPolicy
	}{"cache": {cacheRunObject(t), cache}, "overlay": {overlayRunObject(t), overlay}} {
		security := runTemplateSecurity(t, c.run)
		for _, key := range []string{"runAsUser", "runAsGroup", "fsGroup"} {
			if _, fixed := security[key]; fixed {
				t.Fatal(name, "fixed identity on OpenShift:", key)
			}
		}
		if security["runAsNonRoot"] != true || security["seccompProfile"].(map[string]any)["type"] != "RuntimeDefault" {
			t.Fatal(name, "restricted fields lost", security)
		}
		r := celRequest{operation: "CREATE", resource: "pipelineruns", namespace: CINamespace, username: verifierSA, object: c.run}
		if got, chart := celVerdict(t, catalog, r), celVerdict(t, c.chart, r); got != "admit" || chart != "admit" {
			t.Fatal(name, "OpenShift run refused", got, chart)
		}
	}
}

func TestDependencyRunsOffOpenShiftKeepTheCatalogIdentity(t *testing.T) {
	withCatalogOpenShift(t, false)
	for name, run := range map[string]map[string]any{"cache": cacheRunObject(t), "overlay": overlayRunObject(t)} {
		security := runTemplateSecurity(t, run)
		for _, key := range []string{"runAsUser", "runAsGroup", "fsGroup"} {
			if security[key] != float64(65532) {
				t.Fatal(name, "catalog identity changed:", key, security[key])
			}
		}
	}
}
