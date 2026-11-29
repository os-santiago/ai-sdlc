package externalreview

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/forge"
)

const repo = "os-santiago/homedir"

var (
	branch = "ai-sdlc/issue-3-" + strings.Repeat("a", 32)
	parent = strings.Repeat("b", 40)
	commit = strings.Repeat("c", 40)
)

type call struct{ Method, Path, Body string }

// fakeForge records every request. head is the branch's current commit; it
// applies an updateRefs only when beforeOid is the current head and force is
// false, like the server. moveBeforeUpdate, when set, moves the branch after
// the read and before the update (another actor in the window).
type fakeForge struct {
	mu               sync.Mutex
	calls            []call
	head             string
	resolved         bool
	moveBeforeUpdate string
}

func (f *fakeForge) writer(t *testing.T) *Writer {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, call{r.Method, r.URL.Path, string(raw)})
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/"+repo+"/git/ref/heads/"+branch:
			json.NewEncoder(w).Encode(map[string]any{"ref": "refs/heads/" + branch, "object": map[string]string{"sha": f.head, "type": "commit"}})
		case r.Method == "POST" && r.URL.Path == "/graphql":
			var q struct {
				Query     string
				Variables map[string]any
			}
			json.Unmarshal(raw, &q)
			switch q.Query {
			case repositoryQuery:
				json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": map[string]string{"id": "R_fixture", "nameWithOwner": repo}}})
			case updateRefsMutation:
				if f.moveBeforeUpdate != "" {
					f.head, f.moveBeforeUpdate = f.moveBeforeUpdate, ""
				}
				v := q.Variables
				if v["repository"] != "R_fixture" || v["name"] != "refs/heads/"+branch || !strings.Contains(q.Query, "force:false") {
					t.Error("unexpected ref update", string(raw))
				}
				if v["before"] != f.head {
					json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]string{{"message": "ref moved"}}, "data": map[string]any{"updateRefs": nil}})
					return
				}
				f.head = v["after"].(string)
				json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"updateRefs": map[string]any{"clientMutationId": nil}}})
			case replyMutation:
				json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"addPullRequestReviewThreadReply": map[string]any{"comment": map[string]string{"id": "PRRC_x"}}}})
			case resolveMutation:
				json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"resolveReviewThread": map[string]any{"thread": map[string]any{"id": q.Variables["thread"], "isResolved": f.resolved}}}})
			default:
				t.Error("unexpected query", q.Query)
			}
		default:
			t.Error("unexpected request", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	w, e := NewWriter(forge.Credential{Version: 1, Mode: "gh-cli", Host: "github.com", Repository: repo, ActorID: 42, ActorLogin: "fixture", Token: strings.Repeat("x", 40)})
	if e != nil {
		t.Fatal(e)
	}
	w.base = server.URL
	w.http.Transport.(*http.Transport).TLSClientConfig.RootCAs = server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	return w
}

func (f *fakeForge) methods() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []string{}
	for _, c := range f.calls {
		out = append(out, c.Method)
	}
	return strings.Join(out, ",")
}

var allow WriteFence = func(context.Context) error { return nil }

// The branch only ever moves from the expected parent, checked by the server
// in the same write; a moved branch (even back to an ancestor in the window
// between the read and the write), a refused update or a failed fence writes
// nothing.
func TestFastForwardIsConditionedOnTheParent(t *testing.T) {
	ctx := context.Background()
	f := &fakeForge{head: parent}
	if e := f.writer(t).FastForward(ctx, allow, branch, parent, commit); e != nil || f.head != commit || f.methods() != "GET,POST,POST,GET" {
		t.Fatal("fast-forward", e, f.methods())
	}
	moved := &fakeForge{head: strings.Repeat("e", 40)}
	if e := moved.writer(t).FastForward(ctx, allow, branch, parent, commit); e != ErrMoved || moved.methods() != "GET" {
		t.Fatal("moved branch", e, moved.methods())
	}
	ancestor := strings.Repeat("a", 40)
	race := &fakeForge{head: parent, moveBeforeUpdate: ancestor}
	if e := race.writer(t).FastForward(ctx, allow, branch, parent, commit); e != ErrMoved || race.head != ancestor {
		t.Fatal("a branch moved back in the window was overwritten", e, race.head)
	}
	fenced := &fakeForge{head: parent}
	deny := WriteFence(func(context.Context) error { return errors.New("authority lost") })
	if e := fenced.writer(t).FastForward(ctx, deny, branch, parent, commit); e != ErrForge || fenced.head != parent || strings.Contains(fenced.calls[len(fenced.calls)-1].Body, "updateRefs") {
		t.Fatal("fence", e, fenced.methods())
	}
	refused := &fakeForge{head: parent}
	w := refused.writer(t)
	for _, c := range [][3]string{{"main", parent, commit}, {"refs/heads/" + branch, parent, commit}, {branch, parent, parent}, {branch, "HEAD", commit}} {
		if e := w.FastForward(ctx, allow, c[0], c[1], c[2]); e != ErrForge {
			t.Error("unsafe update accepted", c)
		}
	}
	if e := w.FastForward(ctx, nil, branch, parent, commit); e != ErrForge || refused.methods() != "" {
		t.Fatal("nil fence or invalid input reached the forge", refused.methods())
	}
	if !strings.Contains(updateRefsMutation, "beforeOid:$before") || !strings.Contains(updateRefsMutation, "force:false") {
		t.Fatal("ref update lost its server-side condition")
	}
}

// Replies are only the fixed templates, through the fixed mutation; resolving
// is checked against the forge's answer.
func TestReplyAndResolveAreBounded(t *testing.T) {
	ctx := context.Background()
	f := &fakeForge{resolved: true}
	w := f.writer(t)
	body, _ := AddressedReply(commit)
	if id, e := w.Reply(ctx, allow, "PRRT_x", body); e != nil || id != "PRRC_x" {
		t.Fatal("reply", id, e)
	}
	if e := w.Resolve(ctx, allow, "PRRT_x"); e != nil {
		t.Fatal("resolve", e)
	}
	for _, bad := range []string{"anything the model wrote", "ai-sdlc: not applied automatically: ok."} {
		if _, e := w.Reply(ctx, allow, "PRRT_x", bad); e != ErrForge {
			t.Error("free reply accepted", bad)
		}
	}
	if _, e := w.Reply(ctx, allow, "PRRT_x\"){x}", body); e != ErrForge {
		t.Fatal("malformed thread accepted")
	}
	if got := f.methods(); got != "POST,POST" {
		t.Fatal("refused replies reached the forge", got)
	}
	if !strings.Contains(f.calls[0].Body, `"thread":"PRRT_x"`) {
		t.Fatal("thread not passed as a variable", f.calls[0].Body)
	}
	unresolved := &fakeForge{resolved: false}
	if e := unresolved.writer(t).Resolve(ctx, allow, "PRRT_x"); e != ErrForge {
		t.Fatal("unresolved answer accepted", e)
	}
	if e := w.Resolve(ctx, nil, "PRRT_x"); e != ErrForge {
		t.Fatal("nil fence accepted")
	}
	if strings.Contains(replyMutation+resolveMutation, "delete") || strings.Contains(replyMutation+resolveMutation, "update") {
		t.Fatal("mutation scope widened")
	}
}

// Only a well-formed comment node ID is journaled for a sent reply.
func TestValidCommentID(t *testing.T) {
	for id, want := range map[string]bool{"PRRC_kwDOAbc123": true, "MDI0OlB1bGxSZXF1ZXN0UmV2aWV3Q29tbWVudDE=": true, "": false, "PRRC x": false, strings.Repeat("a", 201): false, "PRRC_\"}": false} {
		if ValidCommentID(id) != want {
			t.Error(id, want)
		}
	}
}
