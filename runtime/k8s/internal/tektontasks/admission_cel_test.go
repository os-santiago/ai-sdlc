package tektontasks

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/ext"
	"gopkg.in/yaml.v3"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

// The ai-sdlc-ci ValidatingAdmissionPolicies, evaluated with CEL the way the
// API server applies them (matchConstraints operations, then every
// matchCondition, then every validation), against the objects this package
// renders. A mutated rule (an added "|| true", a "&&" turned into "||", a
// dropped exemption) changes a verdict here, not only a string.

type policySpec struct {
	MatchConstraints struct {
		ResourceRules []struct {
			Operations []string `yaml:"operations"`
			Resources  []string `yaml:"resources"`
		} `yaml:"resourceRules"`
	} `yaml:"matchConstraints"`
	MatchConditions []struct {
		Name       string `yaml:"name"`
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

func loadPolicies(t *testing.T) map[string]policySpec {
	t.Helper()
	return loadPolicyFile(t, "../../deploy/tekton-ci/ci/admission-policy.yaml")
}

func loadPolicyFile(t *testing.T, path string) map[string]policySpec {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	policies := map[string]policySpec{}
	decoder := yaml.NewDecoder(strings.NewReader(string(raw)))
	for {
		var doc struct {
			Kind     string `yaml:"kind"`
			Metadata struct {
				Name string `yaml:"name"`
			} `yaml:"metadata"`
			Spec policySpec `yaml:"spec"`
		}
		if err := decoder.Decode(&doc); err != nil {
			break
		}
		if doc.Kind == "ValidatingAdmissionPolicy" {
			policies[doc.Metadata.Name] = doc.Spec
		}
	}
	return policies
}

type admission struct {
	operation, resource, username, namespace string
	groups                                   []string
	object, oldObject                        map[string]any
}

// verdict is "skip" when the policy does not apply, else "admit" or "deny".
func verdict(t *testing.T, p policySpec, a admission) string {
	t.Helper()
	matched := false
	for _, rule := range p.MatchConstraints.ResourceRules {
		if slices.Contains(rule.Operations, a.operation) && slices.Contains(rule.Resources, a.resource) {
			matched = true
		}
	}
	if !matched {
		return "skip"
	}
	// The API server's base CEL environment requires homogeneous list and
	// map literals (k8s.io/apiserver/pkg/cel/environment), so a policy
	// literal mixing value types fails to compile there; so it does here.
	// It also includes the extended strings library (split, substring,
	// upperAscii).
	env, err := cel.NewEnv(cel.HomogeneousAggregateLiterals(), ext.Strings(ext.StringsVersion(2)), cel.Variable("object", cel.DynType), cel.Variable("oldObject", cel.DynType),
		cel.Variable("request", cel.DynType), cel.Variable("variables", cel.MapType(cel.StringType, cel.DynType)))
	if err != nil {
		t.Fatal(err)
	}
	groups := []any{}
	for _, g := range a.groups {
		groups = append(groups, g)
	}
	vars := map[string]any{}
	input := map[string]any{"object": a.object, "oldObject": a.oldObject, "variables": vars,
		"request": map[string]any{"operation": a.operation, "namespace": a.namespace, "userInfo": map[string]any{"username": a.username, "groups": groups}}}
	if a.object == nil {
		input["object"] = nil
	}
	if a.oldObject == nil {
		input["oldObject"] = nil
	}
	eval := func(expression string) bool {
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
			t.Fatal("eval", expression, err)
		}
		result, ok := out.Value().(bool)
		if !ok {
			t.Fatal("not a boolean", expression)
		}
		return result
	}
	for _, c := range p.MatchConditions {
		if !eval(c.Expression) {
			return "skip"
		}
	}
	for _, v := range p.Variables {
		ast, issues := env.Compile(v.Expression)
		if issues != nil && issues.Err() != nil {
			t.Fatal(issues.Err())
		}
		program, _ := env.Program(ast)
		out, _, err := program.Eval(input)
		if err != nil {
			t.Fatal(err)
		}
		vars[v.Name] = out.Value()
	}
	for _, v := range p.Validations {
		if !eval(v.Expression) {
			return "deny"
		}
	}
	return "admit"
}

// plain round-trips an object through JSON, as the API server sees it.
func plain(t *testing.T, object map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

const (
	controllerSA = "system:serviceaccount:ai-sdlc-runtime:ai-sdlc-execution-controller"
	publisherSA  = "system:serviceaccount:kube-system:root-ca-cert-publisher"
	gcSA         = "system:serviceaccount:kube-system:generic-garbage-collector"
	kcm          = "system:kube-controller-manager"
)

func toolRun(t *testing.T) (map[string]any, map[string]any) {
	t.Helper()
	raw, err := os.ReadFile("../execution/testdata/generator-tools-project.json")
	if err != nil {
		t.Fatal(err)
	}
	m, err := project.ParseManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	r, err := FromTool(m, "build_test", "rest-villains", nil, strings.Repeat("b", 40))
	if err != nil {
		t.Fatal(err)
	}
	r.Candidate = []byte("--- a/rest-villains/A\n+++ b/rest-villains/A\n@@ -1 +1 @@\n-a\n+b\n")
	r.CandidateConfigMap = NewCandidateName(r.Candidate)
	run, err := r.PipelineRun("ai-sdlc-offline")
	if err != nil {
		t.Fatal(err)
	}
	return plain(t, run), plain(t, CandidateObject(r.CandidateConfigMap, r.Candidate))
}

func TestCIAdmissionPoliciesAdmitTheToolRunAndRefuseMutations(t *testing.T) {
	policies := loadPolicies(t)
	runs := policies["ai-sdlc-ci-pipelineruns"]
	run, _ := toolRun(t)
	create := func(object map[string]any) string {
		return verdict(t, runs, admission{operation: "CREATE", resource: "pipelineruns", username: controllerSA, object: object})
	}
	if got := create(run); got != "admit" {
		t.Fatal("the rendered tool run is refused", got)
	}
	mutate := func(change func(spec map[string]any)) map[string]any {
		copied := plain(t, run)
		change(copied["spec"].(map[string]any))
		return copied
	}
	buildTest := func(spec map[string]any) map[string]any {
		for _, s := range spec["taskRunSpecs"].([]any) {
			if s.(map[string]any)["pipelineTaskName"] == "build-test" {
				return s.(map[string]any)["podTemplate"].(map[string]any)
			}
		}
		t.Fatal("no build-test spec")
		return nil
	}
	for name, change := range map[string]func(map[string]any){
		"runc":        func(s map[string]any) { buildTest(s)["runtimeClassName"] = "runc" },
		"no-sandbox":  func(s map[string]any) { delete(buildTest(s), "runtimeClassName") },
		"no-priority": func(s map[string]any) { delete(buildTest(s), "priorityClassName") },
		// Name resolution: loopback only (issue 1198), never a cluster
		// or outside resolver, a search domain or a half-stated pair.
		"cluster-dns": func(s map[string]any) { buildTest(s)["dnsPolicy"] = "ClusterFirst" },
		"host-dns":    func(s map[string]any) { buildTest(s)["dnsPolicy"] = "Default" },
		"other-nameserver": func(s map[string]any) {
			buildTest(s)["dnsConfig"] = map[string]any{"nameservers": []any{"172.30.0.10"}}
		},
		"search-domain": func(s map[string]any) {
			buildTest(s)["dnsConfig"].(map[string]any)["searches"] = []any{"svc.cluster.local"}
		},
		"dns-policy-alone": func(s map[string]any) { delete(buildTest(s), "dnsConfig") },
		"dns-config-alone": func(s map[string]any) { delete(buildTest(s), "dnsPolicy") },
		"run-template-dns": func(s map[string]any) {
			s["taskRunTemplate"].(map[string]any)["podTemplate"].(map[string]any)["dnsPolicy"] = "None"
		},
		"other-account": func(s map[string]any) { s["taskRunTemplate"].(map[string]any)["serviceAccountName"] = "default" },
		"other-pipeline": func(s map[string]any) {
			s["pipelineRef"].(map[string]any)["name"] = "custom"
		},
		"writable-cache": func(s map[string]any) {
			for _, w := range s["workspaces"].([]any) {
				if claim, ok := w.(map[string]any)["persistentVolumeClaim"].(map[string]any); ok {
					claim["readOnly"] = false
				}
			}
		},
		"inline-spec": func(s map[string]any) { s["pipelineSpec"] = map[string]any{} },
		// A second build-test override, whichever one Tekton would honour.
		"duplicate-build-test": func(s map[string]any) {
			s["taskRunSpecs"] = append(s["taskRunSpecs"].([]any), map[string]any{"pipelineTaskName": "build-test",
				"podTemplate": map[string]any{"automountServiceAccountToken": false}})
		},
	} {
		if got := create(mutate(change)); got != "deny" {
			t.Fatal("mutated run admitted:", name, got)
		}
	}
}

func TestCIAdmissionPoliciesLimitConfigMapsToCandidates(t *testing.T) {
	policies := loadPolicies(t)
	writes, deletes := policies["ai-sdlc-ci-candidate-configmaps"], policies["ai-sdlc-ci-candidate-configmap-deletes"]
	_, candidate := toolRun(t)
	other := plain(t, map[string]any{"metadata": map[string]any{"name": "other"}, "data": map[string]any{"a": "b"}})
	rootCA := plain(t, map[string]any{"metadata": map[string]any{"name": "kube-root-ca.crt"}, "data": map[string]any{"ca.crt": "x"}})
	unlabelled := plain(t, candidate)
	delete(unlabelled["metadata"].(map[string]any), "labels")
	admins := []string{"system:masters"}
	for _, c := range []struct {
		name, operation, user string
		groups                []string
		object                map[string]any
		want                  string
	}{
		{"candidate create", "CREATE", controllerSA, nil, candidate, "admit"},
		{"other create", "CREATE", controllerSA, nil, other, "deny"},
		{"unlabelled candidate create", "CREATE", controllerSA, nil, unlabelled, "deny"},
		{"root CA write by the controller", "UPDATE", controllerSA, nil, rootCA, "deny"},
		{"root CA write by another kube-system account", "UPDATE", gcSA, nil, rootCA, "deny"},
		{"root CA write by its publisher", "UPDATE", publisherSA, nil, rootCA, "skip"},
		{"root CA write by the controller manager", "CREATE", kcm, nil, rootCA, "skip"},
		{"other write by the publisher", "CREATE", publisherSA, nil, other, "deny"},
		{"admin write", "CREATE", "kubernetes-admin", admins, other, "skip"},
		{"delete is not a write", "DELETE", controllerSA, nil, other, "skip"},
	} {
		object := c.object
		if got := verdict(t, writes, admission{operation: c.operation, resource: "configmaps", username: c.user, groups: c.groups, object: object}); got != c.want {
			t.Fatal(c.name, got)
		}
	}
	for _, c := range []struct {
		name, user string
		groups     []string
		old        map[string]any
		want       string
	}{
		{"candidate delete", controllerSA, nil, candidate, "admit"},
		{"other delete", controllerSA, nil, other, "deny"},
		{"unlabelled delete", controllerSA, nil, unlabelled, "deny"},
		{"root CA delete", controllerSA, nil, rootCA, "deny"},
		{"garbage collector", gcSA, nil, other, "skip"},
		{"namespace teardown by the controller manager", kcm, nil, rootCA, "skip"},
		{"admin delete", "kubernetes-admin", admins, rootCA, "skip"},
		{"look-alike user", "system:serviceaccount:ai-sdlc-ci:kube-system", nil, other, "deny"},
	} {
		if got := verdict(t, deletes, admission{operation: "DELETE", resource: "configmaps", username: c.user, groups: c.groups, oldObject: c.old}); got != c.want {
			t.Fatal(c.name, got)
		}
	}
	if got := verdict(t, deletes, admission{operation: "CREATE", resource: "configmaps", username: controllerSA, object: other}); got != "skip" {
		t.Fatal("delete policy applied to a create", got)
	}
}

func TestCIAdmissionPoliciesKeepTheEgressLabel(t *testing.T) {
	labels := loadPolicies(t)["ai-sdlc-ci-pipelinerun-labels"]
	run, _ := toolRun(t)
	changed := plain(t, run)
	changed["metadata"].(map[string]any)["labels"].(map[string]any)["ai-sdlc.io/ci-egress"] = "fetch"
	if got := verdict(t, labels, admission{operation: "UPDATE", resource: "pipelineruns", username: controllerSA, object: run, oldObject: run}); got != "admit" {
		t.Fatal("unchanged labels refused", got)
	}
	if got := verdict(t, labels, admission{operation: "UPDATE", resource: "pipelineruns", username: controllerSA, object: changed, oldObject: run}); got != "deny" {
		t.Fatal("egress label change admitted", got)
	}
	// tekton.dev/task added after creation would reach TaskRuns created
	// later and satisfy ai-sdlc-ci-taskrun-task-labels without the Task's labels.
	marked := plain(t, run)
	marked["metadata"].(map[string]any)["labels"].(map[string]any)["tekton.dev/task"] = "source-checkout"
	if got := verdict(t, labels, admission{operation: "UPDATE", resource: "pipelineruns", username: controllerSA, object: marked, oldObject: run}); got != "deny" {
		t.Fatal("tekton.dev/task added on update admitted", got)
	}
	if got := verdict(t, labels, admission{operation: "UPDATE", resource: "pipelineruns", username: controllerSA, object: run, oldObject: marked}); got != "deny" {
		t.Fatal("tekton.dev/task removed on update admitted", got)
	}
	cancelled := plain(t, run)
	cancelled["spec"].(map[string]any)["status"] = "Cancelled"
	if got := verdict(t, labels, admission{operation: "UPDATE", resource: "pipelineruns", username: controllerSA, object: cancelled, oldObject: run}); got != "admit" {
		t.Fatal("cancellation refused", got)
	}
}

// A PipelineRun cannot carry tekton.dev/task: it propagates to every TaskRun
// and would satisfy ai-sdlc-ci-taskrun-task-labels without the Task's labels.
func TestCIAdmissionPoliciesRefuseARunThatPresetsTheTaskLabel(t *testing.T) {
	runs := loadPolicies(t)["ai-sdlc-ci-pipelineruns"]
	run, _ := toolRun(t)
	preset := plain(t, run)
	preset["metadata"].(map[string]any)["labels"].(map[string]any)["tekton.dev/task"] = "source-checkout"
	if got := verdict(t, runs, admission{operation: "CREATE", resource: "pipelineruns", username: controllerSA, object: preset}); got != "deny" {
		t.Fatal("a run presetting tekton.dev/task admitted", got)
	}
	perTask := plain(t, run)
	spec := perTask["spec"].(map[string]any)
	spec["taskRunSpecs"] = append(spec["taskRunSpecs"].([]any), map[string]any{"pipelineTaskName": "checkout",
		"metadata": map[string]any{"labels": map[string]any{"tekton.dev/task": "source-checkout"}}})
	if got := verdict(t, runs, admission{operation: "CREATE", resource: "pipelineruns", username: controllerSA, object: perTask}); got != "deny" {
		t.Fatal("a per-task tekton.dev/task label admitted", got)
	}
}

// The Tekton controller stores the resolved Task in status.taskSpec once; a
// TaskRun whose label update lost the race must not have that status stored
// without the Task's labels, or its pod is created without its egress label
// (tektoncd/pipeline#4477).
func TestCIAdmissionPoliciesRefuseStoringATaskSpecWithoutTheTaskLabels(t *testing.T) {
	for _, file := range []string{"../../deploy/tekton-ci/ci/admission-policy.yaml", openshiftPolicies} {
		policy, ok := loadPolicyFile(t, file)["ai-sdlc-ci-taskrun-task-labels"]
		if !ok {
			t.Fatal("no ai-sdlc-ci-taskrun-task-labels policy in", file)
		}
		const tektonController = "system:serviceaccount:openshift-pipelines:tekton-pipelines-controller"
		taskRun := func(labels map[string]any, status map[string]any) map[string]any {
			object := map[string]any{"apiVersion": "tekton.dev/v1", "kind": "TaskRun",
				"metadata": map[string]any{"name": "r-checkout", "namespace": "ai-sdlc-ci", "labels": labels},
				"spec":     map[string]any{"taskRef": map[string]any{"kind": "Task", "name": "source-checkout"}}}
			if status != nil {
				object["status"] = status
			}
			return plain(t, object)
		}
		created := map[string]any{"tekton.dev/pipelineTask": "checkout", "tekton.dev/pipelineRun": "r"}
		merged := map[string]any{"tekton.dev/pipelineTask": "checkout", "tekton.dev/pipelineRun": "r",
			"tekton.dev/task": "source-checkout", "ai-sdlc.io/ci-egress": "fetch"}
		resolved := map[string]any{"podName": "", "taskSpec": map[string]any{"steps": []any{map[string]any{"name": "clone"}}}}
		pending := map[string]any{"podName": ""}
		update := func(object, old map[string]any) string {
			return verdict(t, policy, admission{operation: "UPDATE", resource: "taskruns/status", username: tektonController,
				object: object, oldObject: old})
		}
		for name, c := range map[string]struct {
			object, old map[string]any
			want        string
		}{
			"labels merged":              {taskRun(merged, resolved), taskRun(merged, nil), "admit"},
			"labels lost":                {taskRun(created, resolved), taskRun(created, nil), "deny"},
			"labels lost, status exists": {taskRun(created, resolved), taskRun(created, pending), "deny"},
			"spec already stored":        {taskRun(created, resolved), taskRun(created, resolved), "admit"},
			"no spec yet":                {taskRun(created, pending), taskRun(created, nil), "admit"},
		} {
			if got := update(c.object, c.old); got != c.want {
				t.Fatal(file, name, got)
			}
		}
		// The policy judges status writes only: creating the TaskRun (labels
		// arrive later) and its metadata updates are not its concern.
		if got := verdict(t, policy, admission{operation: "CREATE", resource: "taskruns", username: tektonController,
			object: taskRun(created, nil)}); got != "skip" {
			t.Fatal(file, "create judged", got)
		}
	}
}

// imageRun is the PipelineRun tools/tekton_ci_run.py renders for
// ai-sdlc-maven-image (tools/test_tekton_ci_pipeline.py pins that shape).
func imageRun(t *testing.T) map[string]any {
	t.Helper()
	pod := map[string]any{"automountServiceAccountToken": false,
		"securityContext": map[string]any{"runAsNonRoot": true, "runAsUser": 65532, "runAsGroup": 65532, "fsGroup": 65532}}
	sandboxed := map[string]any{}
	for k, v := range pod {
		sandboxed[k] = v
	}
	sandboxed["runtimeClassName"] = "ai-sdlc-offline"
	sandboxed["priorityClassName"] = "ai-sdlc-ci-candidate"
	sandboxed["dnsPolicy"] = "None"
	sandboxed["dnsConfig"] = map[string]any{"nameservers": []any{"127.0.0.1"}}
	return plain(t, map[string]any{
		"apiVersion": "tekton.dev/v1", "kind": "PipelineRun",
		"metadata": map[string]any{"generateName": "maven-image-", "namespace": "ai-sdlc-ci",
			"labels": map[string]any{"app.kubernetes.io/part-of": "ai-sdlc", "ai-sdlc.io/pipeline": "ai-sdlc-maven-image"}},
		"spec": map[string]any{
			"pipelineRef": map[string]any{"name": "ai-sdlc-maven-image"},
			"params": []any{
				map[string]any{"name": "repository", "value": "os-santiago/quarkus-super-heroes"},
				map[string]any{"name": "revision", "value": strings.Repeat("b", 40)},
				map[string]any{"name": "module", "value": "rest-villains"},
				map[string]any{"name": "path", "value": "rest-villains"},
				map[string]any{"name": "base-image", "value": "registry.ai-sdlc-delivery.svc.cluster.local:5000/base@sha256:" + strings.Repeat("c", 64)},
				map[string]any{"name": "registry-address", "value": "10.96.200.50:5000"},
			},
			"timeouts":        map[string]any{"pipeline": "1h0m0s"},
			"taskRunTemplate": map[string]any{"serviceAccountName": "ai-sdlc-ci-runner", "podTemplate": pod},
			"workspaces": []any{
				map[string]any{"name": "source", "volumeClaimTemplate": map[string]any{"spec": map[string]any{
					"accessModes": []any{"ReadWriteOnce"}, "resources": map[string]any{"requests": map[string]any{"storage": "4Gi"}}}}},
				map[string]any{"name": "maven-cache", "persistentVolumeClaim": map[string]any{
					"claimName": "ai-sdlc-ci-maven-cache-0123456789abcdef", "readOnly": true}},
			},
			"taskRunSpecs": []any{map[string]any{"pipelineTaskName": "build-test", "podTemplate": sandboxed}},
		},
	})
}

func TestCIAdmissionPoliciesLimitTheImagePipelineToAdministratorsAndTheSandbox(t *testing.T) {
	runs := loadPolicies(t)["ai-sdlc-ci-pipelineruns"]
	run := imageRun(t)
	create := func(object map[string]any, user string, groups ...string) string {
		return verdict(t, runs, admission{operation: "CREATE", resource: "pipelineruns", username: user, groups: groups, object: object})
	}
	if got := create(run, "kubernetes-admin", "kubeadm:cluster-admins"); got != "admit" {
		t.Fatal("the rendered image run is refused for an administrator", got)
	}
	if got := create(run, "kubernetes-admin", "system:masters"); got != "admit" {
		t.Fatal("the rendered image run is refused for system:masters", got)
	}
	// The execution controller may run build-test, but never the push.
	if got := create(run, controllerSA); got != "deny" {
		t.Fatal("the image pipeline is admitted for a non-administrator", got)
	}
	// The delivery controller may (the chart's own policy limits it to this
	// pipeline, its repository, modules and base image); a look-alike
	// account in another namespace may not.
	if got := create(run, "system:serviceaccount:ai-sdlc-runtime:ai-sdlc-delivery-controller"); got != "admit" {
		t.Fatal("the image run is refused for the delivery controller", got)
	}
	for _, user := range []string{"system:serviceaccount:ai-sdlc-ci:ai-sdlc-delivery-controller", "system:serviceaccount:ai-sdlc-runtime:ai-sdlc-delivery-controller-x", "ai-sdlc-delivery-controller"} {
		if got := create(run, user); got != "deny" {
			t.Fatal("the image run is admitted for a look-alike delivery identity", user, got)
		}
	}
	mutate := func(change func(spec map[string]any)) map[string]any {
		copied := plain(t, run)
		change(copied["spec"].(map[string]any))
		return copied
	}
	specs := func(s map[string]any) []any { return s["taskRunSpecs"].([]any) }
	for name, change := range map[string]func(map[string]any){
		"no-sandbox": func(s map[string]any) {
			delete(specs(s)[0].(map[string]any)["podTemplate"].(map[string]any), "runtimeClassName")
		},
		"runc": func(s map[string]any) {
			specs(s)[0].(map[string]any)["podTemplate"].(map[string]any)["runtimeClassName"] = "runc"
		},
		"no-quota": func(s map[string]any) {
			delete(specs(s)[0].(map[string]any)["podTemplate"].(map[string]any), "priorityClassName")
		},
		"no-specs": func(s map[string]any) { delete(s, "taskRunSpecs") },
		"duplicate-build-test": func(s map[string]any) {
			s["taskRunSpecs"] = append(specs(s), map[string]any{"pipelineTaskName": "build-test",
				"podTemplate": map[string]any{"automountServiceAccountToken": false}})
		},
		// The candidate slot belongs to build-test, not to the push task.
		"quota-on-image": func(s map[string]any) {
			s["taskRunSpecs"] = append(specs(s), map[string]any{"pipelineTaskName": "image",
				"podTemplate": map[string]any{"priorityClassName": "ai-sdlc-ci-candidate"}})
		},
		"writable-cache": func(s map[string]any) {
			s["workspaces"].([]any)[1].(map[string]any)["persistentVolumeClaim"].(map[string]any)["readOnly"] = false
		},
		"candidate": func(s map[string]any) {
			s["workspaces"] = append(s["workspaces"].([]any), map[string]any{"name": "candidate",
				"configMap": map[string]any{"name": "ai-sdlc-candidate-0123456789abcdef-abcdef"}})
		},
		"egress-label": func(s map[string]any) {
			specs(s)[0].(map[string]any)["metadata"] = map[string]any{"labels": map[string]any{"ai-sdlc.io/ci-egress": "registry"}}
		},
	} {
		if got := create(mutate(change), "kubernetes-admin", "system:masters"); got != "deny" {
			t.Fatal("mutated image run admitted:", name, got)
		}
	}
	labelled := plain(t, run)
	labelled["metadata"].(map[string]any)["labels"].(map[string]any)["ai-sdlc.io/ci-egress"] = "registry"
	if got := create(labelled, "kubernetes-admin", "system:masters"); got != "deny" {
		t.Fatal("a run-level registry egress label is admitted", got)
	}
}

// mavenUpdateRun is the PipelineRun tools/tekton_ci_run.py renders for the
// deterministic Maven update (#1570 stage 2).
func mavenUpdateRun(t *testing.T) map[string]any {
	t.Helper()
	pod := map[string]any{"automountServiceAccountToken": false,
		"securityContext": map[string]any{"runAsNonRoot": true, "runAsUser": 65532, "runAsGroup": 65532, "fsGroup": 65532}}
	plan := `{"pipeline":"ai-sdlc-maven-update","module":".","edits":[{"kind":"dependency","coordinates":"com.example:lib","from":"1.2.3","to":"1.2.4"}]}`
	return plain(t, map[string]any{
		"apiVersion": "tekton.dev/v1", "kind": "PipelineRun",
		"metadata": map[string]any{"generateName": "maven-update-", "namespace": "ai-sdlc-ci",
			"labels": map[string]any{"app.kubernetes.io/part-of": "ai-sdlc", "ai-sdlc.io/pipeline": "ai-sdlc-maven-update"}},
		"spec": map[string]any{
			"pipelineRef": map[string]any{"name": "ai-sdlc-maven-update"},
			"params": []any{
				map[string]any{"name": "repository", "value": "os-santiago/otel-example-quarkus"},
				map[string]any{"name": "revision", "value": strings.Repeat("b", 40)},
				map[string]any{"name": "module", "value": "."},
				map[string]any{"name": "plan", "value": plan},
				map[string]any{"name": "services", "value": "none"},
				map[string]any{"name": "maven-args", "value": []any{}},
			},
			"timeouts":        map[string]any{"pipeline": "1h0m0s"},
			"taskRunTemplate": map[string]any{"serviceAccountName": "ai-sdlc-ci-runner", "podTemplate": pod},
			"workspaces": []any{
				map[string]any{"name": "source", "volumeClaimTemplate": map[string]any{"spec": map[string]any{
					"accessModes": []any{"ReadWriteOnce"}, "resources": map[string]any{"requests": map[string]any{"storage": "4Gi"}}}}},
				map[string]any{"name": "maven-cache", "persistentVolumeClaim": map[string]any{
					"claimName": "ai-sdlc-ci-maven-cache-0123456789abcdef", "readOnly": true}},
				map[string]any{"name": "maven-settings", "configMap": map[string]any{"name": "ai-sdlc-maven-settings"}},
			},
		},
	})
}

func TestCIAdmissionPoliciesLimitTheMavenUpdatePipelineToAdministrators(t *testing.T) {
	runs := loadPolicies(t)["ai-sdlc-ci-pipelineruns"]
	run := mavenUpdateRun(t)
	create := func(object map[string]any, user string, groups ...string) string {
		return verdict(t, runs, admission{operation: "CREATE", resource: "pipelineruns", username: user, groups: groups, object: object})
	}
	for _, group := range []string{"system:masters", "kubeadm:cluster-admins"} {
		if got := create(run, "kubernetes-admin", group); got != "admit" {
			t.Fatal("the rendered maven-update run is refused for an administrator", group, got)
		}
	}
	// No controller identity runs it until factory routing (#1570 stage 3).
	for _, user := range []string{controllerSA, "system:serviceaccount:ai-sdlc-runtime:ai-sdlc-delivery-controller",
		"system:serviceaccount:ai-sdlc-runtime:ai-sdlc-verification-controller", "developer"} {
		if got := create(run, user, "system:authenticated"); got != "deny" {
			t.Fatal("the maven-update run is admitted for a non-administrator", user, got)
		}
	}
	mutate := func(change func(spec map[string]any)) map[string]any {
		copied := plain(t, run)
		change(copied["spec"].(map[string]any))
		return copied
	}
	params := func(s map[string]any) []any { return s["params"].([]any) }
	setParam := func(name string, value any) func(map[string]any) {
		return func(s map[string]any) {
			for _, p := range params(s) {
				if p.(map[string]any)["name"] == name {
					p.(map[string]any)["value"] = value
				}
			}
		}
	}
	workspace := func(s map[string]any, name string) map[string]any {
		for _, w := range s["workspaces"].([]any) {
			if w.(map[string]any)["name"] == name {
				return w.(map[string]any)
			}
		}
		t.Fatal("no workspace", name)
		return nil
	}
	for name, change := range map[string]func(map[string]any){
		"short-revision":  setParam("revision", "main"),
		"oversized-plan":  setParam("plan", strings.Repeat("x", 4097)),
		"empty-plan":      setParam("plan", ""),
		"non-ascii-plan":  setParam("plan", `{"module":"é"}`),
		"multi-line-plan": setParam("plan", "{}\n{}"),
		"array-plan":      setParam("plan", []any{"{}"}),
		"no-plan": func(s map[string]any) {
			kept := []any{}
			for _, p := range params(s) {
				if p.(map[string]any)["name"] != "plan" {
					kept = append(kept, p)
				}
			}
			s["params"] = kept
		},
		"two-plans": func(s map[string]any) {
			s["params"] = append(params(s), map[string]any{"name": "plan", "value": "x\n"})
		},
		"writable-cache": func(s map[string]any) {
			workspace(s, "maven-cache")["persistentVolumeClaim"].(map[string]any)["readOnly"] = false
		},
		"verifier-cache": func(s map[string]any) {
			workspace(s, "maven-cache")["persistentVolumeClaim"] = map[string]any{"claimName": "deps-" + strings.Repeat("a", 64), "readOnly": true}
		},
		"other-settings": func(s map[string]any) {
			workspace(s, "maven-settings")["configMap"] = map[string]any{"name": "ai-sdlc-candidate-0123456789abcdef-abcdef"}
		},
		"candidate": func(s map[string]any) {
			s["workspaces"] = append(s["workspaces"].([]any), map[string]any{"name": "candidate",
				"configMap": map[string]any{"name": "ai-sdlc-candidate-0123456789abcdef-abcdef"}})
		},
		"egress-label": func(s map[string]any) {
			s["taskRunSpecs"] = []any{map[string]any{"pipelineTaskName": "update",
				"metadata": map[string]any{"labels": map[string]any{"ai-sdlc.io/ci-egress": "fetch"}}}}
		},
		"step-image": func(s map[string]any) {
			s["params"] = append(params(s), map[string]any{"name": "step-image", "value": "docker.io/library/maven@sha256:" + strings.Repeat("0", 64)})
		},
	} {
		if got := create(mutate(change), "kubernetes-admin", "system:masters"); got != "deny" {
			t.Fatal("mutated maven-update run admitted:", name, got)
		}
	}
	// The browser variant follows the same rules.
	browser := plain(t, run)
	browser["spec"].(map[string]any)["pipelineRef"] = map[string]any{"name": "ai-sdlc-maven-update-browser"}
	if got := create(browser, "kubernetes-admin", "system:masters"); got != "admit" {
		t.Fatal("the browser maven-update run is refused for an administrator", got)
	}
	if got := create(browser, controllerSA); got != "deny" {
		t.Fatal("the browser maven-update run is admitted for a non-administrator", got)
	}
	browser["spec"].(map[string]any)["params"].([]any)[3].(map[string]any)["value"] = strings.Repeat("x", 4097)
	if got := create(browser, "kubernetes-admin", "system:masters"); got != "deny" {
		t.Fatal("an oversized plan is admitted on the browser variant", got)
	}
	// The repository manager settings stay limited to the overlay and
	// maven-update pipelines.
	settings := map[string]any{"name": "maven-settings", "configMap": map[string]any{"name": "ai-sdlc-maven-settings"}}
	image := imageRun(t)
	spec := image["spec"].(map[string]any)
	spec["workspaces"] = append(spec["workspaces"].([]any), settings)
	if got := create(image, "kubernetes-admin", "system:masters"); got != "deny" {
		t.Fatal("the repository manager settings are admitted on the image pipeline", got)
	}
}

func TestOpenShiftCIAdmissionPoliciesLimitTheMavenUpdatePipelineToAdministrators(t *testing.T) {
	runs := loadPolicyFile(t, openshiftPolicies)["ai-sdlc-ci-pipelineruns"]
	create := func(user string, groups ...string) string {
		return verdict(t, runs, admission{operation: "CREATE", resource: "pipelineruns", username: user, groups: groups, object: mavenUpdateRun(t)})
	}
	for _, c := range []struct {
		user   string
		groups []string
		want   string
	}{
		{"kube:admin", []string{"system:cluster-admins"}, "admit"},
		{"someone", []string{"ai-sdlc-admins"}, "admit"},
		{"system:serviceaccount:ai-sdlc-system:ai-sdlc-installer", nil, "admit"},
		{"developer", []string{"system:authenticated"}, "deny"},
		{controllerSA, nil, "deny"},
	} {
		if got := create(c.user, c.groups...); got != c.want {
			t.Fatal("OpenShift maven-update run for", c.user, c.groups, "got", got, "want", c.want)
		}
	}
}

// dependencyDispositionRun is the PipelineRun tools/tekton_ci_run.py renders
// for the dependency disposition (#1732 stage 2).
func dependencyDispositionRun(t *testing.T) map[string]any {
	t.Helper()
	pod := map[string]any{"automountServiceAccountToken": false,
		"securityContext": map[string]any{"runAsNonRoot": true, "runAsUser": 65532, "runAsGroup": 65532, "fsGroup": 65532}}
	issue := "A scanner reports CVE-2022-22965.\n\n> rest-villains: CVE-2022-22965 critical, package org.springframework:spring-beans@5.3.17, fixed in 5.3.18.\n"
	return plain(t, map[string]any{
		"apiVersion": "tekton.dev/v1", "kind": "PipelineRun",
		"metadata": map[string]any{"generateName": "maven-dependency-disposition-", "namespace": "ai-sdlc-ci",
			"labels": map[string]any{"app.kubernetes.io/part-of": "ai-sdlc", "ai-sdlc.io/pipeline": "ai-sdlc-maven-dependency-disposition"}},
		"spec": map[string]any{
			"pipelineRef": map[string]any{"name": "ai-sdlc-maven-dependency-disposition"},
			"params": []any{
				map[string]any{"name": "repository", "value": "os-santiago/quarkus-super-heroes"},
				map[string]any{"name": "revision", "value": strings.Repeat("c", 40)},
				map[string]any{"name": "module", "value": "rest-villains"},
				map[string]any{"name": "issue", "value": issue},
				map[string]any{"name": "timestamp", "value": "2026-12-25T08:00:00Z"},
			},
			"timeouts":        map[string]any{"pipeline": "1h0m0s"},
			"taskRunTemplate": map[string]any{"serviceAccountName": "ai-sdlc-ci-runner", "podTemplate": pod},
			"workspaces": []any{
				map[string]any{"name": "source", "volumeClaimTemplate": map[string]any{"spec": map[string]any{
					"accessModes": []any{"ReadWriteOnce"}, "resources": map[string]any{"requests": map[string]any{"storage": "4Gi"}}}}},
				map[string]any{"name": "maven-cache", "persistentVolumeClaim": map[string]any{
					"claimName": "ai-sdlc-ci-maven-cache-0123456789abcdef", "readOnly": true}},
				map[string]any{"name": "maven-settings", "configMap": map[string]any{"name": "ai-sdlc-maven-settings"}},
			},
		},
	})
}

func TestCIAdmissionPoliciesLimitTheDependencyDispositionPipelineToAdministrators(t *testing.T) {
	runs := loadPolicies(t)["ai-sdlc-ci-pipelineruns"]
	run := dependencyDispositionRun(t)
	create := func(object map[string]any, user string, groups ...string) string {
		return verdict(t, runs, admission{operation: "CREATE", resource: "pipelineruns", username: user, groups: groups, object: object})
	}
	for _, group := range []string{"system:masters", "kubeadm:cluster-admins"} {
		if got := create(run, "kubernetes-admin", group); got != "admit" {
			t.Fatal("the rendered disposition run is refused for an administrator", group, got)
		}
	}
	// No controller identity runs it until factory routing (#1732 stage 3).
	for _, user := range []string{controllerSA, "system:serviceaccount:ai-sdlc-runtime:ai-sdlc-delivery-controller", "developer"} {
		if got := create(run, user, "system:authenticated"); got != "deny" {
			t.Fatal("the disposition run is admitted for a non-administrator", user, got)
		}
	}
	params := func(s map[string]any) []any { return s["params"].([]any) }
	setParam := func(name string, value any) func(map[string]any) {
		return func(s map[string]any) {
			for _, p := range params(s) {
				if p.(map[string]any)["name"] == name {
					p.(map[string]any)["value"] = value
				}
			}
		}
	}
	without := func(name string) func(map[string]any) {
		return func(s map[string]any) {
			kept := []any{}
			for _, p := range params(s) {
				if p.(map[string]any)["name"] != name {
					kept = append(kept, p)
				}
			}
			s["params"] = kept
		}
	}
	workspace := func(s map[string]any, name string) map[string]any {
		for _, w := range s["workspaces"].([]any) {
			if w.(map[string]any)["name"] == name {
				return w.(map[string]any)
			}
		}
		t.Fatal("no workspace", name)
		return nil
	}
	// At most 16384 characters, whatever their encoding.
	if got := create(func() map[string]any {
		copied := plain(t, run)
		setParam("issue", strings.Repeat("é", 16384))(copied["spec"].(map[string]any))
		return copied
	}(), "kubernetes-admin", "system:masters"); got != "admit" {
		t.Fatal("an issue of 16384 characters is refused", got)
	}
	for name, change := range map[string]func(map[string]any){
		"short-revision":  setParam("revision", "main"),
		"oversized-issue": setParam("issue", strings.Repeat("x", 16385)),
		"empty-issue":     setParam("issue", ""),
		"array-issue":     setParam("issue", []any{"x"}),
		"local-timestamp": setParam("timestamp", "2026-12-25T08:00:00-03:00"),
		"no-timestamp":    without("timestamp"),
		"no-issue":        without("issue"),
		"no-revision":     without("revision"),
		"two-issues":      func(s map[string]any) { s["params"] = append(params(s), map[string]any{"name": "issue", "value": "x"}) },
		"two-timestamps": func(s map[string]any) {
			s["params"] = append(params(s), map[string]any{"name": "timestamp", "value": "2026-12-25T08:00:00Z"})
		},
		"writable-cache": func(s map[string]any) {
			workspace(s, "maven-cache")["persistentVolumeClaim"].(map[string]any)["readOnly"] = false
		},
		"other-settings": func(s map[string]any) { workspace(s, "maven-settings")["configMap"] = map[string]any{"name": "other"} },
		"step-image": func(s map[string]any) {
			s["params"] = append(params(s), map[string]any{"name": "step-image", "value": "x"})
		},
		"egress-label": func(s map[string]any) {
			s["taskRunSpecs"] = []any{map[string]any{"pipelineTaskName": "disposition",
				"metadata": map[string]any{"labels": map[string]any{"ai-sdlc.io/ci-egress": "fetch"}}}}
		},
	} {
		copied := plain(t, run)
		change(copied["spec"].(map[string]any))
		if got := create(copied, "kubernetes-admin", "system:masters"); got != "deny" {
			t.Fatal("mutated disposition run admitted:", name, got)
		}
	}
}

func TestOpenShiftCIAdmissionPoliciesLimitTheDependencyDispositionPipelineToAdministrators(t *testing.T) {
	runs := loadPolicyFile(t, openshiftPolicies)["ai-sdlc-ci-pipelineruns"]
	for _, c := range []struct {
		user   string
		groups []string
		want   string
	}{
		{"kube:admin", []string{"system:cluster-admins"}, "admit"},
		{"someone", []string{"ai-sdlc-admins"}, "admit"},
		{"system:serviceaccount:ai-sdlc-system:ai-sdlc-installer", nil, "admit"},
		{"developer", []string{"system:authenticated"}, "deny"},
		{controllerSA, nil, "deny"},
	} {
		got := verdict(t, runs, admission{operation: "CREATE", resource: "pipelineruns", username: c.user, groups: c.groups,
			object: dependencyDispositionRun(t)})
		if got != c.want {
			t.Fatal("OpenShift disposition run verdict", c.user, got)
		}
	}
}
