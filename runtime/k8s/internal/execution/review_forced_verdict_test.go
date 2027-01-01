package execution

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelbroker"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
)

func (h *reaskHarness) reason(t *testing.T) string {
	t.Helper()
	var state, reason string
	if h.f.Admin.Pool.QueryRow(`SELECT state,reason FROM review_runs WHERE id=$1`, h.run.ID).Scan(&state, &reason) != nil || state != "failed" {
		t.Fatal("refused review not stopped", state)
	}
	return reason
}

// A reviewer whose read request exceeds its remaining tool budget (SCC's
// --max-steps counts read tool calls) would end with SCC's exit 22 and no
// verdict. The broker instead runs exactly one forced verdict turn without
// tools: the read request never reaches the worker, the forced request is
// the sent request with tool_choice "none" and the fixed note, its bytes are
// reserved in the review budget, and its verdict (approve included) is
// handed to the worker. Without a verdict, or without the opt-in, the review
// stops as review-budget-exhausted.
func TestReviewForcedVerdictAtTheStepBudget(t *testing.T) {
	// The profile allows 3 read steps; the first turn reads once, the second
	// asks for 3 more reads (4 > 3).
	overflow := reaskAnswer{tool: "read_file", calls: 3}
	for _, tc := range []struct {
		name    string
		reask   bool
		answers []reaskAnswer
		ok      bool
		bodies  int
		verdict string
	}{
		{name: "approve", reask: true, answers: []reaskAnswer{overflow, {content: "Checked the change and its test.\nVERDICT: approve"}}, ok: true, bodies: 3, verdict: "approve"},
		{name: "request-changes", reask: true, answers: []reaskAnswer{overflow, {content: "The test is missing.\nVERDICT: request_changes"}}, ok: true, bodies: 3, verdict: "request_changes"},
		{name: "no-verdict", reask: true, answers: []reaskAnswer{overflow, {content: "I still need to read the tests."}}, bodies: 3},
		{name: "tools-again", reask: true, answers: []reaskAnswer{overflow, {tool: "read_file"}}, bodies: 3},
		{name: "fenced", reask: true, answers: []reaskAnswer{overflow, {content: "Checked.\n<pre>\nVERDICT: approve"}}, bodies: 3},
		{name: "disabled", reask: false, answers: []reaskAnswer{overflow}, bodies: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReaskHarness(t, tc.reask, 3, tc.answers, 0)
			result, err := h.deliver(t, 2)
			bodies, responses, replies := h.captured()
			if len(bodies) != tc.bodies {
				t.Fatalf("provider calls %d, want %d", len(bodies), tc.bodies)
			}
			calls, bytes := h.reserved(t)
			want := 0
			for _, body := range bodies {
				want += len(body)
			}
			// Budget accounting: two worker turns, every provider request's
			// bytes reserved in the review's input budget, the forced one
			// included.
			if calls != 2 || bytes != want {
				t.Fatal("budget", calls, bytes, want)
			}
			if !tc.ok {
				if err == nil || result.FailureStage != modelbroker.ReviewBudgetExhausted || result.HandoffConfirmed || len(replies) != 1 {
					t.Fatal("review without a verdict not stopped as budget-exhausted", result, err, len(replies))
				}
				if reason := h.reason(t); reason != "review-budget-exhausted" {
					t.Fatal("stop reason", reason)
				}
				return
			}
			if err != nil || !result.HandoffConfirmed || len(replies) != 2 {
				t.Fatal("forced verdict not delivered", result, err)
			}
			var sent, forced map[string]json.RawMessage
			if json.Unmarshal(bodies[1], &sent) != nil || json.Unmarshal(bodies[2], &forced) != nil {
				t.Fatal("bodies")
			}
			var sentMessages, forcedMessages []json.RawMessage
			_ = json.Unmarshal(sent["messages"], &sentMessages)
			_ = json.Unmarshal(forced["messages"], &forcedMessages)
			var note struct{ Role, Content string }
			if string(sent["tool_choice"]) != `"auto"` || string(forced["tool_choice"]) != `"none"` || string(forced["tools"]) != string(sent["tools"]) || len(forcedMessages) != len(sentMessages)+1 ||
				json.Unmarshal(forcedMessages[len(forcedMessages)-1], &note) != nil || note.Role != "user" || note.Content != modelbroker.ReviewForcedVerdictNote {
				t.Fatalf("forced request is not the sent request without tools plus the note: %s", bodies[2])
			}
			for i := range sentMessages {
				if string(sentMessages[i]) != string(forcedMessages[i]) {
					t.Fatalf("forced request changed message %d", i)
				}
			}
			// Only the forced verdict reaches the worker, bound to its request.
			if string(replies[1].Payload) != string(responses[2]) || replies[1].RequestSHA256 != h.request(2).RequestSHA256 {
				t.Fatal("worker did not receive only the forced verdict")
			}
			evidence, err := h.db.ReadReviewModelEvidence(context.Background(), h.c)
			if err != nil || len(evidence) != 2 || evidence[1].RequestDigest != modelmailbox.Digest(bodies[1]) || evidence[1].ResponseDigest != modelmailbox.Digest(responses[2]) {
				t.Fatal("journal identity changed", evidence, err)
			}
			var o modelbroker.ReviewObservation
			if err = json.Unmarshal(evidence[1].Observation, &o); err != nil || o.Verdict != tc.verdict || len(o.Tools) != 0 || o.Reask == nil || o.Reask.RequestSHA256 != modelmailbox.Digest(bodies[2]) || o.Reask.FirstResponseSHA256 != authority.Digest(responses[1]) {
				t.Fatal("observation does not bind the forced verdict", string(evidence[1].Observation), err)
			}
		})
	}
}

// The forced verdict shares the re-ask's once-per-review bound: after an
// earlier format re-ask, a read request beyond the budget stops the review
// with no further provider call.
func TestReviewForcedVerdictIsOncePerReview(t *testing.T) {
	h := newReaskHarness(t, true, 4, []reaskAnswer{{content: "Let me check the tests."}, {tool: "read_file"}, {tool: "read_file", calls: 3}}, 0)
	result, err := h.deliver(t, 3)
	bodies, _, replies := h.captured()
	if err == nil || result.FailureStage != modelbroker.ReviewBudgetExhausted || len(bodies) != 4 || len(replies) != 2 {
		t.Fatal("second extra call in one review", result, err, len(bodies), len(replies))
	}
	if reason := h.reason(t); reason != "review-budget-exhausted" {
		t.Fatal("stop reason", reason)
	}
}

// Once the worker has dispatched exactly its tool budget, SCC sends its own
// verdict turn without tools (before the profile's last model turn). The
// broker treats it as the last turn: the request goes to the provider
// unchanged, a tool proposal there is a turn without a verdict, and a fenced
// verdict (which SCC refuses on that turn) is a format refusal.
func TestReviewToolBudgetVerdictTurn(t *testing.T) {
	// 4 read steps: one read, then three, so turn 3 is SCC's verdict turn.
	spend := reaskAnswer{tool: "read_file", calls: 3}
	fenced := "Checked.\n```\ncode\n```\nVERDICT: request_changes"
	for _, tc := range []struct {
		name    string
		reask   bool
		answers []reaskAnswer
		stage   string // "" when delivered
		bodies  int
	}{
		{name: "verdict", reask: false, answers: []reaskAnswer{spend, {content: "Checked.\nVERDICT: approve"}}, bodies: 3},
		{name: "tools", reask: false, answers: []reaskAnswer{spend, {tool: "read_file"}}, stage: modelbroker.ReviewBudgetExhausted, bodies: 3},
		{name: "tools-reasked", reask: true, answers: []reaskAnswer{spend, {tool: "read_file"}, {content: "Checked.\nVERDICT: request_changes"}}, bodies: 4},
		{name: "tools-reasked-tools", reask: true, answers: []reaskAnswer{spend, {tool: "read_file"}, {tool: "read_file"}}, stage: modelbroker.ReviewBudgetExhausted, bodies: 4},
		{name: "fenced", reask: false, answers: []reaskAnswer{spend, {content: fenced}}, stage: "response-policy", bodies: 3},
		{name: "fenced-reasked", reask: true, answers: []reaskAnswer{spend, {content: fenced}, {content: "Checked.\nVERDICT: request_changes"}}, bodies: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReaskHarness(t, tc.reask, 4, tc.answers, 0)
			result, err := h.deliver(t, 3)
			bodies, _, replies := h.captured()
			if len(bodies) != tc.bodies {
				t.Fatalf("provider calls %d, want %d", len(bodies), tc.bodies)
			}
			// SCC's verdict turn is not the profile's last turn: the broker
			// sends it unchanged apart from its read tool definitions (#1860).
			if string(bodies[2]) != sentRequest(t, h.request(3).Payload) {
				t.Fatalf("verdict turn request changed: %s", bodies[2])
			}
			if tc.stage != "" {
				if err == nil || result.FailureStage != tc.stage || len(replies) != 2 {
					t.Fatal("verdict turn not refused", result, err)
				}
				// A fenced verdict on SCC's verdict turn names its rule (issue #1856).
				want := "response-policy-fenced-verdict-tool-final"
				if tc.stage == modelbroker.ReviewBudgetExhausted {
					want = "review-budget-exhausted"
				}
				if tc.stage == "response-policy" && (result.Refusal != modelbroker.RefusalFencedVerdictToolFinal || result.FirstRefusal != "") {
					t.Fatal("refusal", result.Refusal, result.FirstRefusal)
				}
				if reason := h.reason(t); reason != want {
					t.Fatal("stop reason", reason)
				}
				return
			}
			if err != nil || !result.HandoffConfirmed || len(replies) != 3 {
				t.Fatal("verdict turn not delivered", result, err)
			}
		})
	}
}

// Reviews that never reach the tool budget keep their behaviour: tool turns
// within the budget are delivered unchanged (apart from the read tool definitions, #1860) and a verdict completes the
// review with no extra provider call.
func TestReviewWithinTheStepBudgetIsUnchanged(t *testing.T) {
	h := newReaskHarness(t, true, 8, []reaskAnswer{{tool: "read_file", calls: 4}, {tool: "read_file", calls: 2}, {content: "Checked.\nVERDICT: approve"}}, 0)
	result, err := h.deliver(t, 4)
	bodies, responses, replies := h.captured()
	if err != nil || !result.HandoffConfirmed || len(bodies) != 4 || len(replies) != 4 {
		t.Fatal("normal review changed", result, err, len(bodies), len(replies))
	}
	for i := range bodies {
		if string(bodies[i]) != sentRequest(t, h.request(uint64(i+1)).Payload) || string(replies[i].Payload) != string(responses[i]) {
			t.Fatal("turn changed", i)
		}
	}
	evidence, err := h.db.ReadReviewModelEvidence(context.Background(), h.c)
	if err != nil || len(evidence) != 4 {
		t.Fatal(err)
	}
	for _, entry := range evidence {
		var o modelbroker.ReviewObservation
		if json.Unmarshal(entry.Observation, &o) != nil || o.Reask != nil {
			t.Fatal("extra call recorded", string(entry.Observation))
		}
	}
}
