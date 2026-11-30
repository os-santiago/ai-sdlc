package modelbroker

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// Only a well-formed text answer whose verdict format is invalid counts as a
// format refusal; every other refusal stays a plain policy refusal.
func TestReviewFormatRefusalIsNarrow(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  []byte
		want bool
	}{
		{"no verdict", reviewResponse("", "", "Let me also check the tests."), true},
		{"two verdict markers", reviewResponse("", "", "Verdict: fine\nVERDICT: approve"), true},
		{"fenced block", reviewResponse("", "", "  ```java\nx\n  ```\nVERDICT: approve"), true},
		{"html line", reviewResponse("", "", "<dependency>\nVERDICT: approve"), true},
		{"valid verdict", reviewResponse("", "", "Checked.\nVERDICT: approve"), false},
		{"valid tools", reviewResponse("read_file", `{"path":"a"}`, ""), false},
		{"unsafe tool", reviewResponse("run_shell", `{"command":"true"}`, ""), false},
		{"other model", []byte(strings.Replace(string(reviewResponse("", "", "x")), "review-model", "other", 1)), false},
		{"truncated", []byte(strings.Replace(string(reviewResponse("", "", "x")), `"stop"`, `"length"`, 1)), false},
		{"null content", []byte(strings.Replace(string(reviewResponse("", "", "x")), `"x"`, `null`, 1)), false},
		{"not json", []byte("{"), false},
	} {
		o, format, err := observeReviewResponse(tc.raw, "review-model")
		if format != tc.want || (format && (err == nil || o.Version != "")) {
			t.Fatal(tc.name, format, o, err)
		}
		// The public policy is unchanged: a format refusal is still a refusal.
		if _, e := ObserveReviewResponse(tc.raw, "review-model"); (e == nil) != (err == nil) {
			t.Fatal(tc.name, "public policy diverged", e, err)
		}
	}
}

func TestReviewReaskPayloadAppendsOnlyTheFixedNote(t *testing.T) {
	sent := []byte(`{"model":"m","max_tokens":64,"tool_choice":"none","tools":[{"type":"function","function":{"name":"read_file"}}],"messages":[{"role":"user","content":"a <b> & c"},{"role":"user","content":"` + ReviewFinalTurnNote + `"}]}`)
	retry, err := reviewReaskPayload(sent)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(retry, &fields); err != nil || string(fields["tool_choice"]) != `"none"` || string(fields["tools"]) != `[{"type":"function","function":{"name":"read_file"}}]` || string(fields["model"]) != `"m"` || string(fields["max_tokens"]) != "64" || len(fields) != 5 {
		t.Fatalf("other fields changed: %s", retry)
	}
	var messages []json.RawMessage
	if err = json.Unmarshal(fields["messages"], &messages); err != nil || len(messages) != 3 || string(messages[0]) != `{"role":"user","content":"a <b> & c"}` {
		t.Fatalf("messages changed: %s", retry)
	}
	var note struct{ Role, Content string }
	if json.Unmarshal(messages[2], &note) != nil || note.Role != "user" || note.Content != ReviewReaskNote {
		t.Fatalf("re-ask note missing: %s", messages[2])
	}
	for _, bad := range []string{`{"model":"m","model":"n","messages":[{"role":"user"}]}`, `{"model":"m","messages":[]}`, `{"model":"m"}`, `[]`} {
		if _, err = reviewReaskPayload([]byte(bad)); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}

// Only an answer whose last verdict-like line is unambiguously an approval,
// with no negative wording anywhere, may be followed by a re-asked approval.
func TestFirstAnswerApprovesOnlyWhenUnambiguous(t *testing.T) {
	approves := map[string]bool{
		"Checked.\nVerdict: fine\nVERDICT: approve":           true,
		"Checked.\n**VERDICT: approve**":                      true,
		"Checked.\nVERDICT: **APPROVE**":                      true,
		"Checked.\n```\nVERDICT: approve\n```":                true,
		"Checked.\n> verdict: Approved.":                      true,
		"Checked.\n`VERDICT: approve`":                        true,
		"Checked.\nVERDICT: request_changes":                  false,
		"Checked.\nVERDICT: request changes":                  false,
		"Checked.\nVERDICT: REQUEST-CHANGES":                  false,
		"Checked.\nVERDICT: Request/Changes":                  false,
		"Checked.\n**VERDICT: reject**":                       false,
		"Checked.\nVerdict: changes requested":                false,
		"Checked.\nVERDICT: deny":                             false,
		"Checked.\nVERDICT: blocked":                          false,
		"Checked.\nVERDICT: not approved":                     false,
		"I would not approve this.\nVERDICT: approve":         false,
		"Requested changes are missing.\nVERDICT: approve":    false,
		"This rejects null input.\nVERDICT: approve":          false,
		"Checked.\nVERDICT: approve\nThe verdict may change.": false,
		"Checked, no verdict line here.":                      false,
		"Checked.\nVERDICT: approve with nits":                false,
		"Checked.\n~~old note~~\nVERDICT: approve":            false,
		"Checked.\n~~old\nVERDICT: approve\nfin~~":            false,
		"Checked.\nVERDICT: approve\nActually, wait.":         false,
		"Checked.\nVERDICT: approve\n\n```\n":                 true,
		"Checked.\n~~VERDICT: approve~~":                      false,
		"":                                                    false,
	}
	for text, want := range approves {
		if got := firstAnswerApproves(reviewResponse("", "", text)); got != want {
			t.Errorf("%q: %v, want %v", text, got, want)
		}
	}
	for _, raw := range [][]byte{reviewResponse("read_file", `{"path":"a"}`, ""), []byte("{"), []byte(`{"choices":[]}`)} {
		if firstAnswerApproves(raw) {
			t.Errorf("%s may approve", raw)
		}
	}
}

// The re-ask note restates the parser's own rules; keep it in step with them
// and with the documentation.
func TestReviewReaskNoteNamesTheVerdictRules(t *testing.T) {
	for _, rule := range []string{"VERDICT: approve", "VERDICT: request_changes", "no code fences", `"<"`, "only once"} {
		if !strings.Contains(ReviewReaskNote, rule) {
			t.Fatal("note lacks", rule)
		}
	}
	doc, err := os.ReadFile("../../../../docs/operations/review-model-guard.md")
	if err != nil || !strings.Contains(string(doc), ReviewReaskNote) {
		t.Fatal("documentation does not quote ReviewReaskNote", err)
	}
}
