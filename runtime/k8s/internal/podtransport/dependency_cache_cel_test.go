package podtransport

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	core "k8s.io/api/core/v1"
)

// The admission policies that bound the automated dependency cache refresh
// and seal (#1057): the catalog's generic PipelineRun policy, the chart's
// cache policies and the verifier's pipeline policy, evaluated with CEL the
// way the API server applies them (celVerdict).

const (
	cachePolicies    = "../../deploy/helm/ai-sdlc-k8s-runtime/files/dependency-cache-policies.yaml"
	verifierPolicies = "../../deploy/helm/ai-sdlc-k8s-runtime/files/dependency-verifier-policies.yaml"
	cacheSealerSA    = "system:serviceaccount:ai-sdlc-ci:ai-sdlc-ci-cache-sealer"
)

// The slot literals templates/dependency-cache.yaml renders for the
// manifest of cacheRequestFixture (test_helm.py checks the rendering).
const (
	cacheSlotStrings = `{'module-1': 'rest-heroes', 'services-1': 'none', 'browser-1': 'false', 'module-2': 'rest-villains', 'services-2': 'postgres', 'browser-2': 'true'}`
	cacheSlotArgs    = `{'maven-args-1': [], 'maven-args-2': ["-Dtest=!*IT"]}`
)

func loadChartPolicies(t *testing.T, path string, replacements ...string) map[string]celPolicy {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.NewReplacer(replacements...).Replace(string(raw))
	if strings.Contains(text, "__") {
		t.Fatal("unfilled placeholder in", path)
	}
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

func loadCachePolicies(t *testing.T, size, class, mode string) map[string]celPolicy {
	t.Helper()
	return loadChartPolicies(t, cachePolicies, "__CLAIM_SIZE__", "'"+size+"'", "__STORAGE_CLASS__", "'"+class+"'", "__ACCESS_MODE__", "'"+mode+"'",
		"__REPOSITORY__", "'os-santiago/quarkus-super-heroes'", "__SLOT_STRINGS__", cacheSlotStrings, "__SLOT_ARGS__", cacheSlotArgs)
}

func cacheRunObject(t *testing.T) map[string]any {
	r := cacheRequestFixture()
	return asPlain(t, DependencyCacheRun(r, "deps-cache-"+r.Key[:32]+"-0a1b2c"))
}

// The run the verifier builds is admitted by the catalog and the chart; every
// field the policies pin refuses the run when it changes.
func TestCacheRunAdmissionPinsTheVerifiersRun(t *testing.T) {
	catalog := loadCatalogPolicy(t, "ai-sdlc-ci-pipelineruns")
	chart := loadCachePolicies(t, "8Gi", "", "ReadWriteOnce")["ai-sdlc-verifier-dependency-cache-runs"]
	overlay := loadOverlayPolicies(t, "2Gi", "", "ReadWriteOnce")["ai-sdlc-verifier-dependency-overlay-runs"]
	create := func(run map[string]any, user string, groups ...string) (string, string) {
		r := celRequest{operation: "CREATE", resource: "pipelineruns", namespace: CINamespace, username: user, groups: groups, object: run}
		return celVerdict(t, catalog, r), celVerdict(t, chart, r)
	}
	if c, v := create(cacheRunObject(t), verifierSA); c != "admit" || v != "admit" {
		t.Fatal("the verifier's run is refused", c, v)
	}
	// The overlay policy does not apply to cache runs.
	if got := celVerdict(t, overlay, celRequest{operation: "CREATE", resource: "pipelineruns", username: verifierSA, object: cacheRunObject(t)}); got != "skip" {
		t.Fatal("the overlay policy judged a cache run", got)
	}
	// A cluster administrator may run the pipeline by hand; the execution
	// and delivery controllers may not.
	if c, v := create(cacheRunObject(t), "kubernetes-admin", "kubeadm:cluster-admins"); c != "admit" || v != "skip" {
		t.Fatal("administrator", c, v)
	}
	for _, user := range []string{executionSA, "system:serviceaccount:ai-sdlc-runtime:ai-sdlc-delivery-controller"} {
		if c, _ := create(cacheRunObject(t), user); c != "deny" {
			t.Fatal(user, "may run the cache pipeline", c)
		}
	}
	task := func(run map[string]any, name string) map[string]any {
		for _, s := range runSpec(run)["taskRunSpecs"].([]any) {
			if s.(map[string]any)["pipelineTaskName"] == name {
				return s.(map[string]any)
			}
		}
		t.Fatal("no task spec", name)
		return nil
	}
	workspace := func(run map[string]any, name string) map[string]any {
		for _, w := range runSpec(run)["workspaces"].([]any) {
			if w.(map[string]any)["name"] == name {
				return w.(map[string]any)
			}
		}
		t.Fatal("no workspace", name)
		return nil
	}
	for name, c := range map[string]struct {
		change  func(run map[string]any)
		catalog bool
	}{
		// For everyone (catalog).
		"key":      {func(r map[string]any) { runParam(r, "cache-key")["value"] = strings.Repeat("A", 64) }, true},
		"revision": {func(r map[string]any) { runParam(r, "revision")["value"] = "main" }, true},
		"other claim": {func(r map[string]any) {
			workspace(r, "maven-cache")["persistentVolumeClaim"] = map[string]any{"claimName": "deps-" + strings.Repeat("c", 64)}
		}, true},
		"ci cache claim": {func(r map[string]any) {
			workspace(r, "maven-cache")["persistentVolumeClaim"] = map[string]any{"claimName": "ai-sdlc-ci-maven-cache-0123456789abcdef"}
		}, true},
		"overlay claim": {func(r map[string]any) {
			workspace(r, "maven-cache")["persistentVolumeClaim"] = map[string]any{"claimName": "deps-overlay-" + strings.Repeat("ab", 32)}
		}, true},
		"read-only flag": {func(r map[string]any) {
			workspace(r, "maven-cache")["persistentVolumeClaim"].(map[string]any)["readOnly"] = false
		}, true},
		"source data": {func(r map[string]any) {
			workspace(r, "source")["volumeClaimTemplate"].(map[string]any)["spec"].(map[string]any)["dataSource"] = map[string]any{"kind": "PersistentVolumeClaim", "name": "x"}
		}, true},
		"sealer on a fill": {func(r map[string]any) {
			runSpec(r)["taskRunSpecs"] = append(runSpec(r)["taskRunSpecs"].([]any), map[string]any{"pipelineTaskName": "fill-1",
				"serviceAccountName": DependencyCacheSealerAccount, "podTemplate": map[string]any{"automountServiceAccountToken": true}})
		}, true},
		"token on the checkout": {func(r map[string]any) {
			runSpec(r)["taskRunSpecs"] = append(runSpec(r)["taskRunSpecs"].([]any), map[string]any{"pipelineTaskName": "checkout",
				"podTemplate": map[string]any{"automountServiceAccountToken": true}})
		}, true},
		"overlay sealer": {func(r map[string]any) { task(r, "seal")["serviceAccountName"] = DependencyOverlaySealerAccount }, true},
		"runner token": {func(r map[string]any) {
			runSpec(r)["taskRunTemplate"].(map[string]any)["podTemplate"] = map[string]any{"automountServiceAccountToken": true}
		}, true},
		"egress label": {func(r map[string]any) {
			r["metadata"].(map[string]any)["labels"] = map[string]any{"ai-sdlc.io/ci-egress": "fetch"}
		}, true},
		"step image": {func(r map[string]any) {
			runSpec(r)["params"] = append(runSpec(r)["params"].([]any), map[string]any{"name": "step-image", "value": "evil"})
		}, true},
		// The verifier's own shape (chart policy).
		"name": {func(r map[string]any) {
			r["metadata"].(map[string]any)["name"] = "deps-cache-" + strings.Repeat("c", 32) + "-0a1b2c"
		}, false},
		"repository": {func(r map[string]any) { runParam(r, "repository")["value"] = "attacker/fork" }, false},
		"size":       {func(r map[string]any) { runParam(r, "claim-size")["value"] = "99Gi" }, false},
		"class":      {func(r map[string]any) { runParam(r, "storage-class")["value"] = "fast" }, false},
		"mode":       {func(r map[string]any) { runParam(r, "access-mode")["value"] = "ReadWriteMany" }, false},
		"module":     {func(r map[string]any) { runParam(r, "module-1")["value"] = "rest-fights" }, false},
		"services":   {func(r map[string]any) { runParam(r, "services-2")["value"] = "postgres,mongodb" }, false},
		"maven args": {func(r map[string]any) { runParam(r, "maven-args-2")["value"] = []any{"-Dexec.skip=false"} }, false},
		"no args":    {func(r map[string]any) { runParam(r, "maven-args-2")["value"] = []any{} }, false},
		"browser":    {func(r map[string]any) { runParam(r, "browser-1")["value"] = "true" }, false},
		"extra module": {func(r map[string]any) {
			runSpec(r)["params"] = append(runSpec(r)["params"].([]any), map[string]any{"name": "module-3", "value": "rest-fights"})
		}, false},
		"missing slot": {func(r map[string]any) {
			params := runSpec(r)["params"].([]any)
			runSpec(r)["params"] = params[:len(params)-1]
		}, false},
		"duplicate slot": {func(r map[string]any) {
			params := runSpec(r)["params"].([]any)
			params[len(params)-1] = map[string]any{"name": "module-1", "value": "rest-heroes"}
		}, false},
		"swapped modules": {func(r map[string]any) {
			runParam(r, "module-1")["value"], runParam(r, "module-2")["value"] = "rest-villains", "rest-heroes"
		}, false},
		"no seal spec": {func(r map[string]any) { runSpec(r)["taskRunSpecs"] = runSpec(r)["taskRunSpecs"].([]any)[:1] }, false},
		"seal resources": {func(r map[string]any) {
			task(r, "seal")["computeResources"] = map[string]any{"limits": map[string]any{"memory": "8Gi"}}
		}, false},
		"third workspace": {func(r map[string]any) {
			runSpec(r)["workspaces"] = append(runSpec(r)["workspaces"].([]any), map[string]any{"name": "maven-settings", "configMap": map[string]any{"name": "ai-sdlc-maven-settings"}})
		}, false},
	} {
		run := cacheRunObject(t)
		c.change(run)
		catalogVerdict, chartVerdict := create(run, verifierSA)
		if (c.catalog && catalogVerdict != "deny") || (!c.catalog && chartVerdict != "deny") {
			t.Errorf("%s admitted: catalog %s, chart %s", name, catalogVerdict, chartVerdict)
		}
	}
	// The installation's settings: a shared-storage installation admits its
	// own class and mode only.
	shared := loadCachePolicies(t, "16Gi", "ai-sdlc-shared", "ReadWriteMany")["ai-sdlc-verifier-dependency-cache-runs"]
	r := cacheRequestFixture()
	r.Size, r.StorageClass, r.AccessMode = "16Gi", "ai-sdlc-shared", "ReadWriteMany"
	run := asPlain(t, DependencyCacheRun(r, "deps-cache-"+r.Key[:32]+"-0a1b2c"))
	if celVerdict(t, shared, celRequest{operation: "CREATE", resource: "pipelineruns", username: verifierSA, object: run}) != "admit" ||
		celVerdict(t, shared, celRequest{operation: "CREATE", resource: "pipelineruns", username: verifierSA, object: cacheRunObject(t)}) != "deny" {
		t.Fatal("shared-storage settings")
	}
}

// The verifier may create only the enabled dependency pipelines' runs.
func TestVerifierRunsOnlyTheEnabledPipelines(t *testing.T) {
	both := loadChartPolicies(t, verifierPolicies, "__PIPELINES__", "['ai-sdlc-maven-dependency-overlay', 'ai-sdlc-maven-dependency-cache']")["ai-sdlc-verifier-pipelineruns"]
	cacheOnly := loadChartPolicies(t, verifierPolicies, "__PIPELINES__", "['ai-sdlc-maven-dependency-cache']")["ai-sdlc-verifier-pipelineruns"]
	create := func(p celPolicy, run map[string]any, user string) string {
		return celVerdict(t, p, celRequest{operation: "CREATE", resource: "pipelineruns", namespace: CINamespace, username: user, object: run})
	}
	other := cacheRunObject(t)
	runSpec(other)["pipelineRef"] = map[string]any{"name": "ai-sdlc-maven-build-test"}
	if create(both, cacheRunObject(t), verifierSA) != "admit" || create(both, overlayRunObject(t), verifierSA) != "admit" ||
		create(both, other, verifierSA) != "deny" {
		t.Fatal("both enabled")
	}
	if create(cacheOnly, overlayRunObject(t), verifierSA) != "deny" || create(cacheOnly, cacheRunObject(t), verifierSA) != "admit" {
		t.Fatal("cache only")
	}
	if create(both, other, "kubernetes-admin") != "skip" {
		t.Fatal("matched another identity")
	}
}

// The catalog admits the cache sealer on the cache pipeline's prepare and
// seal only, and the overlay sealer never there.
func TestCacheSealerAccountOnlyOnTheCachePipeline(t *testing.T) {
	catalog := loadCatalogPolicy(t, "ai-sdlc-ci-pipelineruns")
	admin := func(run map[string]any) string {
		return celVerdict(t, catalog, celRequest{operation: "CREATE", resource: "pipelineruns", username: "kubernetes-admin", groups: []string{"system:masters"}, object: run})
	}
	overlay := overlayRunObject(t)
	for _, s := range runSpec(overlay)["taskRunSpecs"].([]any) {
		s.(map[string]any)["serviceAccountName"] = DependencyCacheSealerAccount
	}
	if admin(overlay) != "deny" {
		t.Fatal("the cache sealer on the overlay pipeline")
	}
	if admin(cacheRunObject(t)) != "admit" {
		t.Fatal("the cache run refused for an administrator")
	}
}

func cacheClaim(namespace, state string) map[string]any {
	key := strings.Repeat("ab", 32)
	spec := map[string]any{"accessModes": []any{"ReadWriteOnce"}, "resources": map[string]any{"requests": map[string]any{"storage": "8Gi"}},
		"storageClassName": "standard"}
	if namespace == VerifierNamespace {
		spec["volumeName"] = "pvc-0f9e8d7c-1111-4000-8000-00000000abcd"
	}
	return map[string]any{"metadata": map[string]any{"name": "deps-" + key, "namespace": namespace,
		"labels":      map[string]any{"ai-sdlc.io/dependency-state": state},
		"annotations": map[string]any{"ai-sdlc.io/dependency-key": key}}, "spec": spec}
}

func TestCacheSealerClaimAdmission(t *testing.T) {
	policy := loadCachePolicies(t, "8Gi", "", "ReadWriteOnce")["ai-sdlc-ci-cache-sealer-claims"]
	request := func(op, namespace string, object, old map[string]any, user string) string {
		return celVerdict(t, policy, celRequest{operation: op, resource: "persistentvolumeclaims", namespace: namespace, username: user, object: object, oldObject: old})
	}
	if request("CREATE", CINamespace, cacheClaim(CINamespace, "filling"), nil, cacheSealerSA) != "admit" ||
		request("CREATE", VerifierNamespace, cacheClaim(VerifierNamespace, "sealed"), nil, cacheSealerSA) != "admit" {
		t.Fatal("the sealer's claims are refused")
	}
	if request("DELETE", VerifierNamespace, nil, cacheClaim(VerifierNamespace, "sealed"), cacheSealerSA) != "admit" ||
		request("DELETE", CINamespace, nil, cacheClaim(CINamespace, "filling"), cacheSealerSA) != "admit" {
		t.Fatal("the sealer's collection is refused")
	}
	// The overlay sealer is not this policy's identity, and the cache
	// sealer is not the overlay policy's.
	if request("CREATE", CINamespace, map[string]any{"metadata": map[string]any{"name": "x"}}, nil, sealerSA) != "skip" ||
		celVerdict(t, loadOverlayPolicies(t, "2Gi", "", "ReadWriteOnce")["ai-sdlc-ci-overlay-sealer-claims"],
			celRequest{operation: "CREATE", resource: "persistentvolumeclaims", namespace: CINamespace, username: cacheSealerSA, object: cacheClaim(CINamespace, "filling")}) != "skip" {
		t.Fatal("matched another identity")
	}
	for name, c := range map[string]struct {
		op, namespace string
		change        func(map[string]any)
		old           bool
	}{
		"overlay delete": {"DELETE", VerifierNamespace, func(c map[string]any) {
			c["metadata"].(map[string]any)["name"] = "deps-overlay-" + strings.Repeat("ab", 32)
		}, true},
		"ci cache delete": {"DELETE", CINamespace, func(c map[string]any) {
			c["metadata"].(map[string]any)["name"] = "ai-sdlc-ci-maven-cache-0123456789abcdef"
		}, true},
		"source claim delete": {"DELETE", CINamespace, func(c map[string]any) { c["metadata"].(map[string]any)["name"] = "pvc-0a1b2c3d4e" }, true},
		"short key delete":    {"DELETE", VerifierNamespace, func(c map[string]any) { c["metadata"].(map[string]any)["name"] = "deps-abc" }, true},
		"update":              {"UPDATE", VerifierNamespace, func(map[string]any) {}, false},
		"overlay name": {"CREATE", VerifierNamespace, func(c map[string]any) {
			c["metadata"].(map[string]any)["name"] = "deps-overlay-" + strings.Repeat("ab", 32)
		}, false},
		"other key": {"CREATE", VerifierNamespace, func(c map[string]any) {
			c["metadata"].(map[string]any)["annotations"] = map[string]any{"ai-sdlc.io/dependency-key": strings.Repeat("c", 64)}
		}, false},
		"unsealed": {"CREATE", VerifierNamespace, func(c map[string]any) {
			c["metadata"].(map[string]any)["labels"] = map[string]any{"ai-sdlc.io/dependency-state": "filling"}
		}, false},
		"no volume": {"CREATE", VerifierNamespace, func(c map[string]any) { delete(c["spec"].(map[string]any), "volumeName") }, false},
		"data source": {"CREATE", VerifierNamespace, func(c map[string]any) {
			c["spec"].(map[string]any)["dataSource"] = map[string]any{"kind": "PersistentVolumeClaim", "name": "x"}
		}, false},
		"work claim volume": {"CREATE", CINamespace, func(c map[string]any) { c["spec"].(map[string]any)["volumeName"] = "pv-cache" }, false},
		"work claim sealed": {"CREATE", CINamespace, func(c map[string]any) {
			c["metadata"].(map[string]any)["labels"] = map[string]any{"ai-sdlc.io/dependency-state": "sealed"}
		}, false},
		"work claim resolving": {"CREATE", CINamespace, func(c map[string]any) {
			c["metadata"].(map[string]any)["labels"] = map[string]any{"ai-sdlc.io/dependency-state": "resolving"}
		}, false},
		"work claim size": {"CREATE", CINamespace, func(c map[string]any) {
			c["spec"].(map[string]any)["resources"] = map[string]any{"requests": map[string]any{"storage": "100Gi"}}
		}, false},
		"work claim mode":     {"CREATE", CINamespace, func(c map[string]any) { c["spec"].(map[string]any)["accessModes"] = []any{"ReadWriteMany"} }, false},
		"work claim selector": {"CREATE", CINamespace, func(c map[string]any) { c["spec"].(map[string]any)["selector"] = map[string]any{} }, false},
		"work claim data from": {"CREATE", CINamespace, func(c map[string]any) {
			c["spec"].(map[string]any)["dataSourceRef"] = map[string]any{"kind": "PersistentVolumeClaim", "name": "ai-sdlc-ci-maven-cache-0"}
		}, false},
		"static volume": {"CREATE", VerifierNamespace, func(c map[string]any) { c["spec"].(map[string]any)["volumeName"] = "pv-cache" }, false},
		"sealed size": {"CREATE", VerifierNamespace, func(c map[string]any) {
			c["spec"].(map[string]any)["resources"] = map[string]any{"requests": map[string]any{"storage": "100Gi"}}
		}, false},
		"sealed mode": {"CREATE", VerifierNamespace, func(c map[string]any) { c["spec"].(map[string]any)["accessModes"] = []any{"ReadOnlyMany"} }, false},
	} {
		state := "sealed"
		if c.namespace == CINamespace {
			state = "filling"
		}
		claim := cacheClaim(c.namespace, state)
		c.change(claim)
		var got string
		if c.old {
			got = request(c.op, c.namespace, nil, claim, cacheSealerSA)
		} else {
			got = request(c.op, c.namespace, claim, claim, cacheSealerSA)
		}
		if got != "deny" {
			t.Errorf("%s admitted: %s", name, got)
		}
	}
	classed := loadCachePolicies(t, "8Gi", "ai-sdlc-shared", "ReadWriteOnce")["ai-sdlc-ci-cache-sealer-claims"]
	if celVerdict(t, classed, celRequest{operation: "CREATE", resource: "persistentvolumeclaims", namespace: CINamespace, username: cacheSealerSA, object: cacheClaim(CINamespace, "filling")}) != "deny" {
		t.Fatal("another class admitted")
	}
}

func TestCacheSealerVolumeAdmissionMovesOnlyTheClaimReference(t *testing.T) {
	policy := loadCachePolicies(t, "8Gi", "", "ReadWriteOnce")["ai-sdlc-ci-cache-sealer-volumes"]
	name := "deps-" + strings.Repeat("ab", 32)
	update := func(object, old map[string]any, user string) string {
		return celVerdict(t, policy, celRequest{operation: "UPDATE", resource: "persistentvolumes", username: user, object: object, oldObject: old})
	}
	if update(overlayVolume(VerifierNamespace, name), overlayVolume(CINamespace, name), cacheSealerSA) != "admit" {
		t.Fatal("the hand-over is refused")
	}
	if update(overlayVolume(VerifierNamespace, name), overlayVolume(CINamespace, name), sealerSA) != "skip" {
		t.Fatal("matched the overlay sealer")
	}
	// The overlay sealer's volume policy refuses a cache volume.
	overlayPolicy := loadOverlayPolicies(t, "2Gi", "", "ReadWriteOnce")["ai-sdlc-ci-overlay-sealer-volumes"]
	if celVerdict(t, overlayPolicy, celRequest{operation: "UPDATE", resource: "persistentvolumes", username: sealerSA,
		object: overlayVolume(VerifierNamespace, name), oldObject: overlayVolume(CINamespace, name)}) != "deny" {
		t.Fatal("the overlay sealer may move a cache volume")
	}
	for label, change := range map[string]func(object, old map[string]any){
		"overlay volume": func(o, old map[string]any) {
			old["spec"].(map[string]any)["claimRef"].(map[string]any)["name"] = "deps-overlay-" + strings.Repeat("ab", 32)
			o["spec"].(map[string]any)["claimRef"].(map[string]any)["name"] = "deps-overlay-" + strings.Repeat("ab", 32)
		},
		"ci cache volume": func(o, old map[string]any) {
			old["spec"].(map[string]any)["claimRef"].(map[string]any)["name"] = "ai-sdlc-ci-maven-cache-0123456789abcdef"
			o["spec"].(map[string]any)["claimRef"].(map[string]any)["name"] = "ai-sdlc-ci-maven-cache-0123456789abcdef"
		},
		"source volume": func(_, old map[string]any) {
			old["spec"].(map[string]any)["claimRef"].(map[string]any)["name"] = "pvc-0a1b2c3d4e"
		},
		"renamed": func(o, _ map[string]any) {
			o["spec"].(map[string]any)["claimRef"].(map[string]any)["name"] = "deps-" + strings.Repeat("c", 64)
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
		"capacity": func(o, _ map[string]any) { o["spec"].(map[string]any)["capacity"] = map[string]any{"storage": "200Gi"} },
		"annotation": func(o, _ map[string]any) {
			o["metadata"].(map[string]any)["annotations"] = map[string]any{"pv.kubernetes.io/provisioned-by": "rancher.io/local-path", "x": "y"}
		},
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
		if got := update(object, old, cacheSealerSA); got != "deny" {
			t.Errorf("%s admitted: %s", label, got)
		}
	}
	raw, _ := os.ReadFile(cachePolicies)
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

func TestCacheSealerDeletesOnlyFinishedCacheRuns(t *testing.T) {
	policy := loadCachePolicies(t, "8Gi", "", "ReadWriteOnce")["ai-sdlc-ci-cache-sealer-runs"]
	run := func(pipeline string, finished bool) map[string]any {
		r := map[string]any{"spec": map[string]any{"pipelineRef": map[string]any{"name": pipeline}}, "status": map[string]any{}}
		if finished {
			r["status"].(map[string]any)["completionTime"] = "2026-12-07T00:00:00Z"
		}
		return r
	}
	remove := func(old map[string]any) string {
		return celVerdict(t, policy, celRequest{operation: "DELETE", resource: "pipelineruns", namespace: CINamespace, username: cacheSealerSA, oldObject: old})
	}
	if remove(run(DependencyCachePipeline, true)) != "admit" || remove(run(DependencyCachePipeline, false)) != "deny" ||
		remove(run(DependencyOverlayPipeline, true)) != "deny" || remove(run("ai-sdlc-maven-image", true)) != "deny" {
		t.Fatal("run collection")
	}
}

func TestCacheSealerDeletesOnlyFinishedFillPodsHoldingACacheClaim(t *testing.T) {
	policy := loadCachePolicies(t, "8Gi", "", "ReadWriteOnce")["ai-sdlc-ci-cache-sealer-pods"]
	work := "deps-" + strings.Repeat("cd", 32)
	remove := func(username string, old map[string]any) string {
		return celVerdict(t, policy, celRequest{operation: "DELETE", resource: "pods", namespace: CINamespace, username: username, oldObject: old})
	}
	for _, task := range []string{"fill-1", "fill-1-browser", "fill-8", "fill-8-browser"} {
		for _, phase := range []string{"Succeeded", "Failed"} {
			if got := remove(cacheSealerSA, sealerPod(DependencyCachePipeline, task, phase, work)); got != "admit" {
				t.Fatal("finished fill pod", task, phase, got)
			}
		}
	}
	for label, pod := range map[string]map[string]any{
		"running":         sealerPod(DependencyCachePipeline, "fill-1", "Running", work),
		"checkout task":   sealerPod(DependencyCachePipeline, "checkout", "Succeeded", work),
		"seal task":       sealerPod(DependencyCachePipeline, "seal", "Succeeded", work),
		"slot 9":          sealerPod(DependencyCachePipeline, "fill-9", "Succeeded", work),
		"suffixed task":   sealerPod(DependencyCachePipeline, "fill-1-browserx", "Succeeded", work),
		"overlay claim":   sealerPod(DependencyCachePipeline, "fill-1", "Succeeded", "deps-overlay-"+strings.Repeat("cd", 32)),
		"source claim":    sealerPod(DependencyCachePipeline, "fill-1", "Succeeded", "pvc-0015d05ccb"),
		"overlay resolve": sealerPod(DependencyOverlayPipeline, "resolve", "Succeeded", "deps-overlay-"+strings.Repeat("cd", 32)),
		"other pipeline":  sealerPod("ai-sdlc-maven-build-test", "fill-1", "Succeeded", work),
	} {
		if got := remove(cacheSealerSA, pod); got != "deny" {
			t.Error(label, got)
		}
	}
	if remove(sealerSA, sealerPod(DependencyCachePipeline, "fill-1", "Succeeded", work)) != "skip" {
		t.Fatal("the policy matches only the cache sealer's pod deletions")
	}
}
