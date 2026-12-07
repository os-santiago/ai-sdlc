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
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelbroker"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// A compressed whole-file read of a file the candidate changed reaches the
// provider with the candidate's changed hunks first, from the verified delta
// the dispatcher holds (issue #1026). The sent request is no larger, the
// journal records what was sent, and the reply still binds the worker's own
// request.
func TestReviewSendsChangedHunksFirstInACompressedRead(t *testing.T) {
	profile := []byte(`{"version":"ai-sdlc.reviewer-profile/v1","model":"review-model","maxSteps":3,"maxSeconds":90,"maxTokens":2048,"aDevSHA256":"` + strings.Repeat("a", 64) + `"}`)
	_, db, run := reviewJournalFixture(t, authority.Digest(profile))
	c := claimReview(t, db, run)
	pod := startReviewFixture(t, db, c)
	var base, changed []string
	for i := 1; i <= 700; i++ {
		line := fmt.Sprintf("  // line %03d of the test class, with filler text to make the file large", i)
		changed = append(changed, line)
		if i == 650 {
			changed = append(changed[:len(changed)-1], "  @Test", "  void findStrongestVillainNotFound() {", "  }")
		}
		base = append(base, line)
	}
	path := "src/test/java/VillainServiceTests.java"
	after := workspacebundle.File{Path: path, Mode: 0644, Data: []byte(strings.Join(changed, "\n"))}
	changes := reviewview.New(workspacebundle.Bundle{Version: workspacebundle.Version, Files: []workspacebundle.File{{Path: path, Mode: 0644, Data: []byte(strings.Join(base, "\n"))}}},
		candidate.Delta{Changes: []candidate.Change{{Path: path, After: &after}}})
	text := string(after.Data) + "\n\n[702 lines total]"
	compressed := text[:5000] + fmt.Sprintf("\n\n[... Tool output compressed: %d chars → 8000 chars to prevent memory saturation ...]\n\n", len(text)) + text[len(text)-3000:]
	if strings.Contains(compressed, "findStrongestVillainNotFound") {
		t.Fatal("fixture: the compressed read shows the change")
	}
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
		message := map[string]any{"role": "assistant", "content": "Inspected source.\nVERDICT: request_changes"}
		finish := "stop"
		if n == 1 {
			message["content"] = nil
			message["tool_calls"] = []any{map[string]any{"id": "call-1", "type": "function", "function": map[string]string{"name": "read_file", "arguments": `{"path":"` + path + `"}`}}}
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
	d := modelbroker.ReviewDispatcher{DB: db, Provider: provider, ConfigurationDigest: run.ConfigurationDigest, Changes: changes,
		Authority: reviewAuthorityFunc(func(context.Context, store.ReviewRun, store.ReviewClaim) (time.Time, error) { return c.Until, nil }),
		Mailbox: reviewPublisherFunc(func(_ context.Context, envelope modelmailbox.Envelope) error {
			mu.Lock()
			replies = append(replies, envelope)
			mu.Unlock()
			return nil
		}),
	}
	envelope := func(sequence uint64, messages ...any) modelmailbox.Envelope {
		raw, _ := json.Marshal(map[string]any{"model": "review-model", "max_tokens": 2048, "messages": messages})
		return modelmailbox.Envelope{Version: modelmailbox.Version, Kind: "request", Attempt: fmt.Sprintf("%s-1", run.WorkItem), PodUID: pod, Sequence: sequence, RequestSHA256: modelmailbox.Digest(raw), ExpiresAt: time.Now().Add(time.Minute).UnixMilli(), Payload: raw}
	}
	system, user := map[string]any{"role": "system", "content": "Review"}, map[string]any{"role": "user", "content": "Inspect source"}
	first := envelope(1, system, user)
	if result, err := d.DeliverReview(context.Background(), c, profile, first); err != nil || !result.HandoffConfirmed {
		t.Fatal("first review turn", result, err)
	}
	second := envelope(2, system, user,
		map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": "call-1", "type": "function", "function": map[string]string{"name": "read_file", "arguments": `{"path":"` + path + `"}`}}}},
		map[string]any{"role": "tool", "tool_call_id": "call-1", "content": compressed})
	if result, err := d.DeliverReview(context.Background(), c, profile, second); err != nil || !result.HandoffConfirmed {
		t.Fatal("second review turn", result, err)
	}
	if len(bodies) != 2 || string(bodies[0]) != string(first.Payload) {
		t.Fatal("a request without a compressed read was changed")
	}
	if len(bodies[1]) > len(second.Payload) {
		t.Fatalf("sent %d bytes, worker sent %d", len(bodies[1]), len(second.Payload))
	}
	var sent struct {
		Messages []struct {
			Content any `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(bodies[1], &sent); err != nil || len(sent.Messages) != 4 {
		t.Fatal("sent request is not the same conversation", err)
	}
	view, _ := sent.Messages[3].Content.(string)
	hunk := strings.Index(view, "+   651|   void findStrongestVillainNotFound() {")
	if !strings.HasPrefix(view, `[ai-sdlc: the file "`+path+`" is larger than the read output limit`) || hunk < 0 || hunk > strings.Index(view, "line 001 of the test class") {
		t.Fatalf("compressed read not sent with the changed hunk first: %.1500s", view)
	}
	evidence, err := db.ReadReviewModelEvidence(context.Background(), c)
	if err != nil || len(evidence) != 2 || evidence[1].RequestDigest != modelmailbox.Digest(bodies[1]) || evidence[1].InputBytes != len(bodies[1]) {
		t.Fatal("journal does not record the sent request", evidence, err)
	}
	if len(replies) != 2 || replies[1].RequestSHA256 != second.RequestSHA256 {
		t.Fatal("reply no longer binds the worker's request")
	}
}
