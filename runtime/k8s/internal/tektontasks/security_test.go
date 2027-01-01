package tektontasks

import (
	"reflect"
	"testing"
)

// withOpenShift selects the platform for one test.
func withOpenShift(t *testing.T, openShift bool) {
	t.Helper()
	previous := PlatformOpenShift
	PlatformOpenShift = openShift
	t.Cleanup(func() { PlatformOpenShift = previous })
}

// runPodSecurity returns every pod securityContext a rendered run declares.
func runPodSecurity(t *testing.T, run map[string]any) []map[string]any {
	t.Helper()
	spec := run["spec"].(map[string]any)
	var out []map[string]any
	collect := func(holder any) {
		if pod, ok := holder.(map[string]any)["podTemplate"].(map[string]any); ok {
			if security, ok := pod["securityContext"].(map[string]any); ok {
				out = append(out, security)
			}
		}
	}
	collect(spec["taskRunTemplate"])
	if specs, ok := spec["taskRunSpecs"].([]any); ok {
		for _, s := range specs {
			collect(s)
		}
	}
	if len(out) == 0 {
		t.Fatal("no pod securityContext")
	}
	return out
}

func TestPodSecurityContextKeepsTheCatalogIdentityOffOpenShift(t *testing.T) {
	want := map[string]any{"runAsNonRoot": true, "runAsUser": int64(65532), "runAsGroup": int64(65532), "fsGroup": int64(65532),
		"seccompProfile": map[string]any{"type": "RuntimeDefault"}}
	if got := PodSecurityContextFor(false); !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
	withOpenShift(t, false)
	if got := PodSecurityContext(); !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
}

func TestPodSecurityContextLeavesTheIdentityToTheOpenShiftSCC(t *testing.T) {
	want := map[string]any{"runAsNonRoot": true, "seccompProfile": map[string]any{"type": "RuntimeDefault"}}
	if got := PodSecurityContextFor(true); !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
	withOpenShift(t, true)
	if got := PodSecurityContext(); !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
	// Every call is a fresh map: a caller's change never reaches another run.
	PodSecurityContext()["runAsUser"] = int64(0)
	if _, fixed := PodSecurityContext()["runAsUser"]; fixed {
		t.Fatal("shared securityContext")
	}
}

// On OpenShift the controller's catalog runs declare no UID, GID or fsGroup
// and the catalog admission policy still admits them.
func TestOpenShiftToolRunHasNoFixedIdentityAndIsAdmitted(t *testing.T) {
	withOpenShift(t, true)
	run, _ := toolRun(t)
	for _, security := range runPodSecurity(t, run) {
		for _, key := range []string{"runAsUser", "runAsGroup", "fsGroup"} {
			if _, fixed := security[key]; fixed {
				t.Fatal("fixed identity on OpenShift:", key, security)
			}
		}
		if security["runAsNonRoot"] != true || security["seccompProfile"].(map[string]any)["type"] != "RuntimeDefault" {
			t.Fatal("restricted fields lost", security)
		}
	}
	runs := loadPolicies(t)["ai-sdlc-ci-pipelineruns"]
	if got := verdict(t, runs, admission{operation: "CREATE", resource: "pipelineruns", username: controllerSA, object: run}); got != "admit" {
		t.Fatal("the OpenShift tool run is refused", got)
	}
}

func TestKindToolRunKeepsTheCatalogIdentity(t *testing.T) {
	withOpenShift(t, false)
	run, _ := toolRun(t)
	for _, security := range runPodSecurity(t, run) {
		if security["runAsUser"] != float64(65532) || security["runAsGroup"] != float64(65532) || security["fsGroup"] != float64(65532) {
			t.Fatal("catalog identity changed", security)
		}
	}
}
