package mergegate

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
)

func threadsAPI(t *testing.T, mutate func(pull map[string]any)) *Client {
	t.Helper()
	expected := fixtureExpected()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Query string
		}
		if r.Method != "POST" || r.URL.Path != "/graphql" || json.NewDecoder(r.Body).Decode(&q) != nil || q.Query != threadContentQuery {
			t.Error("unexpected request", r.Method, r.URL.Path)
		}
		comment := func(id int, login, body string) map[string]any {
			return map[string]any{"totalCount": 1, "nodes": []map[string]any{{"databaseId": id, "author": map[string]string{"login": login}, "body": body}}}
		}
		pull := map[string]any{"number": 42, "headRefOid": expected.HeadSHA, "reviewThreads": map[string]any{"totalCount": 2, "pageInfo": map[string]bool{"hasNextPage": false}, "nodes": []map[string]any{
			{"id": "PRRT_open", "isResolved": false, "isOutdated": false, "path": "src/A.java", "line": 66, "comments": comment(11, "coderabbitai", "<!-- x --> vacuous assertion")},
			{"id": "PRRT_done", "isResolved": true, "isOutdated": false, "path": "src/B.java", "line": nil, "comments": comment(12, "someone", "fixed")},
		}}}
		if mutate != nil {
			mutate(pull)
		}
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": map[string]any{"nameWithOwner": repository, "pullRequest": pull}}})
	}))
	t.Cleanup(server.Close)
	c, e := New(fixtureCredential())
	if e != nil {
		t.Fatal(e)
	}
	c.base = server.URL
	c.http.Transport.(*http.Transport).TLSClientConfig.RootCAs = server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	return c
}

// Only unresolved threads are returned, with their raw (still untrusted) first
// comment; the head must be the expected one and every shape is checked.
func TestUnresolvedThreadsReadsBoundedThreadContent(t *testing.T) {
	got, e := threadsAPI(t, nil).UnresolvedThreads(context.Background(), fixtureExpected())
	if e != nil || len(got) != 1 {
		t.Fatal(got, e)
	}
	want := externalreview.Thread{ID: "PRRT_open", CommentID: 11, Author: "coderabbitai", Path: "src/A.java", Line: 66, Body: "<!-- x --> vacuous assertion"}
	if got[0] != want {
		t.Fatal("thread", got[0])
	}
	for name, mutate := range map[string]func(map[string]any){
		"moved head": func(p map[string]any) { p["headRefOid"] = strings.Repeat("e", 40) },
		"next page": func(p map[string]any) {
			p["reviewThreads"].(map[string]any)["pageInfo"] = map[string]bool{"hasNextPage": true}
		},
		"count mismatch": func(p map[string]any) { p["reviewThreads"].(map[string]any)["totalCount"] = 3 },
		"no comment": func(p map[string]any) {
			p["reviewThreads"].(map[string]any)["nodes"].([]map[string]any)[0]["comments"] = map[string]any{"totalCount": 0, "nodes": []any{}}
		},
		"oversized body": func(p map[string]any) {
			n := p["reviewThreads"].(map[string]any)["nodes"].([]map[string]any)[0]
			n["comments"] = map[string]any{"totalCount": 1, "nodes": []map[string]any{{"databaseId": 11, "author": map[string]string{"login": "coderabbitai"}, "body": strings.Repeat("x", externalreview.MaxRawCommentBytes+1)}}}
		},
		"duplicate thread": func(p map[string]any) {
			nodes := p["reviewThreads"].(map[string]any)["nodes"].([]map[string]any)
			nodes[1]["id"] = nodes[0]["id"]
		},
	} {
		if _, e := threadsAPI(t, mutate).UnresolvedThreads(context.Background(), fixtureExpected()); e != ErrGate {
			t.Errorf("%s accepted: %v", name, e)
		}
	}
}
