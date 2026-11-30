package modelmailbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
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

var errWithheldTool = errors.New("request forces a withheld tool")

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
// request does not offer.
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
