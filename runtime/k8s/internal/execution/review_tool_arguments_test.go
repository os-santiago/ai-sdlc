package execution

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelbroker"
)

// Arguments the response policy refuses, shaped like the proposals SCC's own
// tool definitions invite (synthetic, issue #1860).
const (
	pathAndGlob   = `{"pattern":"Persistent","path":"deploy","glob":"deploy/**/*.timer"}`
	recursiveList = `{"path":"deploy","recursive":true}`
)

// sentRequest is what the broker sends for a worker request on a turn
// without other rewrites: the request with the broker's read tool
// definitions (issue #1860).
func sentRequest(t *testing.T, payload []byte) string {
	t.Helper()
	sent, err := modelbroker.ReviewRequestTools(payload)
	if err != nil {
		t.Fatal(err)
	}
	return string(sent)
}

// lastNote is the content of the last message of a provider request.
func lastNote(t *testing.T, body []byte) string {
	t.Helper()
	var request struct {
		Messages []struct{ Content string } `json:"messages"`
	}
	if json.Unmarshal(body, &request) != nil || len(request.Messages) == 0 {
		t.Fatal("request", string(body))
	}
	return request.Messages[len(request.Messages)-1].Content
}

// Issue #1860: a read tool call whose arguments the policy refuses, on a
// turn that may still read, is re-asked once with the accepted shapes,
// through the same authority, reservation and claim as every re-ask. The
// refused answer never reaches the worker; the re-asked one does when it is
// accepted, and may never approve.
func TestReviewToolArgumentsReask(t *testing.T) {
	bad := reaskAnswer{tool: "search_text", args: pathAndGlob}
	for _, tc := range []struct {
		name          string
		reask         bool
		steps         int
		answers       []reaskAnswer
		bodies        int
		delivered     bool
		rule, check   string
		first, fcheck string
		reason        string
	}{
		{name: "reasked-read", reask: true, steps: 4, answers: []reaskAnswer{bad, {tool: "read_file"}}, bodies: 3, delivered: true},
		{name: "reasked-request-changes", reask: true, steps: 4, answers: []reaskAnswer{bad, {content: "Checked.\nVERDICT: request_changes"}}, bodies: 3, delivered: true},
		{name: "reasked-still-refused", reask: true, steps: 4, answers: []reaskAnswer{bad, {tool: "list_dir", args: recursiveList}}, bodies: 3,
			rule: "tool-arguments", check: "list_dir:unknown-key", first: "tool-arguments", fcheck: "search_text:path-and-glob", reason: "response-policy-tool-arguments"},
		{name: "reasked-approval", reask: true, steps: 4, answers: []reaskAnswer{bad, {content: "Checked.\nVERDICT: approve"}}, bodies: 3,
			rule: "reask-approval", first: "tool-arguments", fcheck: "search_text:path-and-glob", reason: "response-policy-reask-approval"},
		{name: "reasked-other-rule", reask: true, steps: 4, answers: []reaskAnswer{bad, {tool: "run_shell", args: `{"command":"true"}`}}, bodies: 3,
			rule: "tool-outside-surface", first: "tool-arguments", fcheck: "search_text:path-and-glob", reason: "response-policy-tool-outside-surface"},
		{name: "reask-disabled", reask: false, steps: 4, answers: []reaskAnswer{bad}, bodies: 2, rule: "tool-arguments", check: "search_text:path-and-glob", reason: "response-policy-tool-arguments"},
		// The last turn may not read, so its arguments are never re-asked.
		{name: "last-turn", reask: true, steps: 2, answers: []reaskAnswer{bad}, bodies: 2, rule: "tool-arguments", check: "search_text:path-and-glob", reason: "response-policy-tool-arguments"},
		// A re-asked read the remaining tool budget cannot hold ends at the budget.
		{name: "reasked-overflow", reask: true, steps: 3, answers: []reaskAnswer{bad, {tool: "read_file", calls: 3}}, bodies: 3, reason: "review-budget-exhausted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReaskHarness(t, tc.reask, tc.steps, tc.answers, 0)
			result, err := h.deliver(t, 2)
			bodies, responses, replies := h.captured()
			if len(bodies) != tc.bodies {
				t.Fatalf("provider calls %d, want %d", len(bodies), tc.bodies)
			}
			if tc.bodies == 3 && lastNote(t, bodies[2]) != modelbroker.ReviewArgumentsReaskNote {
				t.Fatal("re-ask note", lastNote(t, bodies[2]))
			}
			if tc.delivered {
				if err != nil || !result.HandoffConfirmed || len(replies) != 2 || string(replies[1].Payload) != string(responses[2]) {
					t.Fatal("re-asked answer not delivered", result, err, len(replies))
				}
				return
			}
			if err == nil || result.HandoffConfirmed || len(replies) != 1 {
				t.Fatal("refused answer delivered", result, err, len(replies))
			}
			if result.Refusal != tc.rule || result.ArgumentCheck != tc.check || result.FirstRefusal != tc.first || result.FirstArgumentCheck != tc.fcheck {
				t.Fatalf("%+v", result)
			}
			if reason := h.reason(t); reason != tc.reason {
				t.Fatal("stop reason", reason)
			}
		})
	}
}

// The tool-arguments re-ask shares the review's one re-ask: after a re-asked
// turn (for arguments or for the answer format), a later refused argument
// stops the review without another re-ask.
func TestReviewToolArgumentsReaskIsOncePerReview(t *testing.T) {
	bad := reaskAnswer{tool: "search_text", args: pathAndGlob}
	for name, answers := range map[string][]reaskAnswer{
		"after-arguments": {bad, {tool: "read_file"}, {tool: "list_dir", args: recursiveList}},
		"after-format":    {{content: "Checked.\n**VERDICT: approve**"}, {tool: "read_file"}, {tool: "list_dir", args: recursiveList}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newReaskHarness(t, true, 5, answers, 0)
			result, err := h.deliver(t, 3)
			bodies, _, replies := h.captured()
			if err == nil || len(bodies) != 4 || len(replies) != 2 || result.Refusal != "tool-arguments" || result.ArgumentCheck != "list_dir:unknown-key" || result.FirstRefusal != "" {
				t.Fatal("second re-ask", result, err, len(bodies), len(replies))
			}
			if reason := h.reason(t); reason != "response-policy-tool-arguments" {
				t.Fatal("stop reason", reason)
			}
		})
	}
}

// The re-ask rechecks authority like every re-ask: revoked after the refused
// answer, the review stops at the re-ask's authority (uncertain), without a
// second provider call.
func TestReviewToolArgumentsReaskRechecksAuthority(t *testing.T) {
	h := newReaskHarness(t, true, 4, []reaskAnswer{{tool: "search_text", args: pathAndGlob}, {tool: "read_file"}}, 1)
	result, err := h.deliver(t, 2)
	bodies, _, replies := h.captured()
	if err == nil || result.FailureStage != "reask-authorization" || len(bodies) != 2 || len(replies) != 1 || result.Refusal != "" || result.ArgumentCheck != "" {
		t.Fatal("re-ask without authority", result, err, len(bodies))
	}
	if reason := h.reason(t); reason != "uncertain" {
		t.Fatal("stop reason", reason)
	}
}

// Every provider request carries the broker's read tool definitions, which
// state the accepted arguments, instead of the worker's.
func TestReviewRequestsCarryTheBrokerToolSchemas(t *testing.T) {
	h := newReaskHarness(t, true, 4, []reaskAnswer{{tool: "search_text", args: pathAndGlob}, {tool: "read_file"}}, 0)
	if _, err := h.deliver(t, 2); err != nil {
		t.Fatal(err)
	}
	bodies, _, _ := h.captured()
	for i, body := range bodies {
		var request struct {
			Tools []struct {
				Function struct {
					Name       string `json:"name"`
					Parameters struct {
						Additional *bool `json:"additionalProperties"`
					} `json:"parameters"`
				} `json:"function"`
			} `json:"tools"`
		}
		if json.Unmarshal(body, &request) != nil || len(request.Tools) != 1 || request.Tools[0].Function.Name != "read_file" ||
			request.Tools[0].Function.Parameters.Additional == nil || *request.Tools[0].Function.Parameters.Additional || !strings.Contains(string(body), `"maximum":100000`) {
			t.Fatal("request", i, string(body))
		}
	}
}
