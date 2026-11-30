package modelmailbox

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"
)

func toolRequest(tools, choice string) []byte {
	body := `{"model":"fixture-model","messages":[{"role":"user","content":"<hi> & é"}],"temperature":0.2,` +
		`"tools":` + tools + `,"stream":false`
	if choice != "" {
		body += `,"tool_choice":` + choice
	}
	return []byte(body + `}`)
}

const (
	readTool  = `{"type":"function","function":{"name":"read_file","description":"Read <a> & b","parameters":{"type":"object"}}}`
	shellTool = `{"type":"function","function":{"name":"run_shell","description":"Run a command","parameters":{"type":"object"}}}`
	ciTool    = `{"type":"function","function":{"name":"mcp__ai-sdlc__build_test","parameters":{"type":"object"}}}`
)

// Only the shell tool's definition is removed; every other byte, member and
// tool keeps its form and order. A request without it is returned as is.
func TestWithoutToolRemovesOnlyTheShellDefinition(t *testing.T) {
	got, err := withoutTool(toolRequest(`[`+readTool+`, `+shellTool+`,`+ciTool+`]`, `"auto"`), ShellToolName)
	if err != nil {
		t.Fatal(err)
	}
	want := toolRequest(`[`+readTool+`,`+ciTool+`]`, `"auto"`)
	if !bytes.Equal(got, want) {
		t.Fatalf("narrowed request\n got %s\nwant %s", got, want)
	}
	for _, unchanged := range [][]byte{toolRequest(`[`+readTool+`]`, ""), testBody, toolRequest(`[]`, `"none"`)} {
		got, err := withoutTool(unchanged, ShellToolName)
		if err != nil || !bytes.Equal(got, unchanged) {
			t.Fatalf("request without the shell tool changed: %s", got)
		}
	}
	only, err := withoutTool(toolRequest(`[`+shellTool+`]`, ""), ShellToolName)
	if err != nil || !bytes.Equal(only, toolRequest(`[]`, "")) || ValidateRequest(only) != nil {
		t.Fatalf("shell-only request: %s %v", only, err)
	}
}

// A request that forces the removed tool, or is malformed, is refused.
func TestWithoutToolRefusesForcedOrMalformedRequests(t *testing.T) {
	for _, raw := range [][]byte{
		toolRequest(`[`+readTool+`]`, `{"type":"function","function":{"name":"run_shell"}}`),
		toolRequest(`{"name":"run_shell"}`, ""),
		[]byte(`{"model":"m","model":"n","messages":[]}`),
		[]byte(`{"model":"m"} {}`),
		[]byte(`[]`),
	} {
		if _, err := withoutTool(raw, ShellToolName); err == nil {
			t.Fatalf("refusable request accepted: %s", raw)
		}
	}
}

// With OmitShellTool the published request, and so its digest, is the
// narrowed one; the client sees the response as usual. A request that forces
// the shell tool is never published.
func TestServerPublishesTheRequestWithoutTheShellTool(t *testing.T) {
	s, _ := newTestStore(t)
	handler, err := NewServer(s, testIdentity, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	handler.OmitShellTool()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	body := toolRequest(`[`+readTool+`,`+shellTool+`]`, "")
	done := send(server, body)
	request := awaitRequest(t, s)
	want := toolRequest(`[`+readTool+`]`, "")
	if !bytes.Equal(request.Payload, want) || request.RequestSHA256 != Digest(want) {
		t.Fatalf("published request %s", request.Payload)
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(request.Payload, &fields) != nil || bytes.Contains(fields["tools"], []byte(ShellToolName)) {
		t.Fatal("shell tool offered")
	}
	if err := s.WriteResponse(testIdentity, testResponse(request)); err != nil {
		t.Fatal(err)
	}
	result(t, done, 200)
	r := result(t, send(server, toolRequest(`[`+readTool+`]`, `{"type":"function","function":{"name":"run_shell"}}`)), 400)
	if !bytes.Contains(r.body, []byte("omitted_tool")) {
		t.Fatalf("forced shell tool: %s", r.body)
	}
	if _, err := s.ReadRequest(testIdentity); err == nil {
		t.Fatal("forced shell request published")
	}
}

// Without OmitShellTool the request is published byte for byte.
func TestServerKeepsTheShellToolByDefault(t *testing.T) {
	s, _, server := setupServer(t, time.Second)
	body := toolRequest(`[`+readTool+`,`+shellTool+`]`, "")
	done := send(server, body)
	request := awaitRequest(t, s)
	if !bytes.Equal(request.Payload, body) {
		t.Fatal("request changed without OmitShellTool")
	}
	if err := s.WriteResponse(testIdentity, testResponse(request)); err != nil {
		t.Fatal(err)
	}
	result(t, done, 200)
}
