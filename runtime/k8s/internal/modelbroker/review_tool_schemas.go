package modelbroker

import (
	"encoding/json"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
)

// reviewToolSchemas are the broker's own definitions of the review's read
// tools (issue #1860). SCC's definitions are looser than reviewArguments:
// search_text calls path and glob aliases and offers regex, line ranges are
// any number, and no tool refuses extra keys, so a model that follows them
// can propose a call the broker refuses. The broker sends these instead on
// every review turn. Each schema states exactly what reviewArguments
// accepts: additionalProperties false, integer line ranges 1-100000, regex
// only false, and the path rules and the path-or-glob choice in the
// descriptions (top-level oneOf is not portable across providers). The
// search_text pattern is described as SCC runs it: a case-insensitive literal
// match (sc-agent-cli 1f2367ab, src/tools/search-text.ts). They are
// guidance only: reviewArguments still decides every answer.
var reviewToolSchemas = map[string]struct{ description, parameters string }{
	"read_file": {
		description: "Read a file of the workspace, optionally a line range.",
		parameters:  `{"type":"object","properties":{"path":{"type":"string","description":"File path relative to the workspace root, such as src/app.py: ` + reviewPathRules + `, no glob characters."},"offset":{"type":"integer","minimum":1,"maximum":100000,"description":"Optional first line to read, 1-indexed. ` + reviewIntegerRule + `"},"limit":{"type":"integer","minimum":1,"maximum":100000,"description":"Optional number of lines to read. ` + reviewIntegerRule + `"}},"required":["path"],"additionalProperties":false}`,
	},
	"list_dir": {
		description: "List the entries of one directory of the workspace (one level, not recursive).",
		parameters:  `{"type":"object","properties":{"path":{"type":"string","description":"Directory relative to the workspace root, such as src/lib, or \".\" for the root: ` + reviewPathRules + `, no glob characters. Omit for the root."}},"additionalProperties":false}`,
	},
	"search_text": {
		description: "Search files of the workspace for a literal text. Give exactly one of path or glob.",
		parameters:  `{"type":"object","properties":{"pattern":{"type":"string","minLength":1,"description":"Literal text to find, case-insensitive; not a regular expression. 1 to 512 bytes of UTF-8, no control characters (no tab or newline)."},"path":{"type":"string","description":"One file to search, relative to the workspace root: ` + reviewPathRules + `. Use either path or glob, never both."},"glob":{"type":"string","description":"Glob of the files to search, relative to the workspace root, such as src/**/*.py: ` + reviewPathRules + `. Use either path or glob, never both."},"regex":{"type":"boolean","enum":[false],"description":"Optional; only false is accepted."}},"required":["pattern"],"additionalProperties":false}`,
	},
	"code_query": {
		description: "List the classes, functions and signatures of one source file (.ts, .js, .java, .py, .go, .rs).",
		parameters:  `{"type":"object","properties":{"path":{"type":"string","description":"Source file path relative to the workspace root: ` + reviewPathRules + `, no glob characters."}},"required":["path"],"additionalProperties":false}`,
	},
}

// reviewPathRules states reviewPath's rules in the tool definitions, as JSON
// string content: \\ is one backslash. Glob characters are named per tool.
const reviewPathRules = `no leading ./, / or -, no inner . segment (such as src/./a), no .. or .git segment, no empty segment (so no trailing slash), none of the characters \\ ~ : ! { } ( ), no control characters, at most 512 bytes`

// reviewIntegerRule states that a line number is a JSON integer without a
// decimal point or exponent: reviewArguments refuses 1.0 and 1e1 although
// JSON Schema accepts them as integers.
const reviewIntegerRule = `Write it as a whole number without a decimal point or exponent, such as 10, never 10.0 or 1e1.`

// reviewToolSchemasPayload returns the request with the description and
// parameters of every read tool it defines replaced by reviewToolSchemas.
// Every other tool, field and message keeps its JSON value; a request without
// tools is returned unchanged. A request whose tools are not a JSON array of
// objects is refused.
func reviewToolSchemasPayload(raw []byte) ([]byte, error) {
	var fields map[string]json.RawMessage
	if authority.DecodeStrict(raw, &fields) != nil || fields == nil {
		return nil, ErrRejected
	}
	value, ok := fields["tools"]
	if !ok {
		return raw, nil
	}
	var tools []map[string]json.RawMessage
	if authority.DecodeStrict(value, &tools) != nil {
		return nil, ErrRejected
	}
	changed := false
	for _, tool := range tools {
		if tool == nil {
			return nil, ErrRejected
		}
		raw, ok := tool["function"]
		if !ok {
			continue
		}
		var function map[string]json.RawMessage
		if authority.DecodeStrict(raw, &function) != nil || function == nil {
			return nil, ErrRejected
		}
		var name string
		if authority.DecodeStrict(function["name"], &name) != nil {
			continue
		}
		schema, ok := reviewToolSchemas[name]
		if !ok {
			continue
		}
		description, err := encodeVerbatim(schema.description)
		if err != nil {
			return nil, ErrRejected
		}
		function["description"], function["parameters"] = description, json.RawMessage(schema.parameters)
		if tool["function"], err = encodeVerbatim(function); err != nil {
			return nil, ErrRejected
		}
		changed = true
	}
	if !changed {
		return raw, nil
	}
	var err error
	if fields["tools"], err = encodeVerbatim(tools); err != nil {
		return nil, ErrRejected
	}
	return encodeVerbatim(fields)
}

// ReviewRequestTools is the request a review turn sends for the worker's
// raw request before any turn-specific rewrite: the worker's request with
// the broker's read tool definitions (reviewToolSchemasPayload).
func ReviewRequestTools(raw []byte) ([]byte, error) { return reviewToolSchemasPayload(raw) }
