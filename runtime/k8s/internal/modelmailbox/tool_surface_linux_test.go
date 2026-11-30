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

func definition(name string) string {
	return `{"type":"function","function":{"name":"` + name + `","description":"<d> & e","parameters":{"type":"object"}}}`
}

// sccTools are the tools SCC registers and offers in every request.
var sccTools = []string{"read_file", "write_file", "edit_file", "list_dir", "search_text", "run_shell", "web_fetch", "memory_read",
	"memory_write", "git", "code_query", "mcp_validate", "repo_probe", "mcp__ai-sdlc__build_test", "mcp__other__x"}

func toolArray(names ...string) string {
	var b bytes.Buffer
	b.WriteByte('[')
	for i, name := range names {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(definition(name))
	}
	b.WriteByte(']')
	return b.String()
}

// The ci surface keeps only the file tools and the generator's CI tools;
// ci-shell adds run_shell. Every other byte, member and kept tool keeps its
// form and order.
func TestRestrictToolsKeepsOnlyTheSurface(t *testing.T) {
	for surface, kept := range map[string][]string{
		SurfaceCI:      {"read_file", "write_file", "edit_file", "list_dir", "search_text", "mcp__ai-sdlc__build_test"},
		SurfaceCIShell: {"read_file", "write_file", "edit_file", "list_dir", "search_text", "run_shell", "mcp__ai-sdlc__build_test"},
	} {
		got, err := restrictTools(toolRequest(toolArray(sccTools...), `"auto"`), surface)
		if err != nil {
			t.Fatal(surface, err)
		}
		if want := toolRequest(toolArray(kept...), `"auto"`); !bytes.Equal(got, want) {
			t.Fatalf("%s\n got %s\nwant %s", surface, got, want)
		}
		if ValidateRequest(got) != nil {
			t.Fatal("restricted request invalid", surface)
		}
	}
	for _, name := range []string{"git", "web_fetch", "mcp_validate", "memory_write", "code_query", "repo_probe", "mcp__other__x", "mcp__ai-sdlc_x", "", "run_shell"} {
		if SurfaceAllows(SurfaceCI, name) {
			t.Fatal("ci surface offers", name)
		}
	}
	if SurfaceAllows("", "read_file") || SurfaceAllows("all", "read_file") {
		t.Fatal("unknown surface offers tools")
	}
}

// A request the surface withholds nothing from is returned as is, the same
// bytes, whitespace included: it is never re-encoded.
func TestRestrictToolsLeavesAllowedRequestsUnchanged(t *testing.T) {
	spaced := []byte("{ \"model\" : \"m\",\n \"messages\" : [ {\"role\":\"user\",\"content\":\"\\u003c\"} ],\n \"tools\" : [ " +
		definition("read_file") + " ,\n " + definition("mcp__ai-sdlc__build_test") + " ] , \"tool_choice\" : \"required\" }")
	for _, unchanged := range [][]byte{spaced, toolRequest(toolArray("read_file"), ""), testBody, toolRequest(`[]`, `"none"`)} {
		got, err := restrictTools(unchanged, SurfaceCI)
		if err != nil || !bytes.Equal(got, unchanged) {
			t.Fatalf("allowed request changed: %s %v", got, err)
		}
	}
	only, err := restrictTools(toolRequest(toolArray("run_shell", "git"), ""), SurfaceCI)
	if err != nil || !bytes.Equal(only, toolRequest(`[]`, "")) {
		t.Fatalf("withheld-only request: %s %v", only, err)
	}
}

// A request that forces a withheld tool, requires a tool when none is left,
// or is malformed is refused.
func TestRestrictToolsRefusesForcedOrMalformedRequests(t *testing.T) {
	for _, raw := range [][]byte{
		toolRequest(toolArray("read_file"), `{"type":"function","function":{"name":"run_shell"}}`),
		toolRequest(toolArray("read_file"), `{"type":"function","function":{"name":"git"}}`),
		toolRequest(toolArray("read_file"), `{"type":"function","function":"read_file"}`),
		toolRequest(toolArray("git"), `"required"`),
		toolRequest(`{"name":"run_shell"}`, ""),
		[]byte(`{"model":"m","model":"n","messages":[]}`),
		[]byte(`{"model":"m"} {}`),
		[]byte(`[]`),
	} {
		if _, err := restrictTools(raw, SurfaceCI); err == nil {
			t.Fatalf("refusable request accepted: %s", raw)
		}
	}
	if _, err := restrictTools(toolRequest(toolArray("read_file", "git"), `{"type":"function","function":{"name":"read_file"}}`), SurfaceCI); err != nil {
		t.Fatal("allowed forced tool refused", err)
	}
}

// With RestrictTools the published request, and so its digest, is the
// restricted one. An invalid request keeps its own error; a request that
// forces a withheld tool is never published.
func TestServerPublishesTheRestrictedRequest(t *testing.T) {
	s, _ := newTestStore(t)
	handler, err := NewServer(s, testIdentity, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if handler.RestrictTools("everything") == nil {
		t.Fatal("unknown surface accepted")
	}
	if err := handler.RestrictTools(SurfaceCI); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	body := toolRequest(toolArray(sccTools...), "")
	done := send(server, body)
	request := awaitRequest(t, s)
	want := toolRequest(toolArray("read_file", "write_file", "edit_file", "list_dir", "search_text", "mcp__ai-sdlc__build_test"), "")
	if !bytes.Equal(request.Payload, want) || request.RequestSHA256 != Digest(want) {
		t.Fatalf("published request %s", request.Payload)
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(request.Payload, &fields) != nil || bytes.Contains(fields["tools"], []byte(`"git"`)) {
		t.Fatal("withheld tool offered")
	}
	if err := s.WriteResponse(testIdentity, testResponse(request)); err != nil {
		t.Fatal(err)
	}
	result(t, done, 200)
	r := result(t, send(server, toolRequest(toolArray("read_file"), `{"type":"function","function":{"name":"run_shell"}}`)), 400)
	if !bytes.Contains(r.body, []byte("withheld_tool")) {
		t.Fatalf("forced withheld tool: %s", r.body)
	}
	r = result(t, send(server, []byte(`{"model":"m","messages":[],"tools":[],"tool_choice":{"type":"function","function":{"name":"git"}}}`)), 400)
	if !bytes.Contains(r.body, []byte("invalid_chat_request")) {
		t.Fatalf("invalid request: %s", r.body)
	}
	if _, err := s.ReadRequest(testIdentity); err == nil {
		t.Fatal("refused request published")
	}
}

// Without RestrictTools the request is published byte for byte.
func TestServerKeepsEveryToolByDefault(t *testing.T) {
	s, _, server := setupServer(t, time.Second)
	body := toolRequest(toolArray(sccTools...), "")
	done := send(server, body)
	request := awaitRequest(t, s)
	if !bytes.Equal(request.Payload, body) {
		t.Fatal("request changed without RestrictTools")
	}
	if err := s.WriteResponse(testIdentity, testResponse(request)); err != nil {
		t.Fatal(err)
	}
	result(t, done, 200)
}
