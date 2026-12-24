package buildworkload

import (
	"encoding/json"
	"strings"
	"testing"

	celgo "github.com/google/cel-go/cel"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/apifloor"
)

// The closed build Pod policy refuses the PodSpec fields that place a Pod in
// a scheduling group or hand its eviction to other responders: schedulingGroup
// (Kubernetes 1.36), evictionResponders (1.37) and workloadRef (alpha in 1.35
// only, still served by such API servers). The validation is evaluated with CEL, as the API
// server applies it, on an otherwise admissible spec (#1382).
func TestBuildPodAdmissionRefusesSchedulingGroupsAndEvictionResponders(t *testing.T) {
	cfg, p, _, _ := setup(t)
	raw, _, e := Admission(p, cfg.Slots)
	if e != nil {
		t.Fatal(e)
	}
	var policy struct {
		Spec struct {
			Validations []struct {
				Expression string `json:"expression"`
			} `json:"validations"`
		} `json:"spec"`
	}
	if e = json.Unmarshal(raw, &policy); e != nil {
		t.Fatal(e)
	}
	var expression string
	for _, v := range policy.Spec.Validations {
		if strings.Contains(v.Expression, "dyn(object.spec).schedulingGroup") {
			if expression != "" {
				t.Fatal("more than one validation names schedulingGroup")
			}
			expression = v.Expression
		}
	}
	if expression == "" {
		t.Fatal("no validation refuses schedulingGroup")
	}
	env, e := celgo.NewEnv(celgo.Variable("object", celgo.DynType))
	if e != nil {
		t.Fatal(e)
	}
	ast, issues := env.Compile(expression)
	if issues.Err() != nil {
		t.Fatal(issues.Err())
	}
	program, e := env.Program(ast)
	if e != nil {
		t.Fatal(e)
	}
	admits := func(spec map[string]any) bool {
		t.Helper()
		out, _, e := program.Eval(map[string]any{"object": map[string]any{"spec": spec}})
		if e != nil {
			t.Fatal(e)
		}
		return out.Value() == true
	}
	base := func() map[string]any {
		return map[string]any{"tolerations": []any{map[string]any{"key": "node.kubernetes.io/not-ready", "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": 300}}}
	}
	if !admits(base()) {
		t.Fatal("an admissible build Pod spec is refused")
	}
	empty := base()
	empty["evictionResponders"] = []any{}
	if !admits(empty) {
		t.Fatal("an empty evictionResponders list is refused")
	}
	for field, value := range map[string]any{
		"schedulingGroup":    map[string]any{"podGroupName": "x"},
		"evictionResponders": []any{map[string]any{"name": "example.com/responder", "priority": 200}},
		"workloadRef":        map[string]any{"name": "x"},
	} {
		spec := base()
		spec[field] = value
		if admits(spec) {
			t.Errorf("a build Pod with %s is admitted", field)
		}
	}
}

// A typed selector of a field newer than the API server's schema is a CEL
// type-checking warning there, which the CI gate
// (tools/verify_admission_type_checking.py) refuses. Every PodSpec selector of
// the generated build Pod policies (validations, variables, match conditions
// and the bounds mutation) names a field of the oldest supported API that its
// CEL types keep; newer fields, such as schedulingGroup, and Quantity fields,
// such as emptyDir.sizeLimit, are read through dyn() (#1382, #1400).
func TestBuildPodPoliciesReadOnlyOldestAPIFieldsTyped(t *testing.T) {
	cfg, p, _, _ := setup(t)
	policy, binding, e := Admission(p, cfg.Slots)
	if e != nil {
		t.Fatal(e)
	}
	mutation, mutationBinding := BoundsMutation()
	pod := map[string]string{"object": "PodSpec", "oldObject": "PodSpec"}
	checked := 0
	for _, raw := range [][]byte{policy, binding, mutation, mutationBinding} {
		var value any
		if e := json.Unmarshal(raw, &value); e != nil {
			t.Fatal(e)
		}
		for _, expression := range celExpressions(value) {
			checked++
			for _, problem := range apifloor.Check(expression, pod) {
				t.Errorf("%s; read it through dyn()", problem)
			}
		}
	}
	if checked < 10 {
		t.Fatalf("only %d CEL expressions found", checked)
	}
}

// celExpressions returns every expression and messageExpression of a policy.
func celExpressions(value any) []string {
	var out []string
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			if s, ok := child.(string); ok && (key == "expression" || key == "messageExpression") {
				out = append(out, s)
			} else {
				out = append(out, celExpressions(child)...)
			}
		}
	case []any:
		for _, child := range v {
			out = append(out, celExpressions(child)...)
		}
	}
	return out
}

// The API server type-checks no ValidatingAdmissionPolicy whose match has a
// wildcard group or version, or names only subresources: its typeChecking
// stays empty and warnings never surface (the CI gate refuses such a policy
// too). The build Pod policy matches concrete core/v1 pods (#1400).
func TestBuildPodPolicyIsTypeCheckable(t *testing.T) {
	cfg, p, _, _ := setup(t)
	raw, _, e := Admission(p, cfg.Slots)
	if e != nil {
		t.Fatal(e)
	}
	var policy struct {
		Spec struct {
			MatchConstraints struct {
				ResourceRules []struct {
					APIGroups   []string `json:"apiGroups"`
					APIVersions []string `json:"apiVersions"`
					Resources   []string `json:"resources"`
				} `json:"resourceRules"`
			} `json:"matchConstraints"`
		} `json:"spec"`
	}
	if e = json.Unmarshal(raw, &policy); e != nil {
		t.Fatal(e)
	}
	rules := policy.Spec.MatchConstraints.ResourceRules
	if len(rules) == 0 {
		t.Fatal("no resource rules")
	}
	for i, r := range rules {
		concrete := false
		for _, resource := range r.Resources {
			concrete = concrete || (resource != "" && !strings.ContainsAny(resource, "*/"))
		}
		if len(r.APIGroups) == 0 || len(r.APIVersions) == 0 || strings.Contains(strings.Join(r.APIGroups, ","), "*") ||
			strings.Contains(strings.Join(r.APIVersions, ","), "*") || !concrete {
			t.Errorf("rule %d (%v %v %v) is not type-checked by the API server", i, r.APIGroups, r.APIVersions, r.Resources)
		}
	}
}

// The closed build Pod policy refuses a container that shares the node's
// cgroup namespace (hostCgroupNamespace, Kubernetes 1.38), in containers and
// init containers alike; false or unset is admitted (#1714).
func TestBuildPodAdmissionRefusesHostCgroupNamespace(t *testing.T) {
	cfg, p, _, _ := setup(t)
	raw, _, e := Admission(p, cfg.Slots)
	if e != nil {
		t.Fatal(e)
	}
	var policy struct {
		Spec struct {
			Validations []struct {
				Expression string `json:"expression"`
			} `json:"validations"`
		} `json:"spec"`
	}
	if e = json.Unmarshal(raw, &policy); e != nil {
		t.Fatal(e)
	}
	env, e := celgo.NewEnv(celgo.Variable("object", celgo.DynType))
	if e != nil {
		t.Fatal(e)
	}
	lists := map[string]bool{}
	for _, v := range policy.Spec.Validations {
		if !strings.Contains(v.Expression, "hostCgroupNamespace") {
			continue
		}
		list := "containers"
		if strings.HasPrefix(v.Expression, "object.spec.initContainers.") {
			list = "initContainers"
		}
		if lists[list] {
			t.Fatalf("more than one validation names hostCgroupNamespace for %s", list)
		}
		lists[list] = true
		ast, issues := env.Compile(v.Expression)
		if issues.Err() != nil {
			t.Fatal(issues.Err())
		}
		program, e := env.Program(ast)
		if e != nil {
			t.Fatal(e)
		}
		admits := func(container map[string]any) bool {
			t.Helper()
			spec := map[string]any{"containers": []any{map[string]any{"name": "a"}}, "initContainers": []any{map[string]any{"name": "b"}}}
			spec[list] = []any{map[string]any{"name": "a"}, container}
			out, _, e := program.Eval(map[string]any{"object": map[string]any{"spec": spec}})
			if e != nil {
				t.Fatal(e)
			}
			return out.Value() == true
		}
		if !admits(map[string]any{"name": "c"}) || !admits(map[string]any{"name": "c", "hostCgroupNamespace": false}) {
			t.Errorf("%s: a container with its own cgroup namespace is refused", list)
		}
		if admits(map[string]any{"name": "c", "hostCgroupNamespace": true}) {
			t.Errorf("%s: a container sharing the host cgroup namespace is admitted", list)
		}
	}
	if !lists["containers"] || !lists["initContainers"] {
		t.Fatalf("hostCgroupNamespace is not refused in both container lists: %v", lists)
	}
}
