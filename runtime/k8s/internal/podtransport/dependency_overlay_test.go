package podtransport

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func overlayRequestFixture() DependencyOverlayRequest {
	return DependencyOverlayRequest{Key: strings.Repeat("ab", 32), Artifacts: "org.apache.commons:commons-text:1.10.0:jar",
		Size: "2Gi", AccessMode: "ReadWriteOnce"}
}

func overlayClient(t *testing.T, handler http.HandlerFunc) (*Client, func()) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	client, err := NewClient(Config{APIServer: server.URL, CA: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), BearerToken: strings.Repeat("x", 32)})
	if err != nil {
		t.Fatal(err)
	}
	return client, server.Close
}

// The run the verifier creates is exactly the shape the chart's admission
// policy admits: the catalog pipeline, the key, the coordinates and the
// pinned claim settings, the token-free runner for every task but the two
// sealer tasks, the key's work claim and the repository manager settings.
func TestDependencyOverlayRunShape(t *testing.T) {
	withCatalogOpenShift(t, false)
	r := overlayRequestFixture()
	name := "deps-overlay-" + r.Key[:32] + "-0a1b2c"
	got, _ := json.Marshal(DependencyOverlayRun(r, name))
	want := `{"apiVersion":"tekton.dev/v1","kind":"PipelineRun","metadata":{"name":"` + name + `","namespace":"ai-sdlc-ci"},` +
		`"spec":{"params":[{"name":"overlay-key","value":"` + r.Key + `"},{"name":"artifacts","value":"org.apache.commons:commons-text:1.10.0:jar"},` +
		`{"name":"claim-size","value":"2Gi"},{"name":"storage-class","value":""},{"name":"access-mode","value":"ReadWriteOnce"}],` +
		`"pipelineRef":{"name":"ai-sdlc-maven-dependency-overlay"},` +
		`"taskRunSpecs":[{"pipelineTaskName":"prepare","podTemplate":{"automountServiceAccountToken":true},"serviceAccountName":"ai-sdlc-ci-overlay-sealer"},` +
		`{"pipelineTaskName":"seal","podTemplate":{"automountServiceAccountToken":true},"serviceAccountName":"ai-sdlc-ci-overlay-sealer"}],` +
		`"taskRunTemplate":{"podTemplate":{"automountServiceAccountToken":false,"securityContext":{"fsGroup":65532,"runAsGroup":65532,"runAsNonRoot":true,"runAsUser":65532,"seccompProfile":{"type":"RuntimeDefault"}}},"serviceAccountName":"ai-sdlc-ci-runner"},` +
		`"timeouts":{"pipeline":"15m0s"},` +
		`"workspaces":[{"name":"overlay","persistentVolumeClaim":{"claimName":"deps-overlay-` + r.Key + `"}},{"configMap":{"name":"ai-sdlc-maven-settings"},"name":"maven-settings"}]}}`
	if string(got) != want {
		t.Fatalf("\n%s\n%s", got, want)
	}
	for label, change := range map[string]func(*DependencyOverlayRequest, *string){
		"key":       func(r *DependencyOverlayRequest, _ *string) { r.Key = "../x" },
		"artifacts": func(r *DependencyOverlayRequest, _ *string) { r.Artifacts = "a:b:1-SNAPSHOT:jar" },
		"size":      func(r *DependencyOverlayRequest, _ *string) { r.Size = "1024Mi" },
		"class":     func(r *DependencyOverlayRequest, _ *string) { r.StorageClass = "Bad Class" },
		"mode":      func(r *DependencyOverlayRequest, _ *string) { r.AccessMode = "ReadWriteOncePod" },
		"name":      func(_ *DependencyOverlayRequest, n *string) { *n = "deps-overlay-x" },
		"other key": func(_ *DependencyOverlayRequest, n *string) {
			*n = "deps-overlay-" + strings.Repeat("c", 32) + "-0a1b2c"
		},
		"long suffix": func(_ *DependencyOverlayRequest, n *string) { *n += "0" },
		"platform list grammar": func(r *DependencyOverlayRequest, _ *string) {
			r.PlatformDependencies = "bom:g:a:1\ndep:g:b:jar:-:system:1"
		},
		"platform list without bom": func(r *DependencyOverlayRequest, _ *string) { r.PlatformDependencies = "dep:g:b:jar:-:compile:-" },
	} {
		r, n := overlayRequestFixture(), name
		change(&r, &n)
		if DependencyOverlayRun(r, n) != nil {
			t.Error("built", label)
		}
	}
	r.StorageClass = "ai-sdlc-shared"
	r.AccessMode = "ReadWriteMany"
	if DependencyOverlayRun(r, name) == nil {
		t.Fatal("shared storage refused")
	}
	// A platform move (issue #1499) adds its dependency list as a sixth
	// parameter, and only then.
	r = overlayRequestFixture()
	r.PlatformDependencies = "bom:io.quarkus.platform:quarkus-bom:3.33.5\ndep:io.quarkus:quarkus-arc:jar:-:compile:-"
	run := DependencyOverlayRun(r, name)
	if run == nil {
		t.Fatal("platform dependency list refused")
	}
	params := run["spec"].(map[string]any)["params"].([]any)
	if len(params) != 6 || params[5].(map[string]any)["name"] != "platform-dependencies" || params[5].(map[string]any)["value"] != r.PlatformDependencies {
		t.Fatalf("platform parameter: %v", params[5:])
	}
}

func TestRequestDependencyOverlayCreatesOneRun(t *testing.T) {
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
		name, err := client.RequestDependencyOverlay(context.Background(), overlayRequestFixture())
		stop()
		if (err == nil) != (status == 201) || (status == 201) != (name != "") {
			t.Fatal(status, name, err)
		}
		if status == 403 && err != ErrPermission {
			t.Fatal("permission not named", err)
		}
		if status == 201 {
			meta := created["metadata"].(map[string]any)
			if meta["name"] != name || !overlayRunName.MatchString(name) || !reflect.DeepEqual(created, jsonRoundTrip(t, DependencyOverlayRun(overlayRequestFixture(), name))) {
				t.Fatal(created)
			}
		}
	}
	client, stop := overlayClient(t, func(http.ResponseWriter, *http.Request) { t.Error("an invalid request reached the API") })
	defer stop()
	bad := overlayRequestFixture()
	bad.Artifacts = ""
	if _, err := client.RequestDependencyOverlay(context.Background(), bad); err == nil {
		t.Fatal("invalid request sent")
	}
	var nilClient *Client
	if _, err := nilClient.RequestDependencyOverlay(context.Background(), overlayRequestFixture()); err == nil {
		t.Fatal("nil client")
	}
}

func jsonRoundTrip(t *testing.T, v any) map[string]any {
	raw, _ := json.Marshal(v)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDependencyOverlayRunState(t *testing.T) {
	name := "deps-overlay-" + strings.Repeat("ab", 16) + "-0a1b2c"
	run := func(name, status string) map[string]any {
		conditions := []any{}
		if status != "" {
			conditions = append(conditions, map[string]any{"type": "Succeeded", "status": status})
		}
		return map[string]any{"metadata": map[string]any{"name": name}, "status": map[string]any{"conditions": conditions}}
	}
	for label, c := range map[string]struct {
		status int
		body   any
		want   DependencyOverlayRunState
	}{
		"running":   {200, run(name, "Unknown"), OverlayRunPending},
		"new":       {200, run(name, ""), OverlayRunPending},
		"succeeded": {200, run(name, "True"), OverlayRunSucceeded},
		"failed":    {200, run(name, "False"), OverlayRunFailed},
		"gone":      {404, map[string]any{}, OverlayRunFailed},
		"forbidden": {403, map[string]any{}, OverlayRunPending},
		"error":     {500, map[string]any{}, OverlayRunPending},
		"other":     {200, run("deps-overlay-other", "True"), OverlayRunPending},
	} {
		client, stop := overlayClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" || r.URL.Path != "/apis/tekton.dev/v1/namespaces/ai-sdlc-ci/pipelineruns/"+name {
				t.Error("unexpected request", r.Method, r.URL.Path)
			}
			writeResource(w, c.status, c.body)
		})
		got := client.DependencyOverlayRunState(context.Background(), name)
		stop()
		if got != c.want {
			t.Error(label, got)
		}
	}
	client, stop := overlayClient(t, func(http.ResponseWriter, *http.Request) { t.Error("an invalid name reached the API") })
	defer stop()
	if client.DependencyOverlayRunState(context.Background(), "../x") != OverlayRunFailed {
		t.Fatal("invalid name")
	}
}
