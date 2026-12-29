package execution

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelbroker"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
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
		turns         int // worker turns (default 2)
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
		// SCC's own verdict turn (toolFinal): turn 2 dispatches the rest of the
		// tool budget (1+4 of 5), so turn 3 may not read although the profile
		// permits 5 turns. Its arguments are never re-asked either.
		{name: "tool-final-turn", reask: true, steps: 5, turns: 3, answers: []reaskAnswer{{tool: "read_file", calls: 4}, bad}, bodies: 3,
			rule: "tool-arguments", check: "search_text:path-and-glob", reason: "response-policy-tool-arguments"},
		// A re-asked read the remaining tool budget cannot hold ends at the budget.
		{name: "reasked-overflow", reask: true, steps: 3, answers: []reaskAnswer{bad, {tool: "read_file", calls: 3}}, bodies: 3, reason: "review-budget-exhausted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			turns := max(tc.turns, 2)
			h := newReaskHarness(t, tc.reask, tc.steps, tc.answers, 0)
			result, err := h.deliver(t, turns)
			bodies, responses, replies := h.captured()
			if len(bodies) != tc.bodies {
				t.Fatalf("provider calls %d, want %d", len(bodies), tc.bodies)
			}
			if tc.bodies == turns+1 && lastNote(t, bodies[turns]) != modelbroker.ReviewArgumentsReaskNote {
				t.Fatal("re-ask note", lastNote(t, bodies[turns]))
			}
			if tc.delivered {
				if err != nil || !result.HandoffConfirmed || len(replies) != 2 || string(replies[1].Payload) != string(responses[2]) {
					t.Fatal("re-asked answer not delivered", result, err, len(replies))
				}
				return
			}
			if err == nil || result.HandoffConfirmed || len(replies) != turns-1 {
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

// requestTools is a worker request for turn sequence with the given tools
// value and a user message padded by pad bytes.
func (h *reaskHarness) requestTools(sequence uint64, tools string, pad int) modelmailbox.Envelope {
	raw := []byte(fmt.Sprintf(`{"model":"review-model","max_tokens":2048,"tools":%s,"tool_choice":"auto","messages":[{"role":"system","content":"Review"},{"role":"user","content":"Inspect source %s"}]}`, tools, strings.Repeat("a", pad)))
	return modelmailbox.Envelope{Version: modelmailbox.Version, Kind: "request", Attempt: fmt.Sprintf("%s-1", h.run.WorkItem), PodUID: h.pod, Sequence: sequence, RequestSHA256: modelmailbox.Digest(raw), ExpiresAt: time.Now().Add(time.Minute).UnixMilli(), Payload: raw}
}

// A worker request whose tools the broker cannot decode is refused at
// request-binding before any reservation or provider call; the worker's own
// bytes are never sent instead (issue #1860).
func TestReviewRequestWithUndecodableToolsIsRefused(t *testing.T) {
	for name, tools := range map[string]string{"object": `{"type":"function"}`, "number": `[1]`, "function-string": `[{"type":"function","function":"read_file"}]`} {
		t.Run(name, func(t *testing.T) {
			h := newReaskHarness(t, true, 4, nil, 0)
			request := h.requestTools(1, tools, 0)
			if modelmailbox.ValidateRequest(request.Payload) != nil {
				t.Fatal("the mailbox must accept the request for the broker to refuse it")
			}
			result, err := h.d.DeliverReview(context.Background(), h.c, h.profile, request)
			bodies, _, replies := h.captured()
			if err == nil || result.FailureStage != "request-binding" || result.DispatchAttempted || result.HandoffConfirmed || len(bodies) != 0 || len(replies) != 0 {
				t.Fatal("undecodable tools not refused at request-binding", result, err, len(bodies))
			}
			if calls, _ := h.reserved(t); calls != 0 {
				t.Fatal("reserved", calls)
			}
			h.stopped(t)
		})
	}
}

// The broker's tool definitions are larger than SCC's, so a worker request
// within the cap can outgrow it once rewritten. One byte over is refused as
// request-too-large, the final turn's name, before any reservation or
// provider call; exactly the cap is sent (issue #1860).
func TestReviewRequestOutgrownByTheToolSchemas(t *testing.T) {
	scc := `[{"type":"function","function":{"name":"search_text","description":"Search for text patterns in files (supports glob patterns)","parameters":{"type":"object","properties":{"pattern":{"type":"string"},"glob":{"type":"string"},"path":{"type":"string"},"regex":{"type":"boolean"}},"required":["pattern"]}}}]`
	for name, over := range map[string]int{"one-byte-over": 1, "exactly-the-cap": 0} {
		t.Run(name, func(t *testing.T) {
			h := newReaskHarness(t, true, 4, nil, 0)
			base := h.requestTools(1, scc, 0).Payload
			rewritten, err := modelbroker.ReviewRequestTools(base)
			if err != nil {
				t.Fatal(err)
			}
			request := h.requestTools(1, scc, modelmailbox.MaxRequestBytes+over-len(rewritten))
			sent, err := modelbroker.ReviewRequestTools(request.Payload)
			if err != nil || len(sent) != modelmailbox.MaxRequestBytes+over || len(request.Payload) >= modelmailbox.MaxRequestBytes || modelmailbox.ValidateRequest(request.Payload) != nil {
				t.Fatal("edge not built", len(request.Payload), len(sent), err)
			}
			result, err := h.d.DeliverReview(context.Background(), h.c, h.profile, request)
			bodies, _, replies := h.captured()
			if over == 0 {
				if err != nil || !result.HandoffConfirmed || len(bodies) != 1 || string(bodies[0]) != string(sent) || len(replies) != 1 {
					t.Fatal("request at the cap not sent", result, err, len(bodies))
				}
				return
			}
			if err == nil || result.FailureStage != "request-too-large" || result.DispatchAttempted || result.HandoffConfirmed || len(bodies) != 0 || len(replies) != 0 {
				t.Fatal("outgrown request not named request-too-large", result, err, len(bodies))
			}
			if calls, _ := h.reserved(t); calls != 0 {
				t.Fatal("reserved", calls)
			}
			h.stopped(t)
		})
	}
}

// A tool-arguments re-ask that is never sent keeps the refusal it was to
// repair, with its check and without a first refusal (CodeRabbit on #1863):
// over the request cap it stays request-too-large; refused by the review's
// input budget (a deterministic refusal that reserved nothing) it is the
// response-policy stop. Any other reservation failure may have reserved
// bytes and stays uncertain at reask-reservation, naming no refusal.
func TestReviewToolArgumentsReaskNotSent(t *testing.T) {
	const tools = `[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}]`
	for _, tc := range []struct {
		name, stage, rule, check, reason string
		pad                              bool
		serve                            func(h *reaskHarness) func(n int)
	}{
		{name: "too-large", stage: "request-too-large", rule: "tool-arguments", check: "search_text:path-and-glob", reason: "uncertain", pad: true},
		// The journal is filled to the review's input budget with rows the
		// schema accepts, balanced: turns 1 and 2 at the per-call maximum
		// and uncertain calls for turns 3-8, so 8 x 128 KiB = 1 MiB is
		// reserved and any re-ask is refused by the budget. No schema change.
		{name: "budget-refused", stage: "response-policy", rule: "tool-arguments", check: "search_text:path-and-glob", reason: "response-policy-tool-arguments", serve: func(h *reaskHarness) func(int) {
			return func(n int) {
				if n != 2 {
					return
				}
				for _, statement := range []string{
					`UPDATE review_model_calls SET input_bytes=131072 WHERE run_id=$1`,
					`INSERT INTO review_model_calls(run_id,sequence,token,pod_uid,request_digest,input_bytes,state) SELECT $1,s,gen_random_uuid(),pod_uid,repeat('a',64),131072,'uncertain' FROM review_model_calls, generate_series(3,8) s WHERE run_id=$1 AND sequence=2`,
					`UPDATE review_runs SET reserved_input_bytes=1048576 WHERE id=$1`,
				} {
					if _, err := h.f.Admin.Pool.Exec(statement, h.run.ID); err != nil {
						t.Error(err)
					}
				}
			}
		}},
		// An unbalanced journal is a reservation error, not a refusal.
		{name: "reservation-error", stage: "reask-reservation", reason: "uncertain", serve: func(h *reaskHarness) func(int) {
			return func(n int) {
				if n != 2 {
					return
				}
				if _, err := h.f.Admin.Pool.Exec(`UPDATE review_runs SET reserved_input_bytes=reserved_input_bytes+1 WHERE id=$1`, h.run.ID); err != nil {
					t.Error(err)
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReaskHarness(t, true, 4, []reaskAnswer{{tool: "search_text", args: pathAndGlob}}, 0)
			if tc.serve != nil {
				h.mu.Lock()
				h.onServe = tc.serve(h)
				h.mu.Unlock()
			}
			if result, err := h.d.DeliverReview(context.Background(), h.c, h.profile, h.request(1)); err != nil || !result.HandoffConfirmed {
				t.Fatal("first turn", result, err)
			}
			second := h.request(2)
			if tc.pad {
				// The sent request fits the cap; the request plus the note does not.
				base, err := modelbroker.ReviewRequestTools(h.requestTools(2, tools, 0).Payload)
				if err != nil {
					t.Fatal(err)
				}
				second = h.requestTools(2, tools, modelmailbox.MaxRequestBytes-64-len(base))
				if sent, err := modelbroker.ReviewRequestTools(second.Payload); err != nil || len(sent) != modelmailbox.MaxRequestBytes-64 {
					t.Fatal("edge not built", len(sent), err)
				}
			}
			result, err := h.d.DeliverReview(context.Background(), h.c, h.profile, second)
			bodies, _, replies := h.captured()
			if err == nil || result.HandoffConfirmed || len(bodies) != 2 || len(replies) != 1 {
				t.Fatal("re-ask sent or answer delivered", result, err, len(bodies))
			}
			if result.FailureStage != tc.stage || result.Refusal != tc.rule || result.ArgumentCheck != tc.check || result.FirstRefusal != "" || result.FirstArgumentCheck != "" {
				t.Fatalf("%+v", result)
			}
			if reason := h.reason(t); reason != tc.reason {
				t.Fatal("stop reason", reason)
			}
		})
	}
}
