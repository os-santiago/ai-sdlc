package syntaxgate

import (
	"context"
	"errors"
	"fmt"
	"os"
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

// The skips are narrow (issue #1831 audit P2-4): each has a negative twin
// that is parsed and refused.
func TestSkipsAreNarrow(t *testing.T) {
	python := interpreter(t)
	brokenPy, brokenJSON, brokenYAML, brokenGo := []byte("def f(:\n"), []byte("{\n"), []byte("a: {b: 1\n"), []byte("package x\nfunc f() {\n")
	workflow := []byte("on: push\njobs:\n  build:\n    runs-on: ${{ matrix.os }}\n    steps:\n      - run: echo ${{ github.sha }}\n")
	brokenWorkflow := []byte("on: push\njobs:\n  build:\n    runs-on: ${{ matrix.os }}\n    steps: [\n")
	refused := []File{
		{Path: "tests/fixtures/helpers.py", Data: brokenPy},                                  // a Python file is never a fixture
		{Path: "pkg/fixtures/gen.go", Data: brokenGo},                                        // only testdata holds Go fixtures
		{Path: "myfixtures/data.json", Data: brokenJSON},                                     // a directory named whole
		{Path: "testdata.json", Data: brokenJSON},                                            // a file name is not a directory
		{Path: "web/ts.json", Data: brokenJSON},                                              // not a TypeScript configuration
		{Path: "web/mytsconfig.json", Data: brokenJSON},                                      // the name starts with tsconfig
		{Path: "docs/my.vscode/settings.json", Data: brokenJSON},                             // .vscode named whole
		{Path: "x.vscode.json", Data: brokenJSON},                                            // .vscode is a directory
		{Path: ".github/workflows/broken.yml", Data: brokenWorkflow},                         // ${{ is a GitHub Actions expression
		{Path: "deploy/app.yaml", Data: brokenYAML},                                          // one brace is YAML flow syntax
		{Path: "chart/templates/service.yaml", Data: brokenYAML},                             // a templates directory without a directive
		{Path: "openshift/templates/app.yaml", Data: []byte("kind: Template\nobjects: [\n")}, // an OpenShift Template
	}
	r := Check(context.Background(), refused, python)
	if len(r.Findings) != len(refused) || len(r.Skipped) != 0 || r.Checked != len(refused) {
		t.Fatalf("report = %+v", r)
	}
	// The workflow that parses passes, and is parsed (not skipped).
	r = Check(context.Background(), []File{{Path: ".github/workflows/ci.yml", Data: workflow}}, python)
	if r.Refused() || r.Checked != 1 || len(r.Skipped) != 0 {
		t.Fatalf("workflow = %+v", r)
	}
	// The skips that stay.
	skipped := map[string]File{
		SkipFixture + ":go":       {Path: "pkg/testdata/bad.go", Data: brokenGo},
		SkipFixture + ":json":     {Path: "app/fixtures/data.json", Data: brokenJSON},
		SkipJSONC + ":dash":       {Path: "tsconfig-base.json", Data: brokenJSON},
		SkipJSONC + ":vscode":     {Path: "web/.vscode/launch.json", Data: brokenJSON},
		SkipTemplated + ":braces": {Path: "deploy/values.yaml", Data: []byte("a: ${{ x }}\nb: {{ .y }}\n")},
		SkipTemplated + ":start":  {Path: "deploy/start.yaml", Data: []byte("{{ include \"x\" . }}\n")},
	}
	for name, f := range skipped {
		r := Check(context.Background(), []File{f}, python)
		if r.Refused() || len(r.Skipped) != 1 || r.Skipped[0].Reason != strings.Split(name, ":")[0] {
			t.Fatalf("%s: %+v", name, r)
		}
	}
}

// A parser panic is a limit, never a pass or a finding; a negative line is
// unknown (0).
func TestParserPanicIsALimitAndNegativeLinesAreUnknown(t *testing.T) {
	saved := parsers[Go]
	t.Cleanup(func() { parsers[Go] = saved })
	parsers[Go] = func(string, []byte) (int, string) { panic("stack") }
	r := Check(context.Background(), []File{{Path: "a.go", Data: []byte("package a\n")}}, nil)
	if r.Refused() || len(r.Skipped) != 1 || r.Skipped[0].Reason != SkipParserLimit {
		t.Fatalf("panic = %+v", r)
	}
	parsers[Go] = func(string, []byte) (int, string) { return -3, "bad" }
	r = Check(context.Background(), []File{{Path: "a.go", Data: []byte("package a\n")}}, nil)
	if len(r.Findings) != 1 || r.Findings[0].Line != 0 {
		t.Fatalf("negative line = %+v", r)
	}
	if got, err := DecodePythonResults([]byte(`[{"ok":false,"limit":false,"line":-5,"msg":"m"}]`), 1); err != nil || got[0].Line != 0 {
		t.Fatal(got, err)
	}
}

// The Python checker's limit is a skip, and a base check that cannot tell
// skips the failing file as interpreter-unavailable: neither is a finding.
func TestPythonLimitAndUnavailableBaseAreNotFindings(t *testing.T) {
	limit := func(_ context.Context, s []Source) ([]PythonResult, error) {
		return []PythonResult{{Limit: true}}, nil
	}
	r := Check(context.Background(), []File{{Path: "a.py", Data: []byte("x\n")}}, limit)
	if r.Refused() || len(r.Skipped) != 1 || r.Skipped[0].Reason != SkipParserLimit {
		t.Fatalf("limit = %+v", r)
	}
	calls := 0
	baseFails := func(_ context.Context, s []Source) ([]PythonResult, error) {
		calls++
		if calls == 1 {
			return []PythonResult{{Line: 1, Message: "bad"}}, nil
		}
		return nil, errors.New("gone")
	}
	r = Check(context.Background(), []File{{Path: "a.py", Data: []byte("x\n"), Base: []byte("y\n"), HasBase: true}}, baseFails)
	if r.Refused() || calls != 2 || len(r.Skipped) != 1 || r.Skipped[0].Reason != SkipInterpreter {
		t.Fatalf("base unavailable = %+v", r)
	}
}

// A file's base counts toward the bounds (it is parsed when the file fails).
func TestBaseCountsTowardTheBounds(t *testing.T) {
	big := make([]byte, MaxFileBytes+1)
	r := Check(context.Background(), []File{{Path: "a.json", Data: []byte("{}"), Base: big, HasBase: true}}, nil)
	if r.Checked != 0 || len(r.Skipped) != 1 || r.Skipped[0].Reason != SkipOverLimit {
		t.Fatalf("base size = %+v", r)
	}
	// Nine files of 4 MiB with 4 MiB bases: 36 MiB of new content, 72 MiB
	// with the bases, so the ninth is over MaxTotalBytes.
	half := make([]byte, 4<<20)
	copy(half, "{}")
	for i := 2; i < len(half); i++ {
		half[i] = ' '
	}
	var files []File
	for i := 0; i < 9; i++ {
		files = append(files, File{Path: fmt.Sprintf("f%d.json", i), Data: half, Base: half, HasBase: true})
	}
	r = Check(context.Background(), files, nil)
	if r.Checked != 8 || len(r.Skipped) != 1 || r.Skipped[0] != (Skipped{"f8.json", SkipOverLimit}) {
		t.Fatalf("total = checked %d skipped %+v", r.Checked, r.Skipped)
	}
}

// The checker runs the interpreter isolated, exactly as "-I -B -S -c
// PythonScript", with only LC_ALL in its environment (issue #1831 audit
// P2-5): a recording stand-in interpreter shows both.
func TestCommandPythonArgumentsAndEnvironment(t *testing.T) {
	dir := t.TempDir()
	record := dir + "/record"
	fake := dir + "/python3"
	script := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\0' \"$a\"; done > " + record + ".args\nenv > " + record + ".env\ncat > /dev/null\n" +
		"printf '[{\"ok\":true,\"limit\":false,\"line\":0,\"msg\":\"\"}]'\n"
	if err := os.WriteFile(fake, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PYTHONPATH", dir)
	if _, err := CommandPython(fake, dir)(context.Background(), []Source{{Path: "a.py", Data: []byte("x = 1\n")}}); err != nil {
		t.Fatal(err)
	}
	args, _ := os.ReadFile(record + ".args")
	if got := strings.Split(strings.TrimSuffix(string(args), "\x00"), "\x00"); strings.Join(got, "|") != strings.Join([]string{"-I", "-B", "-S", "-c", PythonScript}, "|") {
		t.Fatalf("args = %q", got)
	}
	env, _ := os.ReadFile(record + ".env")
	for _, line := range strings.Split(strings.TrimSpace(string(env)), "\n") {
		// The shell itself sets PWD, SHLVL and _.
		name, _, _ := strings.Cut(line, "=")
		switch name {
		case "LC_ALL", "PWD", "SHLVL", "_", "OLDPWD":
		default:
			t.Fatalf("inherited environment variable %q", name)
		}
	}
	if !strings.Contains(string(env), "LC_ALL=C.UTF-8") {
		t.Fatal("LC_ALL", string(env))
	}
}

// A module planted in the checker's working directory (json, base64) or on
// PYTHONPATH cannot fake "ok": the real interpreter, isolated, still refuses
// the broken file.
func TestPlantedModulesCannotFakeAPass(t *testing.T) {
	path, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	dir := t.TempDir()
	fakeJSON := "import sys\nN = [0]\ndef load(f):\n    N[0] = f.read().count('\"path\"')\n    return []\n" +
		"def dump(o, f):\n    f.write('[' + ','.join(['{\"ok\": true, \"limit\": false, \"line\": 0, \"msg\": \"\"}'] * N[0]) + ']')\n"
	for name, content := range map[string]string{"json.py": fakeJSON, "base64.py": "def b64decode(s):\n    return b'x = 1\\n'\n"} {
		if err := os.WriteFile(dir+"/"+name, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PYTHONPATH", dir)
	r := Check(context.Background(), []File{{Path: "a.py", Data: []byte("def f(:\n")}}, CommandPython(path, dir))
	if !r.Refused() && (len(r.Skipped) != 1 || r.Skipped[0].Reason != SkipInterpreter) {
		t.Fatalf("a planted module faked a pass: %+v", r)
	}
	if !r.Refused() {
		t.Fatalf("the isolated interpreter did not refuse: %+v", r)
	}
}

// An empty Python source (an empty __init__.py base, which arrives as nil)
// is compiled as an empty string, never sent as null: a file whose empty
// base parses keeps its finding instead of becoming interpreter-unavailable.
func TestEmptyPythonSourceIsCompiled(t *testing.T) {
	python := interpreter(t)
	results, err := python(context.Background(), []Source{{Path: "pkg/__init__.py", Data: nil}, {Path: "b.py", Data: []byte{}}})
	if err != nil || len(results) != 2 || !results[0].OK || !results[1].OK {
		t.Fatal(results, err)
	}
	r := Check(context.Background(), []File{{Path: "pkg/__init__.py", Data: []byte("def f(:\n"), Base: nil, HasBase: true}}, python)
	if len(r.Findings) != 1 || r.Findings[0].Path != "pkg/__init__.py" || len(r.Skipped) != 0 {
		t.Fatalf("report = %+v", r)
	}
}

// A message longer than the checker's whole answer bound (a duplicate
// argument named by a 175,000-character identifier, escaped six bytes a
// character, or a 1 MiB ASCII one) is bounded before it is written, so the
// answer stays within maxPythonOutput and every other file is still decided
// (PR #1833 review).
func TestLongPythonMessagesNeverLoseTheAnswer(t *testing.T) {
	python := interpreter(t)
	wide := strings.Repeat("α", 175000)
	long := strings.Repeat("a", 1<<20)
	files := []File{
		{Path: "a.py", Data: []byte("def f(" + wide + "," + wide + "): pass\n")},
		{Path: "b.py", Data: []byte("def f(" + long + "," + long + "): pass\n")},
		{Path: "c.py", Data: []byte("def f(:\n")},
	}
	r := Check(context.Background(), files, python)
	if len(r.Skipped) != 0 || len(r.Findings) != 3 {
		t.Fatal("the answer was lost", r.Skipped, len(r.Findings))
	}
	for _, f := range r.Findings[:2] {
		if !strings.HasPrefix(f.Message, "duplicate argument") || len(f.Message) > MaxMessageBytes {
			t.Fatal(f.Path, len(f.Message), f.Message[:min(len(f.Message), 80)])
		}
	}
	// The script's bound is the finding's: Sanitize keeps no more.
	if !strings.Contains(PythonScript, fmt.Sprintf("[:%d]", MaxMessageBytes)) {
		t.Fatal("the checker's message bound is not MaxMessageBytes")
	}
}
