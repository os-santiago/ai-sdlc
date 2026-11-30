package execution

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelbroker"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// A reviewer profile with verdictReask lets the broker re-ask one turn whose
// answer broke only the answer format, once per review. The refused answer
// never reaches the worker, the re-sent request is the sent request plus the
// fixed note, its bytes are reserved before dispatch, and the observation
// binds both digests. Without the setting the same answer stops the review.
func TestReviewVerdictReask(t *testing.T) {
	const invalid = "Checked the service.\nVerdict: looks fine"
	type answer struct{ content, tool string }
	for _, tc := range []struct {
		name    string
		reask   bool
		answers []answer // provider answers in order, after the first tool turn
		steps   int
		turns   int // worker turns after the first
		ok      bool
		bodies  int
	}{
		{name: "disabled", reask: false, answers: []answer{{content: invalid}}, steps: 2, turns: 1, ok: false, bodies: 2},
		{name: "final-format", reask: true, answers: []answer{{content: invalid}, {content: "Checked.\nVERDICT: approve"}}, steps: 2, turns: 1, ok: true, bodies: 3},
		{name: "final-tools", reask: true, answers: []answer{{tool: "read_file"}, {content: "Checked.\nVERDICT: request_changes"}}, steps: 2, turns: 1, ok: true, bodies: 3},
		{name: "still-invalid", reask: true, answers: []answer{{content: invalid}, {content: invalid}}, steps: 2, turns: 1, ok: false, bodies: 3},
		{name: "no-flip-to-approve", reask: true, answers: []answer{{content: "Verdict: broken\nVERDICT: request_changes"}, {content: "Checked.\nVERDICT: approve"}}, steps: 2, turns: 1, ok: false, bodies: 3},
		{name: "once-per-review", reask: true, answers: []answer{{content: "Let me check the tests."}, {tool: "read_file"}, {content: invalid}}, steps: 3, turns: 2, ok: false, bodies: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extra := ""
			if tc.reask {
				extra = `,"verdictReask":true`
			}
			profile := []byte(fmt.Sprintf(`{"version":"ai-sdlc.reviewer-profile/v1","model":"review-model","maxSteps":%d,"maxSeconds":90,"maxTokens":2048,"aDevSHA256":"%s"%s}`, tc.steps, strings.Repeat("a", 64), extra))
			f, db, run := reviewJournalFixture(t, authority.Digest(profile))
			c := claimReview(t, db, run)
			pod := startReviewFixture(t, db, c)
			var mu sync.Mutex
			var bodies [][]byte
			var replies []modelmailbox.Envelope
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, e := io.ReadAll(io.LimitReader(r.Body, 131073))
				if e != nil || len(raw) > 131072 {
					w.WriteHeader(400)
					return
				}
				mu.Lock()
				bodies = append(bodies, raw)
				n := len(bodies)
				mu.Unlock()
				a := answer{tool: "read_file"}
				if n > 1 && n-2 < len(tc.answers) {
					a = tc.answers[n-2]
				}
				message := map[string]any{"role": "assistant", "content": a.content}
				finish := "stop"
				if a.tool != "" {
					message["content"] = nil
					message["tool_calls"] = []any{map[string]any{"id": fmt.Sprintf("call-%d", n), "type": "function", "function": map[string]string{"name": a.tool, "arguments": `{"path":"src/a.js"}`}}}
					finish = "tool_calls"
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"model": "review-model", "choices": []any{map[string]any{"index": 0, "finish_reason": finish, "message": message}}})
			}))
			defer server.Close()
			provider, e := modelbroker.NewProvider(modelbroker.ProviderConfig{Endpoint: server.URL + "/v1/chat/completions", BearerToken: strings.Repeat("x", 48), AllowLoopbackHTTP: true})
			if e != nil {
				t.Fatal(e)
			}
			d := modelbroker.ReviewDispatcher{DB: db, Provider: provider, ConfigurationDigest: run.ConfigurationDigest,
				Authority: reviewAuthorityFunc(func(context.Context, store.ReviewRun, store.ReviewClaim) (time.Time, error) { return c.Until, nil }),
				Mailbox: reviewPublisherFunc(func(_ context.Context, envelope modelmailbox.Envelope) error {
					mu.Lock()
					replies = append(replies, envelope)
					mu.Unlock()
					return nil
				}),
			}
			tools := `"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}],"tool_choice":"auto"`
			request := func(sequence uint64) modelmailbox.Envelope {
				raw := []byte(fmt.Sprintf(`{"model":"review-model","max_tokens":2048,%s,"messages":[{"role":"system","content":"Review"},{"role":"user","content":"Inspect source %d"}]}`, tools, sequence))
				return modelmailbox.Envelope{Version: modelmailbox.Version, Kind: "request", Attempt: fmt.Sprintf("%s-1", run.WorkItem), PodUID: pod, Sequence: sequence, RequestSHA256: modelmailbox.Digest(raw), ExpiresAt: time.Now().Add(time.Minute).UnixMilli(), Payload: raw}
			}
			reservedBytes := func() int {
				var n int
				if f.Admin.Pool.QueryRow(`SELECT reserved_input_bytes FROM review_runs WHERE id=$1`, run.ID).Scan(&n) != nil {
					t.Fatal("reserved bytes")
				}
				return n
			}
			if result, err := d.DeliverReview(context.Background(), c, profile, request(1)); err != nil || !result.HandoffConfirmed {
				t.Fatal("first review turn", result, err)
			}
			var result modelbroker.ReviewDelivery
			var err error
			for turn := 2; turn <= tc.turns+1; turn++ {
				result, err = d.DeliverReview(context.Background(), c, profile, request(uint64(turn)))
				if err != nil && turn < tc.turns+1 {
					t.Fatal("intermediate turn", turn, result, err)
				}
			}
			if len(bodies) != tc.bodies {
				t.Fatalf("provider calls %d, want %d", len(bodies), tc.bodies)
			}
			if !tc.ok {
				if err == nil || result.FailureStage != "response-policy" || result.HandoffConfirmed || len(replies) != tc.turns {
					t.Fatal("refused answer not stopped", result, err, len(replies))
				}
				var state string
				if f.Admin.Pool.QueryRow(`SELECT state FROM review_runs WHERE id=$1`, run.ID).Scan(&state) != nil || state != "failed" {
					t.Fatal("refused review not stopped", state)
				}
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
			var delivered struct {
				Choices []struct {
					Message struct{ Content string } `json:"message"`
				} `json:"choices"`
			}
			if json.Unmarshal(replies[1].Payload, &delivered) != nil || len(delivered.Choices) != 1 || !strings.Contains(delivered.Choices[0].Message.Content, "VERDICT: ") || replies[1].RequestSHA256 != request(2).RequestSHA256 {
				t.Fatal("worker did not receive only the re-asked answer")
			}
			evidence, err := db.ReadReviewModelEvidence(context.Background(), c)
			if err != nil || len(evidence) != 2 || evidence[1].RequestDigest != modelmailbox.Digest(bodies[1]) || evidence[1].ResponseDigest != modelmailbox.Digest(replies[1].Payload) {
				t.Fatal("journal identity changed", evidence, err)
			}
			var o modelbroker.ReviewObservation
			if err = json.Unmarshal(evidence[1].Observation, &o); err != nil || o.Verdict == "" || o.Reask == nil || o.Reask.RequestSHA256 != modelmailbox.Digest(bodies[2]) || len(o.Reask.FirstResponseSHA256) != 64 {
				t.Fatal("observation does not bind the re-ask", string(evidence[1].Observation), err)
			}
			if reservedBytes() != len(bodies[0])+len(bodies[1])+len(bodies[2]) {
				t.Fatal("re-ask bytes not reserved", reservedBytes())
			}
			var calls int
			if f.Admin.Pool.QueryRow(`SELECT reserved_calls FROM review_runs WHERE id=$1`, run.ID).Scan(&calls) != nil || calls != 2 {
				t.Fatal("re-ask changed the call budget", calls)
			}
		})
	}
}
