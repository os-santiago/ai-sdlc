package tektontasks

import "testing"

// The ai-sdlc-ci admission policies as tools/tekton_ci_install.py renders
// them for OpenShift (openshift_ci_files, runtime class kata, no node
// selector). tools/test_tekton_ci_install.py keeps this fixture equal to the
// current rendering; here every rendered expression must compile in the API
// server's CEL environment and keep its verdicts.
const openshiftPolicies = "testdata/openshift-admission-policy.yaml"

func TestOpenShiftCIAdmissionPoliciesAdmitTheKataSandboxOnly(t *testing.T) {
	runs := loadPolicyFile(t, openshiftPolicies)["ai-sdlc-ci-pipelineruns"]
	withClass := func(class string, change func(spec map[string]any)) map[string]any {
		run := imageRun(t)
		spec := run["spec"].(map[string]any)
		spec["taskRunSpecs"].([]any)[0].(map[string]any)["podTemplate"].(map[string]any)["runtimeClassName"] = class
		if change != nil {
			change(spec)
		}
		return run
	}
	create := func(object map[string]any, user string, groups ...string) string {
		return verdict(t, runs, admission{operation: "CREATE", resource: "pipelineruns", username: user, groups: groups, object: object})
	}
	if got := create(withClass("kata", nil), "kube:admin", "system:cluster-admins"); got != "admit" {
		t.Fatal("the kata image run is refused for an OpenShift administrator", got)
	}
	if got := create(withClass("kata", nil), "kubernetes-admin", "system:masters"); got != "admit" {
		t.Fatal("the kata image run is refused for system:masters", got)
	}
	if got := create(withClass("kata", nil), "developer", "system:authenticated"); got != "deny" {
		t.Fatal("the image run is admitted for a non-administrator", got)
	}
	template := func(s map[string]any) map[string]any {
		return s["taskRunTemplate"].(map[string]any)["podTemplate"].(map[string]any)
	}
	for name, run := range map[string]map[string]any{
		"kind-class": withClass("ai-sdlc-offline", nil),
		"runc":       withClass("runc", nil),
		"kind-placement": withClass("kata", func(s map[string]any) {
			template(s)["nodeSelector"] = map[string]any{"ai-sdlc.io/ci-node": "true"}
		}),
		"toleration": withClass("kata", func(s map[string]any) {
			template(s)["tolerations"] = []any{map[string]any{"key": "ai-sdlc.io/sandbox", "operator": "Equal", "value": "true", "effect": "NoSchedule"}}
		}),
	} {
		if got := create(run, "kube:admin", "system:cluster-admins"); got != "deny" {
			t.Fatal("OpenShift policy admits", name, got)
		}
	}
	if got := create(withClass("kata", func(s map[string]any) { template(s)["nodeSelector"] = map[string]any{} }), "kube:admin", "system:cluster-admins"); got != "admit" {
		t.Fatal("an empty node selector is refused", got)
	}
}

func TestOpenShiftCIAdmissionPoliciesExemptEachCABundlePublisherForItsOwnBundle(t *testing.T) {
	policies := loadPolicyFile(t, openshiftPolicies)
	writes, deletes := policies["ai-sdlc-ci-candidate-configmaps"], policies["ai-sdlc-ci-candidate-configmap-deletes"]
	const (
		operator = "system:serviceaccount:openshift-operators:openshift-pipelines-operator"
		network  = "system:serviceaccount:openshift-network-operator:cluster-network-operator"
		injector = "system:serviceaccount:openshift-service-ca:service-ca"
		kcmCA    = "system:serviceaccount:kube-system:service-ca-cert-publisher"
	)
	bundle := func(name string) map[string]any {
		return plain(t, map[string]any{"metadata": map[string]any{"name": name}, "data": map[string]any{"ca-bundle.crt": "x"}})
	}
	for _, c := range []struct {
		name, user, want string
	}{
		{"config-trusted-cabundle", network, "skip"},
		{"config-trusted-cabundle", operator, "skip"},
		{"config-trusted-cabundle", injector, "deny"},
		{"config-service-cabundle", injector, "skip"},
		{"config-service-cabundle", operator, "skip"},
		{"config-service-cabundle", network, "deny"},
		{"openshift-service-ca.crt", kcmCA, "skip"},
		{"openshift-service-ca.crt", injector, "skip"},
		{"openshift-service-ca.crt", operator, "deny"},
		{"other", network, "deny"},
	} {
		if got := verdict(t, writes, admission{operation: "UPDATE", resource: "configmaps", username: c.user, namespace: "ai-sdlc-ci", object: bundle(c.name)}); got != c.want {
			t.Fatal("write", c.name, c.user, got, "want", c.want)
		}
		if got := verdict(t, deletes, admission{operation: "DELETE", resource: "configmaps", username: c.user, namespace: "ai-sdlc-ci", oldObject: bundle(c.name)}); got != c.want {
			t.Fatal("delete", c.name, c.user, got, "want", c.want)
		}
	}
	// system:cluster-admins counts as an administrator for ConfigMaps too.
	if got := verdict(t, writes, admission{operation: "CREATE", resource: "configmaps", username: "kube:admin", groups: []string{"system:cluster-admins"}, namespace: "ai-sdlc-ci", object: bundle("other")}); got != "skip" {
		t.Fatal("an OpenShift administrator is not exempt", got)
	}
}
