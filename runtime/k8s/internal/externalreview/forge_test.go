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

// fakeForge records every request. head is the branch's current commit;
// patch is the status the ref update answers.
type fakeForge struct {
	mu       sync.Mutex
	calls    []call
	head     string
	patch    int
	resolved bool
}

func (f *fakeForge) writer(t *testing.T) *Writer {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, call{r.Method, r.URL.Path, string(raw)})
		refJSON := func(sha string) {
			json.NewEncoder(w).Encode(map[string]any{"ref": "refs/heads/" + branch, "object": map[string]string{"sha": sha, "type": "commit"}})
		}
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/"+repo+"/git/ref/heads/"+branch:
			refJSON(f.head)
		case r.Method == "PATCH" && r.URL.Path == "/repos/"+repo+"/git/refs/heads/"+branch:
			var body struct {
				SHA   string
				Force *bool
			}
			if json.Unmarshal(raw, &body) != nil || body.Force == nil || *body.Force {
				t.Error("ref update without force=false", string(raw))
			}
			if f.patch != 200 {
				w.WriteHeader(f.patch)
				w.Write([]byte(`{"message":"Update is not a fast forward"}`))
				return
			}
			f.head = body.SHA
			refJSON(body.SHA)
		case r.Method == "POST" && r.URL.Path == "/graphql":
			var q struct {
				Query     string
				Variables map[string]string
			}
			json.Unmarshal(raw, &q)
			switch q.Query {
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

// The branch only ever moves forward from the expected parent; a moved
// branch, a refused fast-forward or a failed fence writes nothing.
func TestFastForwardNeverForces(t *testing.T) {
	ctx := context.Background()
	f := &fakeForge{head: parent, patch: 200}
	if e := f.writer(t).FastForward(ctx, allow, branch, parent, commit); e != nil || f.head != commit || f.methods() != "GET,PATCH,GET" {
		t.Fatal("fast-forward", e, f.methods())
	}
	moved := &fakeForge{head: strings.Repeat("e", 40), patch: 200}
	if e := moved.writer(t).FastForward(ctx, allow, branch, parent, commit); e != ErrMoved || moved.methods() != "GET" {
		t.Fatal("moved branch", e, moved.methods())
	}
	race := &fakeForge{head: parent, patch: 422}
	if e := race.writer(t).FastForward(ctx, allow, branch, parent, commit); e != ErrMoved || race.head != parent {
		t.Fatal("non-fast-forward", e)
	}
	fenced := &fakeForge{head: parent, patch: 200}
	deny := WriteFence(func(context.Context) error { return errors.New("authority lost") })
	if e := fenced.writer(t).FastForward(ctx, deny, branch, parent, commit); e != ErrForge || fenced.methods() != "GET" {
		t.Fatal("fence", e, fenced.methods())
	}
	refused := &fakeForge{head: parent, patch: 200}
	w := refused.writer(t)
	for _, c := range [][3]string{{"main", parent, commit}, {"refs/heads/" + branch, parent, commit}, {branch, parent, parent}, {branch, "HEAD", commit}} {
		if e := w.FastForward(ctx, allow, c[0], c[1], c[2]); e != ErrForge {
			t.Error("unsafe update accepted", c)
		}
	}
	if e := w.FastForward(ctx, nil, branch, parent, commit); e != ErrForge || refused.methods() != "" {
		t.Fatal("nil fence or invalid input reached the forge", refused.methods())
	}
}

// Replies are only the fixed templates, through the fixed mutation; resolving
// is checked against the forge's answer.
func TestReplyAndResolveAreBounded(t *testing.T) {
	ctx := context.Background()
	f := &fakeForge{resolved: true}
	w := f.writer(t)
	body, _ := AddressedReply(commit)
	if e := w.Reply(ctx, allow, "PRRT_x", body); e != nil {
		t.Fatal("reply", e)
	}
	if e := w.Resolve(ctx, allow, "PRRT_x"); e != nil {
		t.Fatal("resolve", e)
	}
	for _, bad := range []string{"anything the model wrote", "ai-sdlc: not applied automatically: ok."} {
		if e := w.Reply(ctx, allow, "PRRT_x", bad); e != ErrForge {
			t.Error("free reply accepted", bad)
		}
	}
	if e := w.Reply(ctx, allow, "PRRT_x\"){x}", body); e != ErrForge {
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
