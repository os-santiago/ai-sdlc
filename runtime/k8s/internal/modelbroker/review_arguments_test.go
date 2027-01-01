package modelbroker

import (
	"encoding/json"
	"errors"
	"path"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
)

// legacyReviewArguments is reviewArguments as it was before issue #1860
// (ai-sdlc 12a73927), kept verbatim for the differential test.
func legacyReviewArguments(name, arguments string) bool {
	if len(arguments) == 0 || len(arguments) > 2048 || !utf8.ValidString(arguments) {
		return false
	}
	var fields map[string]json.RawMessage
	if authority.DecodeStrict([]byte(arguments), &fields) != nil || fields == nil {
		return false
	}
	stringField := func(key string) string {
		var v string
		if authority.DecodeStrict(fields[key], &v) != nil {
			return ""
		}
		return v
	}
	switch name {
	case "read_file", "code_query", "list_dir":
		p := stringField("path")
		if name == "list_dir" && fields["path"] == nil {
			p = "."
		}
		if !reviewPath(p, false, name == "list_dir") {
			return false
		}
		for key, v := range fields {
			if key == "path" {
				continue
			}
			if name != "read_file" || (key != "offset" && key != "limit") {
				return false
			}
			var n int
			if authority.DecodeStrict(v, &n) != nil || n < 1 || n > 100000 {
				return false
			}
		}
	case "search_text":
		pattern := stringField("pattern")
		if pattern == "" || len(pattern) > 512 || strings.IndexFunc(pattern, unicode.IsControl) >= 0 {
			return false
		}
		// Regex execution is unnecessary for this bounded recipe and can consume
		// unbounded CPU in SCC's JS engine. Literal search only.
		if raw, ok := fields["regex"]; ok {
			var value bool
			if authority.DecodeStrict(raw, &value) != nil || value || string(raw) == "null" {
				return false
			}
		}
		_, hasPath := fields["path"]
		_, hasGlob := fields["glob"]
		if hasPath == hasGlob {
			return false
		}
		key := "path"
		if hasGlob {
			key = "glob"
		}
		if !reviewPath(stringField(key), true, false) {
			return false
		}
		for key := range fields {
			if key != "pattern" && key != "path" && key != "glob" && key != "regex" {
				return false
			}
		}
	default:
		return false
	}
	return true
}

var _ = path.IsAbs

// argumentCorpus holds accepted and refused arguments for every read tool:
// the shapes models send, every rule's edge, and Sonnet-shaped proposals
// (synthetic, issue #1860).
var argumentCorpus = map[string][]string{
	"read_file": {`{"path":"src/a.go"}`, `{"path": "deploy/client-update/cpeer-update.sh"}`, `{"path":"a","offset":1,"limit":100000}`, `{"path":"a","offset":0}`, `{"path":"a","limit":100001}`,
		`{"path":"a","offset":"10"}`, `{"path":"a","offset":1.5}`, `{"path":"a","offset":null}`, `{"path":"a","start_line":1}`, `{"path":"a","end_line":9,"offset":0}`, `{"path":"./a"}`, `{"path":"/etc/passwd"}`,
		`{"path":"a/../b"}`, `{"path":".git/config"}`, `{"path":"src/"}`, `{"path":"src/*.go"}`, `{"path":""}`, `{}`, `{"path":1}`, `{"path":"a","path":"b"}`, `[]`, `null`, ``, `{"path":"~/a"}`, `{"path":"a:b"}`, `{"path":"-a"}`,
		`{"path":"a\u0000"}`, `{"path":"` + strings.Repeat("a", 513) + `"}`, `{"path":"a","limit":20,"offset":5}`, `{"path":"a","offset":5,"limit":0}`},
	"list_dir":   {`{}`, `{"path":"."}`, `{"path":"src/context_peer"}`, `{"path":"deploy/"}`, `{"path":"./deploy"}`, `{"path":"deploy","recursive":true}`, `{"path":".","depth":2}`, `{"path":""}`, `{"path":null}`, `{"path":".."}`, `{"path":"src/**"}`},
	"code_query": {`{"path":"src/a.py"}`, `{"path":"src/a.py","symbol":"main"}`, `{"path":"."}`, `{"path":"src/"}`, `{}`},
	"search_text": {`{"pattern":"x","path":"a.go"}`, `{"pattern": "cpeer-update", "glob": "**/*.py"}`, `{"pattern":"x","glob":"tests/**"}`, `{"pattern":"x","path":"a","glob":"*.go"}`, `{"pattern":"x"}`,
		`{"pattern":"x","path":"."}`, `{"pattern":"x","glob":"**/*.{py,sh}"}`, `{"pattern":"x","glob":"src/(a|b)/*.go"}`, `{"pattern":"x","path":"a","regex":false}`, `{"pattern":"x","path":"a","regex":true}`, `{"pattern":"x","path":"a","regex":null}`,
		`{"pattern":"x","path":"a","regex":"false"}`, `{"pattern":"x","path":"a","case_sensitive":false}`, `{"pattern":"x","glob":"*.go","ignore_case":true}`, `{"pattern":"","path":"a"}`, `{"pattern":"a\tb","path":"a"}`, `{"pattern":"x","path":"/abs"}`,
		`{"pattern":"x","glob":"../*"}`, `{"pattern":"x","path":"src/","regex":true}`, `{"pattern":"persistent=|Persistent=","glob":"deploy/**/*","regex":true}`, `{"pattern":"x","glob":""}`, `{"pattern":1,"path":"a"}`, `{"pattern":"x","glob":"src/**/*.py","path":"src"}`},
	"run_shell": {`{"command":"true"}`},
}

// Issue #1860: reviewArguments accepts and refuses exactly what it did
// before; it only names the failed check, from the closed set, for the tool.
func TestReviewArgumentsMatchesLegacy(t *testing.T) {
	for name, corpus := range argumentCorpus {
		for _, args := range corpus {
			checkLegacyEquivalence(t, name, args)
		}
	}
}

func checkLegacyEquivalence(t *testing.T, name, args string) {
	t.Helper()
	check := reviewArguments(name, args)
	if legacyReviewArguments(name, args) != (check == "") {
		t.Fatalf("%s %q: legacy %v, check %q", name, args, legacyReviewArguments(name, args), check)
	}
	if slices.Contains(reviewReadTools, name) && check != "" && (!slices.Contains(ReviewArgumentChecks, check) || !strings.HasPrefix(check, name+":")) {
		t.Fatalf("%s %q: check %q outside the closed set", name, args, check)
	}
}

func FuzzReviewArgumentsMatchesLegacy(f *testing.F) {
	for name, corpus := range argumentCorpus {
		for _, args := range corpus {
			f.Add(name, args)
		}
	}
	f.Fuzz(func(t *testing.T, name, args string) {
		checkLegacyEquivalence(t, name, args)
	})
}

// Each refusal names the first rule its arguments break, including the
// shapes SCC's own tool definitions invite (path and glob as aliases, a
// regex search, extra keys) and a Sonnet-shaped refused proposal.
func TestReviewArgumentChecksNameTheRule(t *testing.T) {
	for _, tc := range []struct{ name, args, check string }{
		{"read_file", ``, "read_file:envelope"},
		{"read_file", `{"path":"a","path":"b"}`, "read_file:envelope"},
		{"read_file", `{"path":"src/"}`, "read_file:path"},
		{"read_file", `{"path":"./src/a.go"}`, "read_file:path"},
		{"read_file", `{"path":"a","start_line":10}`, "read_file:unknown-key"},
		{"read_file", `{"path":"a","offset":0,"end_line":3}`, "read_file:unknown-key"},
		{"read_file", `{"path":"a","offset":0}`, "read_file:line-range"},
		{"read_file", `{"path":"a","limit":"50"}`, "read_file:line-range"},
		{"list_dir", `{"path":"deploy/"}`, "list_dir:path"},
		{"list_dir", `{"path":"deploy","recursive":true}`, "list_dir:unknown-key"},
		{"list_dir", `{"path":".","offset":1}`, "list_dir:unknown-key"},
		{"code_query", `{"path":"a.py","symbol":"main"}`, "code_query:unknown-key"},
		{"code_query", `{}`, "code_query:path"},
		{"search_text", `{"pattern":"","path":"a"}`, "search_text:pattern"},
		{"search_text", `{"pattern":"a|b","path":"a","regex":true}`, "search_text:regex"},
		{"search_text", `{"pattern":"x","glob":"src/**/*.py","path":"src"}`, "search_text:path-and-glob"},
		{"search_text", `{"pattern":"x"}`, "search_text:no-scope"},
		{"search_text", `{"pattern":"x","path":"."}`, "search_text:path"},
		{"search_text", `{"pattern":"x","glob":"**/*.{py,sh}"}`, "search_text:glob"},
		{"search_text", `{"pattern":"x","path":"a","case_sensitive":false}`, "search_text:unknown-key"},
		{"search_text", `[1]`, "search_text:envelope"},
	} {
		if got := reviewArguments(tc.name, tc.args); got != tc.check {
			t.Errorf("%s %s: %q, want %q", tc.name, tc.args, got, tc.check)
		}
	}
	if len(ReviewArgumentChecks) != 18 || reviewArguments("run_shell", `{"command":"true"}`) != "-" || slices.Contains(ReviewArgumentChecks, "-") {
		t.Fatal("closed set", ReviewArgumentChecks)
	}
}

// A tool-arguments refusal is an ArgumentRefusal that is the ResponseRefusal
// tool-arguments, an ErrRejected and not a format refusal; its error names
// the rule only. An argument value that spells a check cannot choose it.
func TestArgumentRefusalIsToolArguments(t *testing.T) {
	raw := toolAnswer(nil, [2]string{"read_file", `{"path":"src/a.go"}`}, [2]string{"search_text", `{"pattern":"read_file:line-range","glob":"src/**/*.py","path":"src"}`})
	o, format, err := observeReviewResponse(raw, "review-model")
	var rule ResponseRefusal
	var check ArgumentRefusal
	if format || o.Version != "" || !errors.As(err, &rule) || rule != RefusalToolArguments || !errors.As(err, &check) || check != "search_text:path-and-glob" || !errors.Is(err, ErrRejected) {
		t.Fatal(o, format, err, rule, check)
	}
	if err.Error() != "review answer refused: tool-arguments" || strings.Contains(err.Error(), "src") {
		t.Fatalf("error text %q", err.Error())
	}
	// Other refusals carry no argument check.
	if _, _, err := observeReviewResponse(toolAnswer(nil, [2]string{"run_shell", `{"command":"true"}`}), "review-model"); errors.As(err, &check) {
		t.Fatal("argument check on another rule", err)
	}
	var none *ResponseRefusal
	if (ArgumentRefusal("x")).As(&none) {
		t.Fatal("As matched another target")
	}
}

// A Sonnet-shaped read turn (synthetic, issue #1860) whose search names both
// path and glob, as SCC's definitions invite, is refused as
// search_text:path-and-glob; the same turn with the glob alone is accepted.
func TestSonnetShapedPathAndGlobSearch(t *testing.T) {
	empty := ""
	refused := toolAnswer(&empty, [2]string{"read_file", `{"path": "deploy/client-update/cpeer-update.timer"}`},
		[2]string{"search_text", `{"pattern": "Persistent", "path": "deploy", "glob": "deploy/**/*.timer"}`})
	var check ArgumentRefusal
	if _, _, err := observeReviewResponse(refused, "review-model"); !errors.As(err, &check) || check != "search_text:path-and-glob" {
		t.Fatal(err)
	}
	accepted := toolAnswer(&empty, [2]string{"read_file", `{"path": "deploy/client-update/cpeer-update.timer"}`},
		[2]string{"search_text", `{"pattern": "Persistent", "glob": "deploy/**/*.timer"}`})
	if o, _, err := observeReviewResponse(accepted, "review-model"); err != nil || reviewToolCalls(o) != 2 {
		t.Fatal(o, err)
	}
}

// The broker's tool definitions state exactly what reviewArguments accepts:
// the same keys, required path and pattern, no other keys, integer line
// ranges within its bounds, and regex only false. Every example in a
// description is accepted.
func TestReviewToolSchemasStateTheArgumentRules(t *testing.T) {
	keys := map[string][]string{"read_file": {"limit", "offset", "path"}, "list_dir": {"path"}, "code_query": {"path"}, "search_text": {"glob", "path", "pattern", "regex"}}
	required := map[string][]string{"read_file": {"path"}, "list_dir": nil, "code_query": {"path"}, "search_text": {"pattern"}}
	if len(reviewToolSchemas) != len(reviewReadTools) {
		t.Fatal("tools", len(reviewToolSchemas))
	}
	for _, name := range reviewReadTools {
		schema, ok := reviewToolSchemas[name]
		if !ok || schema.description == "" {
			t.Fatal("missing", name)
		}
		var parameters struct {
			Type       string                     `json:"type"`
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
			Additional *bool                      `json:"additionalProperties"`
		}
		if authority.DecodeStrict([]byte(schema.parameters), &parameters) != nil || parameters.Type != "object" || parameters.Additional == nil || *parameters.Additional {
			t.Fatal(name, "schema", schema.parameters)
		}
		var got []string
		for key := range parameters.Properties {
			got = append(got, key)
		}
		slices.Sort(got)
		if !slices.Equal(got, keys[name]) || !slices.Equal(parameters.Required, required[name]) {
			t.Fatal(name, got, parameters.Required)
		}
		if strings.Contains(schema.parameters, "oneOf") || strings.Contains(schema.parameters, "anyOf") {
			t.Fatal(name, "top-level combinators are not portable")
		}
	}
	var line struct {
		Properties map[string]struct {
			Type    string `json:"type"`
			Minimum int    `json:"minimum"`
			Maximum int    `json:"maximum"`
		} `json:"properties"`
	}
	if json.Unmarshal([]byte(reviewToolSchemas["read_file"].parameters), &line) != nil {
		t.Fatal("read_file")
	}
	for _, key := range []string{"offset", "limit"} {
		if p := line.Properties[key]; p.Type != "integer" || p.Minimum != 1 || p.Maximum != 100000 {
			t.Fatal(key, p)
		}
	}
	var search struct {
		Properties struct {
			Regex struct {
				Type string `json:"type"`
				Enum []bool `json:"enum"`
			} `json:"regex"`
		} `json:"properties"`
	}
	if json.Unmarshal([]byte(reviewToolSchemas["search_text"].parameters), &search) != nil || search.Properties.Regex.Type != "boolean" || !slices.Equal(search.Properties.Regex.Enum, []bool{false}) {
		t.Fatal("regex", search)
	}
	// SCC matches the pattern case-insensitively (sc-agent-cli 1f2367ab,
	// src/tools/search-text.ts: line.toLowerCase().includes(pattern.toLowerCase())).
	var pattern struct {
		Properties struct {
			Pattern struct {
				Description string `json:"description"`
			} `json:"pattern"`
		} `json:"properties"`
	}
	if json.Unmarshal([]byte(reviewToolSchemas["search_text"].parameters), &pattern) != nil || !strings.Contains(pattern.Properties.Pattern.Description, "case-insensitive") || strings.Contains(pattern.Properties.Pattern.Description, "case-sensitive") {
		t.Fatal("pattern description", pattern.Properties.Pattern.Description)
	}
	for name, args := range map[string]string{"read_file": `{"path":"src/app.py"}`, "list_dir": `{"path":"src/lib"}`, "search_text": `{"pattern":"x","glob":"src/**/*.py"}`} {
		if reviewArguments(name, args) != "" {
			t.Fatal("description example refused", name, args)
		}
	}
}

// The rewrite replaces only the read tools' description and parameters:
// another tool, the messages and every other field keep their JSON value. A
// request without tools is unchanged, and tools that are not objects are
// refused.
func TestReviewToolSchemasPayload(t *testing.T) {
	scc := `{"model":"review-model","max_tokens":2048,"tool_choice":"auto","messages":[{"role":"user","content":"Review <a> & b"}],"tools":[` +
		`{"type":"function","function":{"name":"search_text","description":"Search for text patterns in files (supports glob patterns)","parameters":{"type":"object","properties":{"pattern":{"type":"string"},"glob":{"type":"string"},"path":{"type":"string"},"regex":{"type":"boolean"}},"required":["pattern"]}}},` +
		`{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}},` +
		`{"type":"function","function":{"name":"web_fetch","description":"Fetch","parameters":{"type":"object","properties":{"url":{"type":"string"}}}}}]}`
	out, err := reviewToolSchemasPayload([]byte(scc))
	if err != nil {
		t.Fatal(err)
	}
	var before, after struct {
		Model     string            `json:"model"`
		MaxTokens int               `json:"max_tokens"`
		Choice    string            `json:"tool_choice"`
		Messages  []json.RawMessage `json:"messages"`
		Tools     []struct {
			Type     string `json:"type"`
			Function struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Parameters  json.RawMessage `json:"parameters"`
			} `json:"function"`
		} `json:"tools"`
	}
	if authority.DecodeStrict([]byte(scc), &before) != nil || authority.DecodeStrict(out, &after) != nil || len(after.Tools) != 3 {
		t.Fatal(string(out))
	}
	if after.Model != before.Model || after.MaxTokens != before.MaxTokens || after.Choice != "auto" || len(after.Messages) != 1 || string(after.Messages[0]) != string(before.Messages[0]) {
		t.Fatal("other fields changed", string(out))
	}
	for i, tool := range after.Tools {
		want, ok := reviewToolSchemas[tool.Function.Name]
		if !ok {
			if tool.Function.Description != before.Tools[i].Function.Description || string(tool.Function.Parameters) != string(before.Tools[i].Function.Parameters) {
				t.Fatal("other tool changed", tool.Function.Name)
			}
			continue
		}
		if tool.Type != "function" || tool.Function.Description != want.description || string(tool.Function.Parameters) != want.parameters {
			t.Fatal("read tool not replaced", tool.Function.Name, string(tool.Function.Parameters))
		}
	}
	if !strings.Contains(string(out), "Review <a> & b") {
		t.Fatal("HTML escaped", string(out))
	}
	plain := []byte(`{"model":"review-model","messages":[{"role":"user","content":"x"}]}`)
	if got, err := reviewToolSchemasPayload(plain); err != nil || string(got) != string(plain) {
		t.Fatal("no tools", string(got), err)
	}
	other := []byte(`{"model":"review-model","messages":[],"tools":[{"type":"function","function":{"name":"web_fetch"}}]}`)
	if got, err := reviewToolSchemasPayload(other); err != nil || string(got) != string(other) {
		t.Fatal("no read tools", string(got), err)
	}
	for _, bad := range []string{`{"tools":{}}`, `{"tools":[1]}`, `{"tools":[null]}`, `{"tools":[{"function":1}]}`, `{"tools":[{"function":null}]}`, `{"tools":[],"tools":[]}`, `[]`, `x`} {
		if _, err := reviewToolSchemasPayload([]byte(bad)); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}

// The tool-arguments re-ask note is a fixed text apart from the format note:
// it names every read tool and the argument rules, and asks for tool calls,
// never a verdict.
func TestReviewArgumentsReaskNote(t *testing.T) {
	note := ReviewArgumentsReaskNote
	if note == ReviewReaskNote || strings.Contains(strings.ToLower(note), "verdict") || !utf8.ValidString(note) || strings.IndexFunc(note, func(r rune) bool { return unicode.IsControl(r) }) >= 0 {
		t.Fatal(note)
	}
	for _, want := range []string{"read_file", "list_dir", "code_query", "search_text", `"offset"`, `"limit"`, "exactly one of", `"regex" may only be false`, "no trailing slash", "no braces", "no other keys"} {
		if !strings.Contains(note, want) {
			t.Fatal("note misses", want)
		}
	}
	retry, err := reviewReaskPayload([]byte(`{"model":"m","messages":[{"role":"user","content":"x"}]}`), note)
	var request struct {
		Messages []struct{ Role, Content string } `json:"messages"`
	}
	if err != nil || json.Unmarshal(retry, &request) != nil || len(request.Messages) != 2 || request.Messages[1].Role != "user" || request.Messages[1].Content != note {
		t.Fatal(string(retry), err)
	}
}

// Every rule a tool definition states is one reviewArguments enforces
// (CodeRabbit on #1863): the forbidden path characters, each refused; the
// pattern's minLength 1, 512-byte UTF-8 bound and control-character ban;
// and line numbers written without a decimal point. The validator stays the
// authority.
func TestReviewToolSchemaClaimsMatchTheValidator(t *testing.T) {
	type property struct {
		Type        string `json:"type"`
		Description string `json:"description"`
		MinLength   *int   `json:"minLength"`
		MaxLength   *int   `json:"maxLength"`
	}
	properties := func(name string) map[string]property {
		var parameters struct {
			Properties map[string]property `json:"properties"`
		}
		if json.Unmarshal([]byte(reviewToolSchemas[name].parameters), &parameters) != nil {
			t.Fatal(name, reviewToolSchemas[name].parameters)
		}
		return parameters.Properties
	}
	paths := map[string][]string{"read_file": {"path"}, "list_dir": {"path"}, "code_query": {"path"}, "search_text": {"path", "glob"}}
	for name, keys := range paths {
		for _, key := range keys {
			description := properties(name)[key].Description
			for _, c := range []string{`\`, "~", ":", "!", "{", "}", "(", ")"} {
				if !strings.Contains(description, " "+c+" ") && !strings.Contains(description, " "+c+",") {
					t.Fatalf("%s.%s does not name %q: %s", name, key, c, description)
				}
				args := `{"path":"src/a` + strings.ReplaceAll(c, `\`, `\\`) + `b.py"}`
				if name == "search_text" {
					args = `{"pattern":"x","` + key + `":"src/a` + strings.ReplaceAll(c, `\`, `\\`) + `b.py"}`
				}
				if reviewArguments(name, args) == "" {
					t.Fatalf("%s accepts %s", name, args)
				}
			}
			inner := `{"path":"src/./a.py"}`
			if name == "search_text" {
				inner = `{"pattern":"x","` + key + `":"src/./a.py"}`
			}
			if reviewArguments(name, inner) == "" {
				t.Fatalf("%s accepts %s", name, inner)
			}
			for _, want := range []string{"no leading ./, / or -", "no inner . segment", "no control characters", "at most 512 bytes", "no trailing slash"} {
				if !strings.Contains(description, want) {
					t.Fatalf("%s.%s misses %q", name, key, want)
				}
			}
		}
	}
	// A lone "." stays the list_dir root.
	if reviewArguments("list_dir", `{"path":"."}`) != "" || !strings.Contains(properties("list_dir")["path"].Description, `"." for the root`) {
		t.Fatal("list_dir root")
	}
	pattern := properties("search_text")["pattern"]
	if pattern.MinLength == nil || *pattern.MinLength != 1 || pattern.MaxLength != nil || !strings.Contains(pattern.Description, "1 to 512 bytes of UTF-8") || !strings.Contains(pattern.Description, "no control characters") {
		t.Fatalf("pattern %+v", pattern)
	}
	for args, ok := range map[string]bool{
		`{"pattern":"","path":"a"}`: false, `{"pattern":"a\tb","path":"a"}`: false, `{"pattern":"a\nb","path":"a"}`: false,
		`{"pattern":"` + strings.Repeat("a", 512) + `","path":"a"}`: true, `{"pattern":"` + strings.Repeat("a", 513) + `","path":"a"}`: false,
		`{"pattern":"` + strings.Repeat("é", 256) + `","path":"a"}`: true, `{"pattern":"` + strings.Repeat("é", 257) + `","path":"a"}`: false,
	} {
		if (reviewArguments("search_text", args) == "") != ok {
			t.Fatalf("search_text %.40s: accepted %v", args, !ok)
		}
	}
	for _, key := range []string{"offset", "limit"} {
		if p := properties("read_file")[key]; p.Type != "integer" || !strings.Contains(p.Description, "without a decimal point or exponent") || !strings.Contains(p.Description, "never 10.0 or 1e1") {
			t.Fatalf("%s %+v", key, p)
		}
		if reviewArguments("read_file", `{"path":"a","`+key+`":10.0}`) == "" || reviewArguments("read_file", `{"path":"a","`+key+`":1e1}`) == "" || reviewArguments("read_file", `{"path":"a","`+key+`":10}`) != "" {
			t.Fatal(key, "integer rule")
		}
	}
}
