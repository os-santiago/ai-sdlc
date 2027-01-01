package modelmailbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
)

// GeneratorToolServer names the generator tools MCP server; its tools reach
// the model as mcp__<server>__<tool> (executor.ToolServerName).
const GeneratorToolServer = "ai-sdlc"

// ShellToolName is the coding agent's shell tool.
const ShellToolName = "run_shell"

// Tool surfaces a server may restrict model requests to (RestrictTools).
const (
	// SurfaceCI offers the file tools and the generator's CI tools only.
	SurfaceCI = "ci"
	// SurfaceCIShell is SurfaceCI plus the shell tool, for a generation
	// whose reviewed toolchain test command runs with it.
	SurfaceCIShell = "ci-shell"
)

// fileTools are the agent's file tools a restricted generation keeps.
var fileTools = map[string]bool{"read_file": true, "edit_file": true, "write_file": true, "list_dir": true, "search_text": true}

var (
	errWithheldTool     = errors.New("request forces a withheld tool")
	errWithheldProposal = errors.New("response proposes a withheld tool")
)

// SurfaceAllows reports whether a tool surface offers the named tool: the
// file tools, the generator's CI tools and, for SurfaceCIShell, the shell.
// Every other tool the agent registers (git, web fetch, memory, code query,
// repository probes, MCP validation that runs commands) is withheld.
func SurfaceAllows(surface, name string) bool {
	switch surface {
	case SurfaceCI, SurfaceCIShell:
		return fileTools[name] || strings.HasPrefix(name, "mcp__"+GeneratorToolServer+"__") || (surface == SurfaceCIShell && name == ShellToolName)
	}
	return false
}

// RestrictTools makes the server offer the model only the tools of surface
// (SurfaceAllows): every other tool definition is removed from each chat
// request before it is digested and published. The agent registers all its
// tools whatever its configuration, so this is where the generation's tool
// surface is decided; the gateway adapters then refuse a proposal of a tool the
// request does not offer, and the server also refuses an answer that proposes
// a tool the surface withholds (checkResponseTools).
func (s *Server) RestrictTools(surface string) error {
	if surface != SurfaceCI && surface != SurfaceCIShell {
		return errors.New("invalid tool surface")
	}
	s.surface = surface
	return nil
}

// restrictTools returns the request with every function tool definition the
// surface withholds removed from "tools", every other member byte-identical
// and in order. A request that withholds nothing is returned unchanged (the
// same bytes). A tool_choice naming a withheld tool, or "required" with no tool
// left, is refused rather than rewritten.
func restrictTools(raw []byte, surface string) ([]byte, error) {
	keys, values, err := orderedFields(raw)
	if err != nil {
		return nil, err
	}
	changed, left := false, -1
	var choice json.RawMessage
	for i, key := range keys {
		switch key {
		case "tool_choice":
			choice = values[i]
		case "tools":
			var tools []json.RawMessage
			if json.Unmarshal(values[i], &tools) != nil {
				return nil, errors.New("invalid chat request tools")
			}
			kept := make([][]byte, 0, len(tools))
			for _, tool := range tools {
				var definition struct {
					Function struct {
						Name string `json:"name"`
					} `json:"function"`
				}
				if json.Unmarshal(tool, &definition) != nil || !SurfaceAllows(surface, definition.Function.Name) {
					changed = true
					continue
				}
				kept = append(kept, tool)
			}
			left = len(kept)
			values[i] = append(append([]byte("["), bytes.Join(kept, []byte(","))...), ']')
		}
	}
	if choice != nil {
		trimmed := bytes.TrimSpace(choice)
		var forced struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if bytes.HasPrefix(trimmed, []byte("{")) && (json.Unmarshal(choice, &forced) != nil || !SurfaceAllows(surface, forced.Function.Name)) {
			return nil, errWithheldTool
		}
		if bytes.Equal(trimmed, []byte(`"required"`)) && left == 0 {
			return nil, errWithheldTool
		}
	}
	if !changed {
		return raw, nil
	}
	var b bytes.Buffer
	b.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		encoded, _ := json.Marshal(key)
		b.Write(encoded)
		b.WriteByte(':')
		b.Write(values[i])
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// checkResponseTools refuses a chat completion answer that proposes a tool the
// surface withholds, or that could carry a tool call the check cannot see. It
// is the second layer behind the gateway adapters' exact-name check,
// mirroring the broker's review response policy, and follows how the pinned
// SCC reads an answer (sc-agent-cli src/core/provider.ts
// handleNonStreamResponse, src/core/agent.ts embedded tool-call recovery):
//
//   - every choices[].message and choices[].delta is read (SCC reads
//     message ?? delta of the first choice);
//   - each tool_calls entry, and a legacy function_call, must name only tools
//     the surface offers, in its function object and at its top level (SCC
//     falls back to the top level when function is not an object);
//   - content must be a string or null: SCC turns typed content parts
//     ({"type":"tool_use"|"tool_call","name":...}) into tool calls;
//   - string content may not match SCC's own tool-call markup gate
//     (embeddedMarkup), from which SCC recovers calls such as
//     <tool_call>{"name":...}</tool_call>.
//
// It fails closed: an answer it cannot read (not one JSON object, a duplicate
// key at any level it reads, choices, tool_calls or function_call that are not
// an array or object as expected, a call without a name) is refused. An answer
// with no choices member proposes nothing and is accepted.
func checkResponseTools(raw []byte, surface string) error {
	keys, values, err := orderedFields(raw)
	if err != nil {
		return errWithheldProposal
	}
	for i, key := range keys {
		if key != "choices" {
			continue
		}
		var choices []json.RawMessage
		if json.Unmarshal(values[i], &choices) != nil {
			return errWithheldProposal
		}
		for _, choice := range choices {
			choiceKeys, choiceValues, err := orderedFields(choice)
			if err != nil {
				return errWithheldProposal
			}
			for j, member := range choiceKeys {
				if member != "message" && member != "delta" {
					continue
				}
				if err := checkMessageTools(choiceValues[j], surface); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// embeddedMarkup is SCC's ACTION_MARKUP_RE (sc-agent-cli
// src/utils/embedded-tool-calls.ts at the pinned revision): content it
// matches is parsed for tool calls. JavaScript's \s also matches Unicode
// spaces, so the class lists them; Go's case folding is a superset of the
// JavaScript non-Unicode /i, so this matches at least what SCC matches.
// The gateway's Python mirror (tools/codexcli_openai_wrapper.py) must decide
// identically; testdata/embedded_markup.json is the table both suites run.
var embeddedMarkup = regexp.MustCompile(`(?i)<\|channel\||</?(?:[a-zA-Z][\w-]*:)?(?:tool_call|invoke|function_calls|function_call)\b|<function[\s\x{0B}\x{A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}\x{FEFF}=>]`)

// checkMessageTools checks one assistant message (checkResponseTools). A null
// message or member proposes nothing.
func checkMessageTools(raw json.RawMessage, surface string) error {
	if isNull(raw) {
		return nil
	}
	keys, values, err := orderedFields(raw)
	if err != nil {
		return errWithheldProposal
	}
	for i, key := range keys {
		if isNull(values[i]) {
			continue
		}
		switch key {
		case "content":
			var text string
			if json.Unmarshal(values[i], &text) != nil || embeddedMarkup.MatchString(text) {
				return errWithheldProposal
			}
		case "tool_calls":
			var calls []json.RawMessage
			if json.Unmarshal(values[i], &calls) != nil {
				return errWithheldProposal
			}
			for _, call := range calls {
				if !callAllowed(call, surface) {
					return errWithheldProposal
				}
			}
		case "function_call":
			if !callAllowed(values[i], surface) {
				return errWithheldProposal
			}
		}
	}
	return nil
}

// callAllowed reports whether one wire tool call names only tools the surface
// offers: every name it carries, in its function object and at its top level,
// must be offered, and it must carry at least one. A function member that is
// not an object, or a name that is not a string, is not allowed.
func callAllowed(raw json.RawMessage, surface string) bool {
	keys, values, err := orderedFields(raw)
	if err != nil {
		return false
	}
	named := false
	for i, key := range keys {
		switch key {
		case "name":
			if !nameAllowed(values[i], surface) {
				return false
			}
			named = true
		case "function":
			functionKeys, functionValues, err := orderedFields(values[i])
			if err != nil {
				return false
			}
			for j, member := range functionKeys {
				if member == "name" {
					if !nameAllowed(functionValues[j], surface) {
						return false
					}
					named = true
				}
			}
		}
	}
	return named
}

func nameAllowed(raw json.RawMessage, surface string) bool {
	var name string
	return json.Unmarshal(raw, &name) == nil && SurfaceAllows(surface, name)
}

func isNull(raw json.RawMessage) bool { return bytes.Equal(bytes.TrimSpace(raw), []byte("null")) }

// orderedFields decodes one JSON object into its keys, in order, and their
// raw values. Duplicate keys are refused.
func orderedFields(raw []byte) ([]string, []json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return nil, nil, errors.New("expected JSON object")
	}
	var keys []string
	var values []json.RawMessage
	seen := map[string]bool{}
	for d.More() {
		token, err := d.Token()
		if err != nil {
			return nil, nil, err
		}
		key, ok := token.(string)
		if !ok || seen[key] {
			return nil, nil, errors.New("invalid JSON key")
		}
		seen[key] = true
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return nil, nil, err
		}
		keys = append(keys, key)
		values = append(values, value)
	}
	if token, err := d.Token(); err != nil || token != json.Delim('}') {
		return nil, nil, errors.New("invalid JSON object")
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, nil, errors.New("trailing JSON")
	}
	return keys, values, nil
}
