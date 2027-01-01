package podtransport

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
)

func cacheRequestFixture() DependencyCacheRequest {
	return DependencyCacheRequest{Key: strings.Repeat("ab", 32), Repository: "os-santiago/quarkus-super-heroes", Revision: strings.Repeat("c", 40),
		Modules: []DependencyCacheModule{
			{Name: "rest-heroes", Services: []string{"none"}},
			{Name: "rest-villains", Services: []string{"postgres"}, MavenArgs: []string{"-Dtest=!*IT"}, Browser: true}},
		Size: "8Gi", AccessMode: "ReadWriteOnce"}
}

// The run the verifier creates is exactly the shape the chart's admission
// policy admits: the catalog cache pipeline, the key, the repository and
// revision, the pinned claim settings, one slot per module in name order,
// the token-free runner for every task but the two sealer tasks, a fresh
// source claim and the key's work claim.
func TestDependencyCacheRunShape(t *testing.T) {
	withCatalogOpenShift(t, false)
	r := cacheRequestFixture()
	name := "deps-cache-" + r.Key[:32] + "-0a1b2c"
	got, _ := json.Marshal(DependencyCacheRun(r, name))
	want := `{"apiVersion":"tekton.dev/v1","kind":"PipelineRun","metadata":{"name":"` + name + `","namespace":"ai-sdlc-ci"},` +
		`"spec":{"params":[{"name":"cache-key","value":"` + r.Key + `"},{"name":"repository","value":"os-santiago/quarkus-super-heroes"},` +
		`{"name":"revision","value":"` + r.Revision + `"},{"name":"claim-size","value":"8Gi"},{"name":"storage-class","value":""},{"name":"access-mode","value":"ReadWriteOnce"},` +
		`{"name":"module-1","value":"rest-heroes"},{"name":"services-1","value":"none"},{"name":"maven-args-1","value":[]},{"name":"browser-1","value":"false"},` +
		`{"name":"module-2","value":"rest-villains"},{"name":"services-2","value":"postgres"},{"name":"maven-args-2","value":["-Dtest=!*IT"]},{"name":"browser-2","value":"true"}],` +
		`"pipelineRef":{"name":"ai-sdlc-maven-dependency-cache"},` +
		`"taskRunSpecs":[{"pipelineTaskName":"prepare","podTemplate":{"automountServiceAccountToken":true},"serviceAccountName":"ai-sdlc-ci-cache-sealer"},` +
		`{"pipelineTaskName":"seal","podTemplate":{"automountServiceAccountToken":true},"serviceAccountName":"ai-sdlc-ci-cache-sealer"}],` +
		`"taskRunTemplate":{"podTemplate":{"automountServiceAccountToken":false,"securityContext":{"fsGroup":65532,"runAsGroup":65532,"runAsNonRoot":true,"runAsUser":65532,"seccompProfile":{"type":"RuntimeDefault"}}},"serviceAccountName":"ai-sdlc-ci-runner"},` +
		`"timeouts":{"pipeline":"1h0m0s"},` +
		`"workspaces":[{"name":"source","volumeClaimTemplate":{"spec":{"accessModes":["ReadWriteOnce"],"resources":{"requests":{"storage":"4Gi"}}}}},` +
		`{"name":"maven-cache","persistentVolumeClaim":{"claimName":"deps-` + r.Key + `"}}]}}`
	if string(got) != want {
		t.Fatalf("\n%s\n%s", got, want)
	}
	nine := make([]DependencyCacheModule, 9)
	for i := range nine {
		nine[i] = DependencyCacheModule{Name: "m" + string(rune('a'+i)), Services: []string{"none"}}
	}
	for label, change := range map[string]func(*DependencyCacheRequest, *string){
		"key":           func(r *DependencyCacheRequest, _ *string) { r.Key = "../x" },
		"repository":    func(r *DependencyCacheRequest, _ *string) { r.Repository = "x" },
		"revision":      func(r *DependencyCacheRequest, _ *string) { r.Revision = "main" },
		"no modules":    func(r *DependencyCacheRequest, _ *string) { r.Modules = nil },
		"nine modules":  func(r *DependencyCacheRequest, _ *string) { r.Modules = nine },
		"order":         func(r *DependencyCacheRequest, _ *string) { r.Modules[0], r.Modules[1] = r.Modules[1], r.Modules[0] },
		"duplicate":     func(r *DependencyCacheRequest, _ *string) { r.Modules[1].Name = r.Modules[0].Name },
		"module path":   func(r *DependencyCacheRequest, _ *string) { r.Modules[1].Name = "rest/../../etc" },
		"module option": func(r *DependencyCacheRequest, _ *string) { r.Modules[1].Name = "-f" },
		"service":       func(r *DependencyCacheRequest, _ *string) { r.Modules[1].Services = []string{"kafka"} },
		"no service":    func(r *DependencyCacheRequest, _ *string) { r.Modules[1].Services = nil },
		"maven arg":     func(r *DependencyCacheRequest, _ *string) { r.Modules[1].MavenArgs = []string{"-Dmaven.repo.local=/x"} },
		"size":          func(r *DependencyCacheRequest, _ *string) { r.Size = "1024Mi" },
		"class":         func(r *DependencyCacheRequest, _ *string) { r.StorageClass = "Bad Class" },
		"mode":          func(r *DependencyCacheRequest, _ *string) { r.AccessMode = "ReadWriteOncePod" },
		"name":          func(_ *DependencyCacheRequest, n *string) { *n = "deps-cache-x" },
		"overlay name":  func(r *DependencyCacheRequest, n *string) { *n = "deps-overlay-" + r.Key[:32] + "-0a1b2c" },
		"other key":     func(_ *DependencyCacheRequest, n *string) { *n = "deps-cache-" + strings.Repeat("c", 32) + "-0a1b2c" },
		"long suffix":   func(_ *DependencyCacheRequest, n *string) { *n += "0" },
	} {
		r, n := cacheRequestFixture(), name
		change(&r, &n)
		if DependencyCacheRun(r, n) != nil {
			t.Error("built", label)
		}
	}
	r.StorageClass, r.AccessMode = "ai-sdlc-shared", "ReadWriteMany"
	r.Modules = []DependencyCacheModule{{Name: ".", Services: []string{"postgres", "mongodb"}}}
	if DependencyCacheRun(r, name) == nil {
		t.Fatal("shared storage or a root module refused")
	}
}

func TestRequestDependencyCacheCreatesOneRun(t *testing.T) {
	for _, status := range []int{201, 409, 403, 500} {
		var created map[string]any
		client, stop := overlayClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "POST" || r.URL.Path != "/apis/tekton.dev/v1/namespaces/ai-sdlc-ci/pipelineruns" || r.Header.Get("Authorization") != "Bearer "+strings.Repeat("x", 32) {
				t.Error("unexpected request", r.Method, r.URL.Path)
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &created)
			writeResource(w, status, map[string]any{})
		})
		name, err := client.RequestDependencyCache(context.Background(), cacheRequestFixture())
		stop()
		if (err == nil) != (status == 201) || (status == 201) != (name != "") {
			t.Fatal(status, name, err)
		}
		if status == 403 && err != ErrPermission {
			t.Fatal("permission not named", err)
		}
		if status == 201 {
			meta := created["metadata"].(map[string]any)
			if meta["name"] != name || !cacheRunName.MatchString(name) || !reflect.DeepEqual(created, jsonRoundTrip(t, DependencyCacheRun(cacheRequestFixture(), name))) {
				t.Fatal(created)
			}
		}
	}
	client, stop := overlayClient(t, func(http.ResponseWriter, *http.Request) { t.Error("an invalid request reached the API") })
	defer stop()
	bad := cacheRequestFixture()
	bad.Revision = ""
	if _, err := client.RequestDependencyCache(context.Background(), bad); err == nil {
		t.Fatal("invalid request sent")
	}
	if client.DependencyCacheRunState(context.Background(), "deps-overlay-"+strings.Repeat("ab", 16)+"-0a1b2c") != OverlayRunFailed {
		t.Fatal("an overlay run name was read as a cache run")
	}
	var nilClient *Client
	if _, err := nilClient.RequestDependencyCache(context.Background(), cacheRequestFixture()); err == nil {
		t.Fatal("nil client")
	}
	if nilClient.DependencyCacheRunState(context.Background(), "deps-cache-"+strings.Repeat("ab", 16)+"-0a1b2c") != OverlayRunFailed {
		t.Fatal("nil client state")
	}
}

func TestDependencyCacheRunState(t *testing.T) {
	name := "deps-cache-" + strings.Repeat("ab", 16) + "-0a1b2c"
	for label, c := range map[string]struct {
		status int
		cond   string
		want   DependencyOverlayRunState
	}{
		"running":   {200, "Unknown", OverlayRunPending},
		"succeeded": {200, "True", OverlayRunSucceeded},
		"failed":    {200, "False", OverlayRunFailed},
		"gone":      {404, "", OverlayRunFailed},
		"error":     {500, "", OverlayRunPending},
	} {
		client, stop := overlayClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" || r.URL.Path != "/apis/tekton.dev/v1/namespaces/ai-sdlc-ci/pipelineruns/"+name {
				t.Error("unexpected request", r.Method, r.URL.Path)
			}
			writeResource(w, c.status, map[string]any{"metadata": map[string]any{"name": name},
				"status": map[string]any{"conditions": []any{map[string]any{"type": "Succeeded", "status": c.cond}}}})
		})
		got := client.DependencyCacheRunState(context.Background(), name)
		stop()
		if got != c.want {
			t.Error(label, got)
		}
	}
}

// Only a run whose task failed is retried (#1178); a vanished, timed out,
// cancelled or refused run is not.
func TestDependencyCacheRunRetryable(t *testing.T) {
	name := "deps-cache-" + strings.Repeat("ab", 16) + "-0a1b2c"
	for label, c := range map[string]struct {
		status       int
		cond, reason string
		want         bool
	}{
		"task failed": {200, "False", "Failed", true},
		"timeout":     {200, "False", "PipelineRunTimeout", false},
		"cancelled":   {200, "False", "Cancelled", false},
		"invalid":     {200, "False", "PipelineValidationFailed", false},
		"no pipeline": {200, "False", "CouldntGetPipeline", false},
		"running":     {200, "Unknown", "Running", false},
		"succeeded":   {200, "True", "Succeeded", false},
		"gone":        {404, "", "", false},
		"error":       {500, "", "", false},
	} {
		client, stop := overlayClient(t, func(w http.ResponseWriter, r *http.Request) {
			writeResource(w, c.status, map[string]any{"metadata": map[string]any{"name": name},
				"status": map[string]any{"conditions": []any{map[string]any{"type": "Succeeded", "status": c.cond, "reason": c.reason}}}})
		})
		got := client.DependencyCacheRunRetryable(context.Background(), name)
		stop()
		if got != c.want {
			t.Error(label, got)
		}
	}
	var nilClient *Client
	if nilClient.DependencyCacheRunRetryable(context.Background(), name) {
		t.Fatal("nil client")
	}
}

func TestDependencyCacheRunSourceClaimUsesTheWorkspaceStorageClass(t *testing.T) {
	withCatalogOpenShift(t, false)
	previous := tektontasks.WorkspaceStorageClass
	t.Cleanup(func() { tektontasks.WorkspaceStorageClass = previous })
	tektontasks.WorkspaceStorageClass = "gp3-csi"
	r := cacheRequestFixture()
	run := DependencyCacheRun(r, "deps-cache-"+r.Key[:32]+"-0a1b2c")
	source := run["spec"].(map[string]any)["workspaces"].([]any)[0].(map[string]any)
	if source["name"] != "source" || !reflect.DeepEqual(source["volumeClaimTemplate"], tektontasks.WorkspaceClaimTemplateFor("4Gi", "gp3-csi")) {
		t.Fatalf("source workspace: %v", source)
	}
}

// testdata/dependency-cache-run.json holds the request of
// cacheRequestFixture and the run DependencyCacheRun builds for it off and
// on OpenShift. The installer's warm fill (tools/dependency_cache_warm_install.py,
// issue #1184) renders the same run in Python and its test compares it with
// this file, so the two renderings cannot drift apart. Regenerate with
// AI_SDLC_UPDATE_GOLDEN=1.
func TestDependencyCacheRunGolden(t *testing.T) {
	r := cacheRequestFixture()
	r.StorageClass = "gp3-csi"
	name := "deps-cache-" + r.Key[:32] + "-0a1b2c"
	modules := make([]map[string]any, len(r.Modules))
	for i, m := range r.Modules {
		args := m.MavenArgs
		if args == nil {
			args = []string{}
		}
		modules[i] = map[string]any{"name": m.Name, "services": m.Services, "mavenArgs": args, "browser": m.Browser}
	}
	runs := map[string]any{}
	for platform, openShift := range map[string]bool{"kind": false, "openshift": true} {
		withCatalogOpenShift(t, openShift)
		runs[platform] = jsonRoundTrip(t, DependencyCacheRun(r, name))
	}
	golden := map[string]any{
		"request": map[string]any{"key": r.Key, "repository": r.Repository, "revision": r.Revision, "modules": modules,
			"settings": map[string]any{"storageSize": r.Size, "storageClass": r.StorageClass, "accessMode": r.AccessMode}},
		"name": name, "runs": runs,
	}
	got, err := json.MarshalIndent(golden, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := "testdata/dependency-cache-run.json"
	if os.Getenv("AI_SDLC_UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("%s is stale; regenerate with AI_SDLC_UPDATE_GOLDEN=1:\n%s", path, got)
	}
}
