package tektontasks

import (
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The delivery controller's dependency refresh (epic #1035 step 4): the
// catalog policy admits the reviewed fill pipelines for the controller's
// identity (and a deps-<key> verifier work claim only for administrators),
// and the chart's validations
// (deploy/helm/ai-sdlc-k8s-runtime/files/delivery-dependency-validations.yaml,
// rendered into templates/delivery.yaml under delivery.dependencyRefresh)
// limit the controller to its modules' reviewed services and Maven
// arguments, the browser variant for a browser module, and no mirror URL.

const deliverySA = "system:serviceaccount:ai-sdlc-runtime:ai-sdlc-delivery-controller"

// refreshRun mirrors deliveryflow.RefreshRequest.PipelineRun (that package
// imports this one, so the object is written out here).
func refreshRun(t *testing.T, pipeline, claim string) map[string]any {
	t.Helper()
	pod := map[string]any{"automountServiceAccountToken": false,
		"securityContext": map[string]any{"runAsNonRoot": true, "runAsUser": 65532, "runAsGroup": 65532, "fsGroup": 65532}}
	return plain(t, map[string]any{
		"apiVersion": "tekton.dev/v1", "kind": "PipelineRun",
		"metadata": map[string]any{"name": "delivery-deps-" + strings.Repeat("c", 24), "namespace": "ai-sdlc-ci",
			"labels": map[string]any{"app.kubernetes.io/part-of": "ai-sdlc", "ai-sdlc.io/pipeline": pipeline}},
		"spec": map[string]any{
			"pipelineRef": map[string]any{"name": pipeline},
			"params": []any{
				map[string]any{"name": "repository", "value": "os-santiago/quarkus-super-heroes"},
				map[string]any{"name": "revision", "value": strings.Repeat("b", 40)},
				map[string]any{"name": "module", "value": "rest-villains"},
				map[string]any{"name": "services", "value": "postgres"},
				map[string]any{"name": "maven-args", "value": []any{"-Dtest=!UIResourceTests,!*IT", "-DskipITs=true"}},
				map[string]any{"name": "maven-mirror-url", "value": ""},
				map[string]any{"name": "resolution", "value": "no-tests"},
			},
			"timeouts":        map[string]any{"pipeline": "1h0m0s"},
			"taskRunTemplate": map[string]any{"serviceAccountName": "ai-sdlc-ci-runner", "podTemplate": pod},
			"workspaces": []any{
				map[string]any{"name": "source", "volumeClaimTemplate": map[string]any{"spec": map[string]any{
					"accessModes": []any{"ReadWriteOnce"}, "resources": map[string]any{"requests": map[string]any{"storage": "4Gi"}}}}},
				map[string]any{"name": "maven-cache", "persistentVolumeClaim": map[string]any{"claimName": claim}},
			},
		},
	})
}

func TestCIAdmissionAdmitsTheDeliveryRefreshAndAdministratorWorkClaims(t *testing.T) {
	runs := loadPolicies(t)["ai-sdlc-ci-pipelineruns"]
	create := func(object map[string]any, user string, groups ...string) string {
		return verdict(t, runs, admission{operation: "CREATE", resource: "pipelineruns", username: user, groups: groups, object: object})
	}
	cache := CacheClaim("os-santiago/quarkus-super-heroes")
	for _, pipeline := range []string{"ai-sdlc-maven-dependencies", "ai-sdlc-maven-dependencies-browser"} {
		run := refreshRun(t, pipeline, cache)
		if got := create(run, deliverySA); got != "admit" {
			t.Fatal("the delivery refresh is refused", pipeline, got)
		}
		if got := create(run, "kubernetes-admin", "kubeadm:cluster-admins"); got != "admit" {
			t.Fatal("the fill is refused for an administrator", pipeline, got)
		}
		for _, user := range []string{controllerSA, "system:serviceaccount:ai-sdlc-ci:ai-sdlc-delivery-controller", "ai-sdlc-delivery-controller"} {
			if got := create(run, user); got != "deny" {
				t.Fatal("the fill is admitted for another identity", user, got)
			}
		}
		// A deps-<key> verifier work claim: administrators only.
		work := refreshRun(t, pipeline, "deps-"+strings.Repeat("a", 64))
		if got := create(work, "kubernetes-admin", "system:masters"); got != "admit" {
			t.Fatal("an administrator cannot fill a verifier work claim", pipeline, got)
		}
		if got := create(work, deliverySA); got != "deny" {
			t.Fatal("the delivery controller may write a verifier work claim", pipeline, got)
		}
		for _, claim := range []string{"deps-" + strings.Repeat("a", 63), "deps-overlay-" + strings.Repeat("a", 64), "deps-" + strings.Repeat("A", 64), "other"} {
			if got := create(refreshRun(t, pipeline, claim), "kubernetes-admin", "system:masters"); got != "deny" {
				t.Fatal("an unreviewed cache claim is admitted", claim, got)
			}
		}
	}
	// Only the fill pipelines may bind a work claim, and never writable for
	// another pipeline.
	image := imageRun(t)
	image["spec"].(map[string]any)["workspaces"].([]any)[1].(map[string]any)["persistentVolumeClaim"] = map[string]any{
		"claimName": "deps-" + strings.Repeat("a", 64), "readOnly": true}
	if got := create(image, "kubernetes-admin", "system:masters"); got != "deny" {
		t.Fatal("the image pipeline may bind a verifier work claim", got)
	}
}

// chartRefreshPolicy is the chart's delivery controller PipelineRun policy
// restricted to the variables and dependency validations under test, with
// the module literals rendered as templates/delivery.yaml renders them.
func chartRefreshPolicy(t *testing.T) policySpec {
	t.Helper()
	raw, err := os.ReadFile("../../deploy/helm/ai-sdlc-k8s-runtime/files/delivery-dependency-validations.yaml")
	if err != nil {
		t.Fatal(err)
	}
	rendered := strings.NewReplacer("__SERVICES__", `{'rest-villains': 'postgres', 'rest-heroes': 'postgres'}`,
		"__MAVEN_ARGS__", `{'rest-villains': ["-Dtest=!UIResourceTests,!*IT","-DskipITs=true"], 'rest-heroes': []}`,
		"__BROWSER_MODULES__", `["rest-heroes"]`).Replace(string(raw))
	var validations []struct {
		Expression string `yaml:"expression"`
	}
	if err := yaml.Unmarshal([]byte(rendered), &validations); err != nil || len(validations) != 4 {
		t.Fatal("validations", err, len(validations))
	}
	var p policySpec
	p.MatchConstraints.ResourceRules = append(p.MatchConstraints.ResourceRules, struct {
		Operations []string `yaml:"operations"`
		Resources  []string `yaml:"resources"`
	}{Operations: []string{"CREATE"}, Resources: []string{"pipelineruns"}})
	// The variables of templates/delivery.yaml.
	p.Variables = append(p.Variables, struct {
		Name       string `yaml:"name"`
		Expression string `yaml:"expression"`
	}{"params", "has(object.spec.params) ? object.spec.params : []"}, struct {
		Name       string `yaml:"name"`
		Expression string `yaml:"expression"`
	}{"pipeline", "has(object.spec.pipelineRef) && has(object.spec.pipelineRef.name) ? object.spec.pipelineRef.name : ''"})
	for _, v := range validations {
		p.Validations = append(p.Validations, struct {
			Expression string `yaml:"expression"`
		}{v.Expression})
	}
	return p
}

func TestChartRefreshValidationsLimitTheControllerToReviewedModuleEntries(t *testing.T) {
	p := chartRefreshPolicy(t)
	check := func(object map[string]any) string {
		return verdict(t, p, admission{operation: "CREATE", resource: "pipelineruns", username: deliverySA, object: object})
	}
	cache := CacheClaim("os-santiago/quarkus-super-heroes")
	if got := check(refreshRun(t, "ai-sdlc-maven-dependencies", cache)); got != "admit" {
		t.Fatal("the reviewed refresh is refused", got)
	}
	// The image pipeline is not a refresh: these validations pass it on.
	if got := check(imageRun(t)); got != "admit" {
		t.Fatal("the image run is refused by the refresh validations", got)
	}
	heroes := func(pipeline string) map[string]any {
		run := refreshRun(t, pipeline, cache)
		for _, p := range run["spec"].(map[string]any)["params"].([]any) {
			param := p.(map[string]any)
			switch param["name"] {
			case "module":
				param["value"] = "rest-heroes"
			case "maven-args":
				param["value"] = []any{}
			}
		}
		return run
	}
	if got := check(heroes("ai-sdlc-maven-dependencies-browser")); got != "admit" {
		t.Fatal("the browser refresh of a browser module is refused", got)
	}
	if got := check(heroes("ai-sdlc-maven-dependencies")); got != "admit" {
		t.Fatal("the plain refresh of a browser module is refused", got)
	}
	if got := check(refreshRun(t, "ai-sdlc-maven-dependencies-browser", cache)); got != "deny" {
		t.Fatal("the browser variant is admitted for a module without browser tests", got)
	}
	set := func(name string, value any) map[string]any {
		run := refreshRun(t, "ai-sdlc-maven-dependencies", cache)
		params := run["spec"].(map[string]any)["params"].([]any)
		for i, p := range params {
			if p.(map[string]any)["name"] == name {
				if value == nil {
					run["spec"].(map[string]any)["params"] = append(params[:i:i], params[i+1:]...)
				} else {
					p.(map[string]any)["value"] = value
				}
				return run
			}
		}
		run["spec"].(map[string]any)["params"] = append(params, map[string]any{"name": name, "value": value})
		return run
	}
	for name, run := range map[string]map[string]any{
		"mirror":            set("maven-mirror-url", "http://198.51.100.7/maven2"),
		"no mirror param":   set("maven-mirror-url", nil),
		"other services":    set("services", "postgres,mongodb"),
		"no services":       set("services", nil),
		"other args":        set("maven-args", []any{"-DskipTests"}),
		"extra arg":         set("maven-args", []any{"-Dtest=!UIResourceTests,!*IT", "-DskipITs=true", "-X"}),
		"no args":           set("maven-args", nil),
		"undeclared module": set("module", "rest-fights"),
		"extra param":       set("step-image", "docker.io/library/maven@sha256:"+strings.Repeat("0", 64)),
		"runs tests":        set("resolution", "verify"),
		"no resolution":     set("resolution", nil),
	} {
		if got := check(run); got != "deny" {
			t.Fatal("a refresh outside the review is admitted:", name, got)
		}
	}
}

func TestChartRefreshValidationsFileIsAValidationList(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/helm/ai-sdlc-k8s-runtime/files/delivery-dependency-validations.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var validations []map[string]string
	if err := yaml.Unmarshal(raw, &validations); err != nil {
		t.Fatal(err)
	}
	for _, v := range validations {
		if len(v) != 2 || v["expression"] == "" || v["message"] == "" {
			t.Fatal("each entry is an expression and a message", v)
		}
	}
}
