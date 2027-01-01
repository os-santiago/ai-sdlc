package tektontasks

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

// The pinned images the step-image parameter may take (#992): the Tasks'
// default Maven image and the Playwright Java image the -browser pipelines
// pin. tools/tekton_ci_install.py holds the same pair (MAVEN_IMAGE,
// BROWSER_IMAGE) and refuses desired state that disagrees.
const (
	mavenStepImage   = "docker.io/library/maven@sha256:93b8a14ea2f412782e4e842651273b4d903e35cc496284f178fbbe2d67d00976"
	browserStepImage = "quay.io/os-santiago/ai-sdlc@sha256:fe07d3e8cf9489245d02854c9830a8b9c5c688005669210512911ba37d2be849"
	// mcr.microsoft.com/playwright/java:v1.61.0-noble, pinned until #991.
	upstreamPlaywrightImage = "mcr.microsoft.com/playwright/java@sha256:a23837c4bb84165c2156f64411ae79d7e42ef91c9d8f960691d06c5d43a684f4"
)

// browserManifest opts rest-heroes into browser UI tests next to the
// Maven-only rest-villains.
func browserManifest() project.Manifest {
	m := manifest()
	m.Tekton.Modules["rest-heroes"] = project.TektonModule{Services: []string{"postgres"},
		MavenArgs: []string{"-Dtest=!*IT", "-Dsurefire.failIfNoSpecifiedTests=false"}, Browser: true}
	m.Tekton.Pre = append(m.Tekton.Pre, project.TektonInvocation{Pipeline: project.TektonMavenBuildTest, Target: "rest-heroes"})
	return m
}

func pipelineRef(object map[string]any) string {
	return object["spec"].(map[string]any)["pipelineRef"].(map[string]any)["name"].(string)
}

func TestBrowserModulesRunTheBrowserPipelines(t *testing.T) {
	m := browserManifest()
	plain, err := FromTool(m, "build_test", "rest-villains", nil, sha)
	if err != nil || plain.Browser || plain.InstalledPipeline() != "ai-sdlc-maven-build-test" {
		t.Fatal("a module without browser left the plain pipeline", plain, err)
	}
	ui, err := FromTool(m, "build_test", "rest-heroes", nil, sha)
	if err != nil || !ui.Browser || ui.Pipeline != project.TektonMavenBuildTest || strings.Join(ui.MavenArgs, " ") != "-Dtest=!*IT -Dsurefire.failIfNoSpecifiedTests=false" {
		t.Fatal("browser request", ui, err)
	}
	object, err := ui.PipelineRun("ai-sdlc-offline")
	if err != nil {
		t.Fatal(err)
	}
	if name := pipelineRef(object); name != "ai-sdlc-maven-build-test-browser" ||
		object["metadata"].(map[string]any)["labels"].(map[string]any)["ai-sdlc.io/pipeline"] != name {
		t.Fatal("browser run references", name)
	}
	if got, want := renderedParams(object), installedParams(t, "ai-sdlc-maven-build-test-browser"); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatal("parameters drift from the installed browser pipeline", got, want)
	}
	spec := object["spec"].(map[string]any)
	sandbox := spec["taskRunSpecs"].([]any)[0].(map[string]any)
	if template := sandbox["podTemplate"].(map[string]any); sandbox["pipelineTaskName"] != "build-test" ||
		template["runtimeClassName"] != "ai-sdlc-offline" || template["priorityClassName"] != CandidatePriorityClass {
		t.Fatal("the browser build-test left the sandbox", sandbox)
	}
	if cache := spec["workspaces"].([]any)[1].(map[string]any)["persistentVolumeClaim"].(map[string]any); cache["readOnly"] != true {
		t.Fatal("the browser build-test can write the shared cache")
	}
	// The cache fill of a browser module runs in the same image.
	deps := project.TektonInvocation{Pipeline: project.TektonMavenDependencies, Target: "rest-heroes"}
	filled, err := FromInvocation(m, deps, sha, sha)
	if err != nil {
		t.Fatal(err)
	}
	fill, _ := filled.PipelineRun("ai-sdlc-offline")
	if pipelineRef(fill) != "ai-sdlc-maven-dependencies-browser" || fill["spec"].(map[string]any)["taskRunSpecs"] != nil {
		t.Fatal("browser cache fill", pipelineRef(fill))
	}
	if got, want := renderedParams(fill), installedParams(t, "ai-sdlc-maven-dependencies-browser"); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatal("parameters drift from the installed browser fill", got, want)
	}
	// Only Maven pipelines have a browser variant.
	npm, err := FromTool(m, "npm_lock_update", "ui-super-heroes/src/main/webui", nil, sha)
	if err != nil {
		t.Fatal(err)
	}
	npm.Browser = true
	if _, err := npm.PipelineRun(""); !errors.Is(err, ErrRequest) || npm.Validate() == nil {
		t.Fatal("an npm run took a browser variant", err)
	}
}

func TestBrowserToolResultNamesTheVariant(t *testing.T) {
	passing := `{"module":"rest-heroes","mavenExitCode":0,"reports":1,"tests":3,"failures":0,"errors":0,"skipped":0,"failingTests":[],"compilerErrors":[],"missingDependencies":false,"truncated":false}`
	call := ToolCall{Tool: "build_test", Target: "rest-heroes", Diff: "--- a/A.java\n+++ b/A.java\n@@ -1 +1 @@\n-a\n+b\n"}
	cluster := &fakeCluster{reads: []map[string]any{summaryStatus(passing, call.Diff)}}
	result, err := InvokeTool(context.Background(), cluster, &memJournal{}, &ToolBudget{MaxCalls: 1, MaxSeconds: 600}, browserManifest(),
		call, sha, "ai-sdlc-offline", time.Millisecond)
	if err != nil || !result.Passed || !result.Browser || result.Tool != "build_test" || result.Goal != MavenGoal {
		t.Fatal("browser tool result", result, err)
	}
	if pipelineRef(cluster.created) != "ai-sdlc-maven-build-test-browser" {
		t.Fatal("the tool ran", pipelineRef(cluster.created))
	}
	if !strings.HasPrefix(result.Text(), VerificationNote+"\n") ||
		!strings.Contains(result.Text(), `"mavenArgs":["-Dtest=!*IT","-Dsurefire.failIfNoSpecifiedTests=false"],"browser":true,`) {
		t.Fatal("result scope", result.Text())
	}
	// A Maven-only module's result keeps its previous shape.
	plain := ToolResult{Tool: "build_test", Goal: MavenGoal, Summary: json.RawMessage(`{}`)}
	if strings.Contains(plain.Text(), "browser") {
		t.Fatal(plain.Text())
	}
}

// The browser pipelines set step-image to exactly the reviewed Playwright
// image, the Tasks default to the Maven image, and the plain pipelines leave
// it alone; the TaskRun policy admits these two and nothing else.
func TestStepImagesArePinnedAndAdmitted(t *testing.T) {
	read := func(name string) string {
		raw, err := os.ReadFile(filepath.Join("../../deploy/tekton-ci/ci", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	value := regexp.MustCompile(`(?m)^\s*- name: step-image\n(?:\s+type: string\n)?\s+(default|value): (\S+)\s*$`)
	for name, want := range map[string]string{
		"task-maven-build-test.yaml":               "default " + mavenStepImage,
		"task-maven-dependencies.yaml":             "default " + mavenStepImage,
		"pipeline-maven-build-test-browser.yaml":   "value " + browserStepImage,
		"pipeline-maven-dependencies-browser.yaml": "value " + browserStepImage,
		"pipeline-maven-build-test.yaml":           "",
		"pipeline-maven-dependencies.yaml":         "",
		"pipeline-maven-image.yaml":                "",
	} {
		text := read(name)
		var got []string
		for _, m := range value.FindAllStringSubmatch(text, -1) {
			got = append(got, m[1]+" "+m[2])
		}
		if strings.Join(got, ";") != want || strings.Count(text, "- name: step-image") != len(got) {
			t.Fatal("step-image of", name, got)
		}
		if strings.HasPrefix(name, "task-") && strings.Count(text, "image: $(params.step-image)") != 1 {
			t.Fatal("the maven step does not use step-image:", name)
		}
	}
	images := loadPolicies(t)["ai-sdlc-ci-taskrun-step-images"]
	taskRun := func(params ...any) map[string]any {
		return plain(t, map[string]any{"apiVersion": "tekton.dev/v1", "kind": "TaskRun",
			"metadata": map[string]any{"name": "r", "namespace": Namespace},
			"spec":     map[string]any{"taskRef": map[string]any{"name": "maven-build-test"}, "params": params}})
	}
	step := func(value any) any { return map[string]any{"name": "step-image", "value": value} }
	module := map[string]any{"name": "module", "value": "rest-heroes"}
	for _, c := range []struct {
		name, operation string
		object          map[string]any
		want            string
	}{
		{"browser image", "CREATE", taskRun(module, step(browserStepImage)), "admit"},
		{"maven image", "CREATE", taskRun(step(mavenStepImage)), "admit"},
		{"task default", "CREATE", taskRun(module), "admit"},
		{"no params", "CREATE", plain(t, map[string]any{"spec": map[string]any{}}), "admit"},
		{"status update", "UPDATE", taskRun(module, step(browserStepImage)), "admit"},
		{"tag", "CREATE", taskRun(step("quay.io/os-santiago/ai-sdlc:playwright-java")), "deny"},
		{"other digest", "CREATE", taskRun(step(strings.Replace(browserStepImage, "@sha256:fe07", "@sha256:fe08", 1))), "deny"},
		// The upstream image the -browser pipelines pinned before the factory
		// image (#991) is no longer reviewed.
		{"former upstream image", "CREATE", taskRun(step(upstreamPlaywrightImage)), "deny"},
		{"digest suffix", "CREATE", taskRun(step(browserStepImage + "0")), "deny"},
		{"other registry", "CREATE", taskRun(step("example.com/playwright/java@sha256:" + strings.Repeat("a", 64))), "deny"},
		{"array value", "CREATE", taskRun(step([]any{browserStepImage})), "deny"},
		{"no value", "CREATE", taskRun(map[string]any{"name": "step-image"}), "deny"},
		{"changed on update", "UPDATE", taskRun(step("busybox")), "deny"},
	} {
		if got := verdict(t, images, admission{operation: c.operation, resource: "taskruns", username: "system:serviceaccount:tekton-pipelines:tekton-pipelines-controller", object: c.object}); got != c.want {
			t.Fatal(c.name, got)
		}
	}
	if got := verdict(t, images, admission{operation: "CREATE", resource: "pipelineruns", object: taskRun(step("busybox"))}); got != "skip" {
		t.Fatal("the TaskRun policy applied to a PipelineRun", got)
	}
}

func TestCIAdmissionPoliciesAdmitTheBrowserPipelines(t *testing.T) {
	runs := loadPolicies(t)["ai-sdlc-ci-pipelineruns"]
	m := browserManifest()
	r, err := FromTool(m, "build_test", "rest-heroes", nil, sha)
	if err != nil {
		t.Fatal(err)
	}
	r.Candidate = []byte("--- a/rest-heroes/A\n+++ b/rest-heroes/A\n@@ -1 +1 @@\n-a\n+b\n")
	r.CandidateConfigMap = NewCandidateName(r.Candidate)
	rendered, err := r.PipelineRun("ai-sdlc-offline")
	if err != nil {
		t.Fatal(err)
	}
	run := plain(t, rendered)
	create := func(object map[string]any, user string, groups ...string) string {
		return verdict(t, runs, admission{operation: "CREATE", resource: "pipelineruns", username: user, groups: groups, object: object})
	}
	if got := create(run, controllerSA); got != "admit" {
		t.Fatal("the browser tool run is refused", got)
	}
	mutate := func(change func(spec map[string]any)) map[string]any {
		copied := plain(t, run)
		change(copied["spec"].(map[string]any))
		return copied
	}
	podTemplate := func(s map[string]any) map[string]any {
		return s["taskRunSpecs"].([]any)[0].(map[string]any)["podTemplate"].(map[string]any)
	}
	for name, change := range map[string]func(map[string]any){
		"no-sandbox":  func(s map[string]any) { delete(podTemplate(s), "runtimeClassName") },
		"no-priority": func(s map[string]any) { delete(podTemplate(s), "priorityClassName") },
		"no-specs":    func(s map[string]any) { delete(s, "taskRunSpecs") },
		"writable-cache": func(s map[string]any) {
			s["workspaces"].([]any)[1].(map[string]any)["persistentVolumeClaim"].(map[string]any)["readOnly"] = false
		},
		// A run cannot pick the maven step image, not even a reviewed one.
		"step-image": func(s map[string]any) {
			s["params"] = append(s["params"].([]any), map[string]any{"name": "step-image", "value": browserStepImage})
		},
		"other-variant": func(s map[string]any) {
			s["pipelineRef"].(map[string]any)["name"] = "ai-sdlc-maven-build-test-chrome"
		},
	} {
		if got := create(mutate(change), controllerSA); got != "deny" {
			t.Fatal("mutated browser run admitted:", name, got)
		}
	}
	// The plain tool run cannot pick the image either.
	toolObject, _ := toolRun(t)
	toolObject["spec"].(map[string]any)["params"] = append(toolObject["spec"].(map[string]any)["params"].([]any),
		map[string]any{"name": "step-image", "value": browserStepImage})
	if got := create(toolObject, controllerSA); got != "deny" {
		t.Fatal("a plain run chose the step image", got)
	}
	// The browser cache fill writes the shared cache: administrators only.
	filled, err := FromInvocation(m, project.TektonInvocation{Pipeline: project.TektonMavenDependencies, Target: "rest-heroes"}, sha, sha)
	if err != nil {
		t.Fatal(err)
	}
	fillObject, _ := filled.PipelineRun("")
	fill := plain(t, fillObject)
	if got := create(fill, "kubernetes-admin", "system:masters"); got != "admit" {
		t.Fatal("the browser cache fill is refused for an administrator", got)
	}
	if got := create(fill, controllerSA); got != "deny" {
		t.Fatal("the browser cache fill is admitted for a non-administrator", got)
	}
	candidate := plain(t, fill)
	candidate["spec"].(map[string]any)["workspaces"] = append(candidate["spec"].(map[string]any)["workspaces"].([]any),
		map[string]any{"name": "candidate", "configMap": map[string]any{"name": r.CandidateConfigMap}})
	if got := create(candidate, "kubernetes-admin", "system:masters"); got != "deny" {
		t.Fatal("the browser cache fill took a candidate", got)
	}
}
