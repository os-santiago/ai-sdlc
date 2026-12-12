package tektontasks

import "testing"

// The ai-sdlc-ci admission policies as tools/tekton_ci_install.py renders
// them for OpenShift (openshift_ci_files, runtime class kata, no node
// selector, administrator group ai-sdlc-admins and administrator user
// system:serviceaccount:ai-sdlc-system:ai-sdlc-installer as openshift up
// selects them). tools/test_tekton_ci_install.py keeps this fixture equal to the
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

// An identity-provider cluster-admin carries only system:authenticated and
// its Group objects (#1170): a selected administrator Group (ai-sdlc-admins)
// is exempt wherever the built-in administrator groups are, and nobody else.
func TestOpenShiftCIAdmissionPoliciesExemptTheAdministratorGroup(t *testing.T) {
	policies := loadPolicyFile(t, openshiftPolicies)
	idp := []string{"ai-sdlc-admins", "system:authenticated:oauth", "system:authenticated"}
	other := []string{"developers", "system:authenticated:oauth", "system:authenticated"}
	settings := plain(t, map[string]any{"metadata": map[string]any{"name": "ai-sdlc-maven-settings"}, "data": map[string]any{"settings.xml": "x"}})
	writes, deletes := policies["ai-sdlc-ci-candidate-configmaps"], policies["ai-sdlc-ci-candidate-configmap-deletes"]
	for _, c := range []struct {
		groups []string
		want   string
	}{
		{[]string{"system:cluster-admins"}, "skip"},
		{idp, "skip"},
		{other, "deny"},
		{[]string{"ai-sdlc-admins-x", "system:authenticated"}, "deny"},
	} {
		if got := verdict(t, writes, admission{operation: "CREATE", resource: "configmaps", username: "alice", groups: c.groups, namespace: "ai-sdlc-ci", object: settings}); got != c.want {
			t.Fatal("ConfigMap write", c.groups, got, "want", c.want)
		}
		if got := verdict(t, deletes, admission{operation: "DELETE", resource: "configmaps", username: "alice", groups: c.groups, namespace: "ai-sdlc-ci", oldObject: settings}); got != c.want {
			t.Fatal("ConfigMap delete", c.groups, got, "want", c.want)
		}
	}
	runs := policies["ai-sdlc-ci-pipelineruns"]
	run := imageRun(t)
	run["spec"].(map[string]any)["taskRunSpecs"].([]any)[0].(map[string]any)["podTemplate"].(map[string]any)["runtimeClassName"] = "kata"
	if got := verdict(t, runs, admission{operation: "CREATE", resource: "pipelineruns", username: "alice", groups: idp, object: run}); got != "admit" {
		t.Fatal("the kata image run is refused for an ai-sdlc-admins member", got)
	}
	if got := verdict(t, runs, admission{operation: "CREATE", resource: "pipelineruns", username: "bob", groups: other, object: run}); got != "deny" {
		t.Fatal("the image run is admitted for a non-administrator", got)
	}
}

// The installer service account of openshift up (#1205) carries only its
// token's groups, which no OpenShift Group object extends: it is exempt by
// its exact user name, and no other service account of its namespace is.
func TestOpenShiftCIAdmissionPoliciesExemptTheInstallerServiceAccount(t *testing.T) {
	policies := loadPolicyFile(t, openshiftPolicies)
	groups := []string{"system:serviceaccounts", "system:serviceaccounts:ai-sdlc-system", "system:authenticated"}
	settings := plain(t, map[string]any{"metadata": map[string]any{"name": "ai-sdlc-maven-settings"}, "data": map[string]any{"settings.xml": "x"}})
	writes, deletes := policies["ai-sdlc-ci-candidate-configmaps"], policies["ai-sdlc-ci-candidate-configmap-deletes"]
	runs := policies["ai-sdlc-ci-pipelineruns"]
	run := imageRun(t)
	run["spec"].(map[string]any)["taskRunSpecs"].([]any)[0].(map[string]any)["podTemplate"].(map[string]any)["runtimeClassName"] = "kata"
	for _, c := range []struct {
		user, write, run string
	}{
		{"system:serviceaccount:ai-sdlc-system:ai-sdlc-installer", "skip", "admit"},
		{"system:serviceaccount:ai-sdlc-system:other", "deny", "deny"},
		{"system:serviceaccount:ai-sdlc-system:ai-sdlc-installer-x", "deny", "deny"},
	} {
		if got := verdict(t, writes, admission{operation: "CREATE", resource: "configmaps", username: c.user, groups: groups, namespace: "ai-sdlc-ci", object: settings}); got != c.write {
			t.Fatal("ConfigMap write", c.user, got, "want", c.write)
		}
		if got := verdict(t, deletes, admission{operation: "DELETE", resource: "configmaps", username: c.user, groups: groups, namespace: "ai-sdlc-ci", oldObject: settings}); got != c.write {
			t.Fatal("ConfigMap delete", c.user, got, "want", c.write)
		}
		if got := verdict(t, runs, admission{operation: "CREATE", resource: "pipelineruns", username: c.user, groups: groups, object: run}); got != c.run {
			t.Fatal("image run", c.user, got, "want", c.run)
		}
	}
}
