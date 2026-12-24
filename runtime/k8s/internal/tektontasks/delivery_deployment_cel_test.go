package tektontasks

import (
	"flag"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/apifloor"
	"gopkg.in/yaml.v3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

// The chart's delivery Deployment admission policy
// (deploy/helm/ai-sdlc-k8s-runtime/files/delivery-deployment-validations.yaml,
// rendered into templates/delivery.yaml): an UPDATE of a production
// Deployment by the delivery controller may change only containers' images,
// and only to a manifest module of the pinned registry, pinned by digest.
// The file is generated from the field lists below (-update-delivery-policy)
// and evaluated here with CEL as the API server applies it.

var updateDeliveryPolicy = flag.Bool("update-delivery-policy", false, "rewrite the delivery Deployment admission validations")

const deliveryPolicyFile = "../../deploy/helm/ai-sdlc-k8s-runtime/files/delivery-deployment-validations.yaml"

// maxDeliveryContainers bounds the containers compared by index (CEL has no
// range; nested loops over unbounded lists exceed the cost budget).
const maxDeliveryContainers = 4

var (
	deploymentSpecFields = []string{"replicas", "selector", "strategy", "minReadySeconds", "revisionHistoryLimit", "progressDeadlineSeconds", "paused", "scheduling"}
	metadataFields       = []string{"labels", "annotations", "finalizers", "ownerReferences"}
	// podSpecFields are compared exactly, like every other field the delivery
	// controller may not change: setting, changing or removing one is refused,
	// and an unchanged value (set by whoever owns the Deployment) is admitted.
	podSpecFields = []string{"activeDeadlineSeconds", "affinity", "automountServiceAccountToken", "dnsConfig", "dnsPolicy", "enableServiceLinks",
		"ephemeralContainers", "evictionResponders", "hostAliases", "hostIPC", "hostNetwork", "hostPID", "hostUsers", "hostname", "hostnameOverride",
		"imagePullSecrets", "initContainers", "nodeName", "nodeSelector", "os", "overhead", "podNetwork", "preemptionPolicy", "priority", "priorityClassName",
		"readinessGates", "resourceClaims", "resources", "restartPolicy", "runtimeClassName", "schedulerName", "schedulingGates", "schedulingGroup",
		"securityContext", "serviceAccount", "serviceAccountName", "setHostnameAsFQDN", "shareProcessNamespace", "subdomain",
		"terminationGracePeriodSeconds", "tolerations", "topologySpreadConstraints", "volumes"}
	// retiredPodSpecFields left k8s.io/api but are still served by supported
	// API servers, which evaluate the policy: workloadRef (alpha, feature gate
	// GenericWorkload) is a 1.35 PodSpec field that 1.36 replaced with
	// schedulingGroup. The policy keeps comparing it so a 1.35 cluster with the
	// gate enabled cannot have it changed by the delivery controller (#1382).
	retiredPodSpecFields = []string{"workloadRef"}
	// The upcoming*Fields are compared before the vendored k8s.io/api has
	// them, so the policy covers them on the API servers that serve them
	// ahead of the module bump (#1714). Each names the k8s.io/api minor that
	// introduces it: k8s.io/api 0.38 adds DeploymentSpec.scheduling (feature
	// gate WorkloadWithDeployment), the Deployment's gang scheduling policy;
	// PodSpec.podNetwork (NetworkIsolatedPods), the network the Pod joins; and
	// Container.hostCgroupNamespace (CgroupNamespacesSupport), whether a
	// container shares the host's cgroup namespace. None is the delivery
	// controller's to set. The module bump to that minor must drop the entry
	// (the field stays in its compared list): TestDeliveryPolicyComparesEveryAPIField
	// refuses an entry the module already has, or should have by its minor.
	upcomingDeploymentSpecFields = []upcomingField{{"scheduling", 38}}
	upcomingPodSpecFields        = []upcomingField{{"podNetwork", 38}}
	upcomingContainerFields      = []upcomingField{{"hostCgroupNamespace", 38}}
	containerFields              = []string{"args", "command", "env", "envFrom", "hostCgroupNamespace", "imagePullPolicy", "lifecycle", "livenessProbe", "name", "ports",
		"readinessProbe", "resizePolicy", "resources", "restartPolicy", "restartPolicyRules", "securityContext", "startupProbe", "stdin", "stdinOnce",
		"terminationMessagePath", "terminationMessagePolicy", "tty", "volumeDevices", "volumeMounts", "workingDir"}
)

// upcomingField is a field compared before the vendored k8s.io/api has it;
// minor is the k8s.io/api 0.<minor> release that introduces it.
type upcomingField struct {
	name  string
	minor int
}

func upcomingNames(upcoming []upcomingField) []string {
	out := make([]string, len(upcoming))
	for i, u := range upcoming {
		out[i] = u.name
	}
	return out
}

// expectedFields is the compared list a struct needs: its fields in the
// vendored k8s.io/api (0.<moduleMinor>) plus the upcoming ones. It reports an
// upcoming entry missing from the compared list, one the module already has
// (stale: the bump must drop it) and one the module should have by its minor
// but lacks (bogus).
func expectedFields(list string, compared, api []string, upcoming []upcomingField, moduleMinor int) ([]string, []string) {
	out := slices.Clone(api)
	var problems []string
	for _, u := range upcoming {
		switch {
		case u.name == "" || u.minor <= 0:
			problems = append(problems, fmt.Sprintf("upcoming entry %+v has no field or minor", u))
			continue
		case !slices.Contains(compared, u.name):
			problems = append(problems, fmt.Sprintf("upcoming field %s is not in %s", u.name, list))
		}
		switch {
		case slices.Contains(api, u.name):
			problems = append(problems, fmt.Sprintf("k8s.io/api 0.%d has %s: drop its upcoming entry", moduleMinor, u.name))
		case moduleMinor >= u.minor:
			problems = append(problems, fmt.Sprintf("upcoming field %s is due in k8s.io/api 0.%d, but 0.%d lacks it", u.name, u.minor, moduleMinor))
		default:
			out = append(out, u.name)
		}
	}
	sort.Strings(out)
	return out, problems
}

// k8sAPIMinor is the minor of the k8s.io/api release go.mod requires.
func k8sAPIMinor(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s*k8s\.io/api v0\.(\d+)\.\d+`).FindSubmatch(raw)
	if m == nil {
		t.Fatal("go.mod requires no k8s.io/api v0.x release")
	}
	minor, err := strconv.Atoi(string(m[1]))
	if err != nil {
		t.Fatal(err)
	}
	return minor
}

// same is the presence-safe equality of one field of object and oldObject.
func same(path string) string { return sameAt("object.", "oldObject.", path) }

func sameAt(object, oldObject, field string) string {
	return fmt.Sprintf("(has(%[1]s%[3]s) == has(%[2]s%[3]s)) && (!has(%[1]s%[3]s) || %[1]s%[3]s == %[2]s%[3]s)", object, oldObject, field)
}

// all compares fields of the struct typ at prefix. A field the oldest
// supported API server's typ lacks (internal/apifloor) is read through
// dyn(): a typed selector of it is a type-checking warning there. An empty
// typ (ObjectMeta, outside k8s.io/api and stable) reads every field typed.
func all(paths []string, prefix, typ string) string {
	parent := strings.TrimSuffix(prefix, ".")
	parts := make([]string, len(paths))
	for i, p := range paths {
		if typ == "" || apifloor.Typed(typ, p) {
			parts[i] = same(prefix + p)
		} else {
			parts[i] = sameAt("dyn(object."+parent+").", "dyn(oldObject."+parent+").", p)
		}
	}
	return strings.Join(parts, " &&\n  ")
}

type validation struct {
	Expression string `yaml:"expression"`
	Message    string `yaml:"message"`
}

func deliveryValidations() []validation {
	out := []validation{
		{all(metadataFields, "metadata.", ""), "the delivery controller changes no Deployment metadata"},
		{all(deploymentSpecFields, "spec.", "DeploymentSpec"), "the delivery controller changes only container images"},
		{same("spec.template.metadata"), "the delivery controller changes only container images"},
		{all(append(slices.Clone(podSpecFields), retiredPodSpecFields...), "spec.template.spec.", "PodSpec"), "the delivery controller changes only container images"},
		{fmt.Sprintf("size(object.spec.template.spec.containers) == size(oldObject.spec.template.spec.containers) && size(object.spec.template.spec.containers) <= %d", maxDeliveryContainers),
			"the delivery controller neither adds nor removes containers"},
	}
	for i := 0; i < maxDeliveryContainers; i++ {
		guard := fmt.Sprintf("size(object.spec.template.spec.containers) <= %d || (", i)
		prefix := fmt.Sprintf("spec.template.spec.containers[%d].", i)
		image := fmt.Sprintf("object.spec.template.spec.containers[%[1]d].image == oldObject.spec.template.spec.containers[%[1]d].image ||\n"+
			"  (object.metadata.name in __DEPLOYMENT_MODULES__ &&\n"+
			"   object.spec.template.spec.containers[%[1]d].image.startsWith(__REGISTRY_PREFIX__ + __DEPLOYMENT_MODULES__[object.metadata.name] + '@sha256:') &&\n"+
			"   object.spec.template.spec.containers[%[1]d].image.matches(r'^[^@]+@sha256:[0-9a-f]{64}$'))", i)
		out = append(out, validation{guard + "\n  " + all(containerFields, prefix, "Container") + " &&\n  (" + image + "))",
			"the delivery controller changes a container's image only, to its Deployment's own module in the pinned registry, by digest"})
	}
	return out
}

func renderDeliveryValidations() string {
	raw, err := yaml.Marshal(deliveryValidations())
	if err != nil {
		panic(err)
	}
	return "# Generated by internal/tektontasks/delivery_deployment_cel_test.go\n# (go test ./internal/tektontasks -run DeliveryDeployment -update-delivery-policy).\n# __REGISTRY_PREFIX__ (a CEL string) and __DEPLOYMENT_MODULES__ (a CEL map from\n# Deployment name to module) are filled in by templates/delivery.yaml.\n" + string(raw)
}

func deliveryPolicy(t *testing.T) policySpec {
	t.Helper()
	if *updateDeliveryPolicy {
		if err := os.WriteFile(deliveryPolicyFile, []byte(renderDeliveryValidations()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(deliveryPolicyFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != renderDeliveryValidations() {
		t.Fatal("the delivery policy file is out of date; run go test ./internal/tektontasks -run DeliveryDeployment -update-delivery-policy")
	}
	text := strings.ReplaceAll(strings.ReplaceAll(string(raw), "__REGISTRY_PREFIX__", "'registry.ai-sdlc-delivery.svc.cluster.local:5000/'"),
		"__DEPLOYMENT_MODULES__", "{'rest-villains': 'rest-villains', 'rest-heroes': 'rest-heroes'}")
	var validations []validation
	if err := yaml.Unmarshal([]byte(text), &validations); err != nil {
		t.Fatal(err)
	}
	var p policySpec
	p.MatchConstraints.ResourceRules = append(p.MatchConstraints.ResourceRules, struct {
		Operations []string `yaml:"operations"`
		Resources  []string `yaml:"resources"`
	}{[]string{"UPDATE"}, []string{"deployments"}})
	for _, v := range validations {
		p.Validations = append(p.Validations, struct {
			Expression string `yaml:"expression"`
		}{v.Expression})
	}
	return p
}

func deliveryDeployment(image string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"name": "rest-villains", "labels": map[string]any{"app.kubernetes.io/name": "rest-villains"}},
		"spec": map[string]any{"replicas": 1, "selector": map[string]any{"matchLabels": map[string]any{"app.kubernetes.io/name": "rest-villains"}},
			"template": map[string]any{
				"metadata": map[string]any{"labels": map[string]any{"app.kubernetes.io/name": "rest-villains"}},
				"spec": map[string]any{"nodeSelector": map[string]any{"node-role.kubernetes.io/control-plane": ""},
					"containers": []any{map[string]any{"name": "rest-villains", "image": image, "ports": []any{map[string]any{"containerPort": 8084}}}}}}}}
}

func TestDeliveryDeploymentPolicyAdmitsOnlyAnImageChange(t *testing.T) {
	p := deliveryPolicy(t)
	registry := "registry.ai-sdlc-delivery.svc.cluster.local:5000"
	oldImage := registry + "/rest-villains@sha256:" + strings.Repeat("1", 64)
	newImage := registry + "/rest-villains@sha256:" + strings.Repeat("2", 64)
	update := func(change func(o map[string]any)) string {
		old := plain(t, deliveryDeployment(oldImage))
		next := plain(t, deliveryDeployment(newImage))
		if change != nil {
			change(next)
		}
		return verdict(t, p, admission{operation: "UPDATE", resource: "deployments", object: next, oldObject: old})
	}
	if got := update(nil); got != "admit" {
		t.Fatal("the image change is refused", got)
	}
	spec := func(o map[string]any) map[string]any { return o["spec"].(map[string]any) }
	pod := func(o map[string]any) map[string]any {
		return spec(o)["template"].(map[string]any)["spec"].(map[string]any)
	}
	container := func(o map[string]any) map[string]any { return pod(o)["containers"].([]any)[0].(map[string]any) }
	for name, change := range map[string]func(map[string]any){
		"tag": func(o map[string]any) { container(o)["image"] = registry + "/rest-villains:latest" },
		"other registry": func(o map[string]any) {
			container(o)["image"] = "evil.example/rest-villains@sha256:" + strings.Repeat("2", 64)
		},
		"other module": func(o map[string]any) { container(o)["image"] = registry + "/other@sha256:" + strings.Repeat("2", 64) },
		"sibling module": func(o map[string]any) {
			container(o)["image"] = registry + "/rest-heroes@sha256:" + strings.Repeat("2", 64)
		},
		"short digest": func(o map[string]any) {
			container(o)["image"] = registry + "/rest-villains@sha256:" + strings.Repeat("2", 63)
		},
		"suffix":         func(o map[string]any) { container(o)["image"] = newImage + "x" },
		"renamed object": func(o map[string]any) { o["metadata"].(map[string]any)["name"] = "unmanaged" },
		"lookalike": func(o map[string]any) {
			container(o)["image"] = registry + ".evil/rest-villains@sha256:" + strings.Repeat("2", 64)
		},
		"command":  func(o map[string]any) { container(o)["command"] = []any{"sh", "-c", "id"} },
		"env":      func(o map[string]any) { container(o)["env"] = []any{map[string]any{"name": "X", "value": "1"}} },
		"security": func(o map[string]any) { container(o)["securityContext"] = map[string]any{"privileged": true} },
		// Kubernetes 1.38 (#1714): the host's cgroup namespace.
		"host cgroup namespace": func(o map[string]any) { container(o)["hostCgroupNamespace"] = true },
		"port":                  func(o map[string]any) { container(o)["ports"] = []any{} },
		"renamed":               func(o map[string]any) { container(o)["name"] = "other" },
		"extra container": func(o map[string]any) {
			pod(o)["containers"] = append(pod(o)["containers"].([]any), map[string]any{"name": "x", "image": newImage})
		},
		"volume": func(o map[string]any) {
			pod(o)["volumes"] = []any{map[string]any{"name": "host", "hostPath": map[string]any{"path": "/"}}}
		},
		"host network": func(o map[string]any) { pod(o)["hostNetwork"] = true },
		"hostname":     func(o map[string]any) { pod(o)["hostnameOverride"] = "delivery-override" },
		"workload":     func(o map[string]any) { pod(o)["workloadRef"] = map[string]any{"name": "x"} },
		// Kubernetes 1.37 PodSpec fields (#1382): a PodGroup changes how the
		// Pod is scheduled and preempted, and eviction responders who handles
		// its eviction; neither is the delivery controller's to set.
		"scheduling group": func(o map[string]any) {
			pod(o)["schedulingGroup"] = map[string]any{"podGroupName": "x"}
		},
		"eviction responders": func(o map[string]any) {
			pod(o)["evictionResponders"] = []any{map[string]any{"name": "example.com/responder", "priority": 200}}
		},
		"empty eviction responders": func(o map[string]any) { pod(o)["evictionResponders"] = []any{} },
		// Kubernetes 1.38 (#1714): the network the Pod joins.
		"pod network": func(o map[string]any) { pod(o)["podNetwork"] = "Isolated" },
		"restart rules": func(o map[string]any) {
			container(o)["restartPolicyRules"] = []any{map[string]any{"action": "Restart", "exitCodes": map[string]any{"operator": "In", "values": []any{43}}}}
		},
		"service account": func(o map[string]any) { pod(o)["serviceAccountName"] = "admin" },
		"node selector":   func(o map[string]any) { delete(pod(o), "nodeSelector") },
		"init container": func(o map[string]any) {
			pod(o)["initContainers"] = []any{map[string]any{"name": "i", "image": newImage}}
		},
		"replicas": func(o map[string]any) { spec(o)["replicas"] = 5 },
		// Kubernetes 1.38 (#1714): the Deployment's gang scheduling policy.
		"deployment scheduling": func(o map[string]any) {
			spec(o)["scheduling"] = map[string]any{"schedulingPolicy": map[string]any{"gang": map[string]any{"minCount": 1}}}
		},
		"template labels": func(o map[string]any) { spec(o)["template"].(map[string]any)["metadata"] = map[string]any{} },
		"labels":          func(o map[string]any) { o["metadata"].(map[string]any)["labels"] = map[string]any{"x": "y"} },
		"annotations":     func(o map[string]any) { o["metadata"].(map[string]any)["annotations"] = map[string]any{"x": "y"} },
	} {
		if got := update(change); got != "deny" {
			t.Error("admitted", name, got)
		}
	}
	// The rollback to the previous digest is an image change too.
	old := plain(t, deliveryDeployment(newImage))
	back := plain(t, deliveryDeployment(oldImage))
	if got := verdict(t, p, admission{operation: "UPDATE", resource: "deployments", object: back, oldObject: old}); got != "admit" {
		t.Fatal("the rollback is refused", got)
	}
	// A second container keeps its own image unchanged.
	two := func(first string) map[string]any {
		o := plain(t, deliveryDeployment(first))
		pod(o)["containers"] = append(pod(o)["containers"].([]any), map[string]any{"name": "sidecar", "image": "busybox"})
		return o
	}
	if got := verdict(t, p, admission{operation: "UPDATE", resource: "deployments", object: two(newImage), oldObject: two(oldImage)}); got != "admit" {
		t.Fatal("a two-container image change is refused", got)
	}
	changedSidecar := two(newImage)
	pod(changedSidecar)["containers"].([]any)[1].(map[string]any)["image"] = "evil"
	if got := verdict(t, p, admission{operation: "UPDATE", resource: "deployments", object: changedSidecar, oldObject: two(oldImage)}); got != "deny" {
		t.Fatal("a sidecar image change is admitted", got)
	}
}

// The Kubernetes 1.37 and 1.38 PodSpec fields, and the retired workloadRef, are
// compared with the stored Deployment, not only refused when added: a
// Deployment whose owner set one keeps receiving image deliveries, and the
// delivery controller can neither change nor remove it (#1382).
func TestDeliveryPolicyComparesNewAndRetiredPodSpecFields(t *testing.T) {
	p := deliveryPolicy(t)
	registry := "registry.ai-sdlc-delivery.svc.cluster.local:5000"
	oldImage := registry + "/rest-villains@sha256:" + strings.Repeat("1", 64)
	newImage := registry + "/rest-villains@sha256:" + strings.Repeat("2", 64)
	pod := func(o map[string]any) map[string]any {
		return o["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	}
	for field, values := range map[string][2]any{
		"schedulingGroup":    {map[string]any{"podGroupName": "a"}, map[string]any{"podGroupName": "b"}},
		"evictionResponders": {[]any{map[string]any{"name": "example.com/a", "priority": 200}}, []any{map[string]any{"name": "example.com/b", "priority": 200}}},
		"workloadRef":        {map[string]any{"name": "a"}, map[string]any{"name": "b"}},
		"podNetwork":         {"Default", "Isolated"},
		// Compared through dyn() too: a map of Quantity, which the API
		// server's CEL types drop (#1400).
		"overhead": {map[string]any{"cpu": "100m"}, map[string]any{"cpu": "200m"}},
	} {
		update := func(next func(map[string]any)) string {
			old := plain(t, deliveryDeployment(oldImage))
			pod(old)[field] = values[0]
			object := plain(t, deliveryDeployment(newImage))
			pod(object)[field] = values[0]
			next(object)
			return verdict(t, p, admission{operation: "UPDATE", resource: "deployments", object: plain(t, object), oldObject: plain(t, old)})
		}
		if got := update(func(map[string]any) {}); got != "admit" {
			t.Errorf("%s: an image change of a Deployment that keeps it is refused: %s", field, got)
		}
		if got := update(func(o map[string]any) { pod(o)[field] = values[1] }); got != "deny" {
			t.Errorf("%s: a changed value is admitted: %s", field, got)
		}
		if got := update(func(o map[string]any) { delete(pod(o), field) }); got != "deny" {
			t.Errorf("%s: a removed value is admitted: %s", field, got)
		}
	}
}

// The Kubernetes 1.38 Deployment and container fields are compared with the
// stored Deployment too: a Deployment whose owner set one keeps receiving
// image deliveries, and the delivery controller can neither change nor remove
// it (#1714).
func TestDeliveryPolicyComparesUpcomingDeploymentAndContainerFields(t *testing.T) {
	p := deliveryPolicy(t)
	registry := "registry.ai-sdlc-delivery.svc.cluster.local:5000"
	oldImage := registry + "/rest-villains@sha256:" + strings.Repeat("1", 64)
	newImage := registry + "/rest-villains@sha256:" + strings.Repeat("2", 64)
	spec := func(o map[string]any) map[string]any { return o["spec"].(map[string]any) }
	container := func(o map[string]any) map[string]any {
		return spec(o)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	}
	gang := func(n int) map[string]any {
		return map[string]any{"schedulingPolicy": map[string]any{"gang": map[string]any{"minCount": n}}}
	}
	for _, c := range []struct {
		field  string
		at     func(map[string]any) map[string]any
		values [2]any
	}{
		{"scheduling", spec, [2]any{gang(1), gang(2)}},
		{"hostCgroupNamespace", container, [2]any{false, true}},
	} {
		update := func(next func(map[string]any)) string {
			old := plain(t, deliveryDeployment(oldImage))
			c.at(old)[c.field] = c.values[0]
			object := plain(t, deliveryDeployment(newImage))
			c.at(object)[c.field] = c.values[0]
			next(object)
			return verdict(t, p, admission{operation: "UPDATE", resource: "deployments", object: plain(t, object), oldObject: plain(t, old)})
		}
		if got := update(func(map[string]any) {}); got != "admit" {
			t.Errorf("%s: an image change of a Deployment that keeps it is refused: %s", c.field, got)
		}
		if got := update(func(o map[string]any) { c.at(o)[c.field] = c.values[1] }); got != "deny" {
			t.Errorf("%s: a changed value is admitted: %s", c.field, got)
		}
		if got := update(func(o map[string]any) { delete(c.at(o), c.field) }); got != "deny" {
			t.Errorf("%s: a removed value is admitted: %s", c.field, got)
		}
	}
}

// A typed selector of a field newer than the API server's schema is a CEL
// type-checking warning there, which the CI gate
// (tools/verify_admission_type_checking.py) refuses. Every selector of the
// generated delivery policy names a field of the oldest supported API that its
// CEL types keep; the newer PodSpec fields (evictionResponders,
// schedulingGroup, podNetwork), the newer DeploymentSpec.scheduling and
// Container.hostCgroupNamespace, the retired workloadRef and overhead (a map of
// Quantity, which CEL types drop) are compared through dyn() (#1400).
func TestDeliveryPolicyReadsOnlyOldestAPIFieldsTyped(t *testing.T) {
	deployment := map[string]string{"object": "DeploymentSpec", "oldObject": "DeploymentSpec"}
	for _, v := range deliveryValidations() {
		for _, problem := range apifloor.Check(v.Expression, deployment) {
			t.Errorf("%s; generate it through dyn()", problem)
		}
	}
	text := renderDeliveryValidations()
	untyped := 0
	for _, field := range append(slices.Clone(podSpecFields), retiredPodSpecFields...) {
		if apifloor.Typed("PodSpec", field) {
			continue
		}
		untyped++
		if !strings.Contains(text, "dyn(object.spec.template.spec)."+field+" == dyn(oldObject.spec.template.spec)."+field) {
			t.Errorf("the policy does not compare %s through dyn()", field)
		}
	}
	if untyped < 4 {
		t.Fatalf("only %d PodSpec fields compared through dyn()", untyped)
	}
	for _, field := range upcomingNames(upcomingDeploymentSpecFields) {
		if apifloor.Typed("DeploymentSpec", field) {
			t.Fatalf("upcoming deployment spec field %s is typed in the oldest supported API", field)
		}
		if !strings.Contains(text, "dyn(object.spec)."+field+" == dyn(oldObject.spec)."+field) {
			t.Errorf("the policy does not compare deployment spec field %s through dyn()", field)
		}
	}
	for _, field := range upcomingNames(upcomingContainerFields) {
		if apifloor.Typed("Container", field) {
			t.Fatalf("upcoming container field %s is typed in the oldest supported API", field)
		}
		if !strings.Contains(text, "dyn(object.spec.template.spec.containers[0])."+field+" == dyn(oldObject.spec.template.spec.containers[0])."+field) {
			t.Errorf("the policy does not compare container field %s through dyn()", field)
		}
	}
}

// The compared field lists are exactly the API types' fields, minus the
// fields the policy treats on purpose: containers (compared by index), a
// container's image (the one field it may change) and the pod template
// (compared as its metadata and pod spec). A k8s.io/api bump that adds a
// field, or a dropped entry, fails here.
func TestDeliveryPolicyComparesEveryAPIField(t *testing.T) {
	tags := func(v any, exempt ...string) []string {
		var out []string
		ty := reflect.TypeOf(v)
		for i := 0; i < ty.NumField(); i++ {
			name := strings.Split(ty.Field(i).Tag.Get("json"), ",")[0]
			if name != "" && name != "-" && !slices.Contains(exempt, name) {
				out = append(out, name)
			}
		}
		sort.Strings(out)
		return out
	}
	sorted := func(v []string) []string { v = slices.Clone(v); sort.Strings(v); return v }
	// An upcoming field is compared before this k8s.io/api has it.
	minor := k8sAPIMinor(t)
	expect := func(list string, compared, api []string, upcoming []upcomingField) []string {
		want, problems := expectedFields(list, compared, api, upcoming, minor)
		for _, problem := range problems {
			t.Error(problem)
		}
		return want
	}
	if got, want := sorted(podSpecFields), expect("podSpecFields", podSpecFields, tags(corev1.PodSpec{}, "containers"), upcomingPodSpecFields); !slices.Equal(got, want) {
		t.Fatalf("pod spec fields\n got %v\nwant %v", got, want)
	}
	// A retired field is absent from the API type; if it returns, it moves
	// back to podSpecFields.
	for _, retired := range retiredPodSpecFields {
		if slices.Contains(tags(corev1.PodSpec{}), retired) || slices.Contains(podSpecFields, retired) {
			t.Fatalf("retired pod spec field %s is in the API type or the compared list", retired)
		}
	}
	if got, want := sorted(containerFields), expect("containerFields", containerFields, tags(corev1.Container{}, "image"), upcomingContainerFields); !slices.Equal(got, want) {
		t.Fatalf("container fields\n got %v\nwant %v", got, want)
	}
	if got, want := sorted(deploymentSpecFields), expect("deploymentSpecFields", deploymentSpecFields, tags(appsv1.DeploymentSpec{}, "template"), upcomingDeploymentSpecFields); !slices.Equal(got, want) {
		t.Fatalf("deployment spec fields\n got %v\nwant %v", got, want)
	}
}

// The upcoming-field check refuses entries that would let the compared lists
// drift: one that is not compared, one the module already has (stale after
// the bump), one the module should have by its minor (bogus), and an
// incomplete one. A real upcoming field ahead of the module passes.
func TestUpcomingFieldEntriesAreChecked(t *testing.T) {
	compared := []string{"a", "b", "next"}
	api := []string{"a", "b"}
	for name, c := range map[string]struct {
		compared, api []string
		upcoming      []upcomingField
		minor         int
		problem       string
	}{
		"not compared": {[]string{"a", "b"}, api, []upcomingField{{"next", 38}}, 37, "is not in list"},
		"stale":        {compared, []string{"a", "b", "next"}, []upcomingField{{"next", 38}}, 38, "drop its upcoming entry"},
		"stale early":  {compared, []string{"a", "b", "next"}, []upcomingField{{"next", 39}}, 38, "drop its upcoming entry"},
		"bogus":        {append(slices.Clone(compared), "bogus"), api, []upcomingField{{"bogus", 38}}, 38, "but 0.38 lacks it"},
		"bogus later":  {append(slices.Clone(compared), "bogus"), api, []upcomingField{{"bogus", 37}}, 38, "but 0.38 lacks it"},
		"no minor":     {compared, api, []upcomingField{{"next", 0}}, 37, "has no field or minor"},
		"no field":     {compared, api, []upcomingField{{"", 38}}, 37, "has no field or minor"},
	} {
		_, problems := expectedFields("list", c.compared, c.api, c.upcoming, c.minor)
		if len(problems) == 0 || !strings.Contains(strings.Join(problems, "\n"), c.problem) {
			t.Errorf("%s: problems %q, want one containing %q", name, problems, c.problem)
		}
	}
	want, problems := expectedFields("list", compared, api, []upcomingField{{"next", 38}}, 37)
	if len(problems) != 0 || !slices.Equal(want, []string{"a", "b", "next"}) {
		t.Errorf("a field ahead of the module: %v %q", want, problems)
	}
}
