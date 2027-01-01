package mergewriter

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// branchServer answers the pull request read with pr, the branch read with
// the branch's current head (404 once deleted or when head is empty) and
// the GraphQL repository query and ref deletion.
type branchServer struct {
	mu       sync.Mutex
	calls    []string
	pr       map[string]any
	head     string
	refuse   bool // the deletion answers with a GraphQL error
	keep     bool // the deletion is acknowledged but the branch stays
	mutation map[string]string
}

func (s *branchServer) handler(t *testing.T) http.HandlerFunc {
	return func(out http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.calls = append(s.calls, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer "+strings.Repeat("x", 40) || !r.Close {
			t.Error("credential or non-replayable connection")
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/os-santiago/homedir/pulls/42":
			json.NewEncoder(out).Encode(s.pr)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/os-santiago/homedir/git/ref/heads/"+supersedeBranch:
			if s.head == "" {
				out.WriteHeader(http.StatusNotFound)
				json.NewEncoder(out).Encode(map[string]any{"message": "Not Found"})
				return
			}
			json.NewEncoder(out).Encode(map[string]any{"ref": "refs/heads/" + supersedeBranch, "object": map[string]any{"type": "commit", "sha": s.head}})
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			var body struct {
				Query     string            `json:"query"`
				Variables map[string]string `json:"variables"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil {
				t.Error("graphql body")
			}
			if strings.HasPrefix(body.Query, "query(") {
				json.NewEncoder(out).Encode(map[string]any{"data": map[string]any{"repository": map[string]any{"id": "R_1", "nameWithOwner": repository}}})
				return
			}
			s.mutation = body.Variables
			if !strings.Contains(body.Query, `afterOid:"0000000000000000000000000000000000000000"`) || !strings.Contains(body.Query, "beforeOid:$before") {
				t.Error("deletion not conditional on the proven head", body.Query)
			}
			if s.refuse {
				json.NewEncoder(out).Encode(map[string]any{"errors": []any{map[string]any{"message": "stale"}}})
				return
			}
			if !s.keep && body.Variables["before"] == s.head {
				s.head = ""
			}
			json.NewEncoder(out).Encode(map[string]any{"data": map[string]any{"updateRefs": map[string]any{"clientMutationId": nil}}})
		default:
			t.Error("unexpected request", r.Method, r.URL.Path)
			out.WriteHeader(http.StatusNotFound)
		}
	}
}

func (s *branchServer) mutated() bool {
	for _, c := range s.calls {
		if c == "POST /graphql" && s.mutation != nil {
			return true
		}
	}
	return false
}

// A closed, unmerged pull request whose branch is still at the proven head
// has its branch deleted by one conditional ref update, confirmed by a
// fresh read.
func TestDeleteBranchDeletesTheProvenHead(t *testing.T) {
	s := &branchServer{pr: pullRequestObject("closed", false, supersedeBranch), head: provenHead}
	w, ctx := fixture(t, s.handler(t))
	outcome, e := w.DeleteBranch(ctx, target, allow)
	if e != nil || outcome != BranchDeleted {
		t.Fatal(outcome, e)
	}
	want := []string{"GET /repos/os-santiago/homedir/pulls/42", "GET /repos/os-santiago/homedir/git/ref/heads/" + supersedeBranch, "POST /graphql", "POST /graphql", "GET /repos/os-santiago/homedir/git/ref/heads/" + supersedeBranch}
	if strings.Join(s.calls, ",") != strings.Join(want, ",") {
		t.Fatal("request trace", s.calls)
	}
	if s.mutation["repository"] != "R_1" || s.mutation["name"] != "refs/heads/"+supersedeBranch || s.mutation["before"] != provenHead {
		t.Fatal("deletion bound to the wrong ref or head", s.mutation)
	}
}

// Nothing is written to a branch that moved, a pull request opened again or
// merged, a pull request from another branch (a person's) or repository, an
// already deleted branch, or when the fence refuses.
func TestDeleteBranchWritesNothingUnlessItIsTheProvenWork(t *testing.T) {
	refuse := func(context.Context) error { return errors.New("stale") }
	fork := pullRequestObject("closed", false, supersedeBranch)
	fork["head"].(map[string]any)["repo"] = map[string]any{"full_name": "someone/fork"}
	for _, c := range []struct {
		name    string
		pr      map[string]any
		head    string
		fence   SupersedeFence
		outcome string
		err     error
	}{
		{"moved", pullRequestObject("closed", false, supersedeBranch), strings.Repeat("b", 40), allow, BranchKept, nil},
		{"reopened", pullRequestObject("open", false, supersedeBranch), provenHead, allow, BranchKept, nil},
		{"merged", pullRequestObject("closed", true, supersedeBranch), provenHead, allow, BranchKept, nil},
		{"human branch", pullRequestObject("closed", false, "fix/issue-3-by-hand"), provenHead, allow, BranchKept, nil},
		{"fork head", fork, provenHead, allow, BranchKept, nil},
		{"already deleted", pullRequestObject("closed", false, supersedeBranch), "", allow, BranchAbsent, nil},
		{"fence refused", pullRequestObject("closed", false, supersedeBranch), provenHead, refuse, "", ErrBranchNotDeleted},
	} {
		s := &branchServer{pr: c.pr, head: c.head}
		w, ctx := fixture(t, s.handler(t))
		outcome, e := w.DeleteBranch(ctx, target, c.fence)
		if outcome != c.outcome || !errors.Is(e, c.err) && !(c.err == nil && e == nil) {
			t.Fatal(c.name, outcome, e)
		}
		if s.mutated() {
			t.Fatal(c.name, "deleted a ref", s.calls)
		}
	}
}

// A refused or unconfirmed deletion has no known outcome and may be tried
// again; a branch gone after a refused answer is absent, not deleted by us.
func TestDeleteBranchUnconfirmedIsRetryable(t *testing.T) {
	s := &branchServer{pr: pullRequestObject("closed", false, supersedeBranch), head: provenHead, keep: true}
	w, ctx := fixture(t, s.handler(t))
	if outcome, e := w.DeleteBranch(ctx, target, allow); !errors.Is(e, ErrBranchNotDeleted) || outcome != "" {
		t.Fatal("unconfirmed deletion", outcome, e)
	}
	s = &branchServer{pr: pullRequestObject("closed", false, supersedeBranch), head: provenHead, refuse: true}
	w, ctx = fixture(t, s.handler(t))
	if outcome, e := w.DeleteBranch(ctx, target, allow); !errors.Is(e, ErrBranchNotDeleted) || outcome != "" {
		t.Fatal("refused deletion", outcome, e)
	}
	if outcome, e := w.DeleteBranch(ctx, SupersedeTarget{PullRequest: 42, Branch: "main", HeadSHA: provenHead, BaseRef: "main"}, allow); !errors.Is(e, ErrBranchNotDeleted) || outcome != "" {
		t.Fatal("invalid target", outcome, e)
	}
}
