package tektontasks

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestWorkspaceClaimTemplateKeepsItsFormWithoutAClass(t *testing.T) {
	want := map[string]any{"spec": map[string]any{"accessModes": []any{"ReadWriteOnce"},
		"resources": map[string]any{"requests": map[string]any{"storage": "4Gi"}}}}
	if got := WorkspaceClaimTemplateFor("4Gi", ""); !reflect.DeepEqual(got, want) {
		t.Fatalf("default claim template changed: %v", got)
	}
	if WorkspaceStorageClass != "" {
		t.Fatal("tests must run without AI_SDLC_WORKSPACE_STORAGE_CLASS")
	}
	if got := WorkspaceClaimTemplate("4Gi"); !reflect.DeepEqual(got, want) {
		t.Fatalf("the package default is not the cluster's class: %v", got)
	}
	got := WorkspaceClaimTemplateFor("4Gi", "gp3-csi")
	spec := got["spec"].(map[string]any)
	if spec["storageClassName"] != "gp3-csi" || !reflect.DeepEqual(spec["accessModes"], []any{"ReadWriteOnce"}) || len(spec) != 3 {
		t.Fatalf("named class claim template: %v", got)
	}
	// Fresh maps: a caller's change never leaks into the next run.
	spec["storageClassName"] = "changed"
	if WorkspaceClaimTemplateFor("4Gi", "gp3-csi")["spec"].(map[string]any)["storageClassName"] != "gp3-csi" {
		t.Fatal("claim templates share state")
	}
}

func TestRequestRunsUseTheWorkspaceClaimTemplate(t *testing.T) {
	saved := WorkspaceStorageClass
	defer func() { WorkspaceStorageClass = saved }()
	WorkspaceStorageClass = "gp3-csi"
	run, _ := toolRun(t)
	source := run["spec"].(map[string]any)["workspaces"].([]any)[0].(map[string]any)
	if source["name"] != "source" || !reflect.DeepEqual(source["volumeClaimTemplate"], plainValue(t, WorkspaceClaimTemplateFor("4Gi", "gp3-csi"))) {
		t.Fatalf("source workspace: %v", source)
	}
}

func plainValue(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// The installer's --storage-class rewrites the source workspace rule of the
// committed policy (tools/tekton_ci_install.py workspace_rule, kept equal to
// testdata/workspace-storage-class.json by test_tekton_ci_install).
func TestCIAdmissionPolicyAdmitsOnlyTheInstalledWorkspaceClass(t *testing.T) {
	raw, err := os.ReadFile("testdata/workspace-storage-class.json")
	if err != nil {
		t.Fatal(err)
	}
	var rule struct{ StorageClass, Committed, Rendered string }
	if err := json.Unmarshal(raw, &rule); err != nil {
		t.Fatal(err)
	}
	committed := loadPolicies(t)["ai-sdlc-ci-pipelineruns"]
	rendered := committed
	rendered.Validations = nil
	found := 0
	for _, v := range committed.Validations {
		found += strings.Count(v.Expression, rule.Committed)
		v.Expression = strings.ReplaceAll(v.Expression, rule.Committed, rule.Rendered)
		rendered.Validations = append(rendered.Validations, v)
	}
	if found != 1 {
		t.Fatal("the committed policy must hold exactly one source workspace rule", found)
	}
	withClass := func(class any) map[string]any {
		run := imageRun(t)
		spec := run["spec"].(map[string]any)["workspaces"].([]any)[0].(map[string]any)["volumeClaimTemplate"].(map[string]any)["spec"].(map[string]any)
		if class != nil {
			spec["storageClassName"] = class
		}
		return run
	}
	create := func(p policySpec, object map[string]any) string {
		return verdict(t, p, admission{operation: "CREATE", resource: "pipelineruns", username: "kubernetes-admin",
			groups: []string{"kubeadm:cluster-admins"}, object: object})
	}
	for _, c := range []struct {
		name   string
		policy policySpec
		class  any
		want   string
	}{
		{"committed, default class", committed, nil, "admit"},
		{"committed refuses any class", committed, rule.StorageClass, "deny"},
		{"rendered, default class", rendered, nil, "admit"},
		{"rendered, installed class", rendered, rule.StorageClass, "admit"},
		{"rendered refuses another class", rendered, "local-path", "deny"},
		{"rendered refuses an empty class", rendered, "", "deny"},
	} {
		if got := create(c.policy, withClass(c.class)); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
	// Still no selector, data source or volume name with the class.
	run := withClass(rule.StorageClass)
	run["spec"].(map[string]any)["workspaces"].([]any)[0].(map[string]any)["volumeClaimTemplate"].(map[string]any)["spec"].(map[string]any)["volumeName"] = "pv-1"
	if got := create(rendered, run); got != "deny" {
		t.Error("rendered policy admits a volume name", got)
	}
}
