package mergegate

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/cifailure"
)

// failedChecksAPI serves the reads FailedChecks makes: the pull request, the
// native policy, the head's check runs, one failed run and its annotations.
// It fails the test on any other path, including a job log.
func failedChecksAPI(t *testing.T, mode string) (*Client, *[]string) {
	t.Helper()
	policy := PilotPolicy()
	expected := fixtureExpected()
	paths := &[]string{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*paths = append(*paths, r.URL.Path)
		if r.Method != "GET" {
			t.Error("unexpected write", r.Method, r.URL.Path)
		}
		var out any
		failed := policy.Required[0]
		switch r.URL.Path {
		case repoPath("/pulls/42"):
			head := expected.HeadSHA
			if mode == "moved" && len(*paths) > 1 {
				head = strings.Repeat("e", 40)
			}
			out = map[string]any{"number": 42, "state": "open", "draft": false, "merged": false, "mergeable": true, "mergeable_state": "blocked", "head": map[string]any{"ref": expected.Branch, "sha": head, "repo": map[string]any{"full_name": repository}}, "base": map[string]any{"ref": "main", "sha": expected.BaseSHA, "repo": map[string]any{"full_name": repository, "default_branch": "main"}}}
		case repoPath("/rulesets/" + strconv.Itoa(policy.RulesetID)):
			out = map[string]any{"id": policy.RulesetID, "target": "branch", "enforcement": "active", "source": repository, "source_type": "Repository", "bypass_actors": []any{}, "conditions": map[string]any{"ref_name": map[string]any{"include": []string{"~DEFAULT_BRANCH"}, "exclude": []string{}}}, "rules": fixtureRules()}
		case repoPath("/rules/branches/main"):
			rules := fixtureRules()
			for _, rule := range rules {
				rule["ruleset_id"], rule["ruleset_source"], rule["ruleset_source_type"] = policy.RulesetID, repository, "Repository"
			}
			out = rules
		case repoPath("/commits/" + expected.HeadSHA + "/check-runs"):
			runs := []map[string]any{}
			for i, check := range policy.Required {
				runs = append(runs, map[string]any{"id": i + 1, "name": check.Context, "head_sha": expected.HeadSHA, "app": map[string]any{"id": check.AppID}, "status": "completed", "conclusion": "success", "completed_at": "2026-12-03T10:00:00Z"})
			}
			if mode != "passing" {
				runs[0]["conclusion"] = "failure"
			}
			if mode == "pending-rerun" {
				runs = append(runs, map[string]any{"id": 40, "name": failed.Context, "head_sha": expected.HeadSHA, "app": map[string]any{"id": failed.AppID}, "status": "queued", "conclusion": nil, "completed_at": nil})
			}
			out = map[string]any{"total_count": len(runs), "check_runs": runs}
		case repoPath("/check-runs/1"):
			count := 1
			if mode == "many-annotations" {
				count = 60
			}
			summary := any(nil)
			if mode == "summary" {
				summary = "1 test failed"
			}
			out = map[string]any{"id": 1, "name": failed.Context, "head_sha": expected.HeadSHA, "app": map[string]any{"id": failed.AppID}, "status": "completed", "conclusion": "failure",
				"output": map[string]any{"title": nil, "summary": summary, "text": nil, "annotations_count": count}}
		case repoPath("/check-runs/1/annotations"):
			if r.URL.Query().Get("per_page") != "50" {
				t.Error("unbounded annotations read")
			}
			if mode == "many-annotations" {
				t.Error("annotations read beyond one page")
			}
			out = []map[string]any{{"path": ".github", "start_line": 2245, "end_line": 2245, "annotation_level": "failure", "title": "", "message": "Process completed with exit code 1.", "raw_details": ""}}
		default:
			t.Error("unexpected read", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(server.Close)
	c, e := New(fixtureCredential())
	if e != nil {
		t.Fatal(e)
	}
	c.base = server.URL
	c.http.Transport.(*http.Transport).TLSClientConfig.RootCAs = server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	return c, paths
}

// The failed required check's structured output and annotations are read,
// and nothing else: no job log, no write.
func TestFailedChecksReadsStructuredEvidenceOnly(t *testing.T) {
	c, paths := failedChecksAPI(t, "")
	got, e := c.FailedChecks(context.Background(), fixtureExpected(), PilotPolicy())
	if e != nil || len(got) != 1 {
		t.Fatal(got, e)
	}
	want := cifailure.RawCheck{Name: PilotPolicy().Required[0].Context, Conclusion: "failure", Total: 1, Annotations: []cifailure.RawAnnotation{{Path: ".github", StartLine: 2245, Level: "failure", Message: "Process completed with exit code 1."}}}
	if g, _ := json.Marshal(got[0]); string(g) != mustJSON(want) {
		t.Fatalf("read %s", g)
	}
	for _, p := range *paths {
		if strings.Contains(p, "/logs") || strings.Contains(p, "/actions/") {
			t.Fatal("log read", p)
		}
	}
	c, _ = failedChecksAPI(t, "summary")
	if got, e = c.FailedChecks(context.Background(), fixtureExpected(), PilotPolicy()); e != nil || got[0].Summary != "1 test failed" {
		t.Fatal("summary", got, e)
	}
	// More annotations than one page: none read, the count kept so the
	// evidence reports the drop.
	c, _ = failedChecksAPI(t, "many-annotations")
	if got, e = c.FailedChecks(context.Background(), fixtureExpected(), PilotPolicy()); e != nil || got[0].Total != 60 || len(got[0].Annotations) != 0 {
		t.Fatal("many annotations", got, e)
	}
}

// Nothing is reported for a passing check or a pending re-run, nor for a
// pull request whose head moved during the read.
func TestFailedChecksRefuses(t *testing.T) {
	for _, mode := range []string{"passing", "pending-rerun", "moved"} {
		c, _ := failedChecksAPI(t, mode)
		if got, e := c.FailedChecks(context.Background(), fixtureExpected(), PilotPolicy()); e != ErrGate || got != nil {
			t.Error(mode, got, e)
		}
	}
	c, _ := failedChecksAPI(t, "")
	other := fixtureExpected()
	other.Repository = "someone/else"
	if _, e := c.FailedChecks(context.Background(), other, PilotPolicy()); e != ErrGate {
		t.Fatal("other repository read")
	}
}

func mustJSON(v any) string { raw, _ := json.Marshal(v); return string(raw) }
