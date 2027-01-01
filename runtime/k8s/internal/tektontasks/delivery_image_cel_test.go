package tektontasks

import (
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The delivery controller's image runs: the chart's validation
// (deploy/helm/ai-sdlc-k8s-runtime/files/delivery-image-validations.yaml,
// rendered into templates/delivery.yaml) admits a manifest delivery module's
// image only from that module's own directory: its delivery.modules[].path,
// "." for a root module, or its name.

// chartImagePolicy is the chart's delivery controller PipelineRun policy
// restricted to its variables and the image validation, with the module
// literal rendered as templates/delivery.yaml renders it for a manifest with
// rest-villains (no path) and a root module otel-example-quarkus (path ".").
func chartImagePolicy(t *testing.T) policySpec {
	t.Helper()
	raw, err := os.ReadFile("../../deploy/helm/ai-sdlc-k8s-runtime/files/delivery-image-validations.yaml")
	if err != nil {
		t.Fatal(err)
	}
	rendered := strings.ReplaceAll(string(raw), "__IMAGE_PATHS__", `{'rest-villains': 'rest-villains', 'otel-example-quarkus': '.'}`)
	var validations []struct {
		Expression string `yaml:"expression"`
		Message    string `yaml:"message"`
	}
	if err := yaml.Unmarshal([]byte(rendered), &validations); err != nil || len(validations) != 1 || validations[0].Message == "" {
		t.Fatal("validations", err, len(validations))
	}
	var p policySpec
	p.MatchConstraints.ResourceRules = append(p.MatchConstraints.ResourceRules, struct {
		Operations []string `yaml:"operations"`
		Resources  []string `yaml:"resources"`
	}{Operations: []string{"CREATE"}, Resources: []string{"pipelineruns"}})
	p.Variables = append(p.Variables, struct {
		Name       string `yaml:"name"`
		Expression string `yaml:"expression"`
	}{"params", "has(object.spec.params) ? object.spec.params : []"}, struct {
		Name       string `yaml:"name"`
		Expression string `yaml:"expression"`
	}{"pipeline", "has(object.spec.pipelineRef) && has(object.spec.pipelineRef.name) ? object.spec.pipelineRef.name : ''"})
	p.Validations = append(p.Validations, struct {
		Expression string `yaml:"expression"`
	}{validations[0].Expression})
	return p
}

func TestChartImageValidationBuildsEachModuleFromItsOwnDirectory(t *testing.T) {
	p := chartImagePolicy(t)
	check := func(object map[string]any) string {
		return verdict(t, p, admission{operation: "CREATE", resource: "pipelineruns", username: deliverySA, object: object})
	}
	set := func(values map[string]any) map[string]any {
		run := imageRun(t)
		params := run["spec"].(map[string]any)["params"].([]any)
		kept := params[:0:0]
		for _, param := range params {
			name := param.(map[string]any)["name"].(string)
			value, changed := values[name]
			switch {
			case !changed:
				kept = append(kept, param)
			case value != nil:
				kept = append(kept, map[string]any{"name": name, "value": value})
			}
		}
		run["spec"].(map[string]any)["params"] = kept
		return run
	}
	if got := check(imageRun(t)); got != "admit" {
		t.Fatal("a module without a path, built from its name, is refused", got)
	}
	if got := check(set(map[string]any{"module": "otel-example-quarkus", "path": "."})); got != "admit" {
		t.Fatal("the root module built from its path is refused", got)
	}
	// A refresh is not an image run: this validation passes it on.
	if got := check(refreshRun(t, "ai-sdlc-maven-dependencies", CacheClaim("os-santiago/quarkus-super-heroes"))); got != "admit" {
		t.Fatal("a refresh is refused by the image validation", got)
	}
	for name, values := range map[string]map[string]any{
		"no path":                   {"path": nil},
		"another module's dir":      {"path": "rest-heroes"},
		"root dir for another name": {"path": "."},
		"name for the root module":  {"module": "otel-example-quarkus", "path": "otel-example-quarkus"},
		"directory as the image":    {"module": ".", "path": "."},
		"undeclared module":         {"module": "rest-fights", "path": "rest-fights"},
		"traversal":                 {"path": "../rest-villains"},
	} {
		if got := check(set(values)); got != "deny" {
			t.Fatal("an image run outside the manifest is admitted:", name, got)
		}
	}
	// Exactly one module and one path parameter: a duplicate, even one that
	// pairs with a declared module, is refused here.
	with := func(extra ...map[string]any) map[string]any {
		run := imageRun(t)
		params := run["spec"].(map[string]any)["params"].([]any)
		for _, e := range extra {
			params = append(params, e)
		}
		run["spec"].(map[string]any)["params"] = params
		return run
	}
	for name, run := range map[string]map[string]any{
		"second path":          with(map[string]any{"name": "path", "value": "."}),
		"same path twice":      with(map[string]any{"name": "path", "value": "rest-villains"}),
		"second module":        with(map[string]any{"name": "module", "value": "otel-example-quarkus"}),
		"same module twice":    with(map[string]any{"name": "module", "value": "rest-villains"}),
		"second matching pair": with(map[string]any{"name": "module", "value": "otel-example-quarkus"}, map[string]any{"name": "path", "value": "."}),
		"no module":            set(map[string]any{"module": nil}),
	} {
		if got := check(run); got != "deny" {
			t.Fatal("an image run with other than one module and one path is admitted:", name, got)
		}
	}
}
