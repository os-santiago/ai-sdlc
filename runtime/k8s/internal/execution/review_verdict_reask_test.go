package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelbroker"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// reaskAnswer is one scripted provider answer: text, a tool call, or a
// whole-response mutation (model, finish reason).
type reaskAnswer struct {
	content, tool, model, finish string
	toolText                     string // text alongside a tool call
	calls                        int    // tool calls in a tool answer (default 1)
	args                         string // arguments of every tool call (default a read of src/a<i>.js)
}

type reaskHarness struct {
	f         *lifecycleFixture
	db        *store.DB
	run       store.ReviewRun
	c         store.ReviewClaim
	d         modelbroker.ReviewDispatcher
	profile   []byte
	pod       string
	mu        sync.Mutex
	bodies    [][]byte
	responses [][]byte
	replies   []modelmailbox.Envelope
	deny      atomic.Bool // refuse every later authority check
	// onServe, when set, runs before provider answer n (1-based) is served.
	onServe func(n int)
}

// newReaskHarness serves a read_file tool turn first, then answers in order.
// denyOnAnswer > 0 makes authority refuse from the moment that answer
// (1-based, after the first tool turn) has been served.
func newReaskHarness(t *testing.T, reask bool, steps int, answers []reaskAnswer, denyOnAnswer int) *reaskHarness {
	t.Helper()
	extra := ""
	if reask {
		extra = `,"verdictReask":true`
	}
	h := &reaskHarness{profile: []byte(fmt.Sprintf(`{"version":"ai-sdlc.reviewer-profile/v1","model":"review-model","maxSteps":%d,"maxSeconds":90,"maxTokens":2048,"aDevSHA256":"%s"%s}`, steps, strings.Repeat("a", 64), extra))}
	h.f, h.db, h.run = reviewJournalFixture(t, authority.Digest(h.profile))
	h.c = claimReview(t, h.db, h.run)
	h.pod = startReviewFixture(t, h.db, h.c)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, e := io.ReadAll(io.LimitReader(r.Body, 131073))
		if e != nil || len(raw) > 131072 {
			w.WriteHeader(400)
			return
		}
		h.mu.Lock()
		h.bodies = append(h.bodies, raw)
		n := len(h.bodies)
		onServe := h.onServe
		h.mu.Unlock()
		if onServe != nil {
			onServe(n)
		}
		a := reaskAnswer{tool: "read_file"}
		if n > 1 && n-2 < len(answers) {
			a = answers[n-2]
		}
		if denyOnAnswer > 0 && n-1 == denyOnAnswer {
			h.deny.Store(true)
		}
		message := map[string]any{"role": "assistant", "content": a.content}
		finish := "stop"
		if a.tool != "" {
			message["content"] = nil
			if a.toolText != "" {
				message["content"] = a.toolText
			}
			var calls []any
			for i := 0; i < max(1, a.calls); i++ {
				args := fmt.Sprintf(`{"path":"src/a%d.js"}`, i)
				if a.args != "" {
					args = a.args
				}
				calls = append(calls, map[string]any{"id": fmt.Sprintf("call-%d-%d", n, i), "type": "function", "function": map[string]string{"name": a.tool, "arguments": args}})
			}
			message["tool_calls"] = calls
			finish = "tool_calls"
		}
		if a.finish != "" {
			finish = a.finish
		}
		model := "review-model"
		if a.model != "" {
			model = a.model
		}
		body, _ := json.Marshal(map[string]any{"model": model, "choices": []any{map[string]any{"index": 0, "finish_reason": finish, "message": message}}})
		h.mu.Lock()
		h.responses = append(h.responses, body)
		h.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	provider, e := modelbroker.NewProvider(modelbroker.ProviderConfig{Endpoint: server.URL + "/v1/chat/completions", BearerToken: strings.Repeat("x", 48), AllowLoopbackHTTP: true})
	if e != nil {
		t.Fatal(e)
	}
	h.d = modelbroker.ReviewDispatcher{DB: h.db, Provider: provider, ConfigurationDigest: h.run.ConfigurationDigest,
		Authority: reviewAuthorityFunc(func(context.Context, store.ReviewRun, store.ReviewClaim) (time.Time, error) {
			if h.deny.Load() {
				return time.Time{}, errors.New("revoked")
			}
			return h.c.Until, nil
		}),
		Mailbox: reviewPublisherFunc(func(_ context.Context, envelope modelmailbox.Envelope) error {
			h.mu.Lock()
			h.replies = append(h.replies, envelope)
			h.mu.Unlock()
			return nil
		}),
	}
	return h
}

func (h *reaskHarness) request(sequence uint64) modelmailbox.Envelope {
	tools := `"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}],"tool_choice":"auto"`
	raw := []byte(fmt.Sprintf(`{"model":"review-model","max_tokens":2048,%s,"messages":[{"role":"system","content":"Review"},{"role":"user","content":"Inspect source %d"}]}`, tools, sequence))
	return modelmailbox.Envelope{Version: modelmailbox.Version, Kind: "request", Attempt: fmt.Sprintf("%s-1", h.run.WorkItem), PodUID: h.pod, Sequence: sequence, RequestSHA256: modelmailbox.Digest(raw), ExpiresAt: time.Now().Add(time.Minute).UnixMilli(), Payload: raw}
}

// deliver sends turns 1..last; every turn before the last must succeed.
func (h *reaskHarness) deliver(t *testing.T, last int) (modelbroker.ReviewDelivery, error) {
	t.Helper()
	var result modelbroker.ReviewDelivery
	var err error
	for turn := 1; turn <= last; turn++ {
		result, err = h.d.DeliverReview(context.Background(), h.c, h.profile, h.request(uint64(turn)))
		if err != nil && turn < last {
			t.Fatal("intermediate turn", turn, result, err)
		}
	}
	return result, err
}

// captured returns copies of the provider requests, responses and mailbox
// replies, read under the mutex the handlers write them with.
func (h *reaskHarness) captured() (bodies, responses [][]byte, replies []modelmailbox.Envelope) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([][]byte(nil), h.bodies...), append([][]byte(nil), h.responses...), append([]modelmailbox.Envelope(nil), h.replies...)
}

func (h *reaskHarness) stopped(t *testing.T) {
	t.Helper()
	var state string
	if h.f.Admin.Pool.QueryRow(`SELECT state FROM review_runs WHERE id=$1`, h.run.ID).Scan(&state) != nil || state != "failed" {
		t.Fatal("refused review not stopped", state)
	}
}

func (h *reaskHarness) reserved(t *testing.T) (calls, bytes int) {
	t.Helper()
	if h.f.Admin.Pool.QueryRow(`SELECT reserved_calls,reserved_input_bytes FROM review_runs WHERE id=$1`, h.run.ID).Scan(&calls, &bytes) != nil {
		t.Fatal("reserved")
	}
	return calls, bytes
}

// A reviewer profile with verdictReask lets the broker re-ask one turn whose
// answer broke only the answer format, once per review. The refused answer
// never reaches the worker, the re-sent request is the sent request plus the
// fixed note, its bytes are reserved before dispatch, and the observation
// binds both digests. Without the setting the same answer stops the review.
// A re-ask yields an approval only after an unambiguous approval.
func TestReviewVerdictReask(t *testing.T) {
	// A fenced verdict: refused by the format only, clearly approving.
	const approving = "Checked the service.\n```\nVERDICT: approve\n```"
	for _, tc := range []struct {
		name    string
		reask   bool
		answers []reaskAnswer
		steps   int
		turns   int // worker turns after the first
		ok      bool
		bodies  int
	}{
		{name: "disabled", reask: false, answers: []reaskAnswer{{content: approving}}, steps: 2, turns: 1, ok: false, bodies: 2},
		{name: "final-format", reask: true, answers: []reaskAnswer{{content: approving}, {content: "Checked.\nVERDICT: approve"}}, steps: 2, turns: 1, ok: true, bodies: 3},
		{name: "final-tools", reask: true, answers: []reaskAnswer{{tool: "read_file"}, {content: "Checked.\nVERDICT: request_changes"}}, steps: 2, turns: 1, ok: true, bodies: 3},
		{name: "final-tools-no-approve", reask: true, answers: []reaskAnswer{{tool: "read_file"}, {content: "Checked.\nVERDICT: approve"}}, steps: 2, turns: 1, ok: false, bodies: 3},
		{name: "final-tools-with-approving-text", reask: true, answers: []reaskAnswer{{tool: "read_file", toolText: "VERDICT = approve"}, {content: "Checked.\nVERDICT: approve"}}, steps: 2, turns: 1, ok: false, bodies: 3},
		{name: "still-invalid", reask: true, answers: []reaskAnswer{{content: approving}, {content: approving}}, steps: 2, turns: 1, ok: false, bodies: 3},
		{name: "no-flip-request_changes", reask: true, answers: []reaskAnswer{{content: "Verdict: broken\nVERDICT: request_changes"}, {content: "Checked.\nVERDICT: approve"}}, steps: 2, turns: 1, ok: false, bodies: 3},
		{name: "no-flip-spaced", reask: true, answers: []reaskAnswer{{content: "Checked.\nVERDICT: request changes"}, {content: "Checked.\nVERDICT: approve"}}, steps: 2, turns: 1, ok: false, bodies: 3},
		{name: "no-flip-reject", reask: true, answers: []reaskAnswer{{content: "Checked.\n**VERDICT: reject**"}, {content: "Checked.\nVERDICT: approve"}}, steps: 2, turns: 1, ok: false, bodies: 3},
		{name: "ambiguous-may-request-changes", reask: true, answers: []reaskAnswer{{content: "Checked.\nVERDICT: REQUEST-CHANGES"}, {content: "Checked.\nVERDICT: request_changes"}}, steps: 2, turns: 1, ok: true, bodies: 3},
		{name: "once-per-review", reask: true, answers: []reaskAnswer{{content: "Let me check the tests."}, {tool: "read_file"}, {content: approving}}, steps: 3, turns: 2, ok: false, bodies: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReaskHarness(t, tc.reask, tc.steps, tc.answers, 0)
			result, err := h.deliver(t, tc.turns+1)
			bodies, responses, replies := h.captured()
			if len(bodies) != tc.bodies {
				t.Fatalf("provider calls %d, want %d", len(bodies), tc.bodies)
			}
			if !tc.ok {
				if err == nil || result.FailureStage != "response-policy" || result.HandoffConfirmed || len(replies) != tc.turns {
					t.Fatal("refused answer not stopped", result, err, len(replies))
				}
				h.stopped(t)
				return
			}
			if err != nil || !result.HandoffConfirmed || len(replies) != tc.turns+1 {
				t.Fatal("re-asked turn not delivered", result, err)
			}
			// The re-ask is exactly the sent request plus the fixed note.
			var sent, retry map[string]json.RawMessage
			if json.Unmarshal(bodies[1], &sent) != nil || json.Unmarshal(bodies[2], &retry) != nil {
				t.Fatal("bodies")
			}
			var sentMessages, retryMessages []json.RawMessage
			_ = json.Unmarshal(sent["messages"], &sentMessages)
			_ = json.Unmarshal(retry["messages"], &retryMessages)
			var note struct{ Role, Content string }
			if len(retryMessages) != len(sentMessages)+1 || json.Unmarshal(retryMessages[len(retryMessages)-1], &note) != nil || note.Role != "user" || note.Content != modelbroker.ReviewReaskNote || string(retry["tool_choice"]) != `"none"` {
				t.Fatalf("re-ask is not the sent request plus the note: %s", bodies[2])
			}
			for i := range sentMessages {
				if string(sentMessages[i]) != string(retryMessages[i]) {
					t.Fatalf("re-ask changed message %d: %s", i, bodies[2])
				}
			}
			// Only the re-asked answer reaches the worker, bound to its request.
			if string(replies[1].Payload) != string(responses[2]) || replies[1].RequestSHA256 != h.request(2).RequestSHA256 {
				t.Fatal("worker did not receive only the re-asked answer")
			}
			evidence, err := h.db.ReadReviewModelEvidence(context.Background(), h.c)
			if err != nil || len(evidence) != 2 || evidence[1].RequestDigest != modelmailbox.Digest(bodies[1]) || evidence[1].ResponseDigest != modelmailbox.Digest(responses[2]) || evidence[1].InputBytes != len(bodies[1]) {
				t.Fatal("journal identity changed", evidence, err)
			}
			var o modelbroker.ReviewObservation
			if err = json.Unmarshal(evidence[1].Observation, &o); err != nil || o.Verdict == "" || o.Reask == nil || o.Reask.RequestSHA256 != modelmailbox.Digest(bodies[2]) || o.Reask.FirstResponseSHA256 != authority.Digest(responses[1]) {
				t.Fatal("observation does not bind the re-ask", string(evidence[1].Observation), err)
			}
			if calls, bytes := h.reserved(t); calls != 2 || bytes != len(bodies[0])+len(bodies[1])+len(bodies[2]) {
				t.Fatal("re-ask budget", calls, bytes)
			}
		})
	}
}

// With verdictReask on, every refusal outside the format class still stops
// the review plainly: no re-ask, no further provider call, no reserved bytes.
func TestReviewVerdictReaskLeavesOtherRefusalsAlone(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer reaskAnswer
		turn   int // the refused worker turn
	}{
		{"wrong-model", reaskAnswer{content: "Checked.\nVerdict: x\nVERDICT: approve", model: "other-model"}, 2},
		{"unsafe-tool", reaskAnswer{tool: "run_shell"}, 2},
		{"truncated", reaskAnswer{content: "Checked.\nVerdict: x", finish: "length"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReaskHarness(t, true, 3, []reaskAnswer{tc.answer}, 0)
			result, err := h.deliver(t, tc.turn)
			bodies, _, _ := h.captured()
			_, bytes := h.reserved(t)
			if err == nil || result.FailureStage != "response-policy" || len(bodies) != tc.turn || bytes != len(bodies[0])+len(bodies[1]) {
				t.Fatal("non-format refusal re-asked", result, err, len(bodies), bytes)
			}
			h.stopped(t)
		})
	}
	// A verdict on the first turn (before any read) is refused, not re-asked.
	t.Run("turn-1-verdict", func(t *testing.T) {
		h := newReaskHarness(t, true, 3, nil, 0)
		h.d.Provider = nil
		var served atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			served.Add(1)
			body, _ := json.Marshal(map[string]any{"model": "review-model", "choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "Checked.\nVERDICT: approve"}}}})
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
		}))
		defer server.Close()
		provider, e := modelbroker.NewProvider(modelbroker.ProviderConfig{Endpoint: server.URL + "/v1/chat/completions", BearerToken: strings.Repeat("x", 48), AllowLoopbackHTTP: true})
		if e != nil {
			t.Fatal(e)
		}
		h.d.Provider = provider
		result, err := h.d.DeliverReview(context.Background(), h.c, h.profile, h.request(1))
		if err == nil || result.FailureStage != "response-policy" || served.Load() != 1 {
			t.Fatal("turn-1 verdict re-asked", result, err, served.Load())
		}
		h.stopped(t)
	})
}

// A re-ask needs current authority: refused at reask-authorization, the
// review stops before any reservation or second provider call.
func TestReviewVerdictReaskRechecksAuthority(t *testing.T) {
	h := newReaskHarness(t, true, 2, []reaskAnswer{{content: "Checked.\nVerdict: x\nVERDICT: approve"}, {content: "Checked.\nVERDICT: approve"}}, 1)
	result, err := h.deliver(t, 2)
	bodies, _, replies := h.captured()
	_, bytes := h.reserved(t)
	if err == nil || result.FailureStage != "reask-authorization" || len(bodies) != 2 || bytes != len(bodies[0])+len(bodies[1]) || len(replies) != 1 {
		t.Fatal("re-ask without authority", result, err, len(bodies), bytes)
	}
	// Stopped at the re-ask's authority, not at the response policy: the
	// refused first answer's rule is not the reason (issue #1856).
	if reason := h.reason(t); reason != "uncertain" {
		t.Fatal("stop reason", reason)
	}
}

// ReserveReviewReask itself: only the started call with its own token and
// request identity, within the 1 MiB budget, once per review, never twice on
// the same call, and never after a recorded re-ask.
func TestReserveReviewReaskGuards(t *testing.T) {
	ctx := context.Background()
	h := newReaskHarness(t, true, 3, nil, 0)
	if _, err := h.deliver(t, 1); err != nil {
		t.Fatal(err)
	}
	request := h.request(2).Payload
	call, err := h.db.BeginReviewModelCall(ctx, h.c, h.pod, 2, request)
	if err != nil {
		t.Fatal(err)
	}
	retry := []byte(`{"model":"review-model","messages":[{"role":"user","content":"again"}]}`)
	for name, bad := range map[string]store.ReviewModelCall{
		"token":   func() store.ReviewModelCall { c := call; c.Token = store.NewID(); return c }(),
		"request": func() store.ReviewModelCall { c := call; c.RequestDigest = strings.Repeat("0", 64); return c }(),
		"pod":     func() store.ReviewModelCall { c := call; c.PodUID = store.NewID(); return c }(),
	} {
		if h.db.ReserveReviewReask(ctx, bad, retry) == nil {
			t.Fatal("reserved for a mismatched call", name)
		}
	}
	_, before := h.reserved(t)
	// A balanced review at the 1 MiB input budget (eight full calls, set up
	// by the fixture admin) has no room for a re-ask. The database CHECK on
	// reserved_input_bytes enforces the same bound.
	var sizes [2]int
	if err = h.f.Admin.Pool.QueryRow(`SELECT (SELECT input_bytes FROM review_model_calls WHERE run_id=$1 AND sequence=1),(SELECT input_bytes FROM review_model_calls WHERE run_id=$1 AND sequence=2)`, h.run.ID).Scan(&sizes[0], &sizes[1]); err != nil {
		t.Fatal(err)
	}
	admin := func(query string, args ...any) {
		t.Helper()
		if _, err := h.f.Admin.Pool.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	admin(`UPDATE review_model_calls SET input_bytes=131072 WHERE run_id=$1`, h.run.ID)
	admin(`INSERT INTO review_model_calls(run_id,sequence,token,pod_uid,request_digest,input_bytes,state,response_digest,output_bytes,observation,handed_off_at)
 SELECT $1,s,gen_random_uuid(),$2::uuid,repeat('a',64),131072,'handed-off',repeat('b',64),1,'{}'::bytea,clock_timestamp() FROM generate_series(3,8) s`, h.run.ID, h.pod)
	admin(`UPDATE review_runs SET reserved_input_bytes=1048576 WHERE id=$1`, h.run.ID)
	if err = h.db.ReserveReviewReask(ctx, call, retry); store.ModelRefusalReason(err) != store.RefusalBudgetExhausted {
		t.Fatal("reserved beyond the review input budget, or not refused as budget-exhausted", err)
	}
	admin(`DELETE FROM review_model_calls WHERE run_id=$1 AND sequence>2`, h.run.ID)
	admin(`UPDATE review_model_calls SET input_bytes=CASE sequence WHEN 1 THEN $2::int ELSE $3::int END WHERE run_id=$1`, h.run.ID, sizes[0], sizes[1])
	admin(`UPDATE review_runs SET reserved_input_bytes=$2 WHERE id=$1`, h.run.ID, before)
	if err = h.db.ReserveReviewReask(ctx, call, retry); err != nil {
		t.Fatal("first re-ask", err)
	}
	if _, after := h.reserved(t); after != before+len(retry) {
		t.Fatal("re-ask bytes", after, before)
	}
	// A second reservation on the same started call (a replay, or a re-ask
	// already in flight) is refused.
	if h.db.ReserveReviewReask(ctx, call, retry) == nil {
		t.Fatal("replayed re-ask reserved")
	}
	// A completed call is no longer started.
	observation := []byte(`{"version":"ai-sdlc.review-observation/v1","tools":{"read_file":1},"verdict":"","finalSHA256":"","reask":{"requestSHA256":"` + authority.Digest(retry) + `","firstResponseSHA256":"` + strings.Repeat("1", 64) + `"}}`)
	response := []byte(`{"model":"review-model"}`)
	if err = h.db.CompleteReviewModelCall(ctx, call, response, observation); err != nil {
		t.Fatal(err)
	}
	if h.db.ReserveReviewReask(ctx, call, retry) == nil {
		t.Fatal("reserved on a completed call")
	}
	if err = h.db.AcknowledgeReviewModelCall(ctx, call, authority.Digest(response)); err != nil {
		t.Fatal(err)
	}
	// Once a re-ask is recorded, a later turn of the same review cannot get
	// another, even with the byte balance restored.
	next, err := h.db.BeginReviewModelCall(ctx, h.c, h.pod, 3, h.request(3).Payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.f.Admin.Pool.Exec(`UPDATE review_runs SET reserved_input_bytes=(SELECT SUM(input_bytes) FROM review_model_calls WHERE run_id=$1) WHERE id=$1`, h.run.ID); err != nil {
		t.Fatal(err)
	}
	if h.db.ReserveReviewReask(ctx, next, retry) == nil {
		t.Fatal("a second re-ask in one review was reserved")
	}
}
