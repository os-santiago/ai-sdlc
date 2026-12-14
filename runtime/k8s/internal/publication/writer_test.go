package publication

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/forge"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
)

func writerPlan() TreePlan {
	return TreePlan{Repository: "os-santiago/homedir", Request: TreeRequest{BaseTree: strings.Repeat("a", 40), Tree: []TreeEntry{{verification.LocaleSource, "100644", "blob", "source"}, {verification.LocaleNewTest, "100644", "blob", "test"}}}, ExpectedTreeSHA: strings.Repeat("b", 40), Branch: "ai-sdlc/issue-1581-" + strings.Repeat("c", 32), CommitMessage: "fix(ai-sdlc): address issue #1581 [skip release]", CommitIdentity: project.DefaultCommitIdentity}
}
func writerFixture(t *testing.T, handler http.HandlerFunc) (*Writer, *httptest.Server) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	w, e := NewWriter(forge.Credential{Version: 1, Mode: "gh-cli", Host: "github.com", Repository: "os-santiago/homedir", ActorID: 1, ActorLogin: "fixture", Token: strings.Repeat("x", 40)})
	if e != nil {
		t.Fatal(e)
	}
	w.base = server.URL
	w.http.Transport.(*http.Transport).TLSClientConfig.RootCAs = server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	return w, server
}
func TestPublisherFinitePlanThroughActualTLS(t *testing.T) {
	p := writerPlan()
	source := strings.Repeat("d", 40)
	now := time.Now().UTC().Truncate(time.Second)
	commit := commitSHA(commitBody(p.CommitMessage, p.ExpectedTreeSHA, source, p.CommitIdentity, now))
	var calls atomic.Int32
	fences := 0
	var expectedDigest atomic.Value
	w, _ := writerFixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer "+strings.Repeat("x", 40) || r.GetBody != nil {
			t.Error("wrong write boundary")
		}
		var raw map[string]json.RawMessage
		body, _ := io.ReadAll(r.Body)
		if expectedDigest.Load() != authority.Digest(body) {
			t.Error("journal fence digest differs from exact HTTP request")
		}
		if json.Unmarshal(body, &raw) != nil {
			t.Error("invalid request")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(201)
		switch r.URL.Path {
		case "/repos/os-santiago/homedir/git/trees":
			if len(raw) != 2 {
				t.Error("arbitrary tree fields")
			}
			json.NewEncoder(w).Encode(map[string]any{"sha": p.ExpectedTreeSHA, "truncated": false})
		case "/repos/os-santiago/homedir/git/commits":
			b, _ := json.Marshal(raw)
			var c commitRequest
			json.Unmarshal(b, &c)
			if c.Tree != p.ExpectedTreeSHA || len(c.Parents) != 1 || c.Parents[0] != source || !strings.Contains(c.Message, "[skip release]") || !strings.HasSuffix(c.Message, "\n\nSigned-off-by: ai-sdlc[bot] <noreply@ai-sdlc.invalid>\n") || c.Author.Name != "ai-sdlc[bot]" || c.Author.Email != "noreply@ai-sdlc.invalid" || c.Author != c.Committer {
				t.Error("commit identity or scope changed")
			}
			json.NewEncoder(w).Encode(map[string]any{"sha": commit, "message": c.Message, "tree": map[string]string{"sha": c.Tree}, "parents": []any{map[string]string{"sha": source}}, "author": c.Author, "committer": c.Committer})
		case "/repos/os-santiago/homedir/git/refs":
			var ref, sha string
			json.Unmarshal(raw["ref"], &ref)
			json.Unmarshal(raw["sha"], &sha)
			if ref != "refs/heads/"+p.Branch || sha != commit || len(raw) != 2 {
				t.Error("mutable or unrelated ref")
			}
			json.NewEncoder(w).Encode(map[string]any{"ref": ref, "object": map[string]string{"type": "commit", "sha": sha}})
		case "/repos/os-santiago/homedir/pulls":
			var title, body, head, base string
			json.Unmarshal(raw["title"], &title)
			json.Unmarshal(raw["body"], &body)
			json.Unmarshal(raw["head"], &head)
			json.Unmarshal(raw["base"], &base)
			if title != p.CommitMessage || head != p.Branch || base != "main" || !strings.Contains(body, "Refs #1581") || strings.Contains(body, "Closes") {
				t.Error("PR changed derived scope")
			}
			repo := map[string]string{"full_name": "os-santiago/homedir"}
			json.NewEncoder(w).Encode(map[string]any{"number": 1600, "state": "open", "draft": false, "html_url": "https://github.com/os-santiago/homedir/pull/1600", "head": map[string]any{"ref": head, "sha": commit, "repo": repo}, "base": map[string]any{"ref": base, "sha": source, "repo": repo}})
		default:
			t.Error("unsupported endpoint")
		}
	})
	fence := func(_ context.Context, digest string) error { expectedDigest.Store(digest); fences++; return nil }
	ctx := context.Background()
	if sha, e := w.CreateTree(ctx, fence, p); e != nil || sha != p.ExpectedTreeSHA {
		t.Fatal("tree receipt", e)
	}
	if sha, e := w.CreateCommit(ctx, fence, p, source, now); e != nil || sha != commit {
		t.Fatal("commit receipt", e)
	}
	if e := w.CreateBranch(ctx, fence, p, commit); e != nil {
		t.Fatal("branch receipt", e)
	}
	if pr, e := w.CreatePullRequest(ctx, fence, p, source, commit, strings.Repeat("f", 64)); e != nil || pr.Number != 1600 {
		t.Fatal("PR receipt", e)
	}
	if calls.Load() != 4 || fences != 8 {
		t.Fatal("write count or current-authority fences differ")
	}
}
func TestPublisherAmbiguousResponsesNeverRetryOrLeak(t *testing.T) {
	for _, scenario := range []string{"redirect", "server", "duplicate", "wrong-tree", "oversized", "lost-reply", "revoked-after"} {
		t.Run(scenario, func(t *testing.T) {
			var calls, target atomic.Int32
			other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { target.Add(1) }))
			defer other.Close()
			w, _ := writerFixture(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				switch scenario {
				case "redirect":
					w.Header().Set("Location", other.URL)
					w.WriteHeader(307)
				case "server":
					w.WriteHeader(503)
					w.Write([]byte("secret-provider-response"))
				case "duplicate":
					w.WriteHeader(201)
					w.Write([]byte(`{"sha":"` + strings.Repeat("b", 40) + `","sha":"` + strings.Repeat("a", 40) + `"}`))
				case "wrong-tree":
					w.WriteHeader(201)
					w.Write([]byte(`{"sha":"` + strings.Repeat("a", 40) + `"}`))
				case "oversized":
					w.Header().Set("Content-Length", "1048577")
					w.WriteHeader(201)
				case "lost-reply":
					conn, _, e := w.(http.Hijacker).Hijack()
					if e != nil {
						t.Error(e)
					}
					conn.Close()
				default:
					w.WriteHeader(201)
					w.Write([]byte(`{"sha":"` + strings.Repeat("b", 40) + `"}`))
				}
			})
			fences := 0
			fence := func(context.Context, string) error {
				fences++
				if scenario == "revoked-after" && fences == 2 {
					return errors.New("revoked")
				}
				return nil
			}
			if _, e := w.CreateTree(context.Background(), fence, writerPlan()); !errors.Is(e, ErrPublication) {
				t.Fatal("unsafe response yielded receipt", e)
			}
			if calls.Load() != 1 || target.Load() != 0 {
				t.Fatal("write replayed or credential followed redirect")
			}
		})
	}
}
func TestPublisherDeniesUnreviewedPlanBeforeNetwork(t *testing.T) {
	var calls atomic.Int32
	w, _ := writerFixture(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1) })
	for _, mutate := range []func(*TreePlan){func(p *TreePlan) { p.Branch = "main" }, func(p *TreePlan) { p.CommitMessage = "release production" }, func(p *TreePlan) { p.Request.Tree[0].Path = ".github/workflows/release.yml" }, func(p *TreePlan) { p.Request.Tree[0].Mode = "120000" }, func(p *TreePlan) { p.Request.Tree[1] = p.Request.Tree[0] }, func(p *TreePlan) { p.Request.BaseTree = "main" }} {
		p := writerPlan()
		mutate(&p)
		if _, e := w.CreateTree(context.Background(), func(context.Context, string) error { return nil }, p); e == nil {
			t.Fatal("unsafe plan reached writer")
		}
	}
	if _, e := w.CreateTree(context.Background(), nil, writerPlan()); e == nil {
		t.Fatal("missing authority fence")
	}
	if _, e := w.CreateTree(context.Background(), func(context.Context, string) error { return errors.New("revoked") }, writerPlan()); e == nil {
		t.Fatal("revoked fence")
	}
	if calls.Load() != 0 {
		t.Fatal("invalid write reached network")
	}
}

func TestSaferusWriterBindsRepositoryAndFinitePaths(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "POST" || r.URL.Path != "/repos/os-santiago/saferus/git/trees" {
			t.Error("wrong repository path")
		}
		out.WriteHeader(201)
		json.NewEncoder(out).Encode(map[string]any{"sha": strings.Repeat("b", 40), "truncated": false})
	}))
	defer server.Close()
	w, err := NewWriter(forge.Credential{Version: 1, Mode: "gh-cli", Host: "github.com", Repository: "os-santiago/saferus", ActorID: 1, ActorLogin: "fixture", Token: strings.Repeat("x", 40)})
	if err != nil {
		t.Fatal(err)
	}
	w.base = server.URL
	w.http.Transport.(*http.Transport).TLSClientConfig.RootCAs = server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	p := writerPlan()
	p.Repository = "os-santiago/saferus"
	p.Request.Tree = []TreeEntry{{verification.LifetimeSource, "100644", "blob", "source"}, {verification.LifetimeTest, "100644", "blob", "test"}, {verification.LifetimeBrowser, "100644", "blob", "browser assertion"}}
	fence := func(context.Context, string) error { return nil }
	if _, err := w.CreateTree(context.Background(), fence, p); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatal("write count")
	}
	for _, mutate := range []func(*TreePlan){
		func(p *TreePlan) { p.Repository = "os-santiago/homedir" },
		func(p *TreePlan) { p.Request.Tree[0].Path = "cmd/console/main.go" },
		func(p *TreePlan) { p.Request.Tree = p.Request.Tree[:2] },
	} {
		copy := p
		copy.Request.Tree = append([]TreeEntry{}, p.Request.Tree...)
		mutate(&copy)
		if _, err := w.CreateTree(context.Background(), fence, copy); !errors.Is(err, ErrPublication) {
			t.Fatal("scope escaped")
		}
	}
	if calls.Load() != 1 {
		t.Fatal("invalid plan reached network")
	}
}

func TestIssueReferenceClosesOnlyManifestIssues(t *testing.T) {
	for repository, want := range map[string]string{
		project.Homedir:              "Refs #7",
		project.Saferus:              "Refs #7",
		"os-santiago/ai-sdlc-sample": "Closes #7",
	} {
		if got := IssueReference(repository, 7); got != want {
			t.Fatalf("%s: %q", repository, got)
		}
	}
}

// A stopped write names a bounded class so an operator can tell a refusal by
// the forge from a lost connection or a response that is not the plan. The
// error stays ErrPublication, and no response text reaches it.
func TestPublisherStopClassIsBoundedAndCarriesNoResponse(t *testing.T) {
	for scenario, want := range map[string]string{"unprocessable": "status-422", "server": "status-503", "teapot": "status-4xx", "lost-reply": StopTransport, "duplicate": StopResponse, "wrong-tree": StopMismatch, "revoked-after": StopFence} {
		t.Run(scenario, func(t *testing.T) {
			w, _ := writerFixture(t, func(w http.ResponseWriter, r *http.Request) {
				switch scenario {
				case "unprocessable":
					w.WriteHeader(422)
					w.Write([]byte(`{"message":"secret-provider-response"}`))
				case "server":
					w.WriteHeader(503)
				case "teapot":
					w.WriteHeader(418)
				case "lost-reply":
					conn, _, _ := w.(http.Hijacker).Hijack()
					conn.Close()
				case "duplicate":
					w.WriteHeader(201)
					w.Write([]byte(`{"sha":"` + strings.Repeat("b", 40) + `","sha":"` + strings.Repeat("a", 40) + `"}`))
				case "wrong-tree":
					w.WriteHeader(201)
					w.Write([]byte(`{"sha":"` + strings.Repeat("a", 40) + `"}`))
				default:
					w.WriteHeader(201)
					w.Write([]byte(`{"sha":"` + writerPlan().ExpectedTreeSHA + `"}`))
				}
			})
			fences := 0
			fence := func(context.Context, string) error {
				fences++
				if scenario == "revoked-after" && fences == 2 {
					return errors.New("revoked")
				}
				return nil
			}
			_, e := w.CreateTree(context.Background(), fence, writerPlan())
			if !errors.Is(e, ErrPublication) || StopClass(e) != want || strings.Contains(e.Error(), "secret") {
				t.Fatal("stop class", StopClass(e), want, e)
			}
		})
	}
	if StopClass(ErrPublication) != "" {
		t.Fatal("an unclassified refusal gained a class")
	}
}

// Issue #1265: a 201 that is the planned pull request in every field except
// its base SHA, which is a valid other commit, is a known effect (main moved
// after the source was read): the writer returns the created pull request
// with StopBaseMoved. The base SHA alone is relaxed, and only to a valid
// commit SHA: any other difference, alone or with a moved base, and a lost
// authority after the response stay exactly as strict as before.
func TestCreatePullRequestOnAMovedBase(t *testing.T) {
	p := writerPlan()
	source, moved, commit := strings.Repeat("d", 40), strings.Repeat("9", 40), strings.Repeat("e", 40)
	base := func(sha string) func(map[string]any) {
		return func(v map[string]any) { v["base"].(map[string]any)["sha"] = sha }
	}
	both := func(edits ...func(map[string]any)) func(map[string]any) {
		return func(v map[string]any) {
			for _, edit := range edits {
				edit(v)
			}
		}
	}
	movedBase := base(moved)
	for name, c := range map[string]struct {
		edit       func(map[string]any)
		revoked    bool
		class      string
		number     int
		baseSHA    string
		noResponse bool
	}{
		"exact":          {edit: func(map[string]any) {}, number: 1600, baseSHA: source},
		"moved":          {edit: movedBase, class: StopBaseMoved, number: 1600, baseSHA: moved},
		"base-not-a-sha": {edit: base("main"), class: StopMismatch},
		"base-uppercase": {edit: base(strings.Repeat("A", 40)), class: StopMismatch},
		"base-empty":     {edit: base(""), class: StopMismatch},
		"moved-head-sha": {edit: both(movedBase, func(v map[string]any) { v["head"].(map[string]any)["sha"] = strings.Repeat("7", 40) }), class: StopMismatch},
		"moved-head-ref": {edit: both(movedBase, func(v map[string]any) { v["head"].(map[string]any)["ref"] = "other" }), class: StopMismatch},
		"moved-head-repo": {edit: both(movedBase, func(v map[string]any) {
			v["head"].(map[string]any)["repo"] = map[string]string{"full_name": "someone/homedir"}
		}), class: StopMismatch},
		"moved-base-ref": {edit: both(movedBase, func(v map[string]any) { v["base"].(map[string]any)["ref"] = "release" }), class: StopMismatch},
		"moved-base-repo": {edit: both(movedBase, func(v map[string]any) {
			v["base"].(map[string]any)["repo"] = map[string]string{"full_name": "someone/homedir"}
		}), class: StopMismatch},
		"moved-state":       {edit: both(movedBase, func(v map[string]any) { v["state"] = "closed" }), class: StopMismatch},
		"moved-draft":       {edit: both(movedBase, func(v map[string]any) { v["draft"] = true }), class: StopMismatch},
		"moved-url":         {edit: both(movedBase, func(v map[string]any) { v["html_url"] = "https://github.com/os-santiago/homedir/pull/1601" }), class: StopMismatch},
		"moved-number":      {edit: both(movedBase, func(v map[string]any) { v["number"] = 0 }), class: StopMismatch},
		"base-ref-alone":    {edit: func(v map[string]any) { v["base"].(map[string]any)["ref"] = "release" }, class: StopMismatch},
		"moved-revoked":     {edit: movedBase, revoked: true, class: StopFence},
		"moved-server-fail": {noResponse: true, class: "status-503"},
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			w, _ := writerFixture(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path != "/repos/os-santiago/homedir/pulls" {
					t.Error("unexpected endpoint", r.URL.Path)
				}
				if c.noResponse {
					w.WriteHeader(503)
					return
				}
				repo := map[string]string{"full_name": "os-santiago/homedir"}
				body := map[string]any{"number": 1600, "state": "open", "draft": false, "html_url": "https://github.com/os-santiago/homedir/pull/1600",
					"head": map[string]any{"ref": p.Branch, "sha": commit, "repo": repo}, "base": map[string]any{"ref": "main", "sha": source, "repo": repo}}
				c.edit(body)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(201)
				json.NewEncoder(w).Encode(body)
			})
			fences := 0
			fence := func(context.Context, string) error {
				fences++
				if c.revoked && fences == 2 {
					return errors.New("revoked")
				}
				return nil
			}
			pr, e := w.CreatePullRequest(context.Background(), fence, p, source, commit, strings.Repeat("f", 64))
			if calls.Load() != 1 || StopClass(e) != c.class || (e != nil) != (c.class != "") {
				t.Fatal("class", StopClass(e), e)
			}
			if e != nil && !errors.Is(e, ErrPublication) {
				t.Fatal("a stop is not ErrPublication", e)
			}
			if pr.Number != c.number || pr.BaseSHA != c.baseSHA || (c.number > 0 && (pr.HeadSHA != commit || pr.Branch != p.Branch || pr.URL != "https://github.com/os-santiago/homedir/pull/1600")) || (c.number == 0 && pr != (PublishedPullRequest{})) {
				t.Fatal("created pull request", pr)
			}
		})
	}
	if StopError(StopBaseMoved) == nil || StopClass(StopError(StopBaseMoved)) != StopBaseMoved {
		t.Fatal("base-moved class not reproducible by a transport double")
	}
}
