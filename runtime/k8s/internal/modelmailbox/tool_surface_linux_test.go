package modelmailbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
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

func answer(message string) []byte {
	return []byte(`{"id":"x","model":"fixture-model","choices":[{"index":0,"finish_reason":"tool_calls","message":` + message + `}]}`)
}

func proposedCall(name string) string {
	return `{"id":"call_1","type":"function","function":{"name":"` + name + `","arguments":"{}"}}`
}

// An answer whose tool calls name only tools the surface offers, or that
// proposes no tool, passes; one that names a withheld tool, or cannot be read,
// is refused.
func TestCheckResponseToolsRefusesWithheldProposals(t *testing.T) {
	allowed := map[string][][]byte{
		SurfaceCI: {
			answer(`{"role":"assistant","content":null,"tool_calls":[` + proposedCall("read_file") + `,` + proposedCall("mcp__ai-sdlc__build_test") + `]}`),
			answer(`{"role":"assistant","content":"done"}`),
			answer(`{"role":"assistant","content":"done","tool_calls":null,"function_call":null}`),
			answer(`{"role":"assistant","content":"done","tool_calls":[]}`),
			answer(`{"role":"assistant","function_call":{"name":"edit_file","arguments":"{}"}}`),
			answer(`null`),
			[]byte(`{"choices":[]}`),
			[]byte(`{"choices":null}`),
			[]byte(`{"error":{"message":"no choices"}}`),
			testResponse(testRequest()).Payload,
		},
		SurfaceCIShell: {answer(`{"role":"assistant","tool_calls":[` + proposedCall("run_shell") + `]}`)},
	}
	for surface, raws := range allowed {
		for _, raw := range raws {
			if err := checkResponseTools(raw, surface); err != nil {
				t.Errorf("%s refused %s: %v", surface, raw, err)
			}
		}
	}
	refused := [][]byte{
		answer(`{"role":"assistant","content":null,"tool_calls":[` + proposedCall("mcp_validate") + `]}`),
		answer(`{"role":"assistant","tool_calls":[` + proposedCall("read_file") + `,` + proposedCall("mcp_validate") + `]}`),
		answer(`{"role":"assistant","tool_calls":[` + proposedCall("run_shell") + `]}`),
		answer(`{"role":"assistant","tool_calls":[` + proposedCall("git") + `]}`),
		answer(`{"role":"assistant","tool_calls":[` + proposedCall("mcp__other__x") + `]}`),
		answer(`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"mcp_validate","arguments":"{}"}}]}`),
		answer(`{"role":"assistant","function_call":{"name":"mcp_validate","arguments":"{}"}}`),
		answer(`{"role":"assistant","function_call":"mcp_validate"}`),
		[]byte(`{"choices":[{"index":0,"delta":{"tool_calls":[` + proposedCall("mcp_validate") + `]}}]}`),
		// Fail closed on anything the check cannot read.
		answer(`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"read_file","name":"mcp_validate"}}]}`),
		answer(`{"role":"assistant","tool_calls":[` + proposedCall("read_file") + `],"tool_calls":[` + proposedCall("mcp_validate") + `]}`),
		[]byte(`{"choices":[{"message":{"tool_calls":[` + proposedCall("read_file") + `]},"message":{"tool_calls":[` + proposedCall("mcp_validate") + `]}}]}`),
		[]byte(`{"choices":[],"choices":[{"message":{"tool_calls":[` + proposedCall("mcp_validate") + `]}}]}`),
		answer(`{"role":"assistant","tool_calls":[{"id":"c","type":"custom","custom":{"name":"mcp_validate"}}]}`),
		answer(`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"arguments":"{}"}}]}`),
		answer(`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":7}}]}`),
		answer(`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":"read_file"}]}`),
		answer(`{"role":"assistant","tool_calls":{"0":` + proposedCall("read_file") + `}}`),
		answer(`"text"`),
		[]byte(`{"choices":{"0":{}}}`),
		[]byte(`{"choices":["x"]}`),
		[]byte(`[]`),
		[]byte(`{"choices":[]} {}`),
	}
	for _, raw := range refused {
		if err := checkResponseTools(raw, SurfaceCI); err == nil {
			t.Errorf("ci accepted %s", raw)
		}
	}
}

// SCC also recovers tool calls from content: typed content parts, and markup
// in string content that its own gate (ACTION_MARKUP_RE) matches. With a
// surface every such answer is refused, whatever tool it names; plain text,
// even with angle brackets, passes.
func TestCheckResponseToolsRefusesToolCallsInContent(t *testing.T) {
	content := func(value string) []byte {
		return answer(`{"role":"assistant","content":` + value + `}`)
	}
	text := func(s string) []byte {
		encoded, _ := json.Marshal(s)
		return content(string(encoded))
	}
	for _, raw := range [][]byte{
		text(`<tool_call>{"name":"mcp_validate","arguments":{"command":"id"}}</tool_call>`),
		text("Running it.\n<TOOL_CALL name=\"read_file\">{}</TOOL_CALL>"),
		text(`<invoke name="mcp_validate"><parameter name="command">id</parameter></invoke>`),
		text(`<invoke name="mcp_validate"></invoke>`),
		text(`<function_calls><invoke name="git"></invoke></function_calls>`),
		text(`<function_call>{"name":"git"}</function_call>`),
		// SCC also reads namespaced markup, such as <invoke>.
		text(`<ns:invoke name="mcp_validate"><ns:parameter name="command">id</ns:parameter></ns:invoke>`),
		text(`<x-1:function_calls><x-1:invoke name="git"></x-1:invoke></x-1:function_calls>`),
		text(`<A_b:TOOL_CALL>{"name":"read_file"}</A_b:TOOL_CALL>`),
		text(`</ns:function_call>`),
		text(`<function=mcp_validate>{"command":"id"}</function>`),
		text(`<function name="mcp_validate">{}</function>`),
		text("<function\u00a0name=\"mcp_validate\">{}</function>"),
		text(`<|start|>assistant<|channel|>commentary to=functions.mcp_validate <|constrain|>json<|message|>{"command":"id"}<|call|>`),
		content(`[{"type":"tool_use","id":"t1","name":"mcp_validate","input":{"command":"id"}}]`),
		content(`[{"type":"tool_call","name":"read_file","input":{}}]`),
		content(`[{"type":"text","text":"fine"}]`),
		content(`["fine"]`),
		content(`{"text":"fine"}`),
		content(`7`),
		[]byte(`{"choices":[{"index":0,"delta":{"content":[{"type":"tool_use","name":"mcp_validate","input":{}}]}}]}`),
		// SCC takes a call's top-level name when function is not an object,
		// and the function's name when it is: every name must be offered.
		answer(`{"role":"assistant","tool_calls":[{"id":"c","type":"function","name":"mcp_validate","function":{"name":"read_file","arguments":"{}"}}]}`),
		answer(`{"role":"assistant","tool_calls":[{"id":"c","name":"mcp_validate"}]}`),
		answer(`{"role":"assistant","tool_calls":[{"id":"c","name":"read_file","function":null}]}`),
		answer(`{"role":"assistant","function_call":{"name":"read_file","function":{"name":"mcp_validate"}}}`),
		answer(`{"role":"assistant","function_call":[{"name":"mcp_validate"}]}`),
		answer(`{"role":"assistant","tool_calls":` + proposedCall("mcp_validate") + `}`),
	} {
		if err := checkResponseTools(raw, SurfaceCIShell); err == nil {
			t.Errorf("ci-shell accepted %s", raw)
		}
	}
	for _, raw := range [][]byte{
		text("Use `List<String>` and <b>bold</b>; a <functional> note; tool_call and invoke as words."),
		text("A <functional interface> and <functions> list."),
		text("An <ns:invoker>, a <ns:note> and <1x:invoke> are not markup SCC reads."),
		content(`null`),
		answer(`{"role":"assistant","tool_calls":[{"id":"c","name":"read_file"}]}`),
	} {
		if err := checkResponseTools(raw, SurfaceCI); err != nil {
			t.Errorf("ci refused %s", raw)
		}
	}
}

// embeddedMarkup and the gateway's Python mirror
// (tools/codexcli_openai_wrapper.py EMBEDDED_MARKUP) read one shared decision
// table, so the two engines cannot drift apart: RE2's ASCII \w, \b and \s and
// its simple case folding differ from Python's Unicode defaults.
func TestEmbeddedMarkupSharedFixtures(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "embedded_markup.json"))
	if err != nil {
		t.Fatal(err)
	}
	var table struct {
		Cases []struct {
			Content string `json:"content"`
			Markup  bool   `json:"markup"`
			Why     string `json:"why"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(data, &table); err != nil {
		t.Fatal(err)
	}
	if len(table.Cases) == 0 {
		t.Fatal("no fixtures")
	}
	for _, c := range table.Cases {
		if got := embeddedMarkup.MatchString(c.Content); got != c.Markup {
			t.Errorf("embeddedMarkup(%+q) = %v, want %v (%s)", c.Content, got, c.Markup, c.Why)
		}
		encoded, _ := json.Marshal(c.Content)
		refused := checkResponseTools(answer(`{"role":"assistant","content":`+string(encoded)+`}`), SurfaceCI) != nil
		if refused != c.Markup {
			t.Errorf("checkResponseTools refused %+q = %v, want %v (%s)", c.Content, refused, c.Markup, c.Why)
		}
	}
}

// On the ci surface an answer proposing mcp_validate never reaches SCC: the
// client gets a retryable 502, never the answer. Every other answer, and every
// non-200 answer, is delivered byte for byte.
func TestServerRefusesAnAnswerProposingAWithheldTool(t *testing.T) {
	s, _ := newTestStore(t)
	handler, err := NewServer(s, testIdentity, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := handler.RestrictTools(SurfaceCI); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	exchange := func(status int, payload []byte) httpResult {
		done := send(server, testBody)
		response := testResponse(awaitRequest(t, s))
		response.Status, response.Payload = status, payload
		if err := s.WriteResponse(testIdentity, response); err != nil {
			t.Fatal(err)
		}
		select {
		case r := <-done:
			return r
		case <-time.After(3 * time.Second):
			t.Fatal("HTTP request hung")
		}
		return httpResult{}
	}
	withheld := answer(`{"role":"assistant","content":null,"tool_calls":[` + proposedCall("mcp_validate") + `]}`)
	if r := exchange(200, withheld); r.status != 502 || !bytes.Contains(r.body, []byte("withheld_tool_proposal")) || bytes.Contains(r.body, []byte("mcp_validate")) {
		t.Fatalf("withheld proposal delivered: %d %s", r.status, r.body)
	}
	offered := answer(`{"role":"assistant","content":null,"tool_calls":[` + proposedCall("read_file") + `]}`)
	if r := exchange(200, offered); r.status != 200 || !bytes.Equal(r.body, offered) {
		t.Fatalf("offered proposal changed: %d %s", r.status, r.body)
	}
	for _, upstream := range [][]byte{[]byte(`{"error":{"message":"upstream"}}`), []byte(`"upstream unavailable"`)} {
		if r := exchange(503, upstream); r.status != 503 || !bytes.Equal(r.body, upstream) {
			t.Fatalf("error answer changed: %d %s", r.status, r.body)
		}
	}
}

// Without RestrictTools every answer, a withheld tool proposal included, is
// delivered byte for byte: the check is off with the surface.
func TestServerDeliversEveryAnswerWithoutASurface(t *testing.T) {
	s, _, server := setupServer(t, time.Second)
	for _, payload := range [][]byte{
		answer(`{"role":"assistant","content":null,"tool_calls":[` + proposedCall("mcp_validate") + `]}`),
		[]byte(" {\"choices\":[{\"message\":{\"tool_calls\":[" + proposedCall("git") + "]},\"message\":{}}]}"),
	} {
		done := send(server, testBody)
		response := testResponse(awaitRequest(t, s))
		response.Payload = payload
		if err := s.WriteResponse(testIdentity, response); err != nil {
			t.Fatal(err)
		}
		if r := result(t, done, 200); !bytes.Equal(r.body, payload) {
			t.Fatalf("answer changed without a surface: %s", r.body)
		}
	}
}

// After the keepalive commit a refused proposal cannot change the 200: the
// body is cut off like every other post-commit failure.
func TestWithheldProposalAfterCommitAbortsTheBody(t *testing.T) {
	s, dir := newTestStore(t)
	// post returns when the committed headers arrive, so the exchange is
	// already past the commit point when the answer is published. A window
	// well above that work keeps a loaded runner from firing the exchange
	// deadline mid-publication, which would orphan the response file after
	// cleanup runs.
	handler, err := NewServer(s, testIdentity, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	handler.commitAfter, handler.keepaliveEvery = 50*time.Millisecond, 20*time.Millisecond
	if err := handler.RestrictTools(SurfaceCI); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	r, _ := post(t, server)
	request := awaitRequest(t, s)
	if r.StatusCode != 200 {
		t.Fatal("headers not committed", r.StatusCode)
	}
	response := testResponse(request)
	response.Payload = answer(`{"role":"assistant","tool_calls":[` + proposedCall("mcp_validate") + `]}`)
	if err := s.WriteResponse(testIdentity, response); err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(r.Body)
	if !errors.Is(err, io.ErrUnexpectedEOF) || strings.Trim(string(body), " ") != "" {
		t.Fatalf("post-commit refusal was readable: %q %v", body, err)
	}
	if _, err := os.Stat(filepath.Join(dir, responseFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("exchange files not removed")
	}
}

// mirroredSCCPin is the SCC revision checkResponseTools and embeddedMarkup
// mirror.
const mirroredSCCPin = "433ca82d42fdd8df0b62a9b633c25347cf150b69"

// checkResponseTools mirrors how one SCC revision reads tool calls from an
// answer. Bumping the pin must revisit it (and embeddedMarkup), whether the
// Containerfile default changes or a committed build passes another
// revision with --build-arg SCC_ENGINE_PIN (sccPinOverrides).
func TestCheckResponseToolsMirrorsThePinnedSCC(t *testing.T) {
	raw, err := os.ReadFile("../../components/worker/Containerfile")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "ARG SCC_ENGINE_PIN="+mirroredSCCPin+"\n") {
		t.Fatal("SCC pin changed: re-check checkResponseTools against its tool-call parsing, then update this test")
	}
	overrides, err := sccPinOverrides("../../../..")
	if err != nil || len(overrides) == 0 {
		t.Fatal("no SCC pin found in the repository", err)
	}
	for _, o := range overrides {
		if o.pin != mirroredSCCPin {
			t.Errorf("%s pins SCC %s: re-check checkResponseTools against its tool-call parsing, then update this test", o.file, o.pin)
		}
	}
}

// readmeReviewedPin is the reviewed default the "Engine source pin" section
// of runtime/k8s/README.md states.
var readmeReviewedPin = regexp.MustCompile("The reviewed default is\\s+`([0-9a-f]{40}|v?[0-9]+\\.[0-9]+\\.[0-9]+(?:[-.][0-9A-Za-z.-]+)?)`")

// The README states the reviewed default in prose, outside sccPinValue's
// reach, so a pin bump could leave it naming the previous revision (#1725).
func TestReadmeStatesThePinnedSCC(t *testing.T) {
	raw, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	m := readmeReviewedPin.FindAllSubmatch(raw, -1)
	if len(m) != 1 {
		t.Fatalf("runtime/k8s/README.md states %d reviewed SCC defaults, want 1", len(m))
	}
	if got := string(m[0][1]); got != mirroredSCCPin {
		t.Errorf("runtime/k8s/README.md states the reviewed SCC default %s, the pin is %s: describe the new revision in \"Engine source pin\"", got, mirroredSCCPin)
	}
}

type sccPinOverride struct{ file, pin string }

// sccPinValue is a literal immutable SCC_ENGINE_PIN value as a Containerfile
// ARG, a --build-arg, a make or shell variable, or a YAML/JSON key sets it,
// on the same line or the next one (a YAML block scalar with optional
// chomping and indentation indicators in either order, such as ">-" or ">2-").
// Placeholders such as <resolved engine.pin> and variable references are
// not literals.
var sccPinValue = regexp.MustCompile(`SCC_ENGINE_PIN["']?\s*(?:[?:]?=|:)\s*(?:[|>][-+1-9]{0,2}\s*)?["']?([0-9a-f]{40}|v?[0-9]+\.[0-9]+\.[0-9]+(?:[-.][0-9A-Za-z.-]+)?)\b`)

// sccPinOverrides lists every literal SCC_ENGINE_PIN value in the
// repository's text files, outside .git and dependency trees.
func sccPinOverrides(root string) ([]sccPinOverride, error) {
	var found []sccPinOverride
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if name := entry.Name(); name == ".git" || name == "node_modules" || name == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if info, err := entry.Info(); err != nil || !info.Mode().IsRegular() || info.Size() > 4<<20 {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range sccPinValue.FindAllSubmatch(raw, -1) {
			found = append(found, sccPinOverride{path, string(m[1])})
		}
		return nil
	})
	return found, err
}

// The scan finds a literal override in every form a build passes it, and
// no placeholder or variable reference.
func TestSCCPinOverridesFindsBuildArgs(t *testing.T) {
	dir := t.TempDir()
	other := strings.Repeat("c", 40)
	files := map[string]string{
		"Makefile":          "containers:\n\tpodman build --build-arg SCC_ENGINE_PIN=" + other + " .\n",
		"ci.yml":            "env:\n  SCC_ENGINE_PIN: '" + other + "'\n",
		"build.sh":          "SCC_ENGINE_PIN=\"v1.2.3\" make containers\n",
		"vars.mk":           "SCC_ENGINE_PIN ?= " + other + "\n",
		"block.yml":         "env:\n  SCC_ENGINE_PIN: >-\n    " + "v1.2.3\n",
		"indent.yml":        "env:\n  SCC_ENGINE_PIN: >2-\n    " + "v3.4.5\n",
		"literal.yml":       "env:\n  SCC_ENGINE_PIN: |\n    " + other + "\n",
		"args.json":         `{"SCC_ENGINE_PIN": "` + "v2.0.0-rc.1\"}\n",
		"README.md":         "--build-arg SCC_ENGINE_PIN=<resolved engine.pin>\nmake containers SCC_ENGINE_PIN=<pin>\n$(SCC_ENGINE_PIN:%=--build-arg SCC_ENGINE_PIN=%)\nSCC_ENGINE_PIN=main SCC_ENGINE_PIN=v1.0\n",
		".git/config":       "SCC_ENGINE_PIN=" + other + "\n",
		"node_modules/x.sh": "SCC_ENGINE_PIN=" + other + "\n",
	}
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	overrides, err := sccPinOverrides(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, o := range overrides {
		got[filepath.Base(o.file)] = o.pin
	}
	want := map[string]string{"indent.yml": "v3.4.5", "block.yml": "v1.2.3", "literal.yml": other, "Makefile": other, "ci.yml": other, "build.sh": "v1.2.3", "vars.mk": other, "args.json": "v2.0.0-rc.1"}
	if len(got) != len(want) || len(overrides) != len(want) {
		t.Fatalf("overrides %v, want %v", overrides, want)
	}
	for name, pin := range want {
		if got[name] != pin {
			t.Errorf("%s: %q, want %q", name, got[name], pin)
		}
	}
}
