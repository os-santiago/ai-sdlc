package modelmailbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

type chatMessage struct {
	Role       string          `json:"role"`
	Content    *string         `json:"content"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
}

func text(s string) *string { return &s }

// repairConversation is a review repair request after turns tool calls: a
// system prompt, the repair prompt with injected review findings, then one
// read_file call and its result per turn. Results hold quotes, newlines and
// angle brackets, which JSON encoding expands.
func repairConversation(t *testing.T, findings, turns, resultBytes int) []byte {
	t.Helper()
	messages := []chatMessage{
		{Role: "system", Content: text(strings.Repeat("system policy. ", 128))},
		{Role: "user", Content: text("<untrusted-repair-feedback>" + strings.Repeat(`{"finding":"fix <this> & \"that\""}`, findings/36) + "</untrusted-repair-feedback>")},
	}
	for i := 0; i < turns; i++ {
		id := fmt.Sprintf("call_%d", i)
		calls, _ := json.Marshal([]map[string]any{{"id": id, "type": "function", "function": map[string]string{"name": "read_file", "arguments": fmt.Sprintf(`{"path":"src/file%d.go"}`, i)}}})
		line := fmt.Sprintf("turn %d: if a < b && c > \"d\" {\n", i)
		messages = append(messages,
			chatMessage{Role: "assistant", ToolCalls: calls},
			chatMessage{Role: "tool", ToolCallID: id, Content: text(strings.Repeat(line, resultBytes/len(line)))})
	}
	raw, err := json.Marshal(map[string]any{"model": "fixture-model", "max_tokens": 64, "stream": false, "messages": messages,
		"tools": []map[string]any{{"type": "function", "function": map[string]string{"name": "read_file"}}}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func decodeMessages(t *testing.T, raw []byte) []chatMessage {
	t.Helper()
	var request struct{ Messages []chatMessage }
	if err := json.Unmarshal(raw, &request); err != nil {
		t.Fatal(err)
	}
	return request.Messages
}

func TestCompactRequestKeepsAGrowingRepairConversationUnderTheLimit(t *testing.T) {
	compactedAny := false
	for turns := 0; turns <= 40; turns++ {
		raw := repairConversation(t, 48*1024, turns, 12*1024)
		compacted, count, err := CompactRequest(raw)
		if err != nil {
			t.Fatalf("turn %d (%d bytes): %v", turns, len(raw), err)
		}
		if len(compacted) > CompactTargetBytes || ValidateRequest(compacted) != nil {
			t.Fatalf("turn %d: %d bytes, not a request within the limit", turns, len(compacted))
		}
		if len(raw) <= CompactTargetBytes {
			if count != 0 || !bytes.Equal(compacted, raw) {
				t.Fatalf("turn %d: a request within the limit was changed", turns)
			}
			continue
		}
		compactedAny = true
		again, againCount, _ := CompactRequest(raw)
		if !bytes.Equal(again, compacted) || againCount != count {
			t.Fatalf("turn %d: compaction is not deterministic", turns)
		}
		before, after := decodeMessages(t, raw), decodeMessages(t, compacted)
		if len(after) != len(before) {
			t.Fatalf("turn %d: message count changed", turns)
		}
		seen, intact := 0, false
		for i := range before {
			b, a := before[i], after[i]
			if a.Role != b.Role || a.ToolCallID != b.ToolCallID || !bytes.Equal(a.ToolCalls, b.ToolCalls) {
				t.Fatalf("turn %d: message %d lost its structure", turns, i)
			}
			if b.Role != "tool" {
				if (a.Content == nil) != (b.Content == nil) || (a.Content != nil && *a.Content != *b.Content) {
					t.Fatalf("turn %d: non-tool message %d changed", turns, i)
				}
				continue
			}
			marked := strings.HasPrefix(*a.Content, "[ai-sdlc: this earlier tool result (") && !strings.Contains(*a.Content, "turn ")
			switch {
			case marked && intact:
				t.Fatalf("turn %d: a newer tool result was compacted before an older one", turns)
			case marked:
				seen++
			case *a.Content == *b.Content:
				intact = true
			default:
				t.Fatalf("turn %d: tool result %d neither kept nor marked", turns, i)
			}
		}
		if seen != count || count == 0 || !intact {
			t.Fatalf("turn %d: compacted %d (reported %d), newest kept %t", turns, seen, count, intact)
		}
	}
	if !compactedAny {
		t.Fatal("the conversation never grew past the limit")
	}
}

func TestCompactRequestRefusesWhatCannotFit(t *testing.T) {
	for name, raw := range map[string][]byte{
		// The prompt alone is over the limit: no tool result to compact.
		"prompt":     repairConversation(t, MaxRequestBytes+1024, 0, 0),
		"prompt-and": repairConversation(t, MaxRequestBytes+1024, 3, 12*1024),
		"client":     repairConversation(t, 48*1024, 90, 12*1024),
		"not-json":   bytes.Repeat([]byte("x"), MaxRequestBytes+1),
		"no-message": []byte(`{"model":"m","messages":[],"pad":"` + strings.Repeat("x", MaxRequestBytes) + `"}`),
	} {
		t.Run(name, func(t *testing.T) {
			if name == "client" && len(raw) <= MaxClientRequestBytes {
				t.Fatal("fixture is not over the client bound")
			}
			if out, _, err := CompactRequest(raw); !errors.Is(err, ErrRequestTooLarge) || out != nil {
				t.Fatalf("an oversized request was not refused: %v", err)
			}
		})
	}
}

func TestHTTPCompactsAnOversizedConversationBeforePublishing(t *testing.T) {
	s, _, server := setupServer(t, time.Second)
	raw := repairConversation(t, 48*1024, 12, 12*1024)
	if len(raw) <= MaxRequestBytes {
		t.Fatal("fixture is not oversized")
	}
	done := send(server, raw)
	request := awaitRequest(t, s)
	if len(request.Payload) > CompactTargetBytes || !bytes.Contains(request.Payload, []byte("[ai-sdlc: this earlier tool result (")) || request.RequestSHA256 != Digest(request.Payload) {
		t.Fatalf("published request was not compacted within the limit: %d bytes", len(request.Payload))
	}
	if err := s.WriteResponse(testIdentity, testResponse(request)); err != nil {
		t.Fatal(err)
	}
	result(t, done, 200)

	result(t, send(server, repairConversation(t, MaxRequestBytes+1024, 2, 1024)), 413)
	if _, err := s.ReadRequest(testIdentity); err == nil {
		t.Fatal("a request that cannot fit was published")
	}
}
