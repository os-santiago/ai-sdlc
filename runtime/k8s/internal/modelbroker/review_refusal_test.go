package modelbroker

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewresult"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// toolAnswer is a tool answer with the given calls ({name, arguments}) and
// optional text, shaped like the model gateway's normalized answer.
func toolAnswer(text *string, calls ...[2]string) []byte {
	var list []any
	for i, c := range calls {
		list = append(list, map[string]any{"id": "call_" + strings.Repeat("a", 32) + "_" + string(rune('0'+i)), "type": "function", "function": map[string]string{"name": c[0], "arguments": c[1]}})
	}
	var content any
	if text != nil {
		content = *text
	}
	raw, _ := json.Marshal(map[string]any{"model": "review-model", "choices": []any{map[string]any{"index": 0, "finish_reason": "tool_calls", "message": map[string]any{"role": "assistant", "content": content, "tool_calls": list}}}})
	return raw
}

func ptr(s string) *string { return &s }

// Issue #1856: every refusal of a review answer names the rule that refused
// it, from a closed set. Only a verdict rule is a format refusal (re-ask
// eligible), every refusal is still an ErrRejected, and the error names the
// rule only, never the answer.
func TestReviewAnswerRefusalNamesItsRule(t *testing.T) {
	read := [2]string{"read_file", `{"path":"src/a.go"}`}
	for _, tc := range []struct {
		name string
		raw  []byte
		rule string
	}{
		{"oversized", []byte(`{"model":"review-model","pad":"` + strings.Repeat("x", 32768) + `"}`), RefusalEnvelope},
		{"not json", []byte("{"), RefusalEnvelope},
		{"duplicate key", []byte(`{"model":"review-model","model":"review-model","choices":[]}`), RefusalEnvelope},
		{"two choices", []byte(`{"model":"review-model","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"x"}},{"index":1,"finish_reason":"stop","message":{"role":"assistant","content":"y"}}]}`), RefusalEnvelope},
		{"unknown message field", []byte(`{"model":"review-model","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"Checked.\nVERDICT: approve","refusal":null}}]}`), RefusalEnvelope},
		{"null content", []byte(strings.Replace(string(reviewResponse("", "", "x")), `"x"`, `null`, 1)), RefusalEnvelope},
		{"other model", []byte(strings.Replace(string(reviewResponse("", "", "Checked.\nVERDICT: approve")), "review-model", "other", 1)), RefusalServedModel},
		{"truncated text", []byte(strings.Replace(string(reviewResponse("", "", "Checked.")), `"stop"`, `"length"`, 1)), RefusalFinishReason},
		{"tools finished stop", []byte(strings.Replace(string(toolAnswer(nil, read)), `"finish_reason":"tool_calls"`, `"finish_reason":"stop"`, 1)), RefusalFinishReason},
		{"five calls", toolAnswer(nil, read, read, read, read, read), RefusalToolCount},
		{"verdict beside tools", toolAnswer(ptr("Before my verdict: one more file."), read), RefusalToolText},
		{"long text beside tools", toolAnswer(ptr(strings.Repeat("a", 4000)), read), RefusalToolText},
		{"bad id", []byte(strings.Replace(string(reviewResponse("read_file", `{"path":"a"}`, "")), `"call-1"`, `"call 1"`, 1)), RefusalToolID},
		{"shell", reviewResponse("run_shell", `{"command":"true"}`, ""), RefusalToolOutsideSurface},
		{"write", reviewResponse("write_file", `{"path":"a","content":"b"}`, ""), RefusalToolOutsideSurface},
		{"search root path", reviewResponse("search_text", `{"pattern":"x","path":"."}`, ""), RefusalToolArguments},
		{"search without path", reviewResponse("search_text", `{"pattern":"x"}`, ""), RefusalToolArguments},
		{"trailing slash", reviewResponse("list_dir", `{"path":"deploy/"}`, ""), RefusalToolArguments},
		{"empty", reviewResponse("", "", ""), reviewresult.VerdictLength},
		{"carriage return", reviewResponse("", "", "Checked.\r\nVERDICT: approve"), reviewresult.VerdictControlCharacter},
		{"indented fence", reviewResponse("", "", "  ```go\nx\n  ```\nVERDICT: approve"), reviewresult.VerdictFence},
		{"no verdict", reviewResponse("", "", "Let me also check the tests."), reviewresult.VerdictMarkerCount},
		{"two markers", reviewResponse("", "", "Verdict: fine\nVERDICT: approve"), reviewresult.VerdictMarkerCount},
		{"html", reviewResponse("", "", "<details>\nVERDICT: approve"), reviewresult.VerdictHTML},
		{"bold verdict", reviewResponse("", "", "Checked.\n**VERDICT: approve**"), reviewresult.VerdictLastLine},
		{"dashed verdict", reviewResponse("", "", "Checked.\nVERDICT: approve — the work is complete and correct"), reviewresult.VerdictLastLine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, format, err := observeReviewResponse(tc.raw, "review-model")
			var rule ResponseRefusal
			if !errors.As(err, &rule) || string(rule) != tc.rule || !errors.Is(err, ErrRejected) || o.Version != "" {
				t.Fatalf("rule %q (%v), want %q", rule, err, tc.rule)
			}
			if format != slices.Contains(reviewresult.VerdictRefusals, tc.rule) {
				t.Fatal("format refusal", format)
			}
			if err.Error() != "review answer refused: "+tc.rule {
				t.Fatalf("error text %q", err.Error())
			}
			if _, e := ObserveReviewResponse(tc.raw, "review-model"); e == nil {
				t.Fatal("public policy accepted a refused answer")
			}
		})
	}
}

// The rules are a closed set the store admits as response-policy-<rule>
// review stop reasons (migration 0109), every named constant is in it, and
// the verdict rules are reviewresult's.
func TestResponseRefusalsAreTheStoreSet(t *testing.T) {
	if !slices.Equal(ResponseRefusals, store.ReviewResponsePolicyRefusals) {
		t.Fatalf("broker %v, store %v", ResponseRefusals, store.ReviewResponsePolicyRefusals)
	}
	for _, rule := range append([]string{RefusalEnvelope, RefusalServedModel, RefusalFinishReason, RefusalToolCount, RefusalToolText, RefusalToolID, RefusalToolOutsideSurface,
		RefusalToolArguments, RefusalFencedVerdictToolFinal, RefusalVerdictOnFirstTurn, RefusalReaskApproval, RefusalReaskRequest, RefusalForcedRequest, RefusalObservationEncoding},
		reviewresult.VerdictRefusals...) {
		if store.ReviewResponsePolicyReason(rule) != "response-policy-"+rule || store.ReviewResponsePolicyRefusal("response-policy-"+rule) != rule {
			t.Fatal("rule not admitted", rule)
		}
	}
	if len(ResponseRefusals) != 20 || store.ReviewResponsePolicyReason("VERDICT: approve") != "" || store.ReviewResponsePolicyReason("") != "" ||
		store.ReviewResponsePolicyRefusal("response-policy-free text") != "" || store.ReviewResponsePolicyRefusal("uncertain") != "" {
		t.Fatal("closed set leaks")
	}
}

// The answer text cannot choose the recorded rule: an answer whose text is a
// rule name is refused by the rule that actually fired.
func TestRefusalRuleIgnoresAnswerText(t *testing.T) {
	for _, text := range []string{"tool-arguments", "response-policy-envelope", "refusal=served-model"} {
		_, _, err := observeReviewResponse(reviewResponse("", "", text), "review-model")
		var rule ResponseRefusal
		if !errors.As(err, &rule) || rule != ResponseRefusal(reviewresult.VerdictMarkerCount) {
			t.Fatal(text, err)
		}
	}
}

// Sonnet-shaped answers (claude-sonnet-5-5 through the OpenAI-compatible
// gateway, issue #1856; synthetic text with the observed shape): read turns
// with up to four calls and empty content, and a final review in Markdown
// bullets with inline code and bold labels that ends with the bare verdict
// line. Each is accepted exactly as before; the observed tool argument
// shapes (paths, a glob search) pass the read rules.
func TestSonnetShapedReviewAnswersAreAccepted(t *testing.T) {
	empty := ""
	for _, raw := range [][]byte{
		toolAnswer(&empty, [2]string{"read_file", `{"path": "deploy/client-update/cpeer-update.sh"}`}, [2]string{"read_file", `{"path": "deploy/client-update/cpeer-update.timer"}`},
			[2]string{"read_file", `{"path": "deploy/client-update/cpeer-update.service"}`}, [2]string{"search_text", `{"pattern": "def test_", "path": "tests/test_client_update.py"}`}),
		toolAnswer(&empty, [2]string{"search_text", `{"pattern": "cpeer-update", "glob": "**/*.py"}`}, [2]string{"list_dir", `{"path": "src/context_peer"}`}),
	} {
		o, format, err := observeReviewResponse(raw, "review-model")
		if err != nil || format || o.Verdict != "" || reviewToolCalls(o) < 2 {
			t.Fatal("read turn", o, err)
		}
	}
	for verdict, text := range map[string]string{
		"approve":         "I read `greet.go` and `greet_test.go`. I didn't run anything, as instructed.\n\n- **Criterion 1:** `Farewell(\"Ana\")` returns \"Goodbye, Ana!\".\n- **Criterion 2:** `Farewell(\"\")` returns \"Goodbye!\".\n- **Criterion 3:** `TestFarewell` covers both cases.\n\nI found no defects.\n\nVERDICT: approve",
		"request_changes": "FINDING criterion=1 category=criterion-unmet severity=blocking\n\n**Criterion 1.** The gate reads only the first check run per name, so a re-run that failed later is ignored.\n\n- `cpeer-update.sh` line 21: `head -n1` keeps the oldest run.\n\nVERDICT: request_changes",
	} {
		o, format, err := observeReviewResponse(reviewResponse("", "", text), "review-model")
		if err != nil || format || o.Verdict != verdict {
			t.Fatal(verdict, o, err)
		}
	}
}
