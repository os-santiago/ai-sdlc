package publication

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/forge"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

// fakeForge serves a closed set of read endpoints. Any method other than GET
// is a forge write and fails the test.
type fakeForge struct {
	t              *testing.T
	reads, writes  atomic.Int32
	objects        map[string]any // path (with query) -> 200 JSON body
	status         map[string]int // path -> forced status
	controlMissing bool
	controlOnce    bool // the parent commit is readable only on the first read
	controlReads   atomic.Int32
	lastQuery      string
	lastAuthorized bool
}

func (f *fakeForge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		f.writes.Add(1)
		f.t.Error("forge write during reconciliation", r.Method)
		w.WriteHeader(500)
		return
	}
	f.reads.Add(1)
	f.lastAuthorized = r.Header.Get("Authorization") == "Bearer "+strings.Repeat("x", 40)
	path := strings.TrimPrefix(r.URL.Path, "/repos/os-santiago/homedir")
	if r.URL.Path == path {
		w.WriteHeader(403)
		return
	}
	if path == "/pulls" {
		f.lastQuery = r.URL.RawQuery
	}
	if path == "/git/commits/"+strings.Repeat("d", 40) && !f.controlMissing && (f.controlReads.Add(1) == 1 || !f.controlOnce) {
		json.NewEncoder(w).Encode(map[string]string{"sha": strings.Repeat("d", 40)})
		return
	}
	if status, ok := f.status[path]; ok {
		w.WriteHeader(status)
		w.Write([]byte(`{"message":"provider detail"}`))
		return
	}
	if body, ok := f.objects[path]; ok {
		json.NewEncoder(w).Encode(body)
		return
	}
	w.WriteHeader(404)
	w.Write([]byte(`{"message":"Not Found"}`))
}

func readerFixture(t *testing.T, forge_ *fakeForge) *Reader {
	t.Helper()
	forge_.t = t
	server := httptest.NewTLSServer(forge_)
	t.Cleanup(server.Close)
	r, e := NewReader(forge.Credential{Version: 1, Mode: "gh-cli", Host: "github.com", Repository: "os-santiago/homedir", ActorID: 1, ActorLogin: "fixture", Token: strings.Repeat("x", 40)})
	if e != nil {
		t.Fatal(e)
	}
	r.base = server.URL
	r.http.Transport.(*http.Transport).TLSClientConfig.RootCAs = server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	return r
}

func readerExpectations(t *testing.T) map[string]Expectation {
	t.Helper()
	p := writerPlan()
	source, commit := strings.Repeat("d", 40), strings.Repeat("e", 40)
	tree, _ := ExpectTree(p, source)
	c, _ := ExpectCommit(p, source, time.Date(2026, 11, 25, 1, 2, 3, 0, time.UTC))
	branch, _ := ExpectBranch(p.Repository, p.Branch, commit, source)
	pr, _ := ExpectPullRequest(p.Repository, 1581, p.Branch, commit, strings.Repeat("f", 64), source)
	return map[string]Expectation{EffectTree: tree, EffectCommit: c, EffectBranch: branch, EffectPullRequest: pr}
}

// exactObjects returns, per kind, the read path and the forge body showing the
// planned effect exactly.
func exactObjects(x map[string]Expectation) map[string]map[string]any {
	repo := map[string]string{"full_name": "os-santiago/homedir"}
	c := x[EffectCommit]
	person := map[string]string{"name": c.Identity.Name, "email": c.Identity.Email, "date": c.Date.Format(time.RFC3339)}
	b, pr := x[EffectBranch], x[EffectPullRequest]
	body := "Refs #1581\n\nAI-SDLC verified candidate.\n" + proofMarker(pr.PlanDigest) + "\n"
	return map[string]map[string]any{
		EffectTree:   {"/git/trees/" + x[EffectTree].SHA: map[string]any{"sha": x[EffectTree].SHA, "truncated": false}},
		EffectCommit: {"/git/commits/" + c.SHA: map[string]any{"sha": c.SHA, "message": c.Message, "tree": map[string]string{"sha": c.Tree}, "parents": []any{map[string]string{"sha": c.Source}}, "author": person, "committer": person}},
		EffectBranch: {"/git/ref/heads/" + b.Branch: map[string]any{"ref": "refs/heads/" + b.Branch, "object": map[string]string{"type": "commit", "sha": b.SHA}}},
		EffectPullRequest: {"/pulls": []any{map[string]any{"number": 1600, "state": "open", "draft": false, "body": body,
			"head": map[string]any{"ref": pr.Branch, "sha": pr.SHA, "repo": repo}, "base": map[string]any{"ref": "main", "sha": pr.Source, "repo": repo}}}},
	}
}

func TestReaderObservesEachEffectReadOnly(t *testing.T) {
	expectations := readerExpectations(t)
	for _, kind := range []string{EffectTree, EffectCommit, EffectBranch, EffectPullRequest} {
		x := expectations[kind]
		exact := exactObjects(expectations)[kind]
		var path string
		for p := range exact {
			path = p
		}
		t.Run(kind+"/exact", func(t *testing.T) {
			f := &fakeForge{objects: map[string]any{path: exact[path]}}
			got, e := readerFixture(t, f).Observe(context.Background(), x)
			if e != nil || got.State != ObservedExact || (kind == EffectPullRequest) != (got.PullRequest == 1600) || !f.lastAuthorized {
				t.Fatal("exact effect", got, e)
			}
			if kind == EffectPullRequest && f.lastQuery != "head=os-santiago%3A"+strings.ReplaceAll(x.Branch, "/", "%2F")+"&per_page=100&state=all" {
				t.Fatal("pull request query", f.lastQuery)
			}
		})
		t.Run(kind+"/absent", func(t *testing.T) {
			f := &fakeForge{objects: map[string]any{}}
			if kind == EffectPullRequest {
				f.objects[path] = []any{}
				// The head branch still points at the planned commit.
				for p, v := range exactObjects(expectations)[EffectBranch] {
					f.objects[p] = v
				}
			}
			got, e := readerFixture(t, f).Observe(context.Background(), x)
			if e != nil || got.State != ObservedAbsent {
				t.Fatal("absent effect", got, e)
			}
		})
		t.Run(kind+"/absent-after-access-lost", func(t *testing.T) {
			// A 404 counts only if the parent commit is still readable after it.
			f := &fakeForge{objects: map[string]any{}, controlOnce: true}
			if kind == EffectPullRequest {
				f.objects[path] = []any{}
			}
			if got, e := readerFixture(t, f).Observe(context.Background(), x); e == nil && got.State == ObservedAbsent {
				t.Fatal("absence trusted after read access was lost", got)
			}
		})
		t.Run(kind+"/different", func(t *testing.T) {
			var other any
			raw, _ := json.Marshal(exact[path])
			switch kind {
			case EffectTree:
				other = map[string]any{"sha": x.SHA, "truncated": true}
			case EffectCommit:
				var v map[string]any
				json.Unmarshal(raw, &v)
				v["parents"] = []any{map[string]string{"sha": strings.Repeat("7", 40)}}
				other = v
			case EffectBranch:
				other = map[string]any{"ref": "refs/heads/" + x.Branch, "object": map[string]string{"type": "commit", "sha": strings.Repeat("7", 40)}}
			case EffectPullRequest:
				var v []map[string]any
				json.Unmarshal(raw, &v)
				v[0]["body"] = "Refs #1581\n\nedited"
				other = v
			}
			f := &fakeForge{objects: map[string]any{path: other}}
			got, e := readerFixture(t, f).Observe(context.Background(), x)
			if e != nil || got.State != ObservedDifferent {
				t.Fatal("different effect", got, e)
			}
		})
		t.Run(kind+"/error", func(t *testing.T) {
			for _, status := range []int{500, 502, 403, 301} {
				f := &fakeForge{objects: map[string]any{path: exact[path]}, status: map[string]int{path: status}}
				if got, e := readerFixture(t, f).Observe(context.Background(), x); e == nil {
					t.Fatal("observation error became an outcome", status, got)
				}
			}
		})
		t.Run(kind+"/unreadable-repository", func(t *testing.T) {
			// Without a visible parent commit, a 404 proves nothing.
			f := &fakeForge{objects: map[string]any{}, controlMissing: true}
			if got, e := readerFixture(t, f).Observe(context.Background(), x); e == nil {
				t.Fatal("absence trusted without read access", got)
			}
		})
	}
}

func TestReaderPullRequestAmbiguityStaysQuarantined(t *testing.T) {
	x := readerExpectations(t)[EffectPullRequest]
	exact := exactObjects(readerExpectations(t))[EffectPullRequest]["/pulls"].([]any)
	closed := map[string]any{}
	raw, _ := json.Marshal(exact[0])
	json.Unmarshal(raw, &closed)
	closed["state"], closed["number"] = "closed", 1599
	for name, list := range map[string]any{"two": append([]any{closed}, exact...), "closed": []any{closed}, "null": nil, "object": map[string]any{"number": 1}} {
		f := &fakeForge{objects: map[string]any{"/pulls": list}}
		got, e := readerFixture(t, f).Observe(context.Background(), x)
		if e == nil && got.State != ObservedDifferent {
			t.Fatal("ambiguous pull request resolved", name, got)
		}
	}
}

// The observed commit must carry the plan's recorded identity: a plan with a
// non-default identity reconciles as exact, and a commit showing another
// identity is a mismatch, never a receipt.
func TestReaderCommitUsesThePlannedIdentity(t *testing.T) {
	p := writerPlan()
	p.CommitIdentity = configuredIdentity
	x, e := ExpectCommit(p, strings.Repeat("d", 40), time.Date(2026, 11, 25, 1, 2, 3, 0, time.UTC))
	if e != nil {
		t.Fatal(e)
	}
	commit := func(identity project.CommitIdentity) map[string]any {
		person := map[string]string{"name": identity.Name, "email": identity.Email, "date": x.Date.Format(time.RFC3339)}
		return map[string]any{"sha": x.SHA, "message": x.Message, "tree": map[string]string{"sha": x.Tree}, "parents": []any{map[string]string{"sha": x.Source}}, "author": person, "committer": person}
	}
	path := "/git/commits/" + x.SHA
	f := &fakeForge{objects: map[string]any{path: commit(configuredIdentity)}}
	if got, e := readerFixture(t, f).Observe(context.Background(), x); e != nil || got.State != ObservedExact {
		t.Fatal("commit with the planned identity", got, e)
	}
	f = &fakeForge{objects: map[string]any{path: commit(project.DefaultCommitIdentity)}}
	if got, e := readerFixture(t, f).Observe(context.Background(), x); e != nil || got.State != ObservedDifferent {
		t.Fatal("commit with another identity", got, e)
	}
	// An expectation without a recorded identity is refused before the network.
	x.Identity = project.CommitIdentity{}
	f = &fakeForge{objects: map[string]any{}}
	if _, e := readerFixture(t, f).Observe(context.Background(), x); e == nil || f.reads.Load() != 0 {
		t.Fatal("commit expectation without identity observed")
	}
}

// An empty pull request list proves nothing once the head branch is gone or
// has moved: a PR opened from it may no longer match the head filter.
func TestReaderPullRequestAbsenceNeedsThePlannedHeadBranch(t *testing.T) {
	expectations := readerExpectations(t)
	x, b := expectations[EffectPullRequest], expectations[EffectBranch]
	moved := map[string]any{"ref": "refs/heads/" + b.Branch, "object": map[string]string{"type": "commit", "sha": strings.Repeat("7", 40)}}
	for name, ref := range map[string]any{"deleted": nil, "moved": moved} {
		f := &fakeForge{objects: map[string]any{"/pulls": []any{}}}
		if ref != nil {
			f.objects["/git/ref/heads/"+b.Branch] = ref
		}
		got, e := readerFixture(t, f).Observe(context.Background(), x)
		if e != nil || got.State != ObservedDifferent {
			t.Fatal("pull request absence trusted without its head branch", name, got, e)
		}
	}
}

// A PR whose recorded base is a valid other commit, and which matches the
// plan in every other field, is the planned effect on a base that moved
// after the source was read (issue #1265): it is known (base-moved, with its
// number), never exact and never a mismatch. A base SHA that is not a valid
// commit SHA, or a base change together with any other difference, stays a
// mismatch.
func TestReaderPullRequestOnAMovedBaseIsKnown(t *testing.T) {
	expectations := readerExpectations(t)
	x := expectations[EffectPullRequest]
	exact := exactObjects(expectations)[EffectPullRequest]["/pulls"].([]any)
	edited := func(edit func(map[string]any)) []map[string]any {
		var list []map[string]any
		raw, _ := json.Marshal(exact)
		json.Unmarshal(raw, &list)
		edit(list[0])
		return list
	}
	base := func(sha string) func(map[string]any) {
		return func(v map[string]any) { v["base"].(map[string]any)["sha"] = sha }
	}
	f := &fakeForge{objects: map[string]any{"/pulls": edited(base(strings.Repeat("9", 40)))}}
	got, e := readerFixture(t, f).Observe(context.Background(), x)
	if e != nil || got.State != ObservedBaseMoved || got.PullRequest != 1600 {
		t.Fatal("pull request on a moved base not known", got, e)
	}
	for name, edit := range map[string]func(map[string]any){
		"base-not-a-sha": base("main"),
		"base-uppercase": base(strings.Repeat("A", 40)),
		"base-empty":     base(""),
		"base-and-head": func(v map[string]any) {
			base(strings.Repeat("9", 40))(v)
			v["head"].(map[string]any)["sha"] = strings.Repeat("7", 40)
		},
		"base-and-closed": func(v map[string]any) { base(strings.Repeat("9", 40))(v); v["state"] = "closed" },
		"base-and-ref": func(v map[string]any) {
			base(strings.Repeat("9", 40))(v)
			v["base"].(map[string]any)["ref"] = "release"
		},
		"base-and-body": func(v map[string]any) { base(strings.Repeat("9", 40))(v); v["body"] = "no proof" },
		"base-and-repo": func(v map[string]any) {
			base(strings.Repeat("9", 40))(v)
			v["base"].(map[string]any)["repo"] = map[string]string{"full_name": "someone/homedir"}
		},
		"base-and-draft":   func(v map[string]any) { base(strings.Repeat("9", 40))(v); v["draft"] = true },
		"base-and-headref": func(v map[string]any) { base(strings.Repeat("9", 40))(v); v["head"].(map[string]any)["ref"] = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeForge{objects: map[string]any{"/pulls": edited(edit)}}
			got, e := readerFixture(t, f).Observe(context.Background(), x)
			if e != nil || got.State != ObservedDifferent || got.PullRequest != 0 {
				t.Fatal("mismatch relaxed by a moved base", got, e)
			}
		})
	}
	// A moved base applies only to a pull request: a branch elsewhere stays
	// a mismatch.
	b := expectations[EffectBranch]
	f = &fakeForge{objects: map[string]any{"/git/ref/heads/" + b.Branch: map[string]any{"ref": "refs/heads/" + b.Branch, "object": map[string]string{"type": "commit", "sha": strings.Repeat("9", 40)}}}}
	if got, e := readerFixture(t, f).Observe(context.Background(), b); e != nil || got.State != ObservedDifferent {
		t.Fatal("branch elsewhere not a mismatch", got, e)
	}
}

// MainHead reads only refs/heads/main and accepts only a direct commit with a
// valid SHA; anything else is an error, never a SHA.
func TestReaderMainHead(t *testing.T) {
	main := strings.Repeat("e", 40)
	f := &fakeForge{objects: map[string]any{"/git/ref/heads/main": map[string]any{"ref": "refs/heads/main", "object": map[string]string{"type": "commit", "sha": main}}}}
	if got, e := readerFixture(t, f).MainHead(context.Background()); e != nil || got != main || !f.lastAuthorized || f.writes.Load() != 0 {
		t.Fatal("main head", got, e)
	}
	for name, body := range map[string]any{
		"other-ref": map[string]any{"ref": "refs/heads/release", "object": map[string]string{"type": "commit", "sha": main}},
		"tag":       map[string]any{"ref": "refs/heads/main", "object": map[string]string{"type": "tag", "sha": main}},
		"bad-sha":   map[string]any{"ref": "refs/heads/main", "object": map[string]string{"type": "commit", "sha": "main"}},
		"list":      []any{map[string]any{"ref": "refs/heads/main", "object": map[string]string{"type": "commit", "sha": main}}},
	} {
		f := &fakeForge{objects: map[string]any{"/git/ref/heads/main": body}}
		if got, e := readerFixture(t, f).MainHead(context.Background()); e == nil || got != "" {
			t.Fatal("main head accepted", name, got)
		}
	}
	for name, f := range map[string]*fakeForge{
		"missing": {objects: map[string]any{}},
		"server":  {objects: map[string]any{}, status: map[string]int{"/git/ref/heads/main": 503}},
	} {
		if got, e := readerFixture(t, f).MainHead(context.Background()); e == nil || got != "" {
			t.Fatal("main head accepted", name, got)
		}
	}
}

func TestReaderRejectsUnplannedExpectationsBeforeNetwork(t *testing.T) {
	f := &fakeForge{objects: map[string]any{}}
	r := readerFixture(t, f)
	x := readerExpectations(t)
	for _, mutate := range []func(*Expectation){
		func(e *Expectation) { e.Repository = "os-santiago/saferus" },
		func(e *Expectation) { e.Kind = "merge" },
		func(e *Expectation) { e.Branch = "../../pulls" },
		func(e *Expectation) { e.SHA = "main" },
		func(e *Expectation) { e.Source = "" },
	} {
		v := x[EffectBranch]
		mutate(&v)
		if _, e := r.Observe(context.Background(), v); e == nil {
			t.Fatal("unplanned expectation observed")
		}
	}
	if f.reads.Load() != 0 || f.writes.Load() != 0 {
		t.Fatal("unplanned expectation reached the forge")
	}
}

// Each field the reader binds is pinned on its own: one differing field turns
// an otherwise exact commit or pull request into a mismatch. Most are also
// covered by the commit SHA (the forge returns the object at that SHA), but
// the reader must not rely on that.
func TestReaderEachBoundFieldAloneIsAMismatch(t *testing.T) {
	expectations := readerExpectations(t)
	copyOf := func(v any) any {
		raw, _ := json.Marshal(v)
		var out any
		json.Unmarshal(raw, &out)
		return out
	}
	commitPath := "/git/commits/" + expectations[EffectCommit].SHA
	commit := func(edit func(map[string]any)) any {
		v := copyOf(exactObjects(expectations)[EffectCommit][commitPath]).(map[string]any)
		edit(v)
		return v
	}
	person := func(v map[string]any, role, field, value string) { v[role].(map[string]any)[field] = value }
	pull := func(edit func(map[string]any)) any {
		v := copyOf(exactObjects(expectations)[EffectPullRequest]["/pulls"]).([]any)
		edit(v[0].(map[string]any))
		return v
	}
	cases := map[string]struct {
		kind, path string
		body       any
	}{
		"commit/author-name":     {EffectCommit, commitPath, commit(func(v map[string]any) { person(v, "author", "name", "Someone Else") })},
		"commit/author-email":    {EffectCommit, commitPath, commit(func(v map[string]any) { person(v, "author", "email", "someone@example.org") })},
		"commit/author-date":     {EffectCommit, commitPath, commit(func(v map[string]any) { person(v, "author", "date", "2026-11-25T01:02:04Z") })},
		"commit/committer-name":  {EffectCommit, commitPath, commit(func(v map[string]any) { person(v, "committer", "name", "Someone Else") })},
		"commit/committer-email": {EffectCommit, commitPath, commit(func(v map[string]any) { person(v, "committer", "email", "someone@example.org") })},
		"commit/committer-date":  {EffectCommit, commitPath, commit(func(v map[string]any) { person(v, "committer", "date", "2026-11-25T01:02:04Z") })},
		"commit/message":         {EffectCommit, commitPath, commit(func(v map[string]any) { v["message"] = "fix(ai-sdlc): address issue #1 [skip release]" })},
		"commit/tree":            {EffectCommit, commitPath, commit(func(v map[string]any) { v["tree"] = map[string]string{"sha": strings.Repeat("7", 40)} })},
		"commit/second-parent": {EffectCommit, commitPath, commit(func(v map[string]any) {
			v["parents"] = append(v["parents"].([]any), map[string]string{"sha": strings.Repeat("7", 40)})
		})},
		"pull-request/head-repo": {EffectPullRequest, "/pulls", pull(func(v map[string]any) {
			v["head"].(map[string]any)["repo"] = map[string]string{"full_name": "someone/homedir"}
		})},
		"pull-request/head-repo-missing": {EffectPullRequest, "/pulls", pull(func(v map[string]any) { v["head"].(map[string]any)["repo"] = nil })},
		"pull-request/base-repo": {EffectPullRequest, "/pulls", pull(func(v map[string]any) {
			v["base"].(map[string]any)["repo"] = map[string]string{"full_name": "someone/homedir"}
		})},
		"pull-request/head-sha": {EffectPullRequest, "/pulls", pull(func(v map[string]any) { v["head"].(map[string]any)["sha"] = strings.Repeat("7", 40) })},
		"pull-request/base-ref": {EffectPullRequest, "/pulls", pull(func(v map[string]any) { v["base"].(map[string]any)["ref"] = "release" })},
		"pull-request/draft":    {EffectPullRequest, "/pulls", pull(func(v map[string]any) { v["draft"] = true })},
		"pull-request/head-ref": {EffectPullRequest, "/pulls", pull(func(v map[string]any) {
			v["head"].(map[string]any)["ref"] = "ai-sdlc/issue-1-" + strings.Repeat("c", 32)
		})},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := &fakeForge{objects: map[string]any{c.path: c.body}}
			got, e := readerFixture(t, f).Observe(context.Background(), expectations[c.kind])
			if e != nil || got.State != ObservedDifferent || got.PullRequest != 0 {
				t.Fatal("one differing field observed as exact", got, e)
			}
		})
	}
	// The unedited objects are exact, so each case above differs only in its field.
	for _, kind := range []string{EffectCommit, EffectPullRequest} {
		for path, body := range exactObjects(expectations)[kind] {
			f := &fakeForge{objects: map[string]any{path: body}}
			if got, e := readerFixture(t, f).Observe(context.Background(), expectations[kind]); e != nil || got.State != ObservedExact {
				t.Fatal("exact fixture", kind, got, e)
			}
		}
	}
}
