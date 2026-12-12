package tektontasks

import "testing"

// The guard ValidatingAdmissionPolicies ./install.sh openshift up creates in
// its bootstrap tier for the installer service account (#1205,
// tools/openshift_installer_identity.py guard_objects). The installer must
// patch its namespaces (Helm adoption, server-side applies), so these
// policies, matched only for its user name, deny it the namespace security
// keys, bindings of everyone, and aggregated ClusterRoles.
// tools/test_openshift_up_install.py keeps this fixture equal to the
// rendering; here every expression must compile in the API server's CEL
// environment and keep its verdicts.
const installerGuards = "testdata/openshift-installer-guard.yaml"

const installerSA = "system:serviceaccount:ai-sdlc-system:ai-sdlc-installer"

func namespaceObject(labels, annotations map[string]any) map[string]any {
	meta := map[string]any{"name": "ai-sdlc-verifiers"}
	if labels != nil {
		meta["labels"] = labels
	}
	if annotations != nil {
		meta["annotations"] = annotations
	}
	return map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": meta}
}

func TestInstallerGuardKeepsTheNamespaceSecurityKeys(t *testing.T) {
	guard := loadPolicyFile(t, installerGuards)["ai-sdlc-installer-guard-namespaces"]
	allocated := func() map[string]any {
		return map[string]any{"openshift.io/sa.scc.mcs": "s0:c26,c10", "openshift.io/sa.scc.uid-range": "1000680000/10000",
			"openshift.io/sa.scc.supplemental-groups": "1000680000/10000", "ai-sdlc.io/cluster-uid": "uid"}
	}
	old := namespaceObject(map[string]any{"app.kubernetes.io/part-of": "ai-sdlc"}, allocated())
	update := func(user string, labels, annotations map[string]any) string {
		return verdict(t, guard, admission{operation: "UPDATE", resource: "namespaces", username: user,
			object: namespaceObject(labels, annotations), oldObject: old})
	}
	with := func(base map[string]any, key, value string) map[string]any {
		out := map[string]any{}
		for k, v := range base {
			out[k] = v
		}
		if value == "" {
			delete(out, key)
		} else {
			out[key] = value
		}
		return out
	}
	labels := map[string]any{"app.kubernetes.io/part-of": "ai-sdlc"}
	// What Helm and the installer's applies do: admitted.
	helm := with(with(allocated(), "meta.helm.sh/release-name", "ai-sdlc"), "meta.helm.sh/release-namespace", "ai-sdlc-runtime")
	restricted := with(with(with(labels, "app.kubernetes.io/managed-by", "Helm"), "pod-security.kubernetes.io/enforce", "restricted"),
		"pod-security.kubernetes.io/enforce-version", "latest")
	if got := update(installerSA, restricted, helm); got != "admit" {
		t.Fatal("Helm's adoption with restricted Pod Security labels is refused", got)
	}
	if got := update(installerSA, labels, allocated()); got != "admit" {
		t.Fatal("an unchanged apply is refused", got)
	}
	// Each security key, changed, added or removed: denied.
	for _, change := range []struct {
		what                string
		labels, annotations map[string]any
	}{
		{"the MCS level", labels, with(allocated(), "openshift.io/sa.scc.mcs", "s0:c1,c0")},
		{"the UID range removed", labels, with(allocated(), "openshift.io/sa.scc.uid-range", "")},
		{"all annotations removed", labels, nil},
		{"the Pipelines SCC", labels, with(allocated(), "operator.tekton.dev/scc", "privileged")},
		{"the node selector annotation", labels, with(allocated(), "openshift.io/node-selector", "node-role.kubernetes.io/master=")},
		{"the scheduler node selector", labels, with(allocated(), "scheduler.alpha.kubernetes.io/node-selector", "a=b")},
		{"the SCC label sync", with(labels, "security.openshift.io/scc.podSecurityLabelSync", "false"), allocated()},
		{"a Pod Security annotation", labels, with(allocated(), "pod-security.kubernetes.io/enforce", "privileged")},
		{"enforce privileged", with(labels, "pod-security.kubernetes.io/enforce", "privileged"), allocated()},
		{"enforce baseline", with(labels, "pod-security.kubernetes.io/enforce", "baseline"), allocated()},
		{"a pinned old version", with(labels, "pod-security.kubernetes.io/enforce-version", "v1.24"), allocated()},
	} {
		if got := update(installerSA, change.labels, change.annotations); got != "deny" {
			t.Fatal("the installer may change", change.what, got)
		}
	}
	// A restricted label is never removed or weakened.
	oldRestricted := namespaceObject(restricted, allocated())
	for _, next := range []map[string]any{labels, with(restricted, "pod-security.kubernetes.io/enforce", "privileged"), nil} {
		got := verdict(t, guard, admission{operation: "UPDATE", resource: "namespaces", username: installerSA,
			object: namespaceObject(next, allocated()), oldObject: oldRestricted})
		if got != "deny" {
			t.Fatal("the installer may remove or weaken a Pod Security label", next, got)
		}
	}
	// Anyone else (the administrator, the namespace allocator): not matched.
	if got := update("kube:admin", labels, with(allocated(), "openshift.io/sa.scc.mcs", "s0:c1,c0")); got != "skip" {
		t.Fatal("the guard applies to someone other than the installer", got)
	}
	if got := update("system:serviceaccount:ai-sdlc-system:other", labels, with(allocated(), "operator.tekton.dev/scc", "privileged")); got != "skip" {
		t.Fatal("the guard applies to a sibling service account", got)
	}
	if got := verdict(t, guard, admission{operation: "DELETE", resource: "namespaces", username: installerSA, oldObject: old}); got != "skip" {
		t.Fatal("down's namespace deletion is matched", got)
	}
}

func TestInstallerGuardRefusesBindingsOfEveryone(t *testing.T) {
	guard := loadPolicyFile(t, installerGuards)["ai-sdlc-installer-guard-bindings"]
	binding := func(subjects ...map[string]any) map[string]any {
		object := map[string]any{"kind": "RoleBinding", "metadata": map[string]any{"name": "b", "namespace": "ai-sdlc-ci"},
			"roleRef": map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": "system:image-puller"}}
		if subjects != nil {
			list := []any{}
			for _, s := range subjects {
				list = append(list, s)
			}
			object["subjects"] = list
		}
		return object
	}
	subject := func(kind, name string) map[string]any { return map[string]any{"kind": kind, "name": name} }
	sa := map[string]any{"kind": "ServiceAccount", "name": "ai-sdlc-ci-runner", "namespace": "ai-sdlc-ci"}
	for _, resource := range []string{"rolebindings", "clusterrolebindings"} {
		for _, operation := range []string{"CREATE", "UPDATE"} {
			check := func(object map[string]any) string {
				return verdict(t, guard, admission{operation: operation, resource: resource, username: installerSA, object: object,
					oldObject: binding(sa)})
			}
			for _, admitted := range []map[string]any{binding(sa), binding(), binding(sa, subject("Group", "ai-sdlc-console")),
				binding(subject("Group", "system:serviceaccounts:ai-sdlc-runtime"))} {
				if got := check(admitted); got != "admit" {
					t.Fatal("a chart binding is refused", resource, operation, admitted, got)
				}
			}
			for _, broad := range []map[string]any{subject("Group", "system:authenticated"), subject("Group", "system:authenticated:oauth"),
				subject("Group", "system:unauthenticated"), subject("Group", "system:serviceaccounts"), subject("User", "system:anonymous")} {
				if got := check(binding(sa, broad)); got != "deny" {
					t.Fatal("the installer may bind", broad, resource, operation, got)
				}
			}
		}
	}
	if got := verdict(t, guard, admission{operation: "CREATE", resource: "rolebindings", username: "kube:admin",
		object: binding(subject("Group", "system:authenticated"))}); got != "skip" {
		t.Fatal("the guard applies to the administrator", got)
	}
}

func TestInstallerGuardRefusesAggregatedClusterRoles(t *testing.T) {
	guard := loadPolicyFile(t, installerGuards)["ai-sdlc-installer-guard-clusterroles"]
	role := func(labels map[string]any, aggregation bool) map[string]any {
		meta := map[string]any{"name": "ai-sdlc-ci-cache-sealer"}
		if labels != nil {
			meta["labels"] = labels
		}
		object := map[string]any{"kind": "ClusterRole", "metadata": meta,
			"rules": []any{map[string]any{"apiGroups": []any{""}, "resources": []any{"persistentvolumes"}, "verbs": []any{"get"}}}}
		if aggregation {
			object["aggregationRule"] = map[string]any{"clusterRoleSelectors": []any{
				map[string]any{"matchLabels": map[string]any{"rbac.authorization.k8s.io/aggregate-to-admin": "true"}}}}
		}
		return object
	}
	check := func(user string, object map[string]any) string {
		return verdict(t, guard, admission{operation: "CREATE", resource: "clusterroles", username: user, object: object})
	}
	if got := check(installerSA, role(map[string]any{"app.kubernetes.io/part-of": "ai-sdlc"}, false)); got != "admit" {
		t.Fatal("the chart's ClusterRole is refused", got)
	}
	if got := check(installerSA, role(nil, false)); got != "admit" {
		t.Fatal("a ClusterRole without labels is refused", got)
	}
	for _, label := range []string{"rbac.authorization.k8s.io/aggregate-to-view", "rbac.authorization.k8s.io/aggregate-to-edit",
		"rbac.authorization.k8s.io/aggregate-to-cluster-reader"} {
		if got := check(installerSA, role(map[string]any{label: "true"}, false)); got != "deny" {
			t.Fatal("the installer may aggregate into", label, got)
		}
	}
	if got := check(installerSA, role(nil, true)); got != "deny" {
		t.Fatal("the installer may create an aggregated ClusterRole", got)
	}
	if got := check("kube:admin", role(map[string]any{"rbac.authorization.k8s.io/aggregate-to-view": "true"}, false)); got != "skip" {
		t.Fatal("the guard applies to the administrator", got)
	}
}
