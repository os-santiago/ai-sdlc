package podtransport

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/ext"
	"gopkg.in/yaml.v3"
	core "k8s.io/api/core/v1"
)

// The admission policies that bound the dependency overlay resolution
// (#1042): the catalog's generic PipelineRun policy and the chart's overlay
// policies, evaluated with CEL the way the API server applies them
// (matchConstraints operations, matchConditions, variables, validations).
// This mirrors internal/tektontasks/admission_cel_test.go, which cannot
// import this package (podtransport imports tektontasks).

const (
	catalogPolicies = "../../deploy/tekton-ci/ci/admission-policy.yaml"
	overlayPolicies = "../../deploy/helm/ai-sdlc-k8s-runtime/files/dependency-overlay-policies.yaml"
	verifierSA      = "system:serviceaccount:ai-sdlc-runtime:ai-sdlc-verification-controller"
	sealerSA        = "system:serviceaccount:ai-sdlc-ci:ai-sdlc-ci-overlay-sealer"
	executionSA     = "system:serviceaccount:ai-sdlc-runtime:ai-sdlc-execution-controller"
)

type celPolicy struct {
	MatchConstraints struct {
		ResourceRules []struct {
			Operations []string `yaml:"operations"`
			Resources  []string `yaml:"resources"`
		} `yaml:"resourceRules"`
	} `yaml:"matchConstraints"`
	MatchConditions []struct {
		Expression string `yaml:"expression"`
	} `yaml:"matchConditions"`
	Variables []struct {
		Name       string `yaml:"name"`
		Expression string `yaml:"expression"`
	} `yaml:"variables"`
	Validations []struct {
		Expression string `yaml:"expression"`
	} `yaml:"validations"`
}

func loadCatalogPolicy(t *testing.T, name string) celPolicy {
	t.Helper()
	raw, err := os.ReadFile(catalogPolicies)
	if err != nil {
		t.Fatal(err)
	}
	decoder := yaml.NewDecoder(strings.NewReader(string(raw)))
	for {
		var doc struct {
			Kind     string `yaml:"kind"`
			Metadata struct {
				Name string `yaml:"name"`
			} `yaml:"metadata"`
			Spec celPolicy `yaml:"spec"`
		}
		if decoder.Decode(&doc) != nil {
			break
		}
		if doc.Kind == "ValidatingAdmissionPolicy" && doc.Metadata.Name == name {
			return doc.Spec
		}
	}
	t.Fatal("no catalog policy", name)
	return celPolicy{}
}

// loadOverlayPolicies fills the chart's placeholders as the template does.
func loadOverlayPolicies(t *testing.T, size, class, mode string) map[string]celPolicy {
	t.Helper()
	raw, err := os.ReadFile(overlayPolicies)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.NewReplacer("__CLAIM_SIZE__", "'"+size+"'", "__STORAGE_CLASS__", "'"+class+"'", "__ACCESS_MODE__", "'"+mode+"'").Replace(string(raw))
	var doc map[string]struct {
		Spec celPolicy `yaml:"spec"`
	}
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatal(err)
	}
	policies := map[string]celPolicy{}
	for name, entry := range doc {
		policies[name] = entry.Spec
	}
	return policies
}

type celRequest struct {
	operation, resource, username, namespace string
	groups                                   []string
	object, oldObject                        map[string]any
}

// celVerdict is "skip" when the policy does not apply, else "admit" or "deny".
func celVerdict(t *testing.T, p celPolicy, r celRequest) string {
	t.Helper()
	matched := false
	for _, rule := range p.MatchConstraints.ResourceRules {
		if slices.Contains(rule.Operations, r.operation) && slices.Contains(rule.Resources, r.resource) {
			matched = true
		}
	}
	if !matched {
		return "skip"
	}
	// The API server compiles with homogeneous aggregate literals.
	env, err := cel.NewEnv(cel.HomogeneousAggregateLiterals(), ext.Strings(ext.StringsVersion(2)), cel.Variable("object", cel.DynType), cel.Variable("oldObject", cel.DynType),
		cel.Variable("request", cel.DynType), cel.Variable("variables", cel.MapType(cel.StringType, cel.DynType)))
	if err != nil {
		t.Fatal(err)
	}
	groups := []any{}
	for _, g := range r.groups {
		groups = append(groups, g)
	}
	vars := map[string]any{}
	input := map[string]any{"object": r.object, "oldObject": r.oldObject, "variables": vars,
		"request": map[string]any{"operation": r.operation, "namespace": r.namespace, "userInfo": map[string]any{"username": r.username, "groups": groups}}}
	if r.object == nil {
		input["object"] = nil
	}
	if r.oldObject == nil {
		input["oldObject"] = nil
	}
	eval := func(expression string) any {
		ast, issues := env.Compile(expression)
		if issues != nil && issues.Err() != nil {
			t.Fatal("compile", expression, issues.Err())
		}
		program, err := env.Program(ast)
		if err != nil {
			t.Fatal(err)
		}
		out, _, err := program.Eval(input)
		if err != nil {
			// The API server denies on an evaluation error (failurePolicy Fail).
			return false
		}
		return out.Value()
	}
	for _, c := range p.MatchConditions {
		if eval(c.Expression) != true {
			return "skip"
		}
	}
	for _, v := range p.Variables {
		vars[v.Name] = eval(v.Expression)
	}
	for _, v := range p.Validations {
		if eval(v.Expression) != true {
			return "deny"
		}
	}
	return "admit"
}

func asPlain(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func overlayRunObject(t *testing.T) map[string]any {
	r := overlayRequestFixture()
	r.Artifacts = "io.quarkus.platform:quarkus-bom:3.15.2:pom\norg.apache.commons:commons-text:1.10.0:jar"
	return asPlain(t, DependencyOverlayRun(r, "deps-overlay-"+r.Key[:32]+"-0a1b2c"))
}

func runSpec(run map[string]any) map[string]any { return run["spec"].(map[string]any) }

func runParam(run map[string]any, name string) map[string]any {
	for _, p := range runSpec(run)["params"].([]any) {
		if p.(map[string]any)["name"] == name {
			return p.(map[string]any)
		}
	}
	return nil
}

// The run the verifier builds is admitted by both policies; every field the
// policies pin refuses the run when it changes.
func TestOverlayRunAdmissionPinsTheVerifiersRun(t *testing.T) {
	catalog := loadCatalogPolicy(t, "ai-sdlc-ci-pipelineruns")
	chart := loadOverlayPolicies(t, "2Gi", "", "ReadWriteOnce")["ai-sdlc-verifier-dependency-overlay-runs"]
	create := func(run map[string]any, user string, groups ...string) (string, string) {
		r := celRequest{operation: "CREATE", resource: "pipelineruns", namespace: CINamespace, username: user, groups: groups, object: run}
		return celVerdict(t, catalog, r), celVerdict(t, chart, r)
	}
	if c, v := create(overlayRunObject(t), verifierSA); c != "admit" || v != "admit" {
		t.Fatal("the verifier's run is refused", c, v)
	}
	// A cluster administrator may run the pipeline by hand (the chart policy
	// does not apply); any other identity may not.
	if c, v := create(overlayRunObject(t), "kubernetes-admin", "kubeadm:cluster-admins"); c != "admit" || v != "skip" {
		t.Fatal("administrator", c, v)
	}
	if c, _ := create(overlayRunObject(t), executionSA); c != "deny" {
		t.Fatal("the execution controller may run the overlay pipeline", c)
	}
	sealer := func(run map[string]any, task string) map[string]any {
		for _, s := range runSpec(run)["taskRunSpecs"].([]any) {
			if s.(map[string]any)["pipelineTaskName"] == task {
				return s.(map[string]any)
			}
		}
		t.Fatal("no task spec", task)
		return nil
	}
	for name, c := range map[string]struct {
		change func(run map[string]any)
		// Which policy refuses: the catalog (for everyone) or the chart
		// (the verifier's runs).
		catalog bool
	}{
		"snapshot": {func(r map[string]any) { runParam(r, "artifacts")["value"] = "a:b:1.0-SNAPSHOT:jar" }, true},
		"timestamped snapshot": {func(r map[string]any) {
			runParam(r, "artifacts")["value"] = "a:b:1.0-20240101.123456-7:jar"
		}, true},
		"range":            {func(r map[string]any) { runParam(r, "artifacts")["value"] = "a:b:[1.0,2.0):jar" }, true},
		"property":         {func(r map[string]any) { runParam(r, "artifacts")["value"] = "a:b:${v}:jar" }, true},
		"option":           {func(r map[string]any) { runParam(r, "artifacts")["value"] = "-Dmaven.repo.local=/x:b:1:jar" }, true},
		"classifier":       {func(r map[string]any) { runParam(r, "artifacts")["value"] = "a:b:1:jar:sources" }, true},
		"trailing newline": {func(r map[string]any) { runParam(r, "artifacts")["value"] = "a:b:1:jar\n" }, true},
		"too many": {func(r map[string]any) {
			runParam(r, "artifacts")["value"] = strings.TrimSuffix(strings.Repeat("a:b:1:jar\n", 33), "\n")
		}, true},
		"key": {func(r map[string]any) { runParam(r, "overlay-key")["value"] = strings.Repeat("A", 64) }, true},
		"platform list grammar": {func(r map[string]any) {
			runSpec(r)["params"] = append(runSpec(r)["params"].([]any), map[string]any{"name": "platform-dependencies", "value": "bom:g:a:1\nplugin:g:p:1"})
		}, true},
		"platform list snapshot": {func(r map[string]any) {
			runSpec(r)["params"] = append(runSpec(r)["params"].([]any), map[string]any{"name": "platform-dependencies", "value": "bom:g:a:1-SNAPSHOT"})
		}, true},
		"platform list too long": {func(r map[string]any) {
			runSpec(r)["params"] = append(runSpec(r)["params"].([]any), map[string]any{"name": "platform-dependencies",
				"value": "bom:g:a:1" + strings.Repeat("\ndep:g:b:jar:-:compile:-", 256)})
		}, true},
		// Every occurrence counts: a valid list does not cover a malformed
		// second one.
		"platform list twice, one malformed": {func(r map[string]any) {
			runSpec(r)["params"] = append(runSpec(r)["params"].([]any), map[string]any{"name": "platform-dependencies", "value": "bom:g:a:1"},
				map[string]any{"name": "platform-dependencies", "value": "<project/>"})
		}, true},
		"platform list twice, both valid": {func(r map[string]any) {
			runSpec(r)["params"] = append(runSpec(r)["params"].([]any), map[string]any{"name": "platform-dependencies", "value": "bom:g:a:1"},
				map[string]any{"name": "platform-dependencies", "value": "bom:g:a:1"})
		}, true},
		"other claim": {func(r map[string]any) {
			runSpec(r)["workspaces"].([]any)[0].(map[string]any)["persistentVolumeClaim"] = map[string]any{"claimName": "deps-overlay-" + strings.Repeat("c", 64)}
		}, true},
		"cache claim": {func(r map[string]any) {
			runSpec(r)["workspaces"].([]any)[0].(map[string]any)["persistentVolumeClaim"] = map[string]any{"claimName": "deps-" + strings.Repeat("a", 64)}
		}, true},
		"read-only flag": {func(r map[string]any) {
			runSpec(r)["workspaces"].([]any)[0].(map[string]any)["persistentVolumeClaim"].(map[string]any)["readOnly"] = false
		}, true},
		"other settings": {func(r map[string]any) {
			runSpec(r)["workspaces"].([]any)[1].(map[string]any)["configMap"] = map[string]any{"name": "custom"}
		}, true},
		"sealer on resolve": {func(r map[string]any) {
			runSpec(r)["taskRunSpecs"] = append(runSpec(r)["taskRunSpecs"].([]any), map[string]any{"pipelineTaskName": "resolve",
				"serviceAccountName": DependencyOverlaySealerAccount, "podTemplate": map[string]any{"automountServiceAccountToken": true}})
		}, true},
		"token on resolve": {func(r map[string]any) {
			runSpec(r)["taskRunSpecs"] = append(runSpec(r)["taskRunSpecs"].([]any), map[string]any{"pipelineTaskName": "resolve",
				"podTemplate": map[string]any{"automountServiceAccountToken": true}})
		}, true},
		"other account": {func(r map[string]any) { sealer(r, "seal")["serviceAccountName"] = "default" }, true},
		"runner token": {func(r map[string]any) {
			runSpec(r)["taskRunTemplate"].(map[string]any)["podTemplate"] = map[string]any{"automountServiceAccountToken": true}
		}, true},
		"egress label": {func(r map[string]any) {
			r["metadata"].(map[string]any)["labels"] = map[string]any{"ai-sdlc.io/ci-egress": "fetch"}
		}, true},
		// The verifier's own shape (chart policy).
		"name": {func(r map[string]any) {
			r["metadata"].(map[string]any)["name"] = "deps-overlay-" + strings.Repeat("c", 32) + "-0a1b2c"
		}, false},
		"size":  {func(r map[string]any) { runParam(r, "claim-size")["value"] = "9Gi" }, false},
		"class": {func(r map[string]any) { runParam(r, "storage-class")["value"] = "fast" }, false},
		"mode":  {func(r map[string]any) { runParam(r, "access-mode")["value"] = "ReadWriteMany" }, false},
		"extra param": {func(r map[string]any) {
			runSpec(r)["params"] = append(runSpec(r)["params"].([]any), map[string]any{"name": "x", "value": "y"})
		}, false},
		"no seal spec": {func(r map[string]any) { runSpec(r)["taskRunSpecs"] = runSpec(r)["taskRunSpecs"].([]any)[:1] }, false},
		"seal resources": {func(r map[string]any) {
			sealer(r, "seal")["computeResources"] = map[string]any{"limits": map[string]any{"memory": "8Gi"}}
		}, false},
		// The overlay policy applies to overlay runs only (#1057); the
		// catalog refuses the verifier this pipeline, and
		// ai-sdlc-verifier-pipelineruns any pipeline the installation does
		// not enable (TestVerifierRunsOnlyTheEnabledPipelines).
		"other pipeline": {func(r map[string]any) {
			runSpec(r)["pipelineRef"] = map[string]any{"name": "ai-sdlc-maven-dependencies"}
		}, true},
	} {
		run := overlayRunObject(t)
		c.change(run)
		catalogVerdict, chartVerdict := create(run, verifierSA)
		if (c.catalog && catalogVerdict != "deny") || (!c.catalog && chartVerdict != "deny") {
			t.Errorf("%s admitted: catalog %s, chart %s", name, catalogVerdict, chartVerdict)
		}
	}
	// A platform move's run (issue #1499) carries its dependency list.
	platform := overlayRequestFixture()
	platform.PlatformDependencies = "bom:io.quarkus.platform:quarkus-bom:3.33.5\ndep:io.quarkus:quarkus-arc:jar:-:compile:-\ndep:org.assertj:assertj-core:jar:-:test:3.27.7"
	if c, v := create(asPlain(t, DependencyOverlayRun(platform, "deps-overlay-"+platform.Key[:32]+"-0a1b2c")), verifierSA); c != "admit" || v != "admit" {
		t.Fatal("the verifier's platform run is refused", c, v)
	}
	// The chart's settings are the installation's: a shared-storage
	// installation admits its own class and mode only.
	shared := loadOverlayPolicies(t, "4Gi", "ai-sdlc-shared", "ReadWriteMany")["ai-sdlc-verifier-dependency-overlay-runs"]
	r := overlayRequestFixture()
	r.Size, r.StorageClass, r.AccessMode = "4Gi", "ai-sdlc-shared", "ReadWriteMany"
	run := asPlain(t, DependencyOverlayRun(r, "deps-overlay-"+r.Key[:32]+"-0a1b2c"))
	if celVerdict(t, shared, celRequest{operation: "CREATE", resource: "pipelineruns", username: verifierSA, object: run}) != "admit" ||
		celVerdict(t, shared, celRequest{operation: "CREATE", resource: "pipelineruns", username: verifierSA, object: overlayRunObject(t)}) != "deny" {
		t.Fatal("shared-storage settings")
	}
}

// The other catalog pipelines keep the token-free runner: the sealer
// account is admitted only on the overlay pipeline's prepare and seal.
func TestSealerAccountOnlyOnTheOverlayPipeline(t *testing.T) {
	catalog := loadCatalogPolicy(t, "ai-sdlc-ci-pipelineruns")
	run := map[string]any{"spec": map[string]any{
		"pipelineRef": map[string]any{"name": "ai-sdlc-npm-lock-update"},
		"params":      []any{map[string]any{"name": "repository", "value": "a/b"}},
		"taskRunTemplate": map[string]any{"serviceAccountName": "ai-sdlc-ci-runner",
			"podTemplate": map[string]any{"automountServiceAccountToken": false}},
		"taskRunSpecs": []any{map[string]any{"pipelineTaskName": "prepare", "serviceAccountName": DependencyOverlaySealerAccount,
			"podTemplate": map[string]any{"automountServiceAccountToken": true}}},
	}}
	if got := celVerdict(t, catalog, celRequest{operation: "CREATE", resource: "pipelineruns", username: "kubernetes-admin", groups: []string{"system:masters"}, object: run}); got != "deny" {
		t.Fatal("the sealer account on another pipeline", got)
	}
}

func overlayClaim(namespace, state string) map[string]any {
	key := strings.Repeat("ab", 32)
	spec := map[string]any{"accessModes": []any{"ReadWriteOnce"}, "resources": map[string]any{"requests": map[string]any{"storage": "2Gi"}},
		"storageClassName": "standard"}
	if namespace == VerifierNamespace {
		spec["volumeName"] = "pvc-0f9e8d7c-1111-4000-8000-00000000abcd"
	}
	return map[string]any{"metadata": map[string]any{"name": "deps-overlay-" + key, "namespace": namespace,
		"labels":      map[string]any{"ai-sdlc.io/dependency-state": state},
		"annotations": map[string]any{"ai-sdlc.io/dependency-key": key}}, "spec": spec}
}

func TestSealerClaimAdmission(t *testing.T) {
	policy := loadOverlayPolicies(t, "2Gi", "", "ReadWriteOnce")["ai-sdlc-ci-overlay-sealer-claims"]
	request := func(op, namespace string, object, old map[string]any, user string) string {
		return celVerdict(t, policy, celRequest{operation: op, resource: "persistentvolumeclaims", namespace: namespace, username: user, object: object, oldObject: old})
	}
	if request("CREATE", CINamespace, overlayClaim(CINamespace, "resolving"), nil, sealerSA) != "admit" ||
		request("CREATE", VerifierNamespace, overlayClaim(VerifierNamespace, "sealed"), nil, sealerSA) != "admit" {
		t.Fatal("the sealer's claims are refused")
	}
	if request("DELETE", VerifierNamespace, nil, overlayClaim(VerifierNamespace, "sealed"), sealerSA) != "admit" ||
		request("DELETE", CINamespace, nil, overlayClaim(CINamespace, "resolving"), sealerSA) != "admit" {
		t.Fatal("the sealer's collection is refused")
	}
	// Other identities are not this policy's concern (RBAC grants them no
	// claim writes there).
	if request("CREATE", CINamespace, map[string]any{"metadata": map[string]any{"name": "x"}}, nil, "kubernetes-admin") != "skip" {
		t.Fatal("matched another identity")
	}
	cache := overlayClaim(VerifierNamespace, "sealed")
	cache["metadata"].(map[string]any)["name"] = "deps-" + strings.Repeat("ab", 32)
	for name, c := range map[string]struct {
		op, namespace string
		change        func(map[string]any)
		old           bool
	}{
		"cache claim delete":  {"DELETE", VerifierNamespace, func(c map[string]any) { c["metadata"].(map[string]any)["name"] = "deps-" + strings.Repeat("ab", 32) }, true},
		"source claim delete": {"DELETE", CINamespace, func(c map[string]any) { c["metadata"].(map[string]any)["name"] = "pvc-0a1b2c3d4e" }, true},
		"update":              {"UPDATE", VerifierNamespace, func(map[string]any) {}, false},
		"other name":          {"CREATE", VerifierNamespace, func(c map[string]any) { c["metadata"].(map[string]any)["name"] = "deps-" + strings.Repeat("ab", 32) }, false},
		"other key": {"CREATE", VerifierNamespace, func(c map[string]any) {
			c["metadata"].(map[string]any)["annotations"] = map[string]any{"ai-sdlc.io/dependency-key": strings.Repeat("c", 64)}
		}, false},
		"unsealed": {"CREATE", VerifierNamespace, func(c map[string]any) {
			c["metadata"].(map[string]any)["labels"] = map[string]any{"ai-sdlc.io/dependency-state": "resolving"}
		}, false},
		"no volume": {"CREATE", VerifierNamespace, func(c map[string]any) { delete(c["spec"].(map[string]any), "volumeName") }, false},
		"data source": {"CREATE", VerifierNamespace, func(c map[string]any) {
			c["spec"].(map[string]any)["dataSource"] = map[string]any{"kind": "PersistentVolumeClaim", "name": "x"}
		}, false},
		"work claim volume": {"CREATE", CINamespace, func(c map[string]any) { c["spec"].(map[string]any)["volumeName"] = "pv-cache" }, false},
		"work claim sealed": {"CREATE", CINamespace, func(c map[string]any) {
			c["metadata"].(map[string]any)["labels"] = map[string]any{"ai-sdlc.io/dependency-state": "sealed"}
		}, false},
		"work claim size": {"CREATE", CINamespace, func(c map[string]any) {
			c["spec"].(map[string]any)["resources"] = map[string]any{"requests": map[string]any{"storage": "100Gi"}}
		}, false},
		"work claim mode":        {"CREATE", CINamespace, func(c map[string]any) { c["spec"].(map[string]any)["accessModes"] = []any{"ReadWriteMany"} }, false},
		"work claim selector":    {"CREATE", CINamespace, func(c map[string]any) { c["spec"].(map[string]any)["selector"] = map[string]any{} }, false},
		"work claim no class":    {"CREATE", CINamespace, func(c map[string]any) { delete(c["spec"].(map[string]any), "storageClassName") }, false},
		"work claim empty class": {"CREATE", CINamespace, func(c map[string]any) { c["spec"].(map[string]any)["storageClassName"] = "" }, false},
		"static volume":          {"CREATE", VerifierNamespace, func(c map[string]any) { c["spec"].(map[string]any)["volumeName"] = "pv-cache" }, false},
		"sealed size": {"CREATE", VerifierNamespace, func(c map[string]any) {
			c["spec"].(map[string]any)["resources"] = map[string]any{"requests": map[string]any{"storage": "100Gi"}}
		}, false},
		"sealed mode":     {"CREATE", VerifierNamespace, func(c map[string]any) { c["spec"].(map[string]any)["accessModes"] = []any{"ReadOnlyMany"} }, false},
		"sealed no class": {"CREATE", VerifierNamespace, func(c map[string]any) { c["spec"].(map[string]any)["storageClassName"] = "" }, false},
		"work claim data from": {"CREATE", CINamespace, func(c map[string]any) {
			c["spec"].(map[string]any)["dataSourceRef"] = map[string]any{"kind": "PersistentVolumeClaim", "name": "ai-sdlc-ci-maven-cache-0"}
		}, false},
	} {
		state := "sealed"
		if c.namespace == CINamespace {
			state = "resolving"
		}
		claim := overlayClaim(c.namespace, state)
		c.change(claim)
		var got string
		if c.old {
			got = request(c.op, c.namespace, nil, claim, sealerSA)
		} else {
			got = request(c.op, c.namespace, claim, claim, sealerSA)
		}
		if got != "deny" {
			t.Errorf("%s admitted: %s", name, got)
		}
	}
	// With a configured class, the work claim must use it.
	classed := loadOverlayPolicies(t, "2Gi", "ai-sdlc-shared", "ReadWriteOnce")["ai-sdlc-ci-overlay-sealer-claims"]
	if celVerdict(t, classed, celRequest{operation: "CREATE", resource: "persistentvolumeclaims", namespace: CINamespace, username: sealerSA, object: overlayClaim(CINamespace, "resolving")}) != "deny" {
		t.Fatal("another class admitted")
	}
}

func overlayVolume(namespace, claim string) map[string]any {
	ref := map[string]any{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "namespace": namespace, "name": claim}
	if namespace == CINamespace {
		ref["uid"] = "0f9e8d7c-0000-4000-8000-000000000000"
		ref["resourceVersion"] = "12"
	}
	return map[string]any{"metadata": map[string]any{"name": "pvc-0f9e8d7c-1111-4000-8000-00000000abcd", "annotations": map[string]any{"pv.kubernetes.io/provisioned-by": "rancher.io/local-path"}},
		"spec": map[string]any{"capacity": map[string]any{"storage": "2Gi"}, "accessModes": []any{"ReadWriteOnce"}, "claimRef": ref,
			"persistentVolumeReclaimPolicy": "Delete", "storageClassName": "standard", "volumeMode": "Filesystem",
			"hostPath": map[string]any{"path": "/var/local-path-provisioner/pvc-123"},
			"nodeAffinity": map[string]any{"required": map[string]any{"nodeSelectorTerms": []any{map[string]any{"matchExpressions": []any{
				map[string]any{"key": "kubernetes.io/hostname", "operator": "In", "values": []any{"ai-sdlc-worker"}}}}}}}}}
}

func TestSealerVolumeAdmissionMovesOnlyTheClaimReference(t *testing.T) {
	policy := loadOverlayPolicies(t, "2Gi", "", "ReadWriteOnce")["ai-sdlc-ci-overlay-sealer-volumes"]
	name := "deps-overlay-" + strings.Repeat("ab", 32)
	update := func(object, old map[string]any) string {
		return celVerdict(t, policy, celRequest{operation: "UPDATE", resource: "persistentvolumes", username: sealerSA, object: object, oldObject: old})
	}
	if update(overlayVolume(VerifierNamespace, name), overlayVolume(CINamespace, name)) != "admit" {
		t.Fatal("the hand-over is refused")
	}
	for label, change := range map[string]func(object, old map[string]any){
		"cache volume": func(o, old map[string]any) {
			old["spec"].(map[string]any)["claimRef"].(map[string]any)["name"] = "ai-sdlc-ci-maven-cache-0123456789abcdef"
			o["spec"].(map[string]any)["claimRef"].(map[string]any)["name"] = "ai-sdlc-ci-maven-cache-0123456789abcdef"
		},
		"source volume": func(o, old map[string]any) {
			old["spec"].(map[string]any)["claimRef"].(map[string]any)["name"] = "pvc-0a1b2c3d4e"
		},
		"renamed": func(o, _ map[string]any) {
			o["spec"].(map[string]any)["claimRef"].(map[string]any)["name"] = "deps-overlay-" + strings.Repeat("c", 64)
		},
		"other target": func(o, _ map[string]any) {
			o["spec"].(map[string]any)["claimRef"].(map[string]any)["namespace"] = "default"
		},
		"from verifiers": func(_, old map[string]any) {
			old["spec"].(map[string]any)["claimRef"].(map[string]any)["namespace"] = VerifierNamespace
		},
		"with uid": func(o, _ map[string]any) { o["spec"].(map[string]any)["claimRef"].(map[string]any)["uid"] = "x" },
		"reclaim":  func(o, _ map[string]any) { o["spec"].(map[string]any)["persistentVolumeReclaimPolicy"] = "Retain" },
		"path":     func(o, _ map[string]any) { o["spec"].(map[string]any)["hostPath"] = map[string]any{"path": "/etc"} },
		"affinity": func(o, _ map[string]any) { delete(o["spec"].(map[string]any), "nodeAffinity") },
		"modes":    func(o, _ map[string]any) { o["spec"].(map[string]any)["accessModes"] = []any{"ReadWriteMany"} },
		"mount options": func(o, old map[string]any) {
			old["spec"].(map[string]any)["mountOptions"] = []any{"ro"}
			o["spec"].(map[string]any)["mountOptions"] = []any{"rw"}
		},
		"capacity":     func(o, _ map[string]any) { o["spec"].(map[string]any)["capacity"] = map[string]any{"storage": "200Gi"} },
		"label":        func(o, _ map[string]any) { o["metadata"].(map[string]any)["labels"] = map[string]any{"a": "b"} },
		"no reference": func(o, _ map[string]any) { delete(o["spec"].(map[string]any), "claimRef") },
		"static volume": func(o, old map[string]any) {
			delete(old["metadata"].(map[string]any), "annotations")
			delete(o["metadata"].(map[string]any), "annotations")
		},
		"other volume name": func(o, old map[string]any) {
			old["metadata"].(map[string]any)["name"] = "pv-static"
			o["metadata"].(map[string]any)["name"] = "pv-static"
		},
	} {
		object, old := overlayVolume(VerifierNamespace, name), overlayVolume(CINamespace, name)
		change(object, old)
		if got := update(object, old); got != "deny" {
			t.Errorf("%s admitted: %s", label, got)
		}
	}
	// Every PersistentVolumeSpec field but claimRef is compared.
	raw, _ := os.ReadFile(overlayPolicies)
	var fields []string
	var walk func(reflect.Type)
	walk = func(typ reflect.Type) {
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			tag := strings.Split(f.Tag.Get("json"), ",")
			if f.Anonymous || slices.Contains(tag[1:], "inline") {
				walk(f.Type)
				continue
			}
			fields = append(fields, tag[0])
		}
	}
	walk(reflect.TypeOf(core.PersistentVolumeSpec{}))
	for _, field := range fields {
		compared := "(has(object.spec." + field + ") == has(oldObject.spec." + field + ")) && (!has(object.spec." + field + ") || object.spec." + field + " == oldObject.spec." + field + ")"
		if field != "claimRef" && !strings.Contains(string(raw), compared) {
			t.Error("PersistentVolumeSpec field not compared:", field)
		}
	}
}

func TestSealerDeletesOnlyFinishedOverlayRuns(t *testing.T) {
	policy := loadOverlayPolicies(t, "2Gi", "", "ReadWriteOnce")["ai-sdlc-ci-overlay-sealer-runs"]
	run := func(pipeline string, finished bool) map[string]any {
		r := map[string]any{"spec": map[string]any{"pipelineRef": map[string]any{"name": pipeline}}, "status": map[string]any{}}
		if finished {
			r["status"].(map[string]any)["completionTime"] = "2026-12-07T00:00:00Z"
		}
		return r
	}
	remove := func(old map[string]any) string {
		return celVerdict(t, policy, celRequest{operation: "DELETE", resource: "pipelineruns", namespace: CINamespace, username: sealerSA, oldObject: old})
	}
	if remove(run(DependencyOverlayPipeline, true)) != "admit" || remove(run(DependencyOverlayPipeline, false)) != "deny" ||
		remove(run("ai-sdlc-maven-image", true)) != "deny" {
		t.Fatal("run collection")
	}
}

// The catalog policy checks the artifacts grammar of
// project.ValidOverlayArtifactsParam (the shared vectors, which the task's
// own validation also runs in tools/test_tekton_ci_pipeline.py), except
// duplicate lines, which only the task and the verifier refuse.
func TestOverlayArtifactsAdmissionMatchesTheSharedVectors(t *testing.T) {
	raw, err := os.ReadFile("../project/testdata/overlay-artifacts.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Accepted []string `json:"accepted"`
		Refused  []string `json:"refused"`
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	catalog := loadCatalogPolicy(t, "ai-sdlc-ci-pipelineruns")
	check := func(artifacts string) string {
		run := overlayRunObject(t)
		runParam(run, "artifacts")["value"] = artifacts
		return celVerdict(t, catalog, celRequest{operation: "CREATE", resource: "pipelineruns", username: verifierSA, object: run})
	}
	for _, artifacts := range vectors.Accepted {
		if got := check(artifacts); got != "admit" {
			t.Errorf("refused %q", artifacts)
		}
	}
	for _, artifacts := range vectors.Refused {
		lines := strings.Split(artifacts, "\n")
		if len(lines) == 2 && lines[0] == lines[1] && lines[0] != "" {
			continue
		}
		if got := check(artifacts); got != "deny" {
			t.Errorf("admitted %q", artifacts)
		}
	}
}

// sealerPod is a pod as Tekton creates it for a pipeline task, mounting
// claim (issue #1066: claim protection keeps a deleted work claim while any
// pod names it, finished or not).
func sealerPod(pipeline, task, phase, claim string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"name": "run-" + task + "-pod", "namespace": CINamespace,
			"labels": map[string]any{"tekton.dev/pipeline": pipeline, "tekton.dev/pipelineTask": task}},
		"spec": map[string]any{"volumes": []any{
			map[string]any{"name": "ws-a", "persistentVolumeClaim": map[string]any{"claimName": claim}},
			map[string]any{"name": "tekton-internal-workspace", "emptyDir": map[string]any{}}}},
		"status": map[string]any{"phase": phase},
	}
}

func TestSealerDeletesOnlyFinishedResolvePodsHoldingAnOverlayClaim(t *testing.T) {
	policy := loadOverlayPolicies(t, "2Gi", "", "ReadWriteOnce")["ai-sdlc-ci-overlay-sealer-pods"]
	work := "deps-overlay-" + strings.Repeat("ab", 32)
	remove := func(username string, old map[string]any) string {
		return celVerdict(t, policy, celRequest{operation: "DELETE", resource: "pods", namespace: CINamespace, username: username, oldObject: old})
	}
	for _, phase := range []string{"Succeeded", "Failed"} {
		if got := remove(sealerSA, sealerPod(DependencyOverlayPipeline, "resolve", phase, work)); got != "admit" {
			t.Fatal("finished resolve pod", phase, got)
		}
	}
	unlabelled := sealerPod(DependencyOverlayPipeline, "resolve", "Succeeded", work)
	delete(unlabelled["metadata"].(map[string]any), "labels")
	noVolumes := sealerPod(DependencyOverlayPipeline, "resolve", "Succeeded", work)
	delete(noVolumes, "spec")
	noStatus := sealerPod(DependencyOverlayPipeline, "resolve", "Succeeded", work)
	delete(noStatus, "status")
	for label, pod := range map[string]map[string]any{
		"running":         sealerPod(DependencyOverlayPipeline, "resolve", "Running", work),
		"pending":         sealerPod(DependencyOverlayPipeline, "resolve", "Pending", work),
		"no status":       noStatus,
		"prepare task":    sealerPod(DependencyOverlayPipeline, "prepare", "Succeeded", work),
		"other pipeline":  sealerPod("ai-sdlc-maven-build-test", "resolve", "Succeeded", work),
		"cache pipeline":  sealerPod(DependencyCachePipeline, "fill-1", "Succeeded", "deps-"+strings.Repeat("ab", 32)),
		"cache claim":     sealerPod(DependencyOverlayPipeline, "resolve", "Succeeded", "deps-"+strings.Repeat("ab", 32)),
		"ci maven cache":  sealerPod(DependencyOverlayPipeline, "resolve", "Succeeded", "ai-sdlc-ci-maven-cache-0"),
		"no labels":       unlabelled,
		"no volumes":      noVolumes,
		"short key claim": sealerPod(DependencyOverlayPipeline, "resolve", "Succeeded", "deps-overlay-abc"),
	} {
		if got := remove(sealerSA, pod); got != "deny" {
			t.Error(label, got)
		}
	}
	// Other identities are not bound by this policy (RBAC decides for them).
	if remove(cacheSealerSA, sealerPod(DependencyOverlayPipeline, "resolve", "Succeeded", work)) != "skip" ||
		celVerdict(t, policy, celRequest{operation: "CREATE", resource: "pods", namespace: CINamespace, username: sealerSA,
			object: sealerPod(DependencyOverlayPipeline, "resolve", "Pending", work)}) != "skip" {
		t.Fatal("the policy matches only the overlay sealer's pod deletions")
	}
}
