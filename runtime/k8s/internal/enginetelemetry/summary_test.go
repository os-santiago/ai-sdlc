package enginetelemetry

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"
)

func validLine(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/valid-line.json")
	if err != nil {
		t.Fatal(err)
	}
	return bytes.TrimSuffix(raw, []byte("\n"))
}

// mutate decodes the valid line, applies edit and re-encodes it.
func mutate(t *testing.T, edit func(map[string]any)) []byte {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(validLine(t), &doc); err != nil {
		t.Fatal(err)
	}
	edit(doc)
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func sub(doc map[string]any, key string) map[string]any { return doc[key].(map[string]any) }

func TestParseAcceptsTheEngineLine(t *testing.T) {
	s, err := Parse(validLine(t))
	if err != nil {
		t.Fatal(err)
	}
	if s.ExitCode != 0 || s.ExitKind != "success" || s.StepCount != 4 || len(s.Steps) != 4 || s.Tools.ByTool["run_shell"].Refused != 1 || s.Files.RewritesPerFile["1"] != 1 || *s.Engine.Revision != "2777669e0cfb7af5af68b94c2d8c8848a596cf68" || s.Timing.TotalMs != 853 {
		t.Fatalf("summary not read faithfully: %+v", s)
	}
	canonical, err := s.MarshalCanonical()
	if err != nil {
		t.Fatal(err)
	}
	again, err := Parse(canonical)
	if err != nil {
		t.Fatal("canonical form refused", err)
	}
	if !equalJSON(canonical, validLine(t)) {
		t.Fatal("canonical form changed the document")
	}
	if again.Tokens != s.Tokens {
		t.Fatal("round trip changed the summary")
	}
}

func TestParseRefusesEveryShapeOutsideTheSchema(t *testing.T) {
	cases := map[string][]byte{
		"empty":            {},
		"not json":         []byte("schemaVersion=2"),
		"array":            []byte("[]"),
		"trailing value":   append(validLine(t), []byte(" {}")...),
		"embedded newline": append(append([]byte{}, validLine(t)[:10]...), append([]byte("\n"), validLine(t)[10:]...)...),
		"invalid utf8":     bytes.Replace(validLine(t), []byte(`"0.4.2"`), []byte("\"0.4.\xff\""), 1),
		"duplicate member": bytes.Replace(validLine(t), []byte(`"exitCode":0,`), []byte(`"exitCode":0,"exitCode":1,`), 1),
		"float integer":    bytes.Replace(validLine(t), []byte(`"iterations":4`), []byte(`"iterations":4.0`), 1),
		"exponent integer": bytes.Replace(validLine(t), []byte(`"iterations":4`), []byte(`"iterations":4e0`), 1),
		"negative count":   bytes.Replace(validLine(t), []byte(`"iterations":4`), []byte(`"iterations":-4`), 1),
		"too large":        bytes.Replace(validLine(t), []byte(`"iterations":4`), []byte(`"iterations":9007199254740992`), 1),
		"exit above 255":   bytes.Replace(validLine(t), []byte(`"exitCode":0`), []byte(`"exitCode":256`), 1),
		"schema version 1": bytes.Replace(validLine(t), []byte(`"schemaVersion":2`), []byte(`"schemaVersion":1`), 1),
		"string count":     bytes.Replace(validLine(t), []byte(`"iterations":4`), []byte(`"iterations":"4"`), 1),
		"oversize":         append(validLine(t), bytes.Repeat([]byte(" "), MaxLineBytes)...),
		"deep nesting":     []byte(strings.Repeat("[", 20) + strings.Repeat("]", 20)),
	}
	for _, key := range summaryKeys {
		cases["missing "+key] = mutate(t, func(d map[string]any) { delete(d, key) })
	}
	edits := map[string]func(map[string]any){
		"extra member":          func(d map[string]any) { d["prompt"] = "x" },
		"engine extra":          func(d map[string]any) { sub(d, "engine")["path"] = "/x" },
		"engine name":           func(d map[string]any) { sub(d, "engine")["name"] = "other" },
		"engine version":        func(d map[string]any) { sub(d, "engine")["version"] = "v1" },
		"engine revision":       func(d map[string]any) { sub(d, "engine")["revision"] = strings.Repeat("A", 40) },
		"exit kind":             func(d map[string]any) { d["exitKind"] = "done" },
		"budget kind":           func(d map[string]any) { d["budgetKind"] = "calls" },
		"no change cause":       func(d map[string]any) { d["noChangeCause"] = "other" },
		"error class":           func(d map[string]any) { d["errorClass"] = "fatal" },
		"signal":                func(d map[string]any) { d["signal"] = "SIGKILL" },
		"run started":           func(d map[string]any) { d["runStarted"] = "true" },
		"steps beyond 128":      func(d map[string]any) { d["steps"] = slices.Repeat([]any{d["steps"].([]any)[0]}, MaxSteps+1) },
		"step member missing":   func(d map[string]any) { delete(d["steps"].([]any)[0].(map[string]any), "failed") },
		"step extra member":     func(d map[string]any) { d["steps"].([]any)[0].(map[string]any)["text"] = "x" },
		"tokens extra":          func(d map[string]any) { sub(d, "tokens")["total"] = 1 },
		"request bytes missing": func(d map[string]any) { delete(sub(d, "requestBytes"), "p50") },
		"timing extra":          func(d map[string]any) { sub(d, "timing")["idleMs"] = 1 },
		"mcp tool name": func(d map[string]any) {
			sub(sub(d, "tools"), "byTool")["mcp__ai-sdlc__build_test"] = map[string]any{"ok": 1, "error": 0, "refused": 0}
		},
		"path tool name": func(d map[string]any) {
			sub(sub(d, "tools"), "byTool")["/etc/passwd"] = map[string]any{"ok": 1, "error": 0, "refused": 0}
		},
		"long tool name": func(d map[string]any) {
			sub(sub(d, "tools"), "byTool")["a"+strings.Repeat("b", 64)] = map[string]any{"ok": 1, "error": 0, "refused": 0}
		},
		"tool counts extra": func(d map[string]any) { sub(sub(d, "tools"), "byTool")["list_dir"].(map[string]any)["args"] = 1 },
		"tools beyond 51": func(d map[string]any) {
			by := sub(sub(d, "tools"), "byTool")
			for i := 0; len(by) <= MaxTools; i++ {
				by["t"+strings.Repeat("x", i)] = map[string]any{"ok": 0, "error": 0, "refused": 0}
			}
		},
		"rewrite bucket": func(d map[string]any) { sub(sub(d, "files"), "rewritesPerFile")["11"] = 1 },
		"files extra":    func(d map[string]any) { sub(d, "files")["paths"] = []any{} },
		"truncated":      func(d map[string]any) { d["truncated"] = nil },
	}
	for name, edit := range edits {
		cases[name] = mutate(t, edit)
	}
	for name, line := range cases {
		if _, err := Parse(line); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestParseAcceptsTheSchemaBoundaries(t *testing.T) {
	edits := map[string]func(map[string]any){
		"folded tools": func(d map[string]any) {
			by := sub(sub(d, "tools"), "byTool")
			for _, name := range []string{"_mcp", "_unknown", "_other", "a" + strings.Repeat("b", 63), "x.y-z_1"} {
				by[name] = map[string]any{"ok": 1, "error": 2, "refused": 3}
			}
		},
		"51 tools": func(d map[string]any) {
			by := map[string]any{}
			for i := 0; len(by) < MaxTools; i++ {
				by["t"+strings.Repeat("x", i)] = map[string]any{"ok": 0, "error": 0, "refused": 0}
			}
			sub(d, "tools")["byTool"] = by
		},
		"128 steps":  func(d map[string]any) { d["steps"] = slices.Repeat([]any{d["steps"].([]any)[0]}, MaxSteps) },
		"nulls":      func(d map[string]any) { sub(d, "engine")["version"], sub(d, "engine")["revision"] = nil, nil },
		"prerelease": func(d map[string]any) { sub(d, "engine")["version"] = "1.2.3-rc.1" },
		"sha256":     func(d map[string]any) { sub(d, "engine")["revision"] = strings.Repeat("a", 64) },
		"budget exit": func(d map[string]any) {
			d["exitCode"], d["exitKind"], d["budgetKind"] = 22, "budget_exceeded", "seconds"
		},
		"no change": func(d map[string]any) {
			d["exitCode"], d["exitKind"], d["noChangeCause"] = 10, "no_changes", "writes_refused"
		},
		"signal": func(d map[string]any) { d["exitCode"], d["exitKind"], d["signal"] = 143, "interrupted", "SIGTERM" },
		"error class": func(d map[string]any) {
			d["exitCode"], d["exitKind"], d["errorClass"] = 20, "provider_error", "rate_limit"
		},
		"all buckets": func(d map[string]any) {
			r := map[string]any{}
			for _, b := range RewriteBuckets {
				r[b] = 1
			}
			sub(d, "files")["rewritesPerFile"] = r
		},
		"max count": func(d map[string]any) { d["iterations"] = json.Number("9007199254740991") },
		"empty arrays": func(d map[string]any) {
			d["steps"] = []any{}
			sub(sub(d, "tools"), "byTool")["read_file"] = map[string]any{"ok": 0, "error": 0, "refused": 0}
		},
		"usage estimate": func(d map[string]any) { d["steps"].([]any)[0].(map[string]any)["usageReported"] = false },
	}
	for name, edit := range edits {
		if _, err := Parse(mutate(t, edit)); err != nil {
			t.Errorf("%s: refused", name)
		}
	}
}

// The validator mirrors the schema sc-agent-cli publishes at the pinned
// revision (testdata, copied verbatim): every closed set, every object's
// member list and every bound. A schema change at a pin bump fails here
// until the validator follows it.
func TestValidatorMirrorsThePinnedSchema(t *testing.T) {
	raw, err := os.ReadFile("testdata/run-telemetry.v2.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	props := schema["properties"].(map[string]any)
	defs := schema["definitions"].(map[string]any)
	strs := func(v any) []string {
		var out []string
		for _, item := range v.([]any) {
			if item == nil {
				continue
			}
			out = append(out, item.(string))
		}
		return out
	}
	same := func(name string, got, want []string) {
		t.Helper()
		g, w := slices.Clone(got), slices.Clone(want)
		sort.Strings(g)
		sort.Strings(w)
		if !slices.Equal(g, w) {
			t.Errorf("%s: validator %v, schema %v", name, got, want)
		}
	}
	required := func(v any) []string { return strs(v.(map[string]any)["required"]) }
	same("summary members", summaryKeys, required(schema))
	same("engine members", engineKeys, required(props["engine"]))
	same("step members", stepKeys, required(defs["step"]))
	same("token members", tokenKeys, required(props["tokens"]))
	same("request byte members", requestBytesKeys, required(props["requestBytes"]))
	same("timing members", timingKeys, required(props["timing"]))
	same("tools members", toolsKeys, required(props["tools"]))
	same("tool count members", toolCountKeys, required(defs["toolCounts"]))
	same("files members", filesKeys, required(props["files"]))
	same("exit kinds", ExitKinds, strs(props["exitKind"].(map[string]any)["enum"]))
	same("budget kinds", BudgetKinds, strs(props["budgetKind"].(map[string]any)["enum"]))
	same("no change causes", NoChangeCauses, strs(props["noChangeCause"].(map[string]any)["enum"]))
	same("error classes", ErrorClasses, strs(props["errorClass"].(map[string]any)["enum"]))
	same("signals", Signals, strs(props["signal"].(map[string]any)["enum"]))
	files := props["files"].(map[string]any)["properties"].(map[string]any)
	same("rewrite buckets", RewriteBuckets, strs(files["rewritesPerFile"].(map[string]any)["propertyNames"].(map[string]any)["enum"]))
	tools := props["tools"].(map[string]any)["properties"].(map[string]any)["byTool"].(map[string]any)
	if tools["maxProperties"].(float64) != MaxTools || props["steps"].(map[string]any)["maxItems"].(float64) != MaxSteps || defs["count"].(map[string]any)["maximum"].(float64) != maxCount {
		t.Error("a bound changed")
	}
	if tools["propertyNames"].(map[string]any)["pattern"] != `^((?!mcp__)[A-Za-z][A-Za-z0-9_.-]{0,63}|_unknown|_other|_mcp)$` {
		t.Error("tool name pattern changed")
	}
	engine := props["engine"].(map[string]any)["properties"].(map[string]any)
	if engine["version"].(map[string]any)["pattern"] != `^\d+\.\d+\.\d+(-[0-9A-Za-z.-]{1,32})?$` || engine["revision"].(map[string]any)["pattern"] != `^([0-9a-f]{40}|[0-9a-f]{64})$` {
		t.Error("engine pattern changed")
	}
	if !strings.Contains(schema["description"].(string), "at most 32768 bytes") {
		t.Error("line bound changed")
	}
	// Every object forbids additional members, except the two maps.
	var walk func(path string, node any)
	walk = func(path string, node any) {
		m, ok := node.(map[string]any)
		if !ok {
			return
		}
		if m["type"] == "object" && m["properties"] != nil && m["additionalProperties"] != false {
			t.Errorf("%s admits additional members", path)
		}
		for k, v := range m {
			walk(path+"/"+k, v)
		}
	}
	walk("", schema)
}

func equalJSON(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	ra, _ := json.Marshal(x)
	rb, _ := json.Marshal(y)
	return bytes.Equal(ra, rb)
}
