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
	retry, err := reviewReaskPayload(sent, ReviewReaskNote)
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
		if _, err = reviewReaskPayload([]byte(bad), ReviewReaskNote); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}

// Only an answer whose last verdict-like line is unambiguously an approval,
// with no negative wording anywhere, may be followed by a re-asked approval.
func TestFirstAnswerApprovesOnlyWhenUnambiguous(t *testing.T) {
	approves := map[string]bool{
		"Checked.\nVerdict: fine\nVERDICT: approve":           false,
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

// More than one verdict-like line refuses, homoglyphs, full-width letters and
// invisible characters included, and so does every new negative marker.
func TestFirstAnswerApprovesRefusesSecondVerdictsAndNegations(t *testing.T) {
	approves := map[string]bool{
		"My verdict follows.\nVERDICT: approve":                            false,
		"Checked.\nVERDICT: approve\n```\nVERDICT: approve\n```":           false,
		"V\u0415RDICT: r\u0435quest_changes\nVERDICT: approve":             false,
		"ver\u200bdict: r\u0435quest_changes\nVERDICT: approve":            false,
		"\uff56\uff45\uff52\uff44\uff49\uff43\uff54: no\nVERDICT: approve": false,
		"Checked.\nVERDICT: \u0430pprove":                                  false,
		"Checked.\nVERD\u0130CT: approve":                                  false,
		"Checked.\n```\nVERD\u0130CT: approve\n```":                        false,
		"Checked.\nVERDICT: approve\u0301":                                 false,
		"I don't approve of the naming.\nVERDICT: approve":                 false,
		"I can\u2019t approve the retry loop yet.\nVERDICT: approve":       false,
		"Two changes are required.\nVERDICT: approve":                      false,
		"Changes required in the test.\nVERDICT: approve":                  false,
		"The NPE must be fixed before merge.\nVERDICT: approve":            false,
		"You must fix the flaky test.\nVERDICT: approve":                   false,
		"The retry needs to be fixed.\nVERDICT: approve":                   false,
		"Do not merge yet.\nVERDICT: approve":                              false,
		"Please don\u2019t merge this.\nVERDICT: approve":                  false,
		// A bare heading or label is not a second verdict; two values are.
		"## Verdict\n\n**VERDICT: approve**":      true,
		"### Verdict\n```\nVERDICT: approve\n```": true,
		"**Verdict**\nverdict: approve":           true,
		"> **Verdict**\nverdict: approve":         true,
		"## Verdict: fine\n\nVERDICT: approve":    false,
		"**Verdict:**\nverdict: approve":          false,
		"## Vérdict\nVERDICT: approve":            false,
		// Code that names a verdict is not a verdict line; a fenced verdict
		// statement is.
		"Checked.\n```go\nverdict := check(input)\nif verdict == nil {}\n```\nVERDICT: approve": true,
		"Checked.\n```java\nVerdict verdict = Verdict.of(x);\n```\nVERDICT: approve":            true,
		"Verdict: fine\n```\nVERDICT = approve\n```":                                            false,
		"V\u00e9rdict: fine\n```\nVERDICT = approve\n```":                                       false,
		"Checked.\n```py\nverdict = check(x)\n```\nVERDICT: approve":                            true,
		"Checked.\n```\nverdict: maybe\n```\nVERDICT: approve":                                  false,
		"Checked.\n```\nverdict = reject\n```\nVERDICT: approve":                                false, // negatives in that block are scanned
		"Checked.\nverdict := check(input)\nVERDICT: approve":                                   false, // outside a fence every mention counts
		"Checked.\n```\nVERD\u0130CT = approve\n```":                                            false,
		// Non-ASCII prose elsewhere does not refuse.
		"\u4ee3\u7801\u5f88\u597d\uff0c\u6d4b\u8bd5\u901a\u8fc7\u3002\nVERDICT: approve":                                                                                                                        true,
		"\u0412\u0441\u0451 \u0445\u043e\u0440\u043e\u0448\u043e, \u0432\u0435\u0440\u0434\u0438\u043a\u0442 \u043f\u043e\u043b\u043e\u0436\u0438\u0442\u0435\u043b\u044c\u043d\u044b\u0439.\nVERDICT: approve": true,
		"\u7ed3\u8bba VERDICT: approve":                                     false,
		"Checked, the required changes are all in place.\nVERDICT: approve": true,
		"Checked; caf\u00e9 is spelled right.\nVERDICT: approve":            true,
	}
	for text, want := range approves {
		if got := firstAnswerApproves(reviewResponse("", "", text)); got != want {
			t.Errorf("%q: %v, want %v", text, got, want)
		}
	}
	for line, want := range map[string]bool{"verdict: approve": true, "v\u0435rdict": true, "ver\u200bdict": true, "ver\u0301dict": true,
		"\uff56\uff45\uff52\uff44\uff49\uff43\uff54": true, "v\u0435r\u0434i\u0441t": true, "\u0432\u0435\u0440\u0434i\u0441t": false,
		"\u0432\u0435\u0440\u0434\u0438\u043a\u0442": false, "\u8fd9\u662f\u4e00\u4e2a\u5f88\u597d\u7684\u6539\u52a8": false, "verdic": false, "ver dict": false, "vexdict": false, "ve\u2014dict": false} {
		if verdictMention(line) != want {
			t.Errorf("verdictMention(%q) != %v", line, want)
		}
	}
	for line, want := range map[string]bool{"verdict: approve": false, "verdict: \u0430pprove": true, "verdict: approve \u2705": false, "\uff56": true} {
		if hasNonASCIILetter(line) != want {
			t.Errorf("hasNonASCIILetter(%q) != %v", line, want)
		}
	}
}

// Negative wording inside a properly fenced code block is quoted code, not
// the reviewer's opinion: only the negative scan skips it. Everywhere the
// code is not unambiguously fenced the scan stays strict.
func TestFirstAnswerApprovesIgnoresNegativesOnlyInProperFences(t *testing.T) {
	code := "@Blocking\nBlockingQueue<String> queue;\npromise.reject();\nthrow new ForbiddenException(\"access denied\");"
	approves := map[string]bool{
		"Checked.\n```java\n" + code + "\n```\nVERDICT: approve":                        true,
		"Checked.\n````\n" + code + "\n   ```\n`````\nVERDICT: approve":                 true,
		"Checked.\n   ````\n" + code + "\n```\n`````\nVERDICT: approve":                 false, // an indented opener is not a fence here
		"- Item:\n  ```java\n  " + code + "\n  ```\nVERDICT: approve":                   false, // a fence in a list item
		"Checked.\n```java\n" + code + "\n```\n```\nreject()\n```\nVERDICT: approve":    true,
		"Checked.\n```java\n" + code + "\nVERDICT: approve":                             false, // unclosed
		"Checked.\n````\nx\n```java\n" + code + "\n```\nVERDICT: approve":               false, // nothing after an unclosed fence is skipped
		"Checked.\n````\n" + code + "\n```\nVERDICT: approve":                           false, // short closing fence
		"Checked.\n```java\n" + code + "\n    ```\nVERDICT: approve":                    false, // a closing fence indented four spaces is code
		"Checked.\n```java\n" + code + "\n``` ok\nVERDICT: approve":                     false, // text after the closing fence
		"Checked.\n``` `java`\n" + code + "\n```\nVERDICT: approve":                     false, // backtick in the info string
		"Checked.\n    ```\n" + code + "\n    ```\nVERDICT: approve":                    false, // indented code, not a fence
		"Checked.\n\t```\n" + code + "\n\t```\nVERDICT: approve":                        false,
		"Checked.\n> ```\n> " + code + "\n> ```\nVERDICT: approve":                      false, // quoted fence
		"Checked.\n```reject\nx\n```\nVERDICT: approve":                                 false, // the fence line itself is scanned
		"Changes needed.\n```\nreject\n```\n```\nVERDICT: approve\n```":                 false, // a fenced verdict skips no block
		"Checked.\n```java\n" + code + "\n```\n```\nVERDICT: approve\n```":              false,
		"```\nI reject this.\nVERDICT: approve\n```":                                    false, // a block with the verdict is scanned
		"This blocks the release.\n```java\nx\n```\nVERDICT: approve":                   false, // prose outside the block
		"Checked.\n```java\n" + code + "\n```\nI won't approve this.\nVERDICT: approve": false,
		"Checked `reject()`.\nVERDICT: approve":                                         false, // inline code is not a fence
	}
	for text, want := range approves {
		if got := firstAnswerApproves(reviewResponse("", "", text)); got != want {
			t.Errorf("%q: %v, want %v", text, got, want)
		}
	}
	// When a block holds a verdict-like line nothing is skipped, so no
	// closing fence can open a block that would hide the prose after it.
	text := "```\nverdict: x\n```\ni reject this.\n```\ncode\n```"
	lines := strings.Split(text, "\n")
	if got := proseOutsideCodeFences(lines, fencedLines(lines)); got != text {
		t.Errorf("fence pairing: %q", got)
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

// Residual bypasses from the #891 re-audit (#895): each refuses, while the
// clear approvals around them (headings, quoted code, non-ASCII prose) still
// approve.
func TestFirstAnswerApprovesClosesReauditBypasses(t *testing.T) {
	approves := map[string]bool{
		// N1: inside a fence, any mention followed by a separator and a value
		// is a verdict.
		"```\nOverall verdict: incomplete\n```\n**VERDICT: approve**":                                                                      false,
		"```\nMy verdict: incomplete\n```\nVERDICT: approve":                                                                               false,
		"```\nVerdict - incomplete\n```\nVERDICT: approve":                                                                                 false,
		"```\nVerdict \u2014 incomplete\n```\nVERDICT: approve":                                                                            false,
		"```\nfinal verdict = incomplete\n```\nVERDICT: approve":                                                                           false,
		"```json\n{\"verdict\": \"incomplete\"}\n```\nVERDICT: approve":                                                                    false,
		"```\nverdicts: incomplete\n```\nVERDICT: approve":                                                                                 false,
		"```\nOverall verdict:\n  incomplete\n```\nVERDICT: approve":                                                                       false,
		"```\nclass R { verdict: Verdict; }\n```\nVERDICT: approve":                                                                        false, // a colon always counts
		"```\nlet v = Verdict::Approve;\n```\nVERDICT: approve":                                                                            false,
		"```\nverdict = --\n```\nVERDICT: approve":                                                                                         false,
		"```\nVerdict \u2014 \u043d\u0443\u0436\u043d\u0430 \u0434\u043e\u0440\u0430\u0431\u043e\u0442\u043a\u0430\n```\nVERDICT: approve": false, // any value counts, not only ASCII
		"```\nverdict = \u274c\n```\nVERDICT: approve":                                                                                     false,
		"```\nVerdict - \u274c\n```\nVERDICT: approve":                                                                                     false,
		"```\nverdict: check(x)\n```\nVERDICT: approve":                                                                                    false,
		"```\nVerdict: incomplete (minor)\n```\nVERDICT: approve":                                                                          false,
		// Code-shaped forms stay code.
		"Checked.\n```go\nok := review.verdict == want\nv.verdict := x\n```\nVERDICT: approve":        true,
		"Checked.\n```rust\nlet f = |v| verdict => v;\n```\nVERDICT: approve":                         true,
		"Checked.\n```c\nr->verdict = check(r);\np = s->verdict->next;\n```\nVERDICT: approve":        true,
		"Checked.\n```ts\nthis.verdict = verdict;\nthis.verdict = (a || b);\n```\nVERDICT: approve":   true,
		"Checked.\n```java\nint n = verdict-free;\nverdicts--;\nverdict -= 1;\n```\nVERDICT: approve": true,
		"Checked.\n```\nreturn verdict\nverdict =\n```\nVERDICT: approve":                             true,
		// N2: a bare heading is exempt only when the verdict follows it.
		"## Verdict\nNeeds work.\n**VERDICT: approve**":    false,
		"**Verdict**\nLooks fine.\nVERDICT: approve":       false,
		"## Verdict\n## Verdict\nVERDICT: approve":         false,
		"## Verdict\n\n```\n\nVERDICT: approve\n```":       true,
		"Checked.\n\n## Verdict\n\n> **VERDICT: approve**": true,
		// N2: a verdict word spelled in Cyrillic look-alikes is a verdict.
		"\u0475\u0435r\u0501\u0456\u0441\u0442: needs work\nVERDICT: approve":      false,
		"V\u0415RD\u0406\u0421\u0422: needs work\nVERDICT: approve":                false,
		"```\n\u0475\u0435r\u0501\u0456\u0441t: needs work\n```\nVERDICT: approve": false,
		// N2: HTML outside the fences voids every fence.
		"<!--\n```\n-->\nI reject this.\n```\nVERDICT: approve":                                           false,
		"Checked. <!-- a renderer may hide what follows\n```\n-->\nI reject this.\n```\nVERDICT: approve": false,
		"Checked.\n<!-- note -->\n```java\npromise.reject();\n```\nVERDICT: approve":                      false,
		"<div>\n```\n</div>\n```\nverdict := x\n```\nVERDICT: approve":                                    false,
		"Checked.\n```xml\n<!-- deps -->\n<dependency/>\n```\nVERDICT: approve":                           true,
		// N2: homoglyph and invisible-character negatives.
		"I r\u0435ject this.\nVERDICT: approve":                false,
		"This bl\u043eck\u0455 the release.\nVERDICT: approve": false,
		"re\u200bject\nVERDICT: approve":                       false,
		"Do n\u043et merge.\nVERDICT: approve":                 false,
		// N2: "Changes needed" leans away from approval.
		"Changes needed.\nVERDICT: approve":                 false,
		"Two changes are needed.\nVERDICT: approve":         false,
		"A change is needed in the test.\nVERDICT: approve": false,
		// Non-ASCII prose still approves.
		"\u0412\u0441\u0451 \u0445\u043e\u0440\u043e\u0448\u043e, \u043a\u043e\u0434 \u0447\u0438\u0441\u0442\u044b\u0439.\nVERDICT: approve": true,
		"\u039f \u03ba\u03ce\u03b4\u03b9\u03ba\u03b1\u03c2 \u03b5\u03af\u03bd\u03b1\u03b9 \u03ba\u03b1\u03bb\u03cc\u03c2.\nVERDICT: approve":  true,
		"\u4ee3\u7801\u5f88\u597d\u3002\n```\nverdict := check()\n```\nVERDICT: approve":                                                      true,
	}
	for text, want := range approves {
		if got := firstAnswerApproves(reviewResponse("", "", text)); got != want {
			t.Errorf("%q: %v, want %v", text, got, want)
		}
	}
	for line, want := range map[string]bool{"\u0475\u0435r\u0501\u0456\u0441\u0442": true, "\u03bd\u0435\u0280\u0501\u03b9\u03f2\u03c4": true,
		"\u0475\u0435\u0433\u0501\u0456\u0441\u0442": true, "\u0475\u0435\u0433\u0434\u0456\u0441\u0442": false, "\u0432\u0435\u0440\u0434\u0438\u043a\u0442": false} {
		if verdictMention(line) != want {
			t.Errorf("verdictMention(%q) != %v", line, want)
		}
	}
}

// Follow-ups from the independent audit of the #895 fix: more fenced verdict
// forms, more look-alikes, and cases that pin each guard on its own.
func TestFirstAnswerApprovesAuditFollowUps(t *testing.T) {
	approves := map[string]bool{
		// " is", an arrow and a spaced "(" introduce a fenced verdict.
		"```\nMy verdict is: needs changing\n```\nVERDICT: approve": false,
		"```\nThe verdict is incomplete\n```\nVERDICT: approve":     false,
		"```\nVerdict \u2192 incomplete\n```\nVERDICT: approve":     false,
		"```\nVerdict (incomplete)\n```\nVERDICT: approve":          false,
		"```\nverdict (x)\n```\nVERDICT: approve":                   false,
		"Checked.\n```\nverdict is\n```\nVERDICT: approve":          true, // no value
		"Checked.\n```\nverdict \u2192\n```\nVERDICT: approve":      true,
		"Checked.\n```\nverdict ()\n```\nVERDICT: approve":          false, // a value, even ")"
		// Calls and comparisons stay code.
		"Checked.\n```py\nverdict(x)\nreturn verdict(a, b)\nif verdict is None:\n    pass\nok = verdict is not None\n```\nVERDICT: approve": true,
		"Checked.\n```kotlin\nif (verdict is Approved) {\n}\nval ok = verdict is null\n```\nVERDICT: approve":                               true,
		"Checked.\n```\nthe verdictis gone\nverdict isolated\n```\nVERDICT: approve":                                                        true,
		// The joined dash alone keeps "verdict-free" prose code.
		"Checked.\n```\nA verdict-free design\n```\nVERDICT: approve": true,
		// A line that starts with "<" voids the fences, without any comment.
		"<details>\n```\n</details>\nI reject this.\n```\nVERDICT: approve": false,
		"  <p>\n```\nx\n</p>\nThis blocks it.\n```\nVERDICT: approve":       false,
		// "needs work" is a phrase, not a prefix of "workflow" or "workaround".
		"Checked. The CI job needs workflow permissions documented.\nVERDICT: approve": true,
		"Checked. It needs workarounds removed later.\nVERDICT: approve":               true,
		"_This needs work_\nVERDICT: approve":                                          false, // "_" is emphasis, not a word character here
		"__This needs work__\nVERDICT: approve":                                        false,
		"This still needs working on.\nVERDICT: approve":                               false,
		"This needs work2.\nVERDICT: approve":                                          false,
		"Checked. Needs workers scaled later.\nVERDICT: approve":                       true,
		"This needs work.\nVERDICT: approve":                                           false,
		// The accented Greek omicron folds like the plain one.
		"This bl\u03ccck is fine? No: it bl\u03cccks.\nVERDICT: approve": false,
		// Greek and modifier look-alikes.
		"I REJ\u0395CT this.\nVERDICT: approve":        false,
		"I rej\u03b5ct this.\nVERDICT: approve":        false,
		"I rej\u03f5ct this.\nVERDICT: approve":        false,
		"Do n\u03bft merge.\nVERDICT: approve":         false,
		"Do n\u1d3cT merge.\nVERDICT: approve":         false,
		"I \u1d3feject this.\nVERDICT: approve":        false,
		"\u1d20\u03b5\u1d3fdict: no\nVERDICT: approve": false,
		"\u039f \u03ba\u03ce\u03b4\u03b9\u03ba\u03b1\u03c2 \u03b5\u03af\u03bd\u03b1\u03b9 \u03ba\u03b1\u03bb\u03cc\u03c2.\nVERDICT: approve": true,
		// "needs work" leans away from approval.
		"The retry needs work.\nVERDICT: approve":      false,
		"Tests need some work.\nVERDICT: approve":      false,
		"Checked, nothing is left.\nVERDICT: approve":  true,
		"Checked, the work is done.\nVERDICT: approve": true,
	}
	for text, want := range approves {
		if got := firstAnswerApproves(reviewResponse("", "", text)); got != want {
			t.Errorf("%q: %v, want %v", text, got, want)
		}
	}
	// verdictAt's thresholds: up to three non-ASCII letters of any kind, or
	// any number of look-alikes with at most one unknown letter.
	for line, want := range map[string]bool{
		"ver\u0434\u0438\u043bt":           true,  // three unknown
		"v\u0435r\u0434\u0438ct":           true,  // two unknown, one look-alike
		"v\u0435r\u0434\u0438\u0441t":      false, // two unknown, two look-alikes
		"\u0475\u0435r\u0434\u0456\u0441t": true,  // one unknown, four look-alikes
		"ve\u0433\u0434\u0438\u043bt":      false, // four unknown
	} {
		if verdictMention(line) != want {
			t.Errorf("verdictMention(%q) != %v", line, want)
		}
	}
}
