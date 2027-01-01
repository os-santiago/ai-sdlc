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

var (
	supersedeBranch = "ai-sdlc/issue-3-" + strings.Repeat("d", 32)
	provenHead      = strings.Repeat("a", 40)
	target          = SupersedeTarget{PullRequest: 42, Branch: supersedeBranch, HeadSHA: provenHead, BaseRef: "main"}
)

func pullRequestObject(state string, merged bool, ref string) map[string]any {
	return map[string]any{"number": 42, "state": state, "merged": merged,
		"head": map[string]any{"ref": ref, "sha": provenHead, "repo": map[string]any{"full_name": repository}},
		"base": map[string]any{"ref": "main", "repo": map[string]any{"full_name": repository}}}
}

func withTarget(branch string) SupersedeTarget {
	t := target
	t.Branch = branch
	return t
}

// supersedeServer answers the pull request read with pr and records every
// request as "METHOD path"; comment and close answer as given.
type supersedeServer struct {
	mu                    sync.Mutex
	calls                 []string
	pr                    map[string]any
	commentStatus, closed int
	// closedObject answers the close; nil answers {"state":"closed","merged":false}.
	closedObject map[string]any
	// replacement answers the read of pull request 43 (issue #1587).
	replacement map[string]any
	// moveAfterComment moves the head once the comment is posted.
	moveAfterComment bool
	// onReread runs while the pull request is read the second time (the
	// read before the close), before it is answered.
	onReread func(pr map[string]any)
	reads    int
	// replacementReads counts the replacement reads; replacementLater
	// answers the second and later ones when set.
	replacementReads int
	replacementLater map[string]any
}

func (s *supersedeServer) handler(t *testing.T) http.HandlerFunc {
	return func(out http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.calls = append(s.calls, r.Method+" "+r.URL.Path)
		s.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+strings.Repeat("x", 40) || !r.Close {
			t.Error("credential or non-replayable connection")
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/os-santiago/homedir/pulls/42":
			s.reads++
			if s.reads == 2 && s.onReread != nil {
				s.onReread(s.pr)
			}
			json.NewEncoder(out).Encode(s.pr)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/os-santiago/homedir/pulls/43" && s.replacement != nil:
			s.replacementReads++
			if s.replacementReads > 1 && s.replacementLater != nil {
				json.NewEncoder(out).Encode(s.replacementLater)
				return
			}
			json.NewEncoder(out).Encode(s.replacement)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/os-santiago/homedir/issues/42/comments":
			if s.moveAfterComment {
				s.pr["head"].(map[string]any)["sha"] = strings.Repeat("b", 40)
			}
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 1 || body["body"] != "superseded" {
				t.Error("unbounded comment")
			}
			out.WriteHeader(s.commentStatus)
			json.NewEncoder(out).Encode(map[string]any{"id": 9001})
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/os-santiago/homedir/pulls/42":
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 1 || body["state"] != "closed" {
				t.Error("close request changes more than the state")
			}
			out.WriteHeader(s.closed)
			answer := s.closedObject
			if answer == nil {
				answer = map[string]any{"state": "closed", "merged": false}
			}
			json.NewEncoder(out).Encode(answer)
		default:
			t.Error("unexpected request", r.Method, r.URL.Path)
			out.WriteHeader(http.StatusNotFound)
		}
	}
}

func allow(context.Context) error { return nil }

// An open pull request of the expected branch is commented on and closed:
// one read, one comment, one close, in that order.
func TestSupersedeCommentsThenClosesTheExpectedPullRequest(t *testing.T) {
	s := &supersedeServer{pr: pullRequestObject("open", false, supersedeBranch), commentStatus: http.StatusCreated, closed: http.StatusOK}
	w, ctx := fixture(t, s.handler(t))
	outcome, comment, e := w.Supersede(ctx, target, "superseded", allow)
	if e != nil || outcome != SupersedeClosed || comment != 9001 {
		t.Fatal(outcome, comment, e)
	}
	want := []string{"GET /repos/os-santiago/homedir/pulls/42", "POST /repos/os-santiago/homedir/issues/42/comments", "GET /repos/os-santiago/homedir/pulls/42", "PATCH /repos/os-santiago/homedir/pulls/42"}
	if strings.Join(s.calls, ",") != strings.Join(want, ",") {
		t.Fatal("request trace", s.calls)
	}
}

func replacementObject(state string, merged bool, ref string) map[string]any {
	o := pullRequestObject(state, merged, ref)
	o["number"] = 43
	return o
}

// A retried publication (issue #1587) is closed only while its replacement
// is open or merged, from a publication branch of the same repository; a
// replacement closed without a merge, or a person's, sends no write.
func TestSupersedeRequiresALiveReplacement(t *testing.T) {
	retried := target
	retried.Replacement = 43
	newer := "ai-sdlc/issue-3-" + strings.Repeat("e", 32)
	for _, c := range []struct {
		name        string
		replacement map[string]any
		outcome     string
		err         error
	}{
		{"open replacement", replacementObject("open", false, newer), SupersedeClosed, nil},
		{"merged replacement", replacementObject("closed", true, newer), SupersedeClosed, nil},
		{"replacement closed unmerged", replacementObject("closed", false, newer), "", ErrSupersedeNotSent},
		{"replacement from a person's branch", replacementObject("open", false, "fix/issue-3"), "", ErrSupersedeNotSent},
	} {
		s := &supersedeServer{pr: pullRequestObject("open", false, supersedeBranch), commentStatus: http.StatusCreated, closed: http.StatusOK, replacement: c.replacement}
		w, ctx := fixture(t, s.handler(t))
		outcome, _, e := w.Supersede(ctx, retried, "superseded", allow)
		if outcome != c.outcome || !errors.Is(e, c.err) && !(c.err == nil && e == nil) {
			t.Fatal(c.name, outcome, e)
		}
		if c.err != nil {
			for _, call := range s.calls {
				if !strings.HasPrefix(call, "GET ") {
					t.Fatal(c.name, "wrote", s.calls)
				}
			}
		}
	}
	if bad := retried; func() bool { bad.Replacement = 42; return bad.valid() }() {
		t.Fatal("a pull request replacing itself was accepted")
	}
}

// A head moved after the comment is caught by the read immediately before
// the close: the close is not sent, and the outcome is uncertain with the
// comment ID.
func TestSupersedeRereadsTheHeadBeforeTheClose(t *testing.T) {
	s := &supersedeServer{pr: pullRequestObject("open", false, supersedeBranch), commentStatus: http.StatusCreated, closed: http.StatusOK, moveAfterComment: true}
	w, ctx := fixture(t, s.handler(t))
	outcome, comment, e := w.Supersede(ctx, target, "superseded", allow)
	if !errors.Is(e, ErrSupersedeUncertain) || outcome != "" || comment != 9001 {
		t.Fatal(outcome, comment, e)
	}
	for _, call := range s.calls {
		if strings.HasPrefix(call, "PATCH ") {
			t.Fatal("closed a pull request whose head moved", s.calls)
		}
	}
}

// A refused fence, another branch or repository, an unreadable pull
// request or invalid input sends no write; a merged or closed pull request
// is reported without one.
func TestSupersedeWritesNothingUnlessTheExpectedPullRequestIsOpen(t *testing.T) {
	refuse := func(context.Context) error { return errors.New("stale") }
	foreign := pullRequestObject("open", false, supersedeBranch)
	foreign["head"].(map[string]any)["repo"] = map[string]any{"full_name": "someone/fork"}
	moved := pullRequestObject("open", false, supersedeBranch)
	moved["head"].(map[string]any)["sha"] = strings.Repeat("b", 40)
	headless := pullRequestObject("open", false, supersedeBranch)
	delete(headless["head"].(map[string]any), "sha")
	rebased := pullRequestObject("open", false, supersedeBranch)
	rebased["base"].(map[string]any)["ref"] = "release"
	for _, c := range []struct {
		name    string
		pr      map[string]any
		fence   SupersedeFence
		branch  string
		body    string
		outcome string
		err     error
	}{
		{"fence refused", pullRequestObject("open", false, supersedeBranch), refuse, supersedeBranch, "superseded", "", ErrSupersedeNotSent},
		{"other branch", pullRequestObject("open", false, "ai-sdlc/issue-3-"+strings.Repeat("e", 32)), allow, supersedeBranch, "superseded", "", ErrSupersedeNotSent},
		{"fork head", foreign, allow, supersedeBranch, "superseded", "", ErrSupersedeNotSent},
		// A person's pull request for the same issue (issue #1587): its
		// branch is not the publication branch the journal proved.
		{"human branch", pullRequestObject("open", false, "fix/issue-3-by-hand"), allow, supersedeBranch, "superseded", "", ErrSupersedeNotSent},
		{"head moved since the proof", moved, allow, supersedeBranch, "superseded", "", ErrSupersedeNotSent},
		{"head without a commit", headless, allow, supersedeBranch, "superseded", "", ErrSupersedeNotSent},
		{"other base branch", rebased, allow, supersedeBranch, "superseded", "", ErrSupersedeNotSent},
		{"merged outside", pullRequestObject("closed", true, supersedeBranch), allow, supersedeBranch, "superseded", SupersedeMergedOutside, nil},
		{"closed by a person", pullRequestObject("closed", false, supersedeBranch), allow, supersedeBranch, "superseded", SupersedeAlreadyClosed, nil},
		{"invalid branch", pullRequestObject("open", false, supersedeBranch), allow, "main", "superseded", "", ErrSupersedeNotSent},
		{"empty body", pullRequestObject("open", false, supersedeBranch), allow, supersedeBranch, "", "", ErrSupersedeNotSent},
		{"oversized body", pullRequestObject("open", false, supersedeBranch), allow, supersedeBranch, strings.Repeat("x", MaxSupersedeBody+1), "", ErrSupersedeNotSent},
	} {
		s := &supersedeServer{pr: c.pr, commentStatus: http.StatusCreated, closed: http.StatusOK}
		w, ctx := fixture(t, s.handler(t))
		outcome, comment, e := w.Supersede(ctx, withTarget(c.branch), c.body, c.fence)
		if outcome != c.outcome || comment != 0 || !errors.Is(e, c.err) && !(c.err == nil && e == nil) {
			t.Fatal(c.name, outcome, comment, e)
		}
		for _, call := range s.calls {
			if !strings.HasPrefix(call, "GET ") {
				t.Fatal(c.name, "wrote", s.calls)
			}
		}
	}
}

// A failed comment or close may have reached the forge: uncertain, never
// retried, with the comment ID when the comment was acknowledged.
func TestSupersedeFailureAfterTheFirstWriteIsUncertain(t *testing.T) {
	s := &supersedeServer{pr: pullRequestObject("open", false, supersedeBranch), commentStatus: http.StatusBadGateway, closed: http.StatusOK}
	w, ctx := fixture(t, s.handler(t))
	if _, comment, e := w.Supersede(ctx, target, "superseded", allow); !errors.Is(e, ErrSupersedeUncertain) || comment != 0 || len(s.calls) != 2 {
		t.Fatal("failed comment", comment, e, s.calls)
	}
	s = &supersedeServer{pr: pullRequestObject("open", false, supersedeBranch), commentStatus: http.StatusCreated, closed: http.StatusUnprocessableEntity}
	w, ctx = fixture(t, s.handler(t))
	if _, comment, e := w.Supersede(ctx, target, "superseded", allow); !errors.Is(e, ErrSupersedeUncertain) || comment != 9001 || len(s.calls) != 4 {
		t.Fatal("failed close", comment, e, s.calls)
	}
}

// A close the forge answers as merged is reported merged (the work is done:
// the intake must not deliver it again); one that does not say whether it
// merged, or is not closed, is uncertain.
func TestSupersedeCloseAnswerMustSayNotMerged(t *testing.T) {
	for _, c := range []struct {
		name    string
		answer  map[string]any
		outcome string
		comment int64
		err     error
	}{
		{"merged", map[string]any{"state": "closed", "merged": true}, SupersedeMergedOutside, 0, nil},
		{"merged without state", map[string]any{"merged": true}, SupersedeMergedOutside, 0, nil},
		{"merged unknown", map[string]any{"state": "closed"}, "", 9001, ErrSupersedeUncertain},
		{"merged null", map[string]any{"state": "closed", "merged": nil}, "", 9001, ErrSupersedeUncertain},
		{"still open", map[string]any{"state": "open", "merged": false}, "", 9001, ErrSupersedeUncertain},
		{"closed, not merged", map[string]any{"state": "closed", "merged": false}, SupersedeClosed, 9001, nil},
	} {
		s := &supersedeServer{pr: pullRequestObject("open", false, supersedeBranch), commentStatus: http.StatusCreated, closed: http.StatusOK, closedObject: c.answer}
		w, ctx := fixture(t, s.handler(t))
		outcome, comment, e := w.Supersede(ctx, target, "superseded", allow)
		if outcome != c.outcome || comment != c.comment || !errors.Is(e, c.err) && !(c.err == nil && e == nil) || len(s.calls) != 4 {
			t.Fatal(c.name, outcome, comment, e, s.calls)
		}
	}
}

// The fence is checked again before the close: a refusal after the comment
// sends no close and is uncertain, with the comment ID.
func TestSupersedeFenceIsCheckedBeforeTheClose(t *testing.T) {
	calls := 0
	second := func(context.Context) error {
		calls++
		if calls == 2 {
			return errors.New("stale")
		}
		return nil
	}
	s := &supersedeServer{pr: pullRequestObject("open", false, supersedeBranch), commentStatus: http.StatusCreated, closed: http.StatusOK}
	w, ctx := fixture(t, s.handler(t))
	outcome, comment, e := w.Supersede(ctx, target, "superseded", second)
	if !errors.Is(e, ErrSupersedeUncertain) || outcome != "" || comment != 9001 || calls != 2 || len(s.calls) != 3 || strings.HasPrefix(s.calls[len(s.calls)-1], "PATCH") {
		t.Fatal("a refused fence before the close", outcome, comment, e, calls, s.calls)
	}
}

// Nothing external is read between the last fence and the close (audit of
// #1588): a freeze that activates while the pull request is read again, or
// a base retargeted from main during that read with the head unchanged,
// sends no close; the outcome is uncertain with the comment ID.
func TestSupersedeTransitionsDuringThePreCloseReadSendNoClose(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(frozen *bool, pr map[string]any)
	}{
		{"freeze during the read", func(frozen *bool, _ map[string]any) { *frozen = true }},
		{"base retargeted during the read", func(_ *bool, pr map[string]any) { pr["base"].(map[string]any)["ref"] = "release" }},
		{"base repository changed during the read", func(_ *bool, pr map[string]any) {
			pr["base"].(map[string]any)["repo"] = map[string]any{"full_name": "someone/fork"}
		}},
		{"head repository changed during the read", func(_ *bool, pr map[string]any) {
			pr["head"].(map[string]any)["repo"] = map[string]any{"full_name": "someone/fork"}
		}},
		{"merged during the read", func(_ *bool, pr map[string]any) { pr["merged"] = true }},
	} {
		frozen := false
		fence := func(context.Context) error {
			if frozen {
				return errors.New("frozen")
			}
			return nil
		}
		s := &supersedeServer{pr: pullRequestObject("open", false, supersedeBranch), commentStatus: http.StatusCreated, closed: http.StatusOK}
		s.onReread = func(pr map[string]any) { c.change(&frozen, pr) }
		w, ctx := fixture(t, s.handler(t))
		outcome, comment, e := w.Supersede(ctx, target, "superseded", fence)
		if !errors.Is(e, ErrSupersedeUncertain) || outcome != "" || comment != 9001 {
			t.Fatal(c.name, outcome, comment, e)
		}
		for _, call := range s.calls {
			if strings.HasPrefix(call, "PATCH ") {
				t.Fatal(c.name, "closed the pull request", s.calls)
			}
		}
	}
}

// An invalid target (no proven head, another base) sends nothing at all.
func TestSupersedeRefusesAnInvalidTarget(t *testing.T) {
	for _, bad := range []SupersedeTarget{
		{PullRequest: 42, Branch: supersedeBranch, BaseRef: "main"},
		{PullRequest: 42, Branch: supersedeBranch, HeadSHA: strings.Repeat("A", 40), BaseRef: "main"},
		{PullRequest: 42, Branch: supersedeBranch, HeadSHA: provenHead},
		{PullRequest: 0, Branch: supersedeBranch, HeadSHA: provenHead, BaseRef: "main"},
	} {
		s := &supersedeServer{pr: pullRequestObject("open", false, supersedeBranch), commentStatus: http.StatusCreated, closed: http.StatusOK}
		w, ctx := fixture(t, s.handler(t))
		if _, _, e := w.Supersede(ctx, bad, "superseded", allow); !errors.Is(e, ErrSupersedeNotSent) || len(s.calls) != 0 {
			t.Fatal("invalid target", bad, e, s.calls)
		}
	}
}

// A replacement closed without a merge after the comment is caught by the
// read before the close: no close, uncertain with the comment ID.
func TestSupersedeRereadsTheReplacementBeforeTheClose(t *testing.T) {
	retried := target
	retried.Replacement = 43
	newer := "ai-sdlc/issue-3-" + strings.Repeat("e", 32)
	s := &supersedeServer{pr: pullRequestObject("open", false, supersedeBranch), commentStatus: http.StatusCreated, closed: http.StatusOK,
		replacement: replacementObject("open", false, newer), replacementLater: replacementObject("closed", false, newer)}
	w, ctx := fixture(t, s.handler(t))
	outcome, comment, e := w.Supersede(ctx, retried, "superseded", allow)
	if !errors.Is(e, ErrSupersedeUncertain) || outcome != "" || comment != 9001 || s.replacementReads != 2 {
		t.Fatal(outcome, comment, e, s.calls)
	}
	for _, call := range s.calls {
		if strings.HasPrefix(call, "PATCH ") {
			t.Fatal("closed in favour of a dead replacement", s.calls)
		}
	}
}
