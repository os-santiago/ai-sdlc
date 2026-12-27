package syntaxgate

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"
)

// interpreter is the local python3 the Python twins run against; the tests
// that need it skip without one.
func interpreter(t *testing.T) PythonChecker {
	t.Helper()
	path, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	return CommandPython(path, t.TempDir())
}

// truncatedGateway is the replay of issue #1831: the candidate left a
// logging call cut inside its string literal (context-peer#48,
// src/context_peer/gateway.py).
const truncatedGateway = `import logging

log = logging.getLogger(__name__)


def serve(host, port, hub):
    log.info("gateway listening on https://%s:%d (hub %s)", host, port, hub)
    log.info("gateway listening on https://%s:%d (hub
    return host
`

const completeGateway = `import logging

log = logging.getLogger(__name__)


def serve(host, port, hub):
    log.info("gateway listening on https://%s:%d (hub %s)", host, port, hub)
    return host
`

func TestTruncatedStringLiteralReplayIsAFindingWithFileAndLine(t *testing.T) {
	python := interpreter(t)
	r := Check(context.Background(), []File{{Path: "src/context_peer/gateway.py", Data: []byte(truncatedGateway), Base: []byte(completeGateway), HasBase: true}}, python)
	if !r.Refused() || len(r.Findings) != 1 {
		t.Fatalf("report = %+v, want one finding", r)
	}
	f := r.Findings[0]
	if f.Path != "src/context_peer/gateway.py" || f.Language != Python || f.Line != 8 || !strings.Contains(f.Message, "unterminated string literal") {
		t.Fatalf("finding = %+v", f)
	}
	// Positive twin: the complete file passes.
	r = Check(context.Background(), []File{{Path: "src/context_peer/gateway.py", Data: []byte(completeGateway), Base: []byte(completeGateway), HasBase: true}}, python)
	if r.Refused() || r.Checked != 1 || len(r.Skipped) != 0 {
		t.Fatalf("complete report = %+v", r)
	}
}

func TestPythonTwins(t *testing.T) {
	python := interpreter(t)
	cases := []struct {
		name, good, bad, message string
		line                     int
	}{
		{"indentation", "def f():\n    return 1\n", "def f():\nreturn 1\n", "expected an indented block", 2},
		{"unclosed-bracket", "x = [1, 2]\n", "x = [1, 2\n", "never closed", 1},
		// A compiler-stage error, past the parser: pytest collection raises it.
		{"return-outside-function", "def f():\n    return 1\n", "return 1\n", "'return' outside function", 1},
		{"null-byte", "x = 1\n", "x = 1\x00\n", "", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if r := Check(context.Background(), []File{{Path: "pkg/m.py", Data: []byte(c.good)}}, python); r.Refused() || r.Checked != 1 {
				t.Fatalf("good: %+v", r)
			}
			r := Check(context.Background(), []File{{Path: "pkg/m.py", Data: []byte(c.bad)}}, python)
			if len(r.Findings) != 1 || !strings.Contains(r.Findings[0].Message, c.message) || (c.line != 0 && r.Findings[0].Line != c.line) {
				t.Fatalf("bad: %+v", r)
			}
		})
	}
}

func TestGoTwins(t *testing.T) {
	good := "package p\n\nfunc F() string { return \"x\" }\n"
	bad := "package p\n\nfunc F() string { return \"x }\n"
	if r := Check(context.Background(), []File{{Path: "internal/p/p.go", Data: []byte(good)}}, nil); r.Refused() || r.Checked != 1 || len(r.Skipped) != 0 {
		t.Fatalf("good: %+v", r)
	}
	r := Check(context.Background(), []File{{Path: "internal/p/p.go", Data: []byte(bad)}}, nil)
	if len(r.Findings) != 1 || r.Findings[0].Line != 3 || r.Findings[0].Language != Go || !strings.Contains(r.Findings[0].Message, "string literal not terminated") {
		t.Fatalf("bad: %+v", r)
	}
	// Newer syntax the toolchain accepts (range over int, generics) passes.
	newer := "package p\n\nfunc S[T any](xs []T) int { n := 0; for range 3 { n++ }; return n + len(xs) }\n"
	if r := Check(context.Background(), []File{{Path: "p.go", Data: []byte(newer)}}, nil); r.Refused() {
		t.Fatalf("newer: %+v", r)
	}
}

func TestJSONTwins(t *testing.T) {
	good := "{\n  \"a\": [1, 2],\n  \"b\": \"c\"\n}\n"
	for _, c := range []struct {
		name, data string
		line       int
	}{
		{"truncated-string", "{\n  \"a\": [1, 2],\n  \"b\": \"c\n}\n", 3},
		{"trailing-comma", "{\n  \"a\": 1,\n}\n", 3},
		{"empty", "", 1},
		{"trailing-data", "{}\n{}\n", 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := Check(context.Background(), []File{{Path: "config/app.json", Data: []byte(c.data)}}, nil)
			if len(r.Findings) != 1 || r.Findings[0].Line != c.line || r.Findings[0].Language != JSON {
				t.Fatalf("bad: %+v", r)
			}
		})
	}
	if r := Check(context.Background(), []File{{Path: "config/app.json", Data: []byte(good)}}, nil); r.Refused() || r.Checked != 1 {
		t.Fatalf("good: %+v", r)
	}
}

func TestYAMLTwins(t *testing.T) {
	good := "a: 1\nb:\n  - c\n  - d\n---\ne: f\n"
	bad := "a: 1\nb:\n  - c\n - d: [\n"
	if r := Check(context.Background(), []File{{Path: "deploy/app.yaml", Data: []byte(good)}}, nil); r.Refused() || r.Checked != 1 {
		t.Fatalf("good: %+v", r)
	}
	r := Check(context.Background(), []File{{Path: "deploy/app.yml", Data: []byte(bad)}}, nil)
	if len(r.Findings) != 1 || r.Findings[0].Language != YAML || r.Findings[0].Line == 0 {
		t.Fatalf("bad: %+v", r)
	}
	// An error in a later document of a stream is found.
	later := "a: 1\n---\nb: \"unterminated\n"
	if r := Check(context.Background(), []File{{Path: "k.yaml", Data: []byte(later)}}, nil); len(r.Findings) != 1 {
		t.Fatalf("later document: %+v", r)
	}
	// Custom tags and anchors are not expanded and not refused.
	tags := "base: &b {x: 1}\nuse: *b\nref: !Ref Thing\n"
	if r := Check(context.Background(), []File{{Path: "k.yaml", Data: []byte(tags)}}, nil); r.Refused() {
		t.Fatalf("tags: %+v", r)
	}
}

func TestSkipReasons(t *testing.T) {
	bad := []byte("{\n")
	files := []File{
		{Path: "README.md", Data: []byte("# x\n")},
		{Path: "src/Main.java", Data: []byte("class {")},
		{Path: "pkg/testdata/broken.json", Data: bad},
		{Path: "tests/fixtures/broken.yaml", Data: []byte("a: [\n")},
		{Path: "tsconfig.json", Data: []byte("{ // comment\n}\n")},
		{Path: "web/tsconfig.app.json", Data: []byte("{ \"a\": 1, }\n")},
		{Path: ".vscode/settings.json", Data: []byte("{ // c\n}\n")},
		{Path: "chart/templates/deployment.yaml", Data: []byte("metadata:\n  name: {{ .Release.Name }}\n{{- if .x }}\n")},
		{Path: "data/legacy.json", Data: bad, Base: bad, HasBase: true},
	}
	r := Check(context.Background(), files, nil)
	want := map[string]string{
		"README.md": SkipUnsupported, "src/Main.java": SkipUnsupported, "pkg/testdata/broken.json": SkipFixture,
		"tests/fixtures/broken.yaml": SkipFixture, "tsconfig.json": SkipJSONC, "web/tsconfig.app.json": SkipJSONC,
		".vscode/settings.json": SkipJSONC, "chart/templates/deployment.yaml": SkipTemplated, "data/legacy.json": SkipBaseUnparseable,
	}
	if r.Refused() || len(r.Skipped) != len(want) {
		t.Fatalf("report = %+v", r)
	}
	for _, s := range r.Skipped {
		if want[s.Path] != s.Reason {
			t.Fatalf("skip %s = %s, want %s", s.Path, s.Reason, want[s.Path])
		}
	}
	// Twins: a fixture directory name as the file name is not a fixture,
	// and a base that parses keeps the finding.
	r = Check(context.Background(), []File{{Path: "fixtures.json", Data: bad}, {Path: "data/legacy.json", Data: bad, Base: []byte("{}\n"), HasBase: true}}, nil)
	if len(r.Findings) != 2 {
		t.Fatalf("twins = %+v", r)
	}
}

func TestPythonBaseUnparseableIsSkippedAndBaseThatParsesIsNot(t *testing.T) {
	python := interpreter(t)
	bad := []byte("def f(:\n")
	r := Check(context.Background(), []File{{Path: "a.py", Data: bad, Base: bad, HasBase: true}, {Path: "b.py", Data: bad, Base: []byte("x = 1\n"), HasBase: true}, {Path: "c.py", Data: bad}}, python)
	if len(r.Findings) != 2 || r.Findings[0].Path != "b.py" || r.Findings[1].Path != "c.py" || len(r.Skipped) != 1 || r.Skipped[0] != (Skipped{"a.py", SkipBaseUnparseable}) {
		t.Fatalf("report = %+v", r)
	}
}

func TestPythonCheckerThatCannotTellSkipsAndNeverPasses(t *testing.T) {
	failing := func(context.Context, []Source) ([]PythonResult, error) { return nil, errors.New("no interpreter") }
	short := func(context.Context, []Source) ([]PythonResult, error) { return []PythonResult{}, nil }
	for name, checker := range map[string]PythonChecker{"nil": nil, "error": failing, "short": short} {
		r := Check(context.Background(), []File{{Path: "a.py", Data: []byte("def f(:\n")}, {Path: "b.go", Data: []byte("package b\n")}}, checker)
		if r.Refused() || len(r.Skipped) != 1 || r.Skipped[0] != (Skipped{"a.py", SkipInterpreter}) || r.Checked != 2 {
			t.Fatalf("%s: %+v", name, r)
		}
	}
	// A missing interpreter binary is ErrPython.
	if _, err := CommandPython("/nonexistent/python3", t.TempDir())(context.Background(), []Source{{Path: "a.py", Data: []byte("x=1\n")}}); !errors.Is(err, ErrPython) {
		t.Fatalf("missing interpreter = %v", err)
	}
}

func TestPythonParserLimitIsSkipped(t *testing.T) {
	python := interpreter(t)
	deep := strings.Repeat("(", 5000) + strings.Repeat(")", 5000) + "\n"
	r := Check(context.Background(), []File{{Path: "deep.py", Data: []byte(deep)}}, python)
	// CPython reports deep nesting as a SyntaxError ("too many nested
	// parentheses") or a RecursionError; either way it is never a pass.
	if !r.Refused() && (len(r.Skipped) != 1 || r.Skipped[0].Reason != SkipParserLimit) {
		t.Fatalf("report = %+v", r)
	}
}

func TestBounds(t *testing.T) {
	big := make([]byte, MaxFileBytes+1)
	r := Check(context.Background(), []File{{Path: "big.json", Data: big}}, nil)
	if r.Refused() || len(r.Skipped) != 1 || r.Skipped[0].Reason != SkipOverLimit || r.Checked != 0 {
		t.Fatalf("report = %+v", r)
	}
	files := make([]File, MaxFiles+1)
	for i := range files {
		files[i] = File{Path: fmt.Sprintf("f%04d.json", i), Data: []byte("{}")}
	}
	r = Check(context.Background(), files, nil)
	if r.Checked != MaxFiles || len(r.Skipped) != 1 || r.Skipped[0].Reason != SkipOverLimit {
		t.Fatalf("checked=%d skipped=%+v", r.Checked, r.Skipped)
	}
}

func TestSanitize(t *testing.T) {
	if got := Sanitize("a\tb\nc\x1b[31mé"); got != "a b c[31m" {
		t.Fatalf("got %q", got)
	}
	if got := Sanitize(strings.Repeat("x", 500)); len(got) != MaxMessageBytes {
		t.Fatalf("len %d", len(got))
	}
	if Sanitize("\x00\x01") != "syntax error" {
		t.Fatal("empty message")
	}
}

func TestDecodePythonResultsIsStrict(t *testing.T) {
	for _, raw := range []string{
		``, `{}`, `[]`, `[{"ok":true,"limit":false,"line":0}]`,
		`[{"ok":true,"limit":false,"line":0,"msg":"","extra":1}]`,
		`[{"ok":true,"limit":true,"line":0,"msg":""}]`,
		`[{"ok":true,"limit":false,"line":0,"msg":""}] [1]`,
	} {
		if _, err := DecodePythonResults([]byte(raw), 1); err == nil {
			t.Fatalf("accepted %q", raw)
		}
	}
	got, err := DecodePythonResults([]byte(`[{"ok":false,"limit":false,"line":99999999999,"msg":"m"}]`), 1)
	if err != nil || got[0].Line != 0 || got[0].Message != "m" {
		t.Fatalf("got %+v %v", got, err)
	}
}

func TestLanguage(t *testing.T) {
	for p, want := range map[string]string{"a.py": Python, "A.PY": Python, "x.pyi": Python, "m.go": Go, "c.json": JSON, "d.yaml": YAML, "e.yml": YAML, "f.txt": "", "Makefile": "", "go.mod": ""} {
		if got := Language(p); got != want {
			t.Fatalf("Language(%s) = %q", p, got)
		}
	}
}
