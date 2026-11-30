package modelmailbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// ShellToolName is the coding agent's shell tool, removed from the requests of
// a generation whose build and test run only through CI tools.
const ShellToolName = "run_shell"

var errOmittedTool = errors.New("request forces an omitted tool")

// OmitShellTool makes the server remove the shell tool's definition from every
// chat request before it is published, so the model is never offered it. The
// agent registers every tool it has regardless of its configuration; its
// trusted configuration also refuses any shell command, so this only keeps the
// model from spending calls on a tool it cannot use.
func (s *Server) OmitShellTool() { s.omitShell = true }

// withoutTool returns the request with the named function tool's definitions
// removed from "tools", and every other member byte-identical and in order. A
// request without such a definition is returned unchanged (the same bytes). A
// tool_choice that forces the removed tool is refused.
func withoutTool(raw []byte, name string) ([]byte, error) {
	keys, values, err := orderedFields(raw)
	if err != nil {
		return nil, err
	}
	changed := false
	for i, key := range keys {
		switch key {
		case "tool_choice":
			var choice struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			}
			if bytes.HasPrefix(bytes.TrimSpace(values[i]), []byte("{")) && json.Unmarshal(values[i], &choice) == nil && choice.Function.Name == name {
				return nil, errOmittedTool
			}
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
				if json.Unmarshal(tool, &definition) == nil && definition.Function.Name == name {
					changed = true
					continue
				}
				kept = append(kept, tool)
			}
			values[i] = append(append([]byte("["), bytes.Join(kept, []byte(","))...), ']')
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
