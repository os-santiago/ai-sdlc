package tektontasks

import (
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The guard ValidatingAdmissionPolicies ./install.sh openshift up creates in
// its bootstrap tier for the installer service account (#1205,
// tools/openshift_installer_identity.py guard_objects). The installer must
// patch its namespaces (Helm adoption, server-side applies), so these
// policies, matched only for its user name, deny it the namespace security
// keys, bindings of everyone, and aggregated ClusterRoles; and close the
// delegation paths of the third audit: binding a role the chart does not
// render (its own ClusterRoles above all) to another identity, granting
// RBAC, namespace, admission, Secret or token rights in a role, and any
// service account token Secret but the delivery pusher's.
// tools/test_openshift_up_install.py keeps this fixture equal to the
// rendering; here every expression must compile in the API server's CEL
// environment and keep its verdicts.
const installerGuards = "testdata/openshift-installer-guard.yaml"

const installerSA = "system:serviceaccount:ai-sdlc-system:ai-sdlc-installer"

// Every distinct Role, ClusterRole, binding and token Secret the chart
// renders across the installer's supported option combinations
// (tools/test_openshift_up_install.py keeps it equal to helm template).
const installerChartRBAC = "testdata/openshift-installer-chart-rbac.yaml"

// Every Role and binding the installer applies outside the chart on
// OpenShift: the vulnerability intake's (tools/test_openshift_up_install.py
// keeps it equal to its rendering and proves no other installer applies
// RBAC).
const installerAppliedRBAC = "testdata/openshift-installer-applied-rbac.yaml"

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

func loadDocuments(t *testing.T, path string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	documents := []map[string]any{}
	decoder := yaml.NewDecoder(strings.NewReader(string(raw)))
	for {
		var doc map[string]any
		if err := decoder.Decode(&doc); err != nil {
			break
		}
		if doc != nil {
			documents = append(documents, plain(t, doc))
		}
	}
	return documents
}

func TestInstallerGuardsAdmitTheChartRBAC(t *testing.T) {
	guards := loadPolicyFile(t, installerGuards)
	documents := loadDocuments(t, installerChartRBAC)
	if len(documents) < 20 {
		t.Fatal("the chart RBAC fixture is missing objects", len(documents))
	}
	applied := loadDocuments(t, installerAppliedRBAC)
	kinds := map[string]bool{}
	for _, doc := range applied {
		kinds[doc["kind"].(string)] = true
	}
	if !kinds["Role"] || !kinds["RoleBinding"] {
		t.Fatal("the installer-applied RBAC fixture is missing the vulnerability intake's Role and RoleBinding", kinds)
	}
	documents = append(documents, applied...)
	// The guard that must match each kind: an unmatched guard proves nothing.
	owner := map[string]string{"Role": "ai-sdlc-installer-guard-role-rules", "ClusterRole": "ai-sdlc-installer-guard-role-rules",
		"RoleBinding": "ai-sdlc-installer-guard-role-references", "ClusterRoleBinding": "ai-sdlc-installer-guard-role-references",
		"Secret": "ai-sdlc-installer-guard-service-account-tokens"}
	resources := map[string]string{"Role": "roles", "ClusterRole": "clusterroles", "RoleBinding": "rolebindings",
		"ClusterRoleBinding": "clusterrolebindings", "Secret": "secrets"}
	for _, doc := range documents {
		kind := doc["kind"].(string)
		meta := doc["metadata"].(map[string]any)
		namespace, _ := meta["namespace"].(string)
		for _, operation := range []string{"CREATE", "UPDATE"} {
			for name, guard := range guards {
				got := verdict(t, guard, admission{operation: operation, resource: resources[kind], username: installerSA,
					namespace: namespace, object: doc, oldObject: doc})
				if got == "deny" || (name == owner[kind] && got != "admit") {
					t.Fatal(name, operation, kind, namespace, meta["name"], got)
				}
			}
		}
	}
}

func binding(kind, namespace, roleKind, role string) map[string]any {
	meta := map[string]any{"name": "x"}
	if namespace != "" {
		meta["namespace"] = namespace
	}
	return map[string]any{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": kind, "metadata": meta,
		"roleRef":  map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": roleKind, "name": role},
		"subjects": []any{map[string]any{"kind": "ServiceAccount", "name": "x", "namespace": "ai-sdlc-runtime"}}}
}

func TestInstallerGuardRefusesBindingsOfRolesTheChartDoesNotRender(t *testing.T) {
	guard := loadPolicyFile(t, installerGuards)["ai-sdlc-installer-guard-role-references"]
	check := func(user, operation string, object map[string]any) string {
		resource := "rolebindings"
		if object["kind"] == "ClusterRoleBinding" {
			resource = "clusterrolebindings"
		}
		namespace, _ := object["metadata"].(map[string]any)["namespace"].(string)
		return verdict(t, guard, admission{operation: operation, resource: resource, username: user, namespace: namespace,
			object: object, oldObject: object})
	}
	for _, operation := range []string{"CREATE", "UPDATE"} {
		for _, refused := range []map[string]any{
			// The audit's path: its own ClusterRoles, to service account x.
			binding("ClusterRoleBinding", "", "ClusterRole", "ai-sdlc-installer"),
			binding("RoleBinding", "ai-sdlc-runtime", "ClusterRole", "ai-sdlc-installer-namespaced"),
			binding("RoleBinding", "ai-sdlc-runtime", "ClusterRole", "ai-sdlc-installer"),
			binding("ClusterRoleBinding", "", "ClusterRole", "ai-sdlc-installer-namespaced"),
			binding("RoleBinding", "ai-sdlc-runtime", "Role", "ai-sdlc-installer-local"),
			binding("ClusterRoleBinding", "", "ClusterRole", "cluster-admin"),
			binding("RoleBinding", "ai-sdlc-ci", "ClusterRole", "admin"),
			binding("RoleBinding", "ai-sdlc-ci", "ClusterRole", "edit"),
			binding("RoleBinding", "ai-sdlc-ci", "Role", "anything"),
			// A platform role only in a namespace, a chart ClusterRole only cluster-wide.
			binding("ClusterRoleBinding", "", "ClusterRole", "system:image-puller"),
			binding("ClusterRoleBinding", "", "ClusterRole", "system:openshift:scc:nonroot-v2"),
			binding("RoleBinding", "ai-sdlc-ci", "ClusterRole", "ai-sdlc-ci-cache-sealer"),
			binding("RoleBinding", "ai-sdlc-ci", "ClusterRole", "execution-controller"),
			// A Role the installer applies, but in another namespace than its own.
			binding("RoleBinding", "ai-sdlc-ci", "Role", "execution-controller"),
			binding("RoleBinding", "ai-sdlc-runtime", "Role", "verification-controller"),
			binding("RoleBinding", "ai-sdlc-ci", "Role", "vulnerability-intake-scheduler"),
			binding("RoleBinding", "ai-sdlc-production", "Role", "vulnerability-intake-scheduler"),
			binding("RoleBinding", "ai-sdlc-vuln-intake", "Role", "execution-controller"),
			// Production's Role, but in an installation namespace.
			binding("RoleBinding", "ai-sdlc-runtime", "Role", "ai-sdlc-delivery-controller"),
			binding("RoleBinding", "ai-sdlc-vuln-intake", "Role", "ai-sdlc-delivery-controller"),
		} {
			if got := check(installerSA, operation, refused); got != "deny" {
				t.Fatal("the installer may bind", refused["kind"], refused["roleRef"], operation, got)
			}
		}
		for _, admitted := range []map[string]any{
			binding("RoleBinding", "ai-sdlc-executors", "Role", "execution-controller"),
			binding("RoleBinding", "ai-sdlc-ci", "Role", "ai-sdlc-delivery-controller"),
			binding("RoleBinding", "ai-sdlc-production", "Role", "ai-sdlc-delivery-controller"),
			binding("RoleBinding", "shop-production", "Role", "ai-sdlc-delivery-controller"),
			binding("RoleBinding", "ai-sdlc-vuln-intake", "Role", "vulnerability-intake-scheduler"),
			binding("RoleBinding", "ai-sdlc-production", "ClusterRole", "system:image-builder"),
			binding("RoleBinding", "ai-sdlc-runtime", "ClusterRole", "system:openshift:scc:nonroot-v2"),
			binding("ClusterRoleBinding", "", "ClusterRole", "ai-sdlc-sandbox-runtime-class"),
		} {
			if got := check(installerSA, operation, admitted); got != "admit" {
				t.Fatal("a chart binding is refused", admitted["kind"], admitted["roleRef"], operation, got)
			}
		}
	}
	if got := check("kube:admin", "CREATE", binding("ClusterRoleBinding", "", "ClusterRole", "ai-sdlc-installer")); got != "skip" {
		t.Fatal("the guard applies to the administrator (bootstrap binds the installer)", got)
	}
}

func rule(groups, resources, verbs []any) map[string]any {
	return map[string]any{"apiGroups": groups, "resources": resources, "verbs": verbs}
}

func list(values ...string) []any {
	out := []any{}
	for _, v := range values {
		out = append(out, v)
	}
	return out
}

func roleWith(kind, name string, rules ...map[string]any) map[string]any {
	meta := map[string]any{"name": name}
	if kind == "Role" {
		meta["namespace"] = "ai-sdlc-ci"
	}
	items := []any{}
	for _, r := range rules {
		items = append(items, r)
	}
	return map[string]any{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": kind, "metadata": meta, "rules": items}
}

func TestInstallerGuardRefusesDangerousRoleRules(t *testing.T) {
	guard := loadPolicyFile(t, installerGuards)["ai-sdlc-installer-guard-role-rules"]
	check := func(user, operation string, object map[string]any) string {
		resource := "roles"
		if object["kind"] == "ClusterRole" {
			resource = "clusterroles"
		}
		return verdict(t, guard, admission{operation: operation, resource: resource, username: user, object: object, oldObject: object})
	}
	core := list("")
	harmless := rule(core, list("configmaps"), list("get", "create"))
	refused := []map[string]any{
		rule(core, list("namespaces"), list("patch")),
		rule(core, list("namespaces/finalize"), list("update")),
		rule(core, list("namespaces"), list("delete")),
		rule(list("rbac.authorization.k8s.io"), list("rolebindings"), list("create")),
		rule(list("rbac.authorization.k8s.io"), list("clusterrolebindings"), list("update")),
		rule(list("rbac.authorization.k8s.io"), list("clusterroles"), list("bind")),
		rule(list("rbac.authorization.k8s.io"), list("roles"), list("escalate")),
		rule(list("admissionregistration.k8s.io"), list("validatingadmissionpolicies"), list("create")),
		rule(list("admissionregistration.k8s.io"), list("mutatingwebhookconfigurations"), list("patch")),
		rule(core, list("serviceaccounts/token"), list("create")),
		rule(core, list("secrets"), list("get")),
		rule(core, list("secrets"), list("create")),
		rule(core, list("persistentvolumes"), list("patch")),
		rule(core, list("serviceaccounts"), list("impersonate")),
		rule(core, list("configmaps"), list("*")),
		rule(core, list("*"), list("get")),
		rule(list("*"), list("configmaps"), list("get")),
		rule(core, list("pods/*"), list("get")),
		rule(core, list("*/exec"), list("create")),
		rule(list("apps"), list("*/scale"), list("patch")),
	}
	for _, kind := range []string{"Role", "ClusterRole"} {
		for _, operation := range []string{"CREATE", "UPDATE"} {
			if got := check(installerSA, operation, roleWith(kind, "execution-controller", harmless)); got != "admit" {
				t.Fatal("a harmless role is refused", kind, operation, got)
			}
			for _, r := range refused {
				if got := check(installerSA, operation, roleWith(kind, "execution-controller", harmless, r)); got != "deny" {
					t.Fatal("the installer may grant", kind, operation, r, got)
				}
			}
		}
	}
	// Command execution: in a namespace (the chart's controller Roles) yes,
	// cluster-wide no.
	exec := rule(core, list("pods/exec"), list("get", "create"))
	if got := check(installerSA, "CREATE", roleWith("Role", "execution-controller", exec)); got != "admit" {
		t.Fatal("the execution controller's Role is refused", got)
	}
	for _, r := range []map[string]any{exec, rule(core, list("pods/attach"), list("create"))} {
		if got := check(installerSA, "CREATE", roleWith("ClusterRole", "execution-controller", r)); got != "deny" {
			t.Fatal("the installer may grant command execution cluster-wide", r, got)
		}
	}
	// The sealers' PersistentVolume rule: only in their ClusterRoles, exactly.
	sealer := rule(core, list("persistentvolumes"), list("get", "patch"))
	for _, name := range []string{"ai-sdlc-ci-cache-sealer", "ai-sdlc-ci-overlay-sealer"} {
		if got := check(installerSA, "UPDATE", roleWith("ClusterRole", name, sealer)); got != "admit" {
			t.Fatal("the sealer ClusterRole is refused", name, got)
		}
	}
	for _, object := range []map[string]any{
		roleWith("ClusterRole", "other", sealer),
		roleWith("Role", "ai-sdlc-ci-cache-sealer", sealer),
		roleWith("ClusterRole", "ai-sdlc-ci-cache-sealer", rule(core, list("persistentvolumes"), list("get", "patch", "delete"))),
		roleWith("ClusterRole", "ai-sdlc-ci-cache-sealer", sealer, rule(core, list("secrets"), list("list"))),
	} {
		if got := check(installerSA, "UPDATE", object); got != "deny" {
			t.Fatal("the PersistentVolume exemption is broader than the chart's rule", object, got)
		}
	}
	// Reads stay allowed, and anyone else is not matched.
	if got := check(installerSA, "CREATE", roleWith("ClusterRole", "x", rule(core, list("namespaces", "nodes"), list("get", "list")))); got != "admit" {
		t.Fatal("a read is refused", got)
	}
	if got := check("kube:admin", "CREATE", roleWith("ClusterRole", "x", rule(list("*"), list("*"), list("*")))); got != "skip" {
		t.Fatal("the guard applies to the administrator", got)
	}
}

func tokenSecret(namespace, name string, annotations map[string]any) map[string]any {
	meta := map[string]any{"name": name, "namespace": namespace}
	if annotations != nil {
		meta["annotations"] = annotations
	}
	return map[string]any{"apiVersion": "v1", "kind": "Secret", "type": "kubernetes.io/service-account-token", "metadata": meta}
}

func TestInstallerGuardAllowsOnlyThePusherTokenSecret(t *testing.T) {
	guard := loadPolicyFile(t, installerGuards)["ai-sdlc-installer-guard-service-account-tokens"]
	for_ := func(account string) map[string]any {
		return map[string]any{"kubernetes.io/service-account.name": account}
	}
	pusher := tokenSecret("ai-sdlc-ci", "ai-sdlc-delivery-pusher-token", for_("ai-sdlc-delivery-pusher"))
	check := func(user, operation string, object, old map[string]any) string {
		namespace := object["metadata"].(map[string]any)["namespace"].(string)
		return verdict(t, guard, admission{operation: operation, resource: "secrets", username: user, namespace: namespace,
			object: object, oldObject: old})
	}
	if got := check(installerSA, "CREATE", pusher, nil); got != "admit" {
		t.Fatal("the chart's pusher token Secret is refused", got)
	}
	if got := check(installerSA, "UPDATE", pusher, pusher); got != "admit" {
		t.Fatal("Helm's upgrade of the pusher token Secret is refused", got)
	}
	for _, refused := range []map[string]any{
		// The audit's persistence path: a token of service account x.
		tokenSecret("ai-sdlc-runtime", "x-token", for_("x")),
		tokenSecret("ai-sdlc-ci", "x-token", for_("ai-sdlc-delivery-pusher")),
		tokenSecret("ai-sdlc-ci", "ai-sdlc-delivery-pusher-token", for_("ai-sdlc-ci-runner")),
		tokenSecret("ai-sdlc-runtime", "ai-sdlc-delivery-pusher-token", for_("ai-sdlc-delivery-pusher")),
		tokenSecret("ai-sdlc-ci", "ai-sdlc-delivery-pusher-token", nil),
	} {
		if got := check(installerSA, "CREATE", refused, nil); got != "deny" {
			t.Fatal("the installer may request a token Secret", refused["metadata"], got)
		}
	}
	// Changing (or dropping) the pusher token's account: refused.
	for _, changed := range []map[string]any{
		tokenSecret("ai-sdlc-ci", "ai-sdlc-delivery-pusher-token", for_("x")),
		tokenSecret("ai-sdlc-ci", "ai-sdlc-delivery-pusher-token", map[string]any{"other": "y"}),
	} {
		if got := check(installerSA, "UPDATE", changed, pusher); got != "deny" {
			t.Fatal("the installer may change the pusher token's account", changed["metadata"], got)
		}
	}
	// Other Secrets (Helm's release storage, credentials): not this guard's.
	opaque := map[string]any{"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
		"metadata": map[string]any{"name": "x", "namespace": "ai-sdlc-runtime", "annotations": for_("x")}}
	untyped := map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"name": "sh.helm.release.v1.ai-sdlc.v2", "namespace": "ai-sdlc-runtime"}}
	for _, object := range []map[string]any{opaque, untyped} {
		if got := check(installerSA, "CREATE", object, nil); got != "admit" {
			t.Fatal("an ordinary Secret is refused", object["metadata"], got)
		}
	}
	if got := check("kube:admin", "CREATE", tokenSecret("ai-sdlc-runtime", "x-token", for_("x")), nil); got != "skip" {
		t.Fatal("the guard applies to the administrator", got)
	}
}
