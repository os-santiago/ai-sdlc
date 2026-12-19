package tektontasks

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func TestFillRunning(t *testing.T) {
	const repo = "example-org/project"
	base := strings.Repeat("a", 40)
	const pipeline = "ai-sdlc-maven-dependencies"
	for _, tc := range []struct {
		name, status, claim, owner, variant string
		running                             bool
	}{
		{"running", "Unknown", CacheClaim(repo), repo, "", true},
		{"browser", "Unknown", CacheClaim(repo), repo, "-browser", true},
		{"finished", "True", CacheClaim(repo), repo, "", false},
		{"failed", "False", CacheClaim(repo), repo, "", false},
		{"verifier", "Unknown", "deps-other", repo, "", false},
		{"collision", "Unknown", CacheClaim(repo), "example/org.project", "", false},
		{"absent", "", "", repo, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				want := "ai-sdlc.io/pipeline in (ai-sdlc-maven-dependencies,ai-sdlc-maven-dependencies-browser),ai-sdlc.io/repository=example-org.project,ai-sdlc.io/revision=" + base
				if r.Method != "GET" || r.URL.Path != "/apis/tekton.dev/v1/namespaces/ai-sdlc-ci/pipelineruns" || q.Get("labelSelector") != want || q.Get("limit") == "" {
					t.Error("unexpected list", r.URL)
				}
				w.Header().Set("Content-Type", "application/json")
				if q.Get("continue") == "" {
					fmt.Fprint(w, `{"apiVersion":"tekton.dev/v1","kind":"PipelineRunList","metadata":{"continue":"next"},"items":[]}`)
					return
				}
				item := ""
				if tc.status != "" {
					item = fmt.Sprintf(`{"metadata":{"annotations":{"ai-sdlc.io/repository":%q}},"spec":{"pipelineRef":{"name":%q},"workspaces":[{"name":"maven-cache","persistentVolumeClaim":{"claimName":%q}}]},"status":{"conditions":[{"type":"Succeeded","status":%q}]}}`, tc.owner, pipeline+tc.variant, tc.claim, tc.status)
				}
				fmt.Fprintf(w, `{"apiVersion":"tekton.dev/v1","kind":"PipelineRunList","items":[%s]}`, item)
			}))
			defer server.Close()
			client, err := dynamic.NewForConfig(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			got, err := (DynamicCluster{Client: client}).FillRunning(ctx, repo, base)
			if err != nil || got != tc.running {
				t.Fatal(got, err)
			}
		})
	}
}
