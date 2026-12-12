package deliveryflow

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
)

// deliveryRuns renders the image and refresh runs the delivery controller
// creates, as JSON round-tripped objects.
func deliveryRuns(t *testing.T) map[string]map[string]any {
	t.Helper()
	runID := store.DeliveryRunID("merge-"+strings.Repeat("a", 64), "rest-villains")
	image := ImageRequest{Name: PipelineRunName(runID), RunID: runID, Repository: testRepo, Revision: testSHA, Module: "rest-villains",
		BaseImage: testDelivery().BaseImage, Registry: testRegistry, RegistryAddress: "10.96.200.50:5000", RuntimeClass: "ai-sdlc-offline"}
	refreshID := "delivery-" + strings.Repeat("c", 64)
	refresh := RefreshRequest{Name: RefreshRunName(refreshID, false), RunID: refreshID, Repository: testRepo, Revision: testSHA,
		Module: "rest-villains", Services: []string{"postgres"}, MavenArgs: []string{"-DskipITs"}}
	out := map[string]map[string]any{}
	for name, render := range map[string]func() (map[string]any, error){"image": image.PipelineRun, "refresh": refresh.PipelineRun} {
		run, err := render()
		if err != nil {
			t.Fatal(name, err)
		}
		raw, _ := json.Marshal(run)
		var plain map[string]any
		if err := json.Unmarshal(raw, &plain); err != nil {
			t.Fatal(err)
		}
		out[name] = plain
	}
	return out
}

// Every pod securityContext a delivery run declares.
func deliverySecurity(run map[string]any) []map[string]any {
	spec := run["spec"].(map[string]any)
	holders := []any{spec["taskRunTemplate"]}
	if specs, ok := spec["taskRunSpecs"].([]any); ok {
		holders = append(holders, specs...)
	}
	var out []map[string]any
	for _, h := range holders {
		if pod, ok := h.(map[string]any)["podTemplate"].(map[string]any); ok {
			if security, ok := pod["securityContext"].(map[string]any); ok {
				out = append(out, security)
			}
		}
	}
	return out
}

func TestDeliveryRunsFollowThePlatformSecurity(t *testing.T) {
	previous := tektontasks.PlatformOpenShift
	t.Cleanup(func() { tektontasks.PlatformOpenShift = previous })
	for _, openShift := range []bool{false, true} {
		tektontasks.PlatformOpenShift = openShift
		for name, run := range deliveryRuns(t) {
			securities := deliverySecurity(run)
			if len(securities) == 0 {
				t.Fatal(name, "no pod securityContext")
			}
			for _, security := range securities {
				if security["runAsNonRoot"] != true || security["seccompProfile"].(map[string]any)["type"] != "RuntimeDefault" {
					t.Fatal(name, openShift, "restricted fields lost", security)
				}
				for _, key := range []string{"runAsUser", "runAsGroup", "fsGroup"} {
					value, fixed := security[key]
					if openShift && fixed {
						t.Fatal(name, "fixed identity on OpenShift:", key)
					}
					if !openShift && value != float64(65532) {
						t.Fatal(name, "catalog identity changed:", key, value)
					}
				}
			}
		}
	}
}

func TestDeliveryRunsUseTheWorkspaceStorageClass(t *testing.T) {
	previous := tektontasks.WorkspaceStorageClass
	t.Cleanup(func() { tektontasks.WorkspaceStorageClass = previous })
	for _, class := range []string{"", "gp3-csi"} {
		tektontasks.WorkspaceStorageClass = class
		for name, run := range deliveryRuns(t) {
			source := run["spec"].(map[string]any)["workspaces"].([]any)[0].(map[string]any)
			spec := source["volumeClaimTemplate"].(map[string]any)["spec"].(map[string]any)
			got, set := spec["storageClassName"]
			if source["name"] != "source" || set != (class != "") || (set && got != class) || len(spec) != 2+map[bool]int{true: 1}[set] {
				t.Fatalf("%s run, class %q: source workspace %v", name, class, source)
			}
		}
	}
}
