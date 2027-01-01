package mergegate

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
)

type threadsServer struct {
	pull       map[string]any
	bodies     map[string]any
	bodyReads  int
	mutateBody func(nodes []any) []any
}

func threadsAPI(t *testing.T, mutate func(pull map[string]any, bodies map[string]any)) (*Client, *threadsServer) {
	t.Helper()
	expected := fixtureExpected()
	comment := func(id int, login string) map[string]any {
		return map[string]any{"totalCount": 1, "nodes": []map[string]any{{"id": "PRRC_" + strconv.Itoa(id), "databaseId": id, "author": map[string]string{"login": login}}}}
	}
	state := &threadsServer{
		pull: map[string]any{"number": 42, "headRefOid": expected.HeadSHA, "reviewThreads": map[string]any{"totalCount": 2, "pageInfo": map[string]bool{"hasNextPage": false}, "nodes": []map[string]any{
			{"id": "PRRT_open", "isResolved": false, "isOutdated": false, "path": "src/A.java", "line": 66, "comments": comment(11, "coderabbitai")},
			{"id": "PRRT_done", "isResolved": true, "isOutdated": false, "path": "src/B.java", "line": nil, "comments": comment(12, "someone")},
		}}},
		bodies: map[string]any{"PRRC_11": "<!-- x --> vacuous assertion", "PRRC_12": "fixed"},
	}
	if mutate != nil {
		mutate(state.pull, state.bodies)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Query     string
			Variables struct{ IDs []string }
		}
		if r.Method != "POST" || r.URL.Path != "/graphql" || json.NewDecoder(r.Body).Decode(&q) != nil {
			t.Error("unexpected request", r.Method, r.URL.Path)
		}
		switch q.Query {
		case threadContentQuery:
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": map[string]any{"nameWithOwner": repository, "pullRequest": state.pull}}})
		case commentBodyQuery:
			state.bodyReads++
			if len(q.Variables.IDs) == 0 || len(q.Variables.IDs) > bodyBatch {
				t.Error("unbounded body read", len(q.Variables.IDs))
			}
			nodes := []any{}
			for _, id := range q.Variables.IDs {
				nodes = append(nodes, map[string]any{"id": id, "body": state.bodies[id]})
			}
			if state.mutateBody != nil {
				nodes = state.mutateBody(nodes)
			}
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"nodes": nodes}})
		default:
			t.Error("unexpected query", q.Query)
		}
	}))
	t.Cleanup(server.Close)
	c, e := New(fixtureCredential())
	if e != nil {
		t.Fatal(e)
	}
	c.base = server.URL
	c.http.Transport.(*http.Transport).TLSClientConfig.RootCAs = server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	return c, state
}

func threadNodes(p map[string]any) []map[string]any {
	return p["reviewThreads"].(map[string]any)["nodes"].([]map[string]any)
}

// Only unresolved threads are returned, with their raw (still untrusted) first
// comment; the head must be the expected one and every shape is checked.
func TestUnresolvedThreadsReadsBoundedThreadContent(t *testing.T) {
	c, _ := threadsAPI(t, nil)
	got, e := c.UnresolvedThreads(context.Background(), fixtureExpected())
	if e != nil || len(got) != 1 {
		t.Fatal(got, e)
	}
	want := externalreview.Thread{ID: "PRRT_open", CommentID: 11, Author: "coderabbitai", Path: "src/A.java", Line: 66, Body: "<!-- x --> vacuous assertion", Comments: 1, Authors: []string{"coderabbitai"},
		CommentIDs: []string{"PRRC_11"}, Edited: []bool{false}}
	if !reflect.DeepEqual(got[0], want) {
		t.Fatal("thread", got[0])
	}
	for name, mutate := range map[string]func(map[string]any, map[string]any){
		"moved head": func(p, _ map[string]any) { p["headRefOid"] = strings.Repeat("e", 40) },
		"next page": func(p, _ map[string]any) {
			p["reviewThreads"].(map[string]any)["pageInfo"] = map[string]bool{"hasNextPage": true}
		},
		"count mismatch": func(p, _ map[string]any) { p["reviewThreads"].(map[string]any)["totalCount"] = 3 },
		"no comment": func(p, _ map[string]any) {
			threadNodes(p)[0]["comments"] = map[string]any{"totalCount": 0, "nodes": []any{}}
		},
		"no comment id": func(p, _ map[string]any) {
			threadNodes(p)[0]["comments"].(map[string]any)["nodes"].([]map[string]any)[0]["id"] = ""
		},
		"null body":        func(_, b map[string]any) { b["PRRC_11"] = nil },
		"duplicate thread": func(p, _ map[string]any) { threadNodes(p)[1]["id"] = threadNodes(p)[0]["id"] },
	} {
		c, _ := threadsAPI(t, mutate)
		if _, e := c.UnresolvedThreads(context.Background(), fixtureExpected()); e != ErrGate {
			t.Errorf("%s accepted: %v", name, e)
		}
	}
	for name, mutateBody := range map[string]func([]any) []any{
		"other comment": func(n []any) []any { n[0].(map[string]any)["id"] = "PRRC_99"; return n },
		"missing node":  func([]any) []any { return []any{} },
		"null node":     func([]any) []any { return []any{nil} },
	} {
		c, s := threadsAPI(t, nil)
		s.mutateBody = mutateBody
		if _, e := c.UnresolvedThreads(context.Background(), fixtureExpected()); e != ErrGate {
			t.Errorf("%s accepted: %v", name, e)
		}
	}
}

// Every comment's author is read (bounded), with the comment count: a
// maintainer's reply in a listed reviewer's thread is visible to Triage, and
// an account the forge no longer names reads as "".
func TestUnresolvedThreadsReadsEveryCommentAuthor(t *testing.T) {
	c, _ := threadsAPI(t, func(p, _ map[string]any) {
		threadNodes(p)[0]["comments"] = map[string]any{"totalCount": 3, "nodes": []map[string]any{
			{"id": "PRRC_11", "databaseId": 11, "author": map[string]string{"login": "coderabbitai"}},
			{"id": "PRRC_21", "databaseId": 21, "author": map[string]string{"login": "maintainer"}, "lastEditedAt": "2026-11-28T10:00:00Z"},
			{"id": "PRRC_22", "databaseId": 22, "author": nil, "lastEditedAt": nil},
		}}
	})
	got, e := c.UnresolvedThreads(context.Background(), fixtureExpected())
	if e != nil || len(got) != 1 || got[0].Comments != 3 || !reflect.DeepEqual(got[0].Authors, []string{"coderabbitai", "maintainer", ""}) || got[0].Author != "coderabbitai" ||
		!reflect.DeepEqual(got[0].CommentIDs, []string{"PRRC_11", "PRRC_21", "PRRC_22"}) || !reflect.DeepEqual(got[0].Edited, []bool{false, true, false}) {
		t.Fatal("authors", got, e)
	}
	// More comments than the bound: the first MaxThreadComments are read and
	// the count says more exist; a page that does not match the count fails.
	nodes := []map[string]any{}
	for i := 0; i < externalreview.MaxThreadComments; i++ {
		nodes = append(nodes, map[string]any{"id": "PRRC_" + strconv.Itoa(100+i), "databaseId": 100 + i, "author": map[string]string{"login": "coderabbitai"}})
	}
	nodes[0]["id"], nodes[0]["databaseId"] = "PRRC_11", 11
	c, _ = threadsAPI(t, func(p, _ map[string]any) {
		threadNodes(p)[0]["comments"] = map[string]any{"totalCount": 50, "nodes": nodes}
	})
	if got, e = c.UnresolvedThreads(context.Background(), fixtureExpected()); e != nil || got[0].Comments != 50 || len(got[0].Authors) != externalreview.MaxThreadComments {
		t.Fatal("bounded authors", e)
	}
	c, _ = threadsAPI(t, func(p, _ map[string]any) {
		threadNodes(p)[0]["comments"].(map[string]any)["totalCount"] = 2
	})
	if _, e = c.UnresolvedThreads(context.Background(), fixtureExpected()); e != ErrGate {
		t.Fatal("comment page shorter than the count accepted", e)
	}
}

// manyThreads gives the pull request n unresolved threads with the given
// first comment body each.
func manyThreads(n int, body string) func(map[string]any, map[string]any) {
	return func(p, b map[string]any) {
		nodes := []map[string]any{}
		for i := 1; i <= n; i++ {
			id := "PRRC_" + strconv.Itoa(i)
			nodes = append(nodes, map[string]any{"id": "PRRT_" + strconv.Itoa(i), "isResolved": false, "isOutdated": false, "path": "src/A.java", "line": i,
				"comments": map[string]any{"totalCount": 1, "nodes": []map[string]any{{"id": id, "databaseId": i, "author": map[string]string{"login": "coderabbitai"}}}}})
			b[id] = body
		}
		p["reviewThreads"] = map[string]any{"totalCount": n, "pageInfo": map[string]bool{"hasNextPage": false}, "nodes": nodes}
	}
}

// An oversized comment is one unreadable thread, not a failed read: a body
// over MaxRawCommentBytes, or one that alone exceeds the response bound, is
// returned Oversized and empty, and the other threads are still read.
func TestUnresolvedThreadsMarksOversizedCommentsUnreadable(t *testing.T) {
	c, _ := threadsAPI(t, func(p, b map[string]any) {
		b["PRRC_11"] = strings.Repeat("x", externalreview.MaxRawCommentBytes+1)
		threadNodes(p)[1]["isResolved"] = false
		b["PRRC_12"] = "fine"
	})
	got, e := c.UnresolvedThreads(context.Background(), fixtureExpected())
	if e != nil || len(got) != 2 || !got[0].Oversized || got[0].Body != "" || got[1].Oversized || got[1].Body != "fine" {
		t.Fatal("oversized comment", len(got), e)
	}
	c, _ = threadsAPI(t, func(p, b map[string]any) {
		b["PRRC_11"] = strings.Repeat("y", maxResponseBytes+1)
		threadNodes(p)[1]["isResolved"] = false
	})
	got, e = c.UnresolvedThreads(context.Background(), fixtureExpected())
	if e != nil || len(got) != 2 || !got[0].Oversized || got[1].Oversized || got[1].Body != "fixed" {
		t.Fatal("comment over the response bound", len(got), e)
	}
}

// Many comments together over the response bound are read in split batches,
// each response within the bound: ten bodies at the raw limit that JSON
// escapes to six bytes per byte (about 3.8 MiB in all) are all read intact.
func TestUnresolvedThreadsSplitsLargeBatches(t *testing.T) {
	body := strings.Repeat("\x01", externalreview.MaxRawCommentBytes)
	c, s := threadsAPI(t, manyThreads(25, body))
	got, e := c.UnresolvedThreads(context.Background(), fixtureExpected())
	if e != nil || len(got) != 25 {
		t.Fatal("large batch", len(got), e)
	}
	for _, th := range got {
		if th.Oversized || th.Body != body {
			t.Fatal("thread", th.ID, th.Oversized, len(th.Body))
		}
	}
	// 25 threads: batches 10, 10, 5; each 10 splits into 5 and 5.
	if s.bodyReads != 7 {
		t.Fatal("body reads", s.bodyReads)
	}
}

// Current is the fence's head re-check: the pull request must still be open
// at the expected head, base and branch.
func TestCurrentRechecksTheHead(t *testing.T) {
	c, _ := fixtureAPI(t, "ready")
	if e := c.Current(context.Background(), fixtureExpected()); e != nil {
		t.Fatal("current pull request refused", e)
	}
	for _, mode := range []string{"changed-head", "closed", "merged-outside"} {
		c, _ := fixtureAPI(t, mode)
		if e := c.Current(context.Background(), fixtureExpected()); e != ErrGate {
			t.Error(mode, "accepted", e)
		}
	}
	moved := fixtureExpected()
	moved.HeadSHA = strings.Repeat("e", 40)
	if e := c.Current(context.Background(), moved); e != ErrGate {
		t.Fatal("moved head accepted", e)
	}
}

// participantsAPI serves threadParticipantsQuery with node (nil: a null node).
func participantsAPI(t *testing.T, node func() map[string]any) *Client {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Query     string
			Variables struct{ ID string }
		}
		if r.Method != "POST" || r.URL.Path != "/graphql" || json.NewDecoder(r.Body).Decode(&q) != nil || q.Query != threadParticipantsQuery || q.Variables.ID != "PRRT_open" {
			t.Error("unexpected request", r.Method, r.URL.Path, q.Query)
		}
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"node": node()}})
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

// The per-write re-read returns one thread's resolution and every comment
// author, and refuses an answer for another thread, pull request, head or
// repository, or with unreadable participants.
func TestThreadParticipantsRereadsOneThread(t *testing.T) {
	expected := fixtureExpected()
	base := func() map[string]any {
		return map[string]any{"id": "PRRT_open", "isResolved": false,
			"pullRequest": map[string]any{"number": 42, "headRefOid": expected.HeadSHA, "repository": map[string]any{"nameWithOwner": repository}},
			"comments": map[string]any{"totalCount": 3, "nodes": []any{map[string]any{"id": "PRRC_1", "author": map[string]any{"login": "coderabbitai"}},
				map[string]any{"id": "PRRC_2", "author": map[string]any{"login": "maintainer"}, "lastEditedAt": "2026-11-28T10:00:00Z"}, map[string]any{"id": "PRRC_3", "author": nil}}}}
	}
	th, resolved, e := participantsAPI(t, base).ThreadParticipants(context.Background(), expected, "PRRT_open")
	if e != nil || resolved || th.ID != "PRRT_open" || th.Author != "coderabbitai" || th.Comments != 3 || !reflect.DeepEqual(th.Authors, []string{"coderabbitai", "maintainer", ""}) ||
		!reflect.DeepEqual(th.CommentIDs, []string{"PRRC_1", "PRRC_2", "PRRC_3"}) || !reflect.DeepEqual(th.Edited, []bool{false, true, false}) {
		t.Fatal("participants", th, resolved, e)
	}
	if _, resolved, e = participantsAPI(t, func() map[string]any { n := base(); n["isResolved"] = true; return n }).ThreadParticipants(context.Background(), expected, "PRRT_open"); e != nil || !resolved {
		t.Fatal("resolved thread", resolved, e)
	}
	for name, change := range map[string]func(map[string]any){
		"other thread": func(n map[string]any) { n["id"] = "PRRT_other" },
		"other pull":   func(n map[string]any) { n["pullRequest"].(map[string]any)["number"] = 43 },
		"other head":   func(n map[string]any) { n["pullRequest"].(map[string]any)["headRefOid"] = strings.Repeat("9", 40) },
		"other repo": func(n map[string]any) {
			n["pullRequest"].(map[string]any)["repository"] = map[string]any{"nameWithOwner": "someone/else"}
		},
		"count mismatch": func(n map[string]any) { n["comments"].(map[string]any)["totalCount"] = 4 },
		"no comments":    func(n map[string]any) { n["comments"] = map[string]any{"totalCount": 0, "nodes": []any{}} },
		"no resolution":  func(n map[string]any) { delete(n, "isResolved") },
	} {
		if _, _, e := participantsAPI(t, func() map[string]any { n := base(); change(n); return n }).ThreadParticipants(context.Background(), expected, "PRRT_open"); e == nil {
			t.Error("accepted", name)
		}
	}
	if _, _, e := participantsAPI(t, func() map[string]any { return nil }).ThreadParticipants(context.Background(), expected, "PRRT_open"); e == nil {
		t.Error("accepted a null node")
	}
}
