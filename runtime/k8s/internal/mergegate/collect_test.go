package mergegate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/forge"
)

func fixtureExpected() Expected {
	return Expected{Repository: repository, PullRequest: 42, HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), TreeSHA: strings.Repeat("c", 40), Branch: "ai-sdlc/issue-3-" + strings.Repeat("d", 32)}
}
func fixtureCredential() forge.Credential {
	return forge.Credential{Version: 1, Mode: "gh-cli", Host: "github.com", Repository: repository, ActorID: 42, ActorLogin: "fixture", Token: strings.Repeat("x", 40)}
}

const repository = "os-santiago/homedir"

func repoPath(suffix string) string { return "/repos/" + repository + suffix }

func fixtureRules() []map[string]any { return fixtureRulesFor(PilotPolicy()) }
func fixtureRulesFor(policy Policy) []map[string]any {
	required := []map[string]any{}
	for _, r := range policy.Required {
		required = append(required, map[string]any{"context": r.Context, "integration_id": r.AppID})
	}
	return []map[string]any{
		{"type": "required_status_checks", "parameters": map[string]any{"strict_required_status_checks_policy": true, "required_status_checks": required}},
		{"type": "pull_request", "parameters": map[string]any{"required_review_thread_resolution": true, "required_approving_review_count": 0}},
	}
}
func fixtureAPI(t *testing.T, mode string) (*Client, *atomic.Int32) {
	return fixtureAPIForRepository(t, mode, repository)
}
func fixtureAPIForRepository(t *testing.T, mode, repository string) (*Client, *atomic.Int32) {
	expected := fixtureExpected()
	expected.Repository = repository
	return fixtureAPIFor(t, mode, expected, nil)
}

// fixtureAPIFor serves the expected pull request; parents, when set, maps a
// commit SHA to the parents the forge reports for it (the head's default is
// its expected immediate parent).
func fixtureAPIFor(t *testing.T, mode string, expected Expected, parents map[string][]string) (*Client, *atomic.Int32) {
	repository := expected.Repository
	policy := PolicyForRepository(repository, "")
	repoPath := func(suffix string) string { return "/repos/" + repository + suffix }
	t.Helper()
	calls := new(atomic.Int32)
	pulls := new(atomic.Int32)
	sets := new(atomic.Int32)
	checkReads := new(atomic.Int32)
	statusReads := new(atomic.Int32)
	reviewReads := new(atomic.Int32)
	threadReads := new(atomic.Int32)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+fixtureCredential().Token {
			t.Error("missing private API credential")
		}
		if mode == "redirect" {
			w.Header().Set("Location", "https://untrusted.invalid")
			w.WriteHeader(302)
			return
		}
		if mode == "forbidden" {
			w.WriteHeader(403)
			w.Write([]byte("secret response must not escape"))
			return
		}
		if mode == "duplicate" {
			w.Write([]byte(`{"number":42,"number":43}`))
			return
		}
		if mode == "oversize" {
			w.Write([]byte(strings.Repeat("x", 2*1024*1024+1)))
			return
		}
		if mode == "pagination" {
			w.Header().Set("Link", `<https://api.github.com/next>; rel="next"`)
		}
		var out any
		if sha, ok := strings.CutPrefix(r.URL.Path, repoPath("/git/commits/")); ok && sha != expected.HeadSHA {
			list, known := parents[sha]
			if !known {
				w.WriteHeader(404)
				return
			}
			out := map[string]any{"sha": sha, "tree": map[string]string{"sha": strings.Repeat("f", 40)}, "parents": []map[string]string{}}
			for _, parent := range list {
				out["parents"] = append(out["parents"].([]map[string]string), map[string]string{"sha": parent})
			}
			json.NewEncoder(w).Encode(out)
			return
		}
		switch r.URL.Path {
		case repoPath("/pulls/42"):
			if r.Method != "GET" {
				t.Error("unexpected write")
			}
			head, base := expected.HeadSHA, expected.BaseSHA
			if mode == "changed-head" || mode == "late-head" && pulls.Load() > 0 {
				head = strings.Repeat("e", 40)
			}
			if mode == "changed-base" || mode == "late-base" && pulls.Load() > 0 {
				base = strings.Repeat("e", 40)
			}
			pulls.Add(1)
			state, merged := "open", false
			switch mode {
			case "closed", "closed-other-head":
				state = "closed"
			case "merged-outside":
				state, merged = "closed", true
			}
			if mode == "closed-other-head" {
				head = strings.Repeat("e", 40)
			}
			number, headRepo, baseRepo := 42, repository, repository
			switch mode {
			case "closed-other-number":
				state, number = "closed", 43
			case "closed-other-head-repo":
				state, headRepo = "closed", "someone/fork"
			case "closed-other-base-repo":
				state, baseRepo = "closed", "someone/fork"
			}
			pullOut := map[string]any{"number": number, "state": state, "draft": false, "merged": merged, "mergeable": true, "mergeable_state": "clean", "head": map[string]any{"ref": expected.Branch, "sha": head, "repo": map[string]any{"full_name": headRepo}}, "base": map[string]any{"ref": "main", "sha": base, "repo": map[string]any{"full_name": baseRepo, "default_branch": "main"}}}
			if mode == "closed-merged-unknown" {
				pullOut["state"] = "closed"
				delete(pullOut, "merged")
			}
			out = pullOut
		case repoPath("/git/commits/" + expected.HeadSHA):
			tree := expected.TreeSHA
			if mode == "wrong-tree" {
				tree = strings.Repeat("e", 40)
			}
			parent := expected.BaseSHA
			if recorded, _ := expected.Parents(); len(recorded) > 0 {
				parent = recorded[0]
			}
			list := []map[string]string{{"sha": parent}}
			if override, ok := parents[expected.HeadSHA]; ok {
				list = []map[string]string{}
				for _, parent := range override {
					list = append(list, map[string]string{"sha": parent})
				}
			}
			out = map[string]any{"sha": expected.HeadSHA, "tree": map[string]string{"sha": tree}, "parents": list}
		case repoPath("/rulesets/" + strconv.Itoa(policy.RulesetID)), repoPath("/rules/branches/main"):
			rules := fixtureRulesFor(policy)
			if mode == "strict-off" {
				rules[0]["parameters"].(map[string]any)["strict_required_status_checks_policy"] = false
			}
			if mode == "threads-rule-off" {
				rules[1]["parameters"].(map[string]any)["required_review_thread_resolution"] = false
			}
			if r.URL.Path == repoPath("/rulesets/"+strconv.Itoa(policy.RulesetID)) {
				bypass := []any{}
				if mode == "bypass" || mode == "late-protection" && sets.Load() > 0 {
					bypass = append(bypass, map[string]any{"actor_id": 5, "actor_type": "RepositoryRole", "bypass_mode": "pull_request"})
				}
				sets.Add(1)
				out = map[string]any{"id": policy.RulesetID, "target": "branch", "enforcement": "active", "source": repository, "source_type": "Repository", "bypass_actors": bypass, "conditions": map[string]any{"ref_name": map[string]any{"include": []string{"~DEFAULT_BRANCH"}, "exclude": []string{}}}, "rules": rules}
			} else {
				for _, rule := range rules {
					rule["ruleset_id"] = policy.RulesetID
					rule["ruleset_source"] = repository
					rule["ruleset_source_type"] = "Repository"
				}
				out = rules
			}
		case repoPath("/commits/" + expected.HeadSHA + "/check-runs"):
			if r.URL.Query().Get("filter") != "latest" || r.URL.Query().Get("per_page") != "100" {
				t.Error("unbounded checks")
			}
			runs := []map[string]any{}
			for i, check := range policy.Required {
				runs = append(runs, map[string]any{"id": i + 1, "name": check.Context, "head_sha": expected.HeadSHA, "app": map[string]any{"id": check.AppID}, "status": "completed", "conclusion": "success", "completed_at": "2026-12-03T10:00:00Z"})
			}
			switch mode {
			case "wrong-app":
				runs[0]["app"] = map[string]any{"id": 1}
			case "failed-check":
				runs[0]["conclusion"] = "failure"
			case "cancelled-check":
				runs[0]["conclusion"] = "cancelled"
			case "timed-out-check":
				runs[0]["conclusion"] = "timed_out"
			case "action-required-check":
				runs[0]["conclusion"] = "action_required"
			case "startup-failure-check":
				runs[0]["conclusion"] = "startup_failure"
			case "missing-completed-at":
				runs[0]["conclusion"] = "failure"
				delete(runs[0], "completed_at")
			case "older-failed-newer-passed", "older-passed-newer-failed", "both-suites-failed", "older-failed-newer-cancelled":
				// Two check suites report the same required name (two
				// workflows with the same job, or two events): the latest
				// filter returns one run per suite.
				pair := map[string]string{
					"older-failed-newer-passed":    "failure,success",
					"older-passed-newer-failed":    "success,failure",
					"both-suites-failed":           "failure,timed_out",
					"older-failed-newer-cancelled": "failure,cancelled",
				}[mode]
				older, newer, _ := strings.Cut(pair, ",")
				runs[0]["conclusion"] = older
				second := map[string]any{}
				for k, v := range runs[0] {
					second[k] = v
				}
				second["id"], second["conclusion"], second["completed_at"] = 40, newer, "2026-12-03T10:05:00Z"
				runs = append(runs, second)
			case "stale-check":
				runs[0]["conclusion"] = "stale"
			case "neutral-required":
				runs[0]["conclusion"] = "neutral"
			case "wrong-app-failure":
				runs[0]["app"] = map[string]any{"id": 1}
				runs[0]["conclusion"] = "failure"
			case "failed-check-rerun-pending":
				// A re-run of the failed check is queued again: the
				// latest runs hold the failure and the new run.
				runs[0]["conclusion"] = "failure"
				rerun := map[string]any{}
				for k, v := range runs[0] {
					rerun[k] = v
				}
				rerun["id"] = 30
				rerun["status"] = "queued"
				rerun["conclusion"] = nil
				runs = append(runs, rerun)
			case "pending-check":
				runs[0]["status"] = "in_progress"
			case "skipped-required":
				runs[0]["conclusion"] = "skipped"
			case "missing-check":
				runs = runs[:len(runs)-1]
			case "cross-app-check":
				runs[1]["name"] = runs[0]["name"]
				runs[1]["app"] = map[string]any{"id": 99}
			case "duplicate-required", "duplicate-required-pending", "duplicate-required-failure":
				copy := map[string]any{}
				for k, v := range runs[0] {
					copy[k] = v
				}
				copy["id"] = 20
				if mode == "duplicate-required-pending" {
					copy["status"] = "in_progress"
				}
				if mode == "duplicate-required-failure" {
					copy["conclusion"] = "failure"
				}
				runs = append(runs, copy)
			case "duplicate-optional", "duplicate-optional-pending", "duplicate-optional-failure":
				for i := 0; i < 2; i++ {
					runs = append(runs, map[string]any{"id": 20 + i, "name": "optional", "head_sha": expected.HeadSHA, "app": map[string]any{"id": 15368}, "status": "completed", "conclusion": "success"})
				}
				if mode == "duplicate-optional-pending" {
					runs[len(runs)-1]["status"] = "in_progress"
				}
				if mode == "duplicate-optional-failure" {
					runs[len(runs)-1]["conclusion"] = "failure"
				}
			case "wrong-check-head":
				runs[0]["head_sha"] = strings.Repeat("e", 40)
			case "failed-optional":
				runs = append(runs, map[string]any{"id": 10, "name": "optional", "head_sha": expected.HeadSHA, "app": map[string]any{"id": 15368}, "status": "completed", "conclusion": "failure"})
			case "optional-failed-for-good", "optional-failed-status-failed", "optional-failed-required-pending", "optional-failed-required-failed", "optional-failed-other-pending", "optional-failed-rerun-pending", "optional-failed-newer-cancelled", "optional-failed-other-passed", "optional-failed-rotating", "optional-failed-two-suites":
				// Issue #1502: CodeQL default setup's analysis job failed
				// (not required); its neutral summary check and a skipped
				// check pass.
				runs = append(runs,
					map[string]any{"id": 10, "name": "Analyze (java-kotlin)", "head_sha": expected.HeadSHA, "app": map[string]any{"id": 15368}, "status": "completed", "conclusion": "failure", "completed_at": "2026-12-03T10:01:00Z"},
					map[string]any{"id": 11, "name": "CodeQL", "head_sha": expected.HeadSHA, "app": map[string]any{"id": 57789}, "status": "completed", "conclusion": "neutral", "completed_at": "2026-12-03T10:02:00Z"},
					map[string]any{"id": 12, "name": "CodeRabbit", "head_sha": expected.HeadSHA, "app": map[string]any{"id": 347564}, "status": "completed", "conclusion": "skipped", "completed_at": "2026-12-03T10:02:00Z"})
				switch mode {
				case "optional-failed-required-pending":
					runs[0]["status"], runs[0]["conclusion"] = "in_progress", nil
				case "optional-failed-required-failed":
					runs[0]["conclusion"] = "failure"
				case "optional-failed-other-pending":
					runs = append(runs, map[string]any{"id": 13, "name": "lint", "head_sha": expected.HeadSHA, "app": map[string]any{"id": 15368}, "status": "queued", "conclusion": nil})
				case "optional-failed-rerun-pending":
					runs = append(runs, map[string]any{"id": 13, "name": "Analyze (java-kotlin)", "head_sha": expected.HeadSHA, "app": map[string]any{"id": 15368}, "status": "in_progress", "conclusion": nil})
				case "optional-failed-newer-cancelled":
					runs = append(runs, map[string]any{"id": 13, "name": "Analyze (java-kotlin)", "head_sha": expected.HeadSHA, "app": map[string]any{"id": 15368}, "status": "completed", "conclusion": "cancelled", "completed_at": "2026-12-03T10:09:00Z"})
				case "optional-failed-other-passed":
					runs = append(runs, map[string]any{"id": 13, "name": "Analyze (java-kotlin)", "head_sha": expected.HeadSHA, "app": map[string]any{"id": 15368}, "status": "completed", "conclusion": "success", "completed_at": "2026-12-03T10:09:00Z"})
				case "optional-failed-two-suites":
					// Two suites report the same check name and both
					// failed for good (issue #1589 review).
					runs = append(runs, map[string]any{"id": 13, "name": "Analyze (java-kotlin)", "head_sha": expected.HeadSHA, "app": map[string]any{"id": 15368}, "status": "completed", "conclusion": "timed_out", "completed_at": "2026-12-03T10:04:00Z"})
				case "optional-failed-rotating":
					// From the third read on (after one Collect), the
					// failed run is replaced on the same head by a newly
					// failed run (a person re-ran it and it failed again):
					// same flags, another run and completion time.
					if checkReads.Load() >= 2 {
						runs[len(runs)-3]["id"], runs[len(runs)-3]["completed_at"] = 14, "2026-12-03T11:02:00Z"
					}
				}
			}
			if mode == "late-check" && checkReads.Load() > 0 {
				runs[0]["conclusion"] = "failure"
			}
			if mode == "failed-check-rotating" {
				// A required failure replaced, after one Collect, by a
				// newly failed run of the same check.
				runs[0]["conclusion"] = "failure"
				if checkReads.Load() >= 2 {
					runs[0]["id"], runs[0]["completed_at"] = 50, "2026-12-03T11:00:00Z"
				}
			}
			if mode == "late-rerun" {
				// A failure observed first, then re-run while the gate
				// was still collecting.
				runs[0]["conclusion"] = "failure"
				if checkReads.Load() > 0 {
					runs[0]["status"], runs[0]["conclusion"] = "in_progress", nil
				}
			}
			checkReads.Add(1)
			out = map[string]any{"total_count": len(runs), "check_runs": runs}
		case repoPath("/commits/" + expected.HeadSHA + "/status"):
			state := "success"
			if mode == "failed-status" || mode == "optional-failed-status-failed" || mode == "late-status" && statusReads.Load() > 0 {
				state = "failure"
			}
			statusReads.Add(1)
			out = map[string]any{"sha": expected.HeadSHA, "state": state, "total_count": 1, "statuses": []map[string]any{{"id": 1, "context": "external-check", "state": state}}}
		case repoPath("/pulls/42/reviews"):
			list := []any{}
			review := func(id int, state, head string) map[string]any {
				return map[string]any{"id": id, "state": state, "commit_id": head, "user": map[string]any{"id": 7, "type": "User"}}
			}
			switch mode {
			case "changes-requested", "comment-after-request", "stale-approval", "resolved-request":
				list = append(list, review(1, "CHANGES_REQUESTED", expected.HeadSHA))
				if mode == "comment-after-request" {
					list = append(list, review(2, "COMMENTED", expected.HeadSHA))
				}
				if mode == "stale-approval" {
					list = append(list, review(2, "APPROVED", expected.BaseSHA))
				}
				if mode == "resolved-request" {
					list = append(list, review(2, "APPROVED", expected.HeadSHA))
				}
			}
			if mode == "late-review" && reviewReads.Load() > 0 {
				list = append(list, review(1, "CHANGES_REQUESTED", expected.HeadSHA))
			}
			reviewReads.Add(1)
			out = list
		case "/graphql":
			if r.Method != "POST" {
				t.Error("query method")
			}
			var query struct {
				Query     string
				Variables struct {
					Number      int
					Owner, Name string
				}
			}
			if json.NewDecoder(r.Body).Decode(&query) != nil || query.Query != threadQuery || query.Variables.Number != 42 || query.Variables.Owner != "os-santiago" || query.Variables.Name != strings.Split(repository, "/")[1] {
				t.Error("caller controlled query")
			}
			out = map[string]any{"data": map[string]any{"repository": map[string]any{"nameWithOwner": repository, "pullRequest": map[string]any{"number": 42, "headRefOid": expected.HeadSHA, "baseRefOid": expected.BaseSHA, "closingIssuesReferences": map[string]any{"totalCount": 0, "pageInfo": map[string]bool{"hasNextPage": false}, "nodes": []map[string]string{}}, "reviewThreads": map[string]any{"totalCount": 1, "pageInfo": map[string]any{"hasNextPage": mode == "truncated-threads"}, "nodes": []map[string]any{{"id": "thread1", "isResolved": mode != "unresolved-thread" && !(mode == "late-thread" && threadReads.Load() > 0)}}}}}}}
			pull := out.(map[string]any)["data"].(map[string]any)["repository"].(map[string]any)["pullRequest"].(map[string]any)
			if strings.HasPrefix(mode, "many-threads") {
				// many-threads: 150 threads, a full first page of 100.
				total, next, count := 150, true, 100
				switch mode {
				case "many-threads-short": // claims more pages but holds 1
					count = 1
				case "many-threads-no-next": // more than 100 without a next page
					next = false
				case "many-threads-next-at-100": // exactly 100 but says more follow
					total = 100
				}
				nodes := []map[string]any{}
				for i := 0; i < count; i++ {
					nodes = append(nodes, map[string]any{"id": fmt.Sprintf("thread%d", i), "isResolved": true})
				}
				pull["reviewThreads"] = map[string]any{"totalCount": total, "pageInfo": map[string]any{"hasNextPage": next}, "nodes": nodes}
			}
			if mode == "closing-issue" || mode == "late-closing-issue" && threadReads.Load() > 0 {
				pull["closingIssuesReferences"] = map[string]any{"totalCount": 1, "pageInfo": map[string]bool{"hasNextPage": false}, "nodes": []map[string]string{{"id": "linked-issue"}}}
			}
			if mode == "missing-closing-issues" {
				delete(pull, "closingIssuesReferences")
			}
			if mode == "truncated-closing-issues" {
				pull["closingIssuesReferences"] = map[string]any{"totalCount": 0, "pageInfo": map[string]bool{"hasNextPage": true}, "nodes": []map[string]string{}}
			}
			threadReads.Add(1)
			if mode == "graphql-error" {
				out = map[string]any{"errors": []map[string]string{{"message": "private diagnostic"}}}
			}
		default:
			t.Error("unexpected API path", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(server.Close)
	credential := fixtureCredential()
	credential.Repository = repository
	c, e := New(credential)
	if e != nil {
		t.Fatal(e)
	}
	c.base = server.URL
	c.http.Transport.(*http.Transport).TLSClientConfig.RootCAs = server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	return c, calls
}
func TestAuthenticatedGateCompleteBoundEvidence(t *testing.T) {
	for _, mode := range []string{"success", "resolved-request", "duplicate-required", "duplicate-optional"} {
		t.Run(mode, func(t *testing.T) {
			c, calls := fixtureAPI(t, mode)
			result, e := c.Collect(context.Background(), fixtureExpected(), PilotPolicy())
			if e != nil || !result.Ready || result.MergeAuthorized || len(result.Reasons) != 0 || calls.Load() != 15 || result.Expected != fixtureExpected() || result.ObservedAt.IsZero() {
				t.Fatal("valid observation", result, e, calls.Load())
			}
		})
	}
}
func TestAuthenticatedGateBlocksIncompleteOrUnsafeEvidence(t *testing.T) {
	for _, mode := range []string{"bypass", "strict-off", "threads-rule-off", "wrong-app", "failed-check", "pending-check", "skipped-required", "missing-check", "failed-optional", "failed-status", "changes-requested", "comment-after-request", "stale-approval", "unresolved-thread", "duplicate-required-pending", "duplicate-required-failure", "duplicate-optional-pending", "duplicate-optional-failure"} {
		t.Run(mode, func(t *testing.T) {
			c, _ := fixtureAPI(t, mode)
			r, e := c.Collect(context.Background(), fixtureExpected(), PilotPolicy())
			if e != nil || r.Ready || len(r.Reasons) == 0 {
				t.Fatal("unsafe observation", r, e)
			}
		})
	}
}

// More review threads than one page holds is a thread wait with an unknown
// count, not an unavailable gate; a page that does not hold exactly the
// first 100 is still refused.
func TestAuthenticatedGateWaitsOnTooManyThreads(t *testing.T) {
	c, _ := fixtureAPI(t, "many-threads")
	r, e := c.Collect(context.Background(), fixtureExpected(), PilotPolicy())
	if e != nil || r.Ready || len(r.Reasons) != 1 || r.Reasons[0] != ReasonThreadsUnresolved || r.UnresolvedThreads != 0 || !r.UnresolvedThreadsUnknown {
		t.Fatal("truncated threads", r, e)
	}
	for _, mode := range []string{"many-threads-short", "many-threads-no-next", "many-threads-next-at-100"} {
		c, _ = fixtureAPI(t, mode)
		if r, e := c.Collect(context.Background(), fixtureExpected(), PilotPolicy()); !errors.Is(e, ErrGate) || r.Ready {
			t.Fatal("malformed truncated page accepted", mode, r, e)
		}
	}
}

// A closed pull request is a distinct observation, not an unavailable gate,
// but only for the expected pull request, branch and head.
func TestAuthenticatedGateReportsAClosedPullRequest(t *testing.T) {
	for mode, want := range map[string]error{"closed": ErrClosed, "merged-outside": ErrMergedOutside, "closed-other-head": ErrGate,
		"closed-other-number": ErrGate, "closed-other-head-repo": ErrGate, "closed-other-base-repo": ErrGate, "closed-merged-unknown": ErrGate} {
		t.Run(mode, func(t *testing.T) {
			c, calls := fixtureAPI(t, mode)
			r, e := c.Collect(context.Background(), fixtureExpected(), PilotPolicy())
			if !errors.Is(e, want) || (want == ErrGate) != (DenialReason(e) == DenialPullRequestMismatch) || r.Ready || calls.Load() != 1 {
				t.Fatal("closed pull request", r, e, calls.Load())
			}
		})
	}
}

// Each review blocker is its own reason: an unresolved thread is not a request
// for changes, and the thread count travels with the observation.
func TestAuthenticatedGateNamesEachReviewBlocker(t *testing.T) {
	for mode, want := range map[string]struct {
		reason  string
		threads int
	}{
		"unresolved-thread": {ReasonThreadsUnresolved, 1},
		"changes-requested": {ReasonChangesRequested, 0},
	} {
		t.Run(mode, func(t *testing.T) {
			c, _ := fixtureAPI(t, mode)
			r, e := c.Collect(context.Background(), fixtureExpected(), PilotPolicy())
			if e != nil || r.Ready || len(r.Reasons) != 1 || r.Reasons[0] != want.reason || r.UnresolvedThreads != want.threads {
				t.Fatal("review blocker", r, e)
			}
		})
	}
	c, _ := fixtureAPI(t, "success")
	r, e := c.Collect(context.Background(), fixtureExpected(), PilotPolicy())
	raw, _ := json.Marshal(r)
	if e != nil || strings.Contains(string(raw), "unresolvedThreads") {
		t.Fatal("a ready gate changed shape", string(raw), e)
	}
	known := map[string]bool{}
	for _, reason := range Reasons {
		known[reason] = true
	}
	if len(known) != 5 || !known[ReasonThreadsUnresolved] || !known[ReasonChangesRequested] {
		t.Fatal("reason set", Reasons)
	}
}

// A required check that failed for good on the expected head is terminal
// (RequiredCheckFailed); a pending, re-run, cancelled, stale, neutral,
// optional or foreign-app check, a passing run of the same name from
// another suite, a commit status, or a run without a completion time is
// not, and keeps the gate waiting.
func TestAuthenticatedGateTellsAConcludedFailureFromAPendingCheck(t *testing.T) {
	for mode, failed := range map[string]bool{
		"failed-check": true, "timed-out-check": true, "action-required-check": true, "startup-failure-check": true, "both-suites-failed": true,
		// A success or a cancellation of the same name, or a newer
		// cancelled run, is not a failure for good.
		"cancelled-check": false, "duplicate-required-failure": false, "older-failed-newer-passed": false, "older-passed-newer-failed": false,
		"older-failed-newer-cancelled": false, "missing-completed-at": false,
		"pending-check": false, "failed-check-rerun-pending": false, "duplicate-required-pending": false, "stale-check": false,
		"neutral-required": false, "skipped-required": false, "failed-optional": false, "failed-status": false, "wrong-app-failure": false,
		"missing-check": false, "unresolved-thread": false,
	} {
		t.Run(mode, func(t *testing.T) {
			c, _ := fixtureAPI(t, mode)
			r, e := c.Collect(context.Background(), fixtureExpected(), PilotPolicy())
			if e != nil || r.Ready || r.RequiredCheckFailed != failed {
				t.Fatal("required check failure", r, e)
			}
			if failed && !slices.Contains(r.Reasons, ReasonChecksNotPassed) {
				t.Fatal("a failed check is not a passed one", r.Reasons)
			}
			raw, _ := json.Marshal(r)
			if strings.Contains(string(raw), "requiredCheckFailed") != failed {
				t.Fatal("observation shape", string(raw))
			}
			// FailedAt comes with the flag, from the same snapshot: the
			// newest completion of the failed required check's runs.
			want := time.Time{}
			if failed {
				want = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
				if mode == "both-suites-failed" {
					want = time.Date(2026, 12, 3, 10, 5, 0, 0, time.UTC)
				}
			}
			if !r.FailedAt.Equal(want) || strings.Contains(string(raw), "failedAt") != failed {
				t.Fatal("failure time", r.FailedAt, string(raw))
			}
		})
	}
	if slices.Contains(Reasons, ReasonRequiredCheckFailed) {
		t.Fatal("a terminal stop is not a wait reason")
	}
	// A failure that changes while the gate collects (here re-run) is not a
	// stable observation: the gate is unavailable, never terminal.
	c, _ := fixtureAPI(t, "late-rerun")
	if r, e := c.Collect(context.Background(), fixtureExpected(), PilotPolicy()); !errors.Is(e, ErrGate) || r.RequiredCheckFailed {
		t.Fatal("flapping check stopped", r, e)
	}
}

// Issue #1502: a head held only by checks that are not required and failed
// for good (every required check and commit status passed, every other
// check passed or failed for good) is NonRequiredCheckFailed, never
// RequiredCheckFailed and never ready. A pending check, a pending re-run, a
// failed status, a pending or failed required check, a newer cancelled run
// or a pass of the same name keep today's plain wait. FailedNonRequiredRuns
// names the failed check and its newest run, and refuses any other state.
func TestAuthenticatedGateTellsANonRequiredFailureForGood(t *testing.T) {
	for mode, held := range map[string]bool{
		"optional-failed-for-good":         true,
		"optional-failed-status-failed":    false,
		"optional-failed-required-pending": false,
		"optional-failed-required-failed":  false,
		"optional-failed-other-pending":    false,
		"optional-failed-rerun-pending":    false,
		"optional-failed-newer-cancelled":  false,
		"optional-failed-other-passed":     false,
		// No completion time: the judgement is unknown.
		"failed-optional": false,
		"failed-check":    false,
		"pending-check":   false,
		"":                false,
	} {
		t.Run(mode, func(t *testing.T) {
			c, _ := fixtureAPI(t, mode)
			r, e := c.Collect(context.Background(), fixtureExpected(), PilotPolicy())
			if e != nil || r.NonRequiredCheckFailed != held || (held && (r.Ready || r.RequiredCheckFailed || !slices.Contains(r.Reasons, ReasonChecksNotPassed))) {
				t.Fatal("non-required failure", r, e)
			}
			if mode == "optional-failed-required-failed" && !r.RequiredCheckFailed {
				t.Fatal("a required failure is still terminal", r)
			}
			raw, _ := json.Marshal(r)
			if strings.Contains(string(raw), "nonRequiredCheckFailed") != held {
				t.Fatal("observation shape", string(raw))
			}
			if held != !r.FailedAt.IsZero() && !r.RequiredCheckFailed {
				t.Fatal("failure time", r.FailedAt)
			}
			failed, checks, err := c.FailedNonRequiredRuns(context.Background(), fixtureExpected(), PilotPolicy())
			if !held {
				if !errors.Is(err, ErrGate) || failed != nil || checks != "" {
					t.Fatal("listed a head that is not held by a non-required failure", failed, err)
				}
				return
			}
			at := time.Date(2026, 12, 3, 10, 1, 0, 0, time.UTC)
			want := []FailedRun{{Context: "Analyze (java-kotlin)", AppID: 15368, ID: 10, CompletedAt: at}}
			if err != nil || !slices.Equal(failed, want) {
				t.Fatal("failed non-required runs", failed, err)
			}
			// The listing is bound to the observation by the checks
			// digest of its one snapshot, and FailedAt is the newest
			// failure's completion (the failed CodeQL analysis, not its
			// later neutral summary).
			if checks != r.ChecksSHA256 || !r.FailedAt.Equal(at) {
				t.Fatal("listing not bound to the observation", checks, r.ChecksSHA256, r.FailedAt)
			}
		})
	}
}

// Issue #1589 review: one check name reported by two check suites that both
// failed for good lists the failed run of each suite, newest first, so the
// classification judges, and the re-run covers, every failure of the
// check. Listing only the newest let its passing re-run leave the other
// suite's failure behind: a pass and a failure of one name, which the gate
// neither passes nor judges failed, a wait without a stop deadline.
// Required and non-required checks list alike.
func TestFailedRunListingsNameEverySuitesFailure(t *testing.T) {
	required := PilotPolicy().Required[0]
	for _, tc := range []struct {
		mode string
		list func(*Client) ([]FailedRun, string, error)
		want []FailedRun
	}{
		{"both-suites-failed", func(c *Client) ([]FailedRun, string, error) {
			return c.FailedRuns(context.Background(), fixtureExpected(), PilotPolicy())
		}, []FailedRun{
			{Context: required.Context, AppID: required.AppID, ID: 40, CompletedAt: time.Date(2026, 12, 3, 10, 5, 0, 0, time.UTC)},
			{Context: required.Context, AppID: required.AppID, ID: 1, CompletedAt: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)},
		}},
		{"optional-failed-two-suites", func(c *Client) ([]FailedRun, string, error) {
			return c.FailedNonRequiredRuns(context.Background(), fixtureExpected(), PilotPolicy())
		}, []FailedRun{
			{Context: "Analyze (java-kotlin)", AppID: 15368, ID: 13, CompletedAt: time.Date(2026, 12, 3, 10, 4, 0, 0, time.UTC)},
			{Context: "Analyze (java-kotlin)", AppID: 15368, ID: 10, CompletedAt: time.Date(2026, 12, 3, 10, 1, 0, 0, time.UTC)},
		}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			c, _ := fixtureAPI(t, tc.mode)
			r, e := c.Collect(context.Background(), fixtureExpected(), PilotPolicy())
			if e != nil || r.RequiredCheckFailed == r.NonRequiredCheckFailed || !r.FailedAt.Equal(tc.want[0].CompletedAt) {
				t.Fatal("observation", r, e)
			}
			failed, checks, err := tc.list(c)
			if err != nil || !slices.Equal(failed, tc.want) {
				t.Fatal("failed runs", failed, err)
			}
			if checks != r.ChecksSHA256 {
				t.Fatal("listing not bound to the observation", checks, r.ChecksSHA256)
			}
		})
	}
}

// Issue #1589 audit: a failed run replaced on the same head by a newly
// failed run between the observation and the listing keeps the gate's flags
// and head, but not its checks digest. Each listing returns the runs, the
// judgement and the digest of one snapshot, so the caller sees that its
// classification is not the observation's evidence; the replacement's own
// observation carries the new run's completion time.
func TestFailedRunListingsAreBoundToTheirSnapshot(t *testing.T) {
	for _, tc := range []struct {
		mode string
		list func(*Client) ([]FailedRun, string, error)
		id   int64
		at   time.Time
	}{
		{"optional-failed-rotating", func(c *Client) ([]FailedRun, string, error) {
			return c.FailedNonRequiredRuns(context.Background(), fixtureExpected(), PilotPolicy())
		}, 14, time.Date(2026, 12, 3, 11, 2, 0, 0, time.UTC)},
		{"failed-check-rotating", func(c *Client) ([]FailedRun, string, error) {
			return c.FailedRuns(context.Background(), fixtureExpected(), PilotPolicy())
		}, 50, time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC)},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			c, _ := fixtureAPI(t, tc.mode)
			first, e := c.Collect(context.Background(), fixtureExpected(), PilotPolicy())
			if e != nil || (!first.NonRequiredCheckFailed && !first.RequiredCheckFailed) || first.FailedAt.IsZero() {
				t.Fatal("first observation", first, e)
			}
			failed, checks, err := tc.list(c)
			if err != nil || len(failed) != 1 || failed[0].ID != tc.id || !failed[0].CompletedAt.Equal(tc.at) {
				t.Fatal("listing", failed, err)
			}
			if checks == "" || checks == first.ChecksSHA256 {
				t.Fatal("a replaced failed run kept the observation's digest", checks)
			}
			second, e := c.Collect(context.Background(), fixtureExpected(), PilotPolicy())
			if e != nil || second.RequiredCheckFailed != first.RequiredCheckFailed || second.NonRequiredCheckFailed != first.NonRequiredCheckFailed {
				t.Fatal("same flags", second, e)
			}
			if second.ChecksSHA256 != checks || !second.FailedAt.Equal(tc.at) {
				t.Fatal("the listing's snapshot is not the replacement's observation", second, checks)
			}
		})
	}
}

func TestAuthenticatedGateRejectsAmbiguityChangesAndTransport(t *testing.T) {
	for _, mode := range []string{"changed-head", "changed-base", "late-head", "late-base", "late-protection", "wrong-tree", "cross-app-check", "late-check", "late-status", "late-review", "late-thread", "wrong-check-head", "truncated-threads", "graphql-error", "pagination", "redirect", "forbidden", "duplicate", "oversize"} {
		t.Run(mode, func(t *testing.T) {
			c, _ := fixtureAPI(t, mode)
			r, e := c.Collect(context.Background(), fixtureExpected(), PilotPolicy())
			if !errors.Is(e, ErrGate) || r.Ready {
				t.Fatal("untrusted observation accepted", r, e)
			}
		})
	}
}
func TestGateCannotWriteAndHonorsCancellation(t *testing.T) {
	c, calls := fixtureAPI(t, "success")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, e := c.Collect(ctx, fixtureExpected(), PilotPolicy()); !errors.Is(e, ErrGate) || calls.Load() != 0 {
		t.Fatal("canceled query reached API")
	}
	wrong := fixtureExpected()
	wrong.Repository = "os-santiago/saferus"
	if _, e := c.Collect(context.Background(), wrong, PilotPolicy()); !errors.Is(e, ErrGate) || calls.Load() != 0 {
		t.Fatal("cross-repository evidence reached API")
	}
	p := PilotPolicy()
	p.Required = nil
	if _, e := c.Collect(context.Background(), fixtureExpected(), p); !errors.Is(e, ErrGate) || calls.Load() != 0 {
		t.Fatal("empty configured policy accepted")
	}
	credential := fixtureCredential()
	credential.Repository = "other/repo"
	if _, e := New(credential); !errors.Is(e, ErrGate) {
		t.Fatal("wrong repository accepted")
	}
}

func TestSaferusPolicyAndCredentialScope(t *testing.T) {
	for _, mode := range []string{"success", "wrong-app", "failed-check", "unresolved-thread", "changes-requested", "missing-check", "closing-issue", "late-closing-issue", "missing-closing-issues", "truncated-closing-issues"} {
		t.Run(mode, func(t *testing.T) {
			c, calls := fixtureAPIForRepository(t, mode, "os-santiago/saferus")
			expected := fixtureExpected()
			expected.Repository = "os-santiago/saferus"
			r, err := c.Collect(context.Background(), expected, PolicyForRepository("os-santiago/saferus", ""))
			if (err != nil) != strings.Contains(mode, "closing-issue") || r.Ready != (mode == "success") || calls.Load() == 0 {
				t.Fatal(r, err)
			}
			before := calls.Load()
			if _, err := c.Collect(context.Background(), fixtureExpected(), PolicyForRepository("os-santiago/saferus", "")); !errors.Is(err, ErrGate) || calls.Load() != before {
				t.Fatal("cross-repository evidence reached API")
			}
			if _, err := c.Collect(context.Background(), fixtureExpected(), PilotPolicy()); !errors.Is(err, ErrGate) || calls.Load() != before {
				t.Fatal("cross-repository policy reached API")
			}
		})
	}
}

// roundExpected is the expectation after external review rounds: the head is
// round n's result, its parent the previous head and its lineage the recorded
// chain back to the published commit (issue #1505). The published commit is
// "1"x40, round results "2"x40, "3"x40 and "4"x40.
func roundExpected(round int) (Expected, map[string][]string) {
	e := fixtureExpected()
	chain := []string{strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40), strings.Repeat("4", 40)}
	lineage := map[string][]string{chain[0]: {e.BaseSHA}}
	for i := 1; i < len(chain); i++ {
		lineage[chain[i]] = []string{chain[i-1]}
	}
	if round > 0 {
		e.HeadSHA = chain[round]
		recorded := []string{}
		for i := round - 1; i >= 0; i-- {
			recorded = append(recorded, chain[i])
		}
		e.Lineage = LineageOf(recorded)
	}
	return e, lineage
}

// A round result whose parent is the previous head, leading back through the
// recorded lineage to the published commit on the base, is observed ready;
// only the lineage walk adds reads (one per recorded commit).
func TestAuthenticatedGateObservesRoundResults(t *testing.T) {
	for _, round := range []int{1, 2, 3} {
		t.Run(strconv.Itoa(round), func(t *testing.T) {
			e, lineage := roundExpected(round)
			c, calls := fixtureAPIFor(t, "success", e, lineage)
			r, err := c.Collect(context.Background(), e, PilotPolicy())
			if err != nil || !r.Ready || r.Expected != e || len(r.Reasons) != 0 || calls.Load() != 15+int32(round) {
				t.Fatal("round result not observed", r, err, calls.Load())
			}
		})
	}
}

// Any parentage other than the recorded lineage is still denied, with the
// check that denied it named.
func TestAuthenticatedGateDeniesForgedRoundParentage(t *testing.T) {
	published, r1 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	unrecorded := strings.Repeat("9", 40)
	cases := map[string]struct {
		round  int
		mutate func(*Expected, map[string][]string)
		reason string
	}{
		// The round-1 result has the base as its parent (it is not a
		// round result on the published commit).
		"round-head-on-base": {1, func(e *Expected, l map[string][]string) { l[e.HeadSHA] = []string{e.BaseSHA} }, DenialHeadParentMismatch},
		// The head's parent is a commit the lineage never recorded.
		"unrecorded-parent": {2, func(e *Expected, l map[string][]string) { l[e.HeadSHA] = []string{unrecorded} }, DenialHeadParentMismatch},
		// The round-2 result skips round 1.
		"skipped-round": {2, func(e *Expected, l map[string][]string) { l[e.HeadSHA] = []string{published} }, DenialHeadParentMismatch},
		// A merge commit as the head.
		"two-parents": {1, func(e *Expected, l map[string][]string) { l[e.HeadSHA] = []string{published, e.BaseSHA} }, DenialHeadParentMismatch},
		// A recorded commit whose parent is not the next recorded one.
		"published-off-base": {1, func(e *Expected, l map[string][]string) {
			l[published] = []string{unrecorded}
			l[unrecorded] = []string{e.BaseSHA}
		}, DenialLineageMismatch},
		"round-off-chain": {2, func(e *Expected, l map[string][]string) {
			l[r1] = []string{unrecorded}
			l[unrecorded] = []string{published}
		}, DenialLineageMismatch},
		"published-merge":   {2, func(e *Expected, l map[string][]string) { l[published] = []string{e.BaseSHA, unrecorded} }, DenialLineageMismatch},
		"published-missing": {2, func(e *Expected, l map[string][]string) { delete(l, published) }, DenialLineageUnavailable},
		// Malformed recorded lineages.
		"lineage-names-base": {1, func(e *Expected, _ map[string][]string) { e.Lineage = e.BaseSHA }, DenialInputInvalid},
		"lineage-names-head": {1, func(e *Expected, _ map[string][]string) { e.Lineage = e.HeadSHA }, DenialInputInvalid},
		"lineage-repeated":   {2, func(e *Expected, _ map[string][]string) { e.Lineage = LineageOf([]string{r1, r1}) }, DenialInputInvalid},
		"lineage-invalid":    {1, func(e *Expected, _ map[string][]string) { e.Lineage = "not-a-sha" }, DenialInputInvalid},
		"lineage-too-long": {3, func(e *Expected, _ map[string][]string) {
			e.Lineage += "," + unrecorded
		}, DenialInputInvalid},
		// The published commit without a recorded lineage must sit on the base.
		"no-round-parent-not-base": {0, func(e *Expected, l map[string][]string) { l[e.HeadSHA] = []string{published} }, DenialHeadParentMismatch},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e, lineage := roundExpected(tc.round)
			tc.mutate(&e, lineage)
			c, _ := fixtureAPIFor(t, "success", e, lineage)
			r, err := c.Collect(context.Background(), e, PilotPolicy())
			if !errors.Is(err, ErrGate) || r.Ready || DenialReason(err) != tc.reason {
				t.Fatal("forged parentage accepted or misnamed", r, err, DenialReason(err))
			}
		})
	}
}

// Every refusal names a reason of the closed set, and the reason text
// carries nothing from the forge response.
func TestAuthenticatedGateNamesEachDenial(t *testing.T) {
	for mode, reason := range map[string]string{"changed-head": DenialPullRequestMismatch, "late-head": DenialPullRequestChanged, "wrong-tree": DenialHeadTreeMismatch, "late-check": DenialChecksChanged, "late-review": DenialReviewsChanged, "late-protection": DenialProtectionChanged, "forbidden": DenialPullRequestUnavailable, "graphql-error": DenialReviewsUnavailable, "cross-app-check": DenialChecksUnavailable} {
		t.Run(mode, func(t *testing.T) {
			c, _ := fixtureAPI(t, mode)
			_, err := c.Collect(context.Background(), fixtureExpected(), PilotPolicy())
			if DenialReason(err) != reason || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "private") {
				t.Fatal("denial not named", err)
			}
		})
	}
	if DenialReason(ErrGate) != "" || DenialReason(DenialError{Reason: "forge text"}) != "unknown" || DenialReason(nil) != "" {
		t.Fatal("denial reason not bounded")
	}
	for _, reason := range Denials {
		if !errors.Is(DenialError{Reason: reason}, ErrGate) || DenialReason(DenialError{Reason: reason}) != reason {
			t.Fatal("denial does not unwrap", reason)
		}
	}
}

// An expectation without rounds encodes exactly as before the lineage
// existed, so signed gates and merge commands of such publications are
// unchanged.
func TestExpectedWithoutRoundsEncodesUnchanged(t *testing.T) {
	raw, _ := json.Marshal(fixtureExpected())
	want := `{"Repository":"os-santiago/homedir","PullRequest":42,"HeadSHA":"` + strings.Repeat("a", 40) + `","BaseSHA":"` + strings.Repeat("b", 40) + `","TreeSHA":"` + strings.Repeat("c", 40) + `","Branch":"ai-sdlc/issue-3-` + strings.Repeat("d", 32) + `"}`
	if string(raw) != want {
		t.Fatal("expectation encoding changed", string(raw))
	}
	e, _ := roundExpected(2)
	raw, _ = json.Marshal(e)
	var back Expected
	if json.Unmarshal(raw, &back) != nil || back != e || !strings.Contains(string(raw), `"Lineage":"`+strings.Repeat("2", 40)+","+strings.Repeat("1", 40)+`"`) {
		t.Fatal("lineage not encoded", string(raw))
	}
}
