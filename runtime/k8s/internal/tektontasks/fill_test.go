package tektontasks

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func fillServer(t *testing.T, handle func(selector, page string) (int, string)) DynamicCluster {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != "GET" || r.URL.Path != "/apis/tekton.dev/v1/namespaces/ai-sdlc-ci/pipelineruns" || q.Get("limit") == "" {
			t.Error("unexpected list", r.URL)
		}
		status, body := handle(q.Get("labelSelector"), q.Get("continue"))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(server.Close)
	client, err := dynamic.NewForConfig(&rest.Config{Host: server.URL, QPS: 1000, Burst: 1000})
	if err != nil {
		t.Fatal(err)
	}
	return DynamicCluster{Client: client}
}

func runList(cont string, items ...string) string {
	return fmt.Sprintf(`{"apiVersion":"tekton.dev/v1","kind":"PipelineRunList","metadata":{"continue":%q},"items":[%s]}`, cont, strings.Join(items, ","))
}

func runStatus(state, completed string) string {
	return fmt.Sprintf(`{"conditions":[{"type":"Succeeded","status":%q}],"completionTime":%q}`, state, completed)
}

// FillRuns lists the fill chain of a base revision, finished runs included:
// the module runs (also the browser variant) into the repository's shared
// CI cache claim, and the deps-cache head of the revision. Verifier fills
// of another claim, colliding repositories, other revisions and runs being
// deleted are not part of it.
func TestFillRunsListsTheChainOfTheRevision(t *testing.T) {
	const repo = "example-org/project"
	base := strings.Repeat("a", 40)
	other := strings.Repeat("b", 40)
	claim := CacheClaim(repo)
	// The fill chain identity: valid on one run, invalid on another.
	chains := map[string]string{"maven-dependencies-running": "0123456789abcdef", "maven-dependencies-failed": "NOT-A-CHAIN"}
	module := func(name, pipeline, owner, rev, pvc, st, extra string) string {
		return fmt.Sprintf(`{"metadata":{"name":%q,"creationTimestamp":"2026-12-19T15:45:00Z","labels":{"ai-sdlc.io/revision":%q},"annotations":{"ai-sdlc.io/repository":%q,"ai-sdlc.io/target":"rest-heroes","ai-sdlc.io/fill-chain":%q}%s},"spec":{"pipelineRef":{"name":%q},"workspaces":[{"name":"maven-cache","persistentVolumeClaim":{"claimName":%q}}]},"status":%s}`,
			name, rev, owner, chains[name], extra, pipeline, pvc, st)
	}
	head := func(name, owner, rev, st string) string {
		return fmt.Sprintf(`{"metadata":{"name":%q,"creationTimestamp":"2026-12-19T15:44:00Z"},"spec":{"pipelineRef":{"name":"ai-sdlc-maven-dependency-cache"},"params":[{"name":"repository","value":%q},{"name":"revision","value":%q}]},"status":%s}`,
			name, owner, rev, st)
	}
	modules := "ai-sdlc.io/pipeline in (ai-sdlc-maven-dependencies,ai-sdlc-maven-dependencies-browser),ai-sdlc.io/repository=example-org.project,ai-sdlc.io/revision=" + base
	cluster := fillServer(t, func(selector, page string) (int, string) {
		switch selector {
		case modules:
			if page == "" {
				return 200, runList("next", module("maven-dependencies-running", "ai-sdlc-maven-dependencies", repo, base, claim, `{}`, ""),
					module("maven-dependencies-verifier", "ai-sdlc-maven-dependencies", repo, base, "deps-other", `{}`, ""))
			}
			return 200, runList("", module("maven-dependencies-browser-done", "ai-sdlc-maven-dependencies-browser", repo, base, claim, runStatus("True", "2026-12-19T15:53:00Z"), ""),
				module("maven-dependencies-failed", "ai-sdlc-maven-dependencies", repo, base, claim, runStatus("False", "2026-12-19T15:52:00Z"), ""),
				module("maven-dependencies-collision", "ai-sdlc-maven-dependencies", "example/org.project", base, claim, `{}`, ""),
				module("maven-dependencies-other-revision", "ai-sdlc-maven-dependencies", repo, other, claim, `{}`, ""),
				module("maven-dependencies-deleting", "ai-sdlc-maven-dependencies", repo, base, claim, `{}`, `,"deletionTimestamp":"2026-12-19T15:46:00Z"`))
		case "tekton.dev/pipeline=ai-sdlc-maven-dependency-cache":
			return 200, runList("", head("deps-cache-own", repo, base, runStatus("True", "2026-12-19T15:50:00Z")),
				head("deps-cache-other-revision", repo, other, `{}`), head("deps-cache-other-repo", "example-org/other", base, `{}`))
		}
		t.Error("unexpected selector", selector)
		return 500, `{}`
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	runs, err := cluster.FillRuns(ctx, repo, base)
	if err != nil {
		t.Fatal(err)
	}
	at := func(s string) time.Time { v, _ := time.Parse(time.RFC3339, s); return v }
	want := []FillRun{
		{Name: "maven-dependencies-running", Pipeline: "ai-sdlc-maven-dependencies", Target: "rest-heroes", Chain: "0123456789abcdef", State: FillPending, Created: at("2026-12-19T15:45:00Z")},
		{Name: "maven-dependencies-browser-done", Pipeline: "ai-sdlc-maven-dependencies-browser", Target: "rest-heroes", State: FillSucceeded, Created: at("2026-12-19T15:45:00Z"), Completed: at("2026-12-19T15:53:00Z")},
		{Name: "maven-dependencies-failed", Pipeline: "ai-sdlc-maven-dependencies", Target: "rest-heroes", State: FillFailed, Created: at("2026-12-19T15:45:00Z"), Completed: at("2026-12-19T15:52:00Z")},
		{Name: "deps-cache-own", Head: true, State: FillSucceeded, Created: at("2026-12-19T15:44:00Z"), Completed: at("2026-12-19T15:50:00Z")},
	}
	if len(runs) != len(want) {
		t.Fatalf("%+v", runs)
	}
	for i := range want {
		if !runs[i].Created.Equal(want[i].Created) || !runs[i].Completed.Equal(want[i].Completed) {
			t.Fatalf("run %d: %+v", i, runs[i])
		}
		runs[i].Created, runs[i].Completed, want[i].Created, want[i].Completed = time.Time{}, time.Time{}, time.Time{}, time.Time{}
		if runs[i] != want[i] {
			t.Fatalf("run %d: %+v, want %+v", i, runs[i], want[i])
		}
	}
	if _, err := cluster.FillRuns(ctx, "not a repository", base); !errors.Is(err, ErrOutcome) {
		t.Fatal("invalid repository", err)
	}
}

// A list failure, or a list longer than the page bound, is returned: the
// readiness worker treats the observation as best effort.
func TestFillRunsReportsListFailures(t *testing.T) {
	const repo = "example-org/project"
	base := strings.Repeat("a", 40)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	failing := fillServer(t, func(selector, page string) (int, string) {
		if strings.HasPrefix(selector, "tekton.dev/pipeline=") {
			return 403, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`
		}
		return 200, runList("")
	})
	if _, err := failing.FillRuns(ctx, repo, base); err == nil {
		t.Fatal("a forbidden list was not reported")
	}
	pages := 0
	endless := fillServer(t, func(selector, page string) (int, string) {
		pages++
		return 200, runList("next")
	})
	if _, err := endless.FillRuns(ctx, repo, base); !errors.Is(err, ErrOutcome) || pages != maxFillListPages {
		t.Fatal("endless list", err, pages)
	}
}
