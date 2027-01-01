package modelbroker

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// The forced verdict request is the sent request as a last turn: tool
// definitions kept, tool_choice "none", and only the fixed note appended.
func TestForcedVerdictPayloadAppendsOnlyTheFixedNote(t *testing.T) {
	sent := []byte(`{"model":"m","max_tokens":64,"tool_choice":"auto","tools":[{"type":"function","function":{"name":"read_file"}}],"messages":[{"role":"user","content":"a <b> & c"}]}`)
	forced, err := forcedVerdictPayload(sent)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(forced, &fields); err != nil || string(fields["tool_choice"]) != `"none"` || string(fields["tools"]) != `[{"type":"function","function":{"name":"read_file"}}]` || string(fields["model"]) != `"m"` || string(fields["max_tokens"]) != "64" || len(fields) != 5 {
		t.Fatalf("other fields changed: %s", forced)
	}
	var messages []json.RawMessage
	if err = json.Unmarshal(fields["messages"], &messages); err != nil || len(messages) != 2 || string(messages[0]) != `{"role":"user","content":"a <b> & c"}` {
		t.Fatalf("messages changed: %s", forced)
	}
	var note struct{ Role, Content string }
	if json.Unmarshal(messages[1], &note) != nil || note.Role != "user" || note.Content != ReviewForcedVerdictNote {
		t.Fatalf("forced verdict note missing: %s", messages[1])
	}
	// Deterministic: the same request always yields the same bytes.
	again, _ := forcedVerdictPayload(sent)
	if string(again) != string(forced) {
		t.Fatal("forced verdict payload is not deterministic")
	}
	// The final turn keeps its own note.
	final, err := finalReviewTurnPayload(sent)
	if err != nil || !strings.Contains(string(final), ReviewFinalTurnNote) || strings.Contains(string(final), ReviewForcedVerdictNote) {
		t.Fatalf("final turn payload changed: %s", final)
	}
	for _, bad := range []string{`{"model":"m","model":"n","messages":[{"role":"user"}]}`, `{"model":"m","messages":[]}`, `{"model":"m"}`, `[]`} {
		if _, err = forcedVerdictPayload([]byte(bad)); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}

// The forced verdict note restates the parser's rules, carries no request
// content, and is quoted by the documentation.
func TestReviewForcedVerdictNoteNamesTheVerdictRules(t *testing.T) {
	for _, rule := range []string{"Return your verdict now from what you have read", "no tools remain", "VERDICT: approve", "VERDICT: request_changes", "no code fences", `"<"`, "only once"} {
		if !strings.Contains(ReviewForcedVerdictNote, rule) {
			t.Fatal("note lacks", rule)
		}
	}
	doc, err := os.ReadFile("../../../../docs/operations/review-model-guard.md")
	if err != nil || !strings.Contains(string(doc), ReviewForcedVerdictNote) || !strings.Contains(string(doc), ReviewBudgetExhausted) {
		t.Fatal("documentation does not quote ReviewForcedVerdictNote or name the stop reason", err)
	}
}

func TestReviewToolCallsAndFences(t *testing.T) {
	if reviewToolCalls(ReviewObservation{Tools: map[string]int{"read_file": 3, "search_text": 1}}) != 4 || reviewToolCalls(ReviewObservation{}) != 0 {
		t.Fatal("tool call count")
	}
	for text, want := range map[string]bool{
		"Checked.\nVERDICT: approve":                 false,
		"Checked.\n```\ncode\n```\nVERDICT: approve": true,
		"Checked.\n~~~\ncode\n~~~\nVERDICT: approve": true,
		"Checked `x`.\nVERDICT: approve":             false,
	} {
		if answerHasFence(reviewResponse("", "", text)) != want {
			t.Errorf("%q: fence %v", text, !want)
		}
	}
	if answerHasFence(reviewResponse("read_file", `{"path":"a"}`, "")) || answerHasFence([]byte("{")) {
		t.Fatal("a tool proposal or invalid response has no fenced answer")
	}
}
