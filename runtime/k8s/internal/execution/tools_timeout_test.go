package execution

import (
	"context"
	"encoding/json"
	"errors"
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
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "The tool run timed out: it was cancelled after 23") || !strings.Contains(lines[0], "at its 240 s deadline") ||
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
	text := toolTimeoutText(call, strings.Repeat("r", 63), 95*time.Second, 0, false)
	if !strings.Contains(text, "after 95 s, at its bound") || strings.Contains(text, "budgetSeconds") || strings.Contains(text, "cancellation") {
		t.Fatal("no window", text)
	}
	for _, unconfirmed := range []bool{false, true} {
		text := toolTimeoutText(call, strings.Repeat("r", 63), 900*time.Second, 900*time.Second, unconfirmed)
		if len(toolPayload(text, false)) > modelmailbox.MaxToolResponseBytes || len(text) > 2048 {
			t.Fatal("bound", len(text))
		}
	}
}

// The deadline the call actually had (less than the window when the
// generation had less time left) is reported, and a failed cancellation is
// worded as unconfirmed while the status stays timeout.
func TestToolTimeoutReportsTheActualDeadlineAndUnconfirmedCancellation(t *testing.T) {
	request := toolRequest(1, `{"tool":"build_test","target":"rest-villains","diff":""}`)
	session := &fakeToolSession{requests: []modelmailbox.Envelope{request}}
	d := &toolDispatch{session: session, window: 600 * time.Second, run: func(context.Context, tektontasks.ToolCall) (tektontasks.ToolResult, error) {
		return tektontasks.ToolResult{}, &tektontasks.ToolTimeoutError{PipelineRun: "run-1", Deadline: 170 * time.Second, Elapsed: 171 * time.Second, Unconfirmed: true}
	}}
	if err := d.poll(context.Background()); err != nil || len(session.published) != 1 || session.published[0].Status != 504 {
		t.Fatal(err, session.published)
	}
	var payload struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(session.published[0].Payload, &payload) != nil {
		t.Fatal("payload")
	}
	lines := strings.Split(payload.Text, "\n")
	if !strings.Contains(lines[0], "deadline reached; cancellation not confirmed (it ran 171 s of its 170 s deadline") {
		t.Fatal("text", lines[0])
	}
	var detail map[string]any
	if json.Unmarshal([]byte(lines[1]), &detail) != nil || detail["status"] != "timeout" || detail["budgetSeconds"] != float64(170) ||
		detail["elapsedSeconds"] != float64(171) || detail["cancellation"] != "unconfirmed" {
		t.Fatal("detail", lines[1])
	}
}

// failingPublishSession refuses the tool answer at a named publication step.
type failingPublishSession struct{ fakeToolSession }

type stagedPublishError struct{}

func (stagedPublishError) Error() string {
	return "mailbox publication failed at helper-transport: secret detail"
}
func (stagedPublishError) PublicationStage() string { return "helper-transport" }

func (f *failingPublishSession) PublishToolResponse(context.Context, modelmailbox.Envelope) error {
	return stagedPublishError{}
}

// A timeout logs what the tool run's wait loop observed, and a refused
// answer logs its fixed publication step, never error text (#1703).
func TestToolTimeoutAndRefusedAnswerAreLoggedWithoutContent(t *testing.T) {
	lines := captureReadLog(t)
	request := toolRequest(3, `{"tool":"build_test","target":"rest-villains","diff":""}`)
	session := &failingPublishSession{fakeToolSession{requests: []modelmailbox.Envelope{request}}}
	d := &toolDispatch{session: session, window: 600 * time.Second, run: func(context.Context, tektontasks.ToolCall) (tektontasks.ToolResult, error) {
		return tektontasks.ToolResult{}, &tektontasks.ToolTimeoutError{PipelineRun: "maven-build-test-ppfks", Deadline: 590 * time.Second, Elapsed: 590 * time.Second,
			Observations: tektontasks.WaitObservations{Reads: 59, ReadFailures: 30, LastFailure: "unauthorized", LastCondition: "Unknown"}}
	}}
	var stop driveStop
	if err := d.poll(context.Background()); !errors.As(err, &stop) || stop.stage != "execution-tool-publish" {
		t.Fatal("publish refusal", err)
	}
	got := lines()
	if len(got) != 2 ||
		got[0] != "generator tool run timed out: sequence=3 elapsedSeconds=590 budgetSeconds=590 reads=59 readFailures=30 lastReadFailure=unauthorized lastCondition=Unknown cancellation=requested" ||
		got[1] != "generator tool answer not published: sequence=3 status=504 step=helper-transport" {
		t.Fatal("log", got)
	}
	for _, line := range got {
		if strings.Contains(line, "secret") || strings.Contains(line, "ppfks") {
			t.Fatal("content in log", line)
		}
	}
	// Observations of an unclassified loop are logged as none.
	plain := &failingPublishSession{fakeToolSession{requests: []modelmailbox.Envelope{toolRequest(4, `{"tool":"build_test","target":"rest-villains","diff":""}`)}}}
	d.session, d.run = plain, func(context.Context, tektontasks.ToolCall) (tektontasks.ToolResult, error) {
		return tektontasks.ToolResult{}, &tektontasks.ToolTimeoutError{Deadline: time.Second, Elapsed: time.Second, Unconfirmed: true}
	}
	d.previous = modelmailbox.Envelope{}
	_ = d.poll(context.Background())
	if got := lines(); len(got) != 4 || !strings.Contains(got[2], "reads=0 readFailures=0 lastReadFailure=none lastCondition=none cancellation=unconfirmed") {
		t.Fatal("empty observations", got)
	}
}

// An answer that is ready only after the request expired (a slow
// cancellation) is not published and does not stop the run: the mailbox
// already answered the generator 504 and removed the request, so the call
// ended unanswered, as for ErrToolNotPending (#1703 review).
func TestToolAnswerReadyAfterExpiryEndsTheCallUnanswered(t *testing.T) {
	lines := captureReadLog(t)
	request := toolRequest(5, `{"tool":"build_test","target":"rest-villains","diff":""}`)
	request.ExpiresAt = time.Now().Add(30 * time.Millisecond).UnixMilli()
	session := &failingPublishSession{fakeToolSession{requests: []modelmailbox.Envelope{request}}}
	published := false
	d := &toolDispatch{session: &publishSpy{toolSession: session, published: &published}, window: 600 * time.Second,
		run: func(context.Context, tektontasks.ToolCall) (tektontasks.ToolResult, error) {
			time.Sleep(60 * time.Millisecond) // the cancellation outlasts the window
			return tektontasks.ToolResult{}, &tektontasks.ToolTimeoutError{Deadline: time.Second, Elapsed: time.Second}
		}}
	if err := d.poll(context.Background()); err != nil || published || d.previous.Sequence != 5 {
		t.Fatal("expired answer", err, published, d.previous.Sequence)
	}
	got := lines()
	if len(got) != 2 || got[1] != "generator tool answer expired before publication: sequence=5 status=504" {
		t.Fatal("log", got)
	}
	// A live request is still published (the spy sees the attempt).
	live := &failingPublishSession{fakeToolSession{requests: []modelmailbox.Envelope{toolRequest(6, `{"tool":"build_test","target":"rest-villains","diff":""}`)}}}
	d.session = &publishSpy{toolSession: live, published: &published}
	d.run = func(context.Context, tektontasks.ToolCall) (tektontasks.ToolResult, error) {
		return tektontasks.ToolResult{}, &tektontasks.ToolTimeoutError{Deadline: time.Second, Elapsed: time.Second}
	}
	var stop driveStop
	if err := d.poll(context.Background()); !errors.As(err, &stop) || stop.stage != "execution-tool-publish" || !published {
		t.Fatal("live answer not published", err, published)
	}
}

// publishSpy records whether a publication was attempted.
type publishSpy struct {
	toolSession
	published *bool
}

func (p *publishSpy) PublishToolResponse(ctx context.Context, e modelmailbox.Envelope) error {
	*p.published = true
	return p.toolSession.PublishToolResponse(ctx, e)
}
