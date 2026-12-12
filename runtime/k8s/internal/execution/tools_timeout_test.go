package execution

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
)

// A tool run cancelled at its deadline is answered as a timeout, with the
// elapsed time and the tool window, not as a generic failure (#1194). The
// text is bounded and names only the declared tool, target and run.
func TestToolDispatchReportsADeadlineAsATimeout(t *testing.T) {
	window := 240 * time.Second
	request := toolRequest(1, `{"tool":"build_test","target":"rest-villains","diff":""}`)
	// The generator sent it 230 s ago: 10 s of its window are left.
	request.ExpiresAt = time.Now().Add(10 * time.Second).UnixMilli()
	session := &fakeToolSession{requests: []modelmailbox.Envelope{request}}
	d := &toolDispatch{session: session, window: window, run: func(context.Context, tektontasks.ToolCall) (tektontasks.ToolResult, error) {
		return tektontasks.ToolResult{}, &tektontasks.ToolTimeoutError{PipelineRun: "ai-sdlc-tool-abc12"}
	}}
	if err := d.poll(context.Background()); err != nil || len(session.published) != 1 {
		t.Fatal(err, session.published)
	}
	answer := session.published[0]
	var payload struct {
		Text   string `json:"text"`
		Passed bool   `json:"passed"`
	}
	if answer.Status != 504 || json.Unmarshal(answer.Payload, &payload) != nil || payload.Passed {
		t.Fatal("answer", answer.Status, string(answer.Payload))
	}
	lines := strings.Split(payload.Text, "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "The tool run timed out: it was cancelled after 23") || !strings.Contains(lines[0], "the 240 s tool window") ||
		!strings.Contains(lines[0], "not a build or test failure") {
		t.Fatal("text", payload.Text)
	}
	var detail map[string]any
	if json.Unmarshal([]byte(lines[1]), &detail) != nil || detail["status"] != "timeout" || detail["tool"] != "build_test" || detail["target"] != "rest-villains" ||
		detail["pipelineRun"] != "ai-sdlc-tool-abc12" || detail["budgetSeconds"] != float64(240) || detail["elapsedSeconds"].(float64) < 229 || len(detail) != 6 {
		t.Fatal("detail", lines[1])
	}
	// Any other deadline error keeps the generic bounded answer.
	if status, text := toolFailure(tektontasks.ErrDeadline); status != 504 || strings.Contains(text, "timed out") {
		t.Fatal("generic deadline", status, text)
	}
}

// Without a known window the elapsed time is measured from the read and the
// budget is omitted; the longest declared names stay within the response bound.
func TestToolTimeoutTextIsBounded(t *testing.T) {
	call := tektontasks.ToolCall{Tool: strings.Repeat("t", 64), Target: strings.Repeat("m", 256)}
	text := toolTimeoutText(call, strings.Repeat("r", 63), 95*time.Second, 0)
	if !strings.Contains(text, "after 95 s, at its bound") || strings.Contains(text, "budgetSeconds") {
		t.Fatal("no window", text)
	}
	if len(toolPayload(text, false)) > modelmailbox.MaxToolResponseBytes || len(text) > 2048 {
		t.Fatal("bound", len(text))
	}
}
