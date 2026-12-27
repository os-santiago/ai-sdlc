// Package syntaxgate is the deterministic syntax gate of a generation's
// changed files (issue #1831). After the generator's last edit, and before a
// candidate can reach verification, every changed Python, Go, JSON and YAML
// file must parse. The gate parses each file with the language's reference
// parser: CPython's compile (in a child process the caller supplies, never
// writing bytecode), go/parser, encoding/json and yaml.v3. Any other file is
// skipped with a recorded reason. It makes no model call, reads no network
// and runs no repository code.
//
// The gate refuses only what the reference parser refuses. The surfaces where
// a reference parser would still refuse a file the project's own toolchain
// accepts are skipped, each with a named reason: a base file that already
// failed to parse, a JSON-with-comments file, a templated YAML file, a data
// file in a fixture directory (and a Go file under testdata, which the Go
// toolchain ignores) and a parser resource limit. Python files are never
// skipped as fixtures: pytest imports them.
package syntaxgate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/parser"
	"go/scanner"
	"go/token"
	"io"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Languages the gate parses.
const (
	Python = "python"
	Go     = "go"
	JSON   = "json"
	YAML   = "yaml"
)

// Reasons a changed file is not parsed. Every skipped file names one.
const (
	// SkipUnsupported: no parser for the file's extension.
	SkipUnsupported = "unsupported-language"
	// SkipBaseUnparseable: the file's base version already failed to parse,
	// so the generation did not make it unparseable.
	SkipBaseUnparseable = "base-unparseable"
	// SkipJSONC: a file that conventionally holds JSON with comments.
	SkipJSONC = "jsonc"
	// SkipTemplated: a YAML file holding a template directive: "{{" not
	// preceded by "$" (a GitHub Actions expression is plain YAML), or any
	// YAML file under a Helm chart's templates directory.
	SkipTemplated = "templated-yaml"
	// SkipFixture: a JSON or YAML file in a test fixture directory, or a Go
	// file under testdata, which may be invalid on purpose.
	SkipFixture = "fixture-path"
	// SkipInterpreter: the Python checker could not run or answered
	// outside its protocol, so the gate cannot tell.
	SkipInterpreter = "interpreter-unavailable"
	// SkipParserLimit: the parser hit a resource limit (recursion or
	// memory), so the gate cannot tell.
	SkipParserLimit = "parser-limit"
	// SkipNotRegular: the changed path is not a regular file (a symbolic
	// link or a nested repository); the caller records it.
	SkipNotRegular = "not-regular-file"
	// SkipOverLimit: the file is beyond the gate's bounds (MaxFiles,
	// MaxFileBytes, MaxTotalBytes).
	SkipOverLimit = "over-limit"
)

// Bounds of one gate run.
const (
	// MaxFiles bounds the files parsed; the rest are skipped (over-limit).
	MaxFiles = 400
	// MaxFileBytes bounds one parsed file.
	MaxFileBytes = 8 << 20
	// MaxTotalBytes bounds the content parsed by one run.
	MaxTotalBytes = 64 << 20
	// MaxMessageBytes bounds a finding's message.
	MaxMessageBytes = 200
	// MaxLine bounds a finding's line; a larger one is reported as 0
	// (unknown).
	MaxLine = 10_000_000
)

// File is one changed file of the candidate: its repository path, its new
// content, and its base content when the base tree has it.
type File struct {
	Path    string
	Data    []byte
	Base    []byte
	HasBase bool
}

// Finding is a changed file that does not parse: its path, language, the
// 1-based line the parser reports (0 when it names none) and the parser's
// message, sanitized (printable ASCII, at most MaxMessageBytes).
type Finding struct {
	Path     string
	Language string
	Line     int
	Message  string
}

// Skipped is a changed file the gate did not parse, and why.
type Skipped struct {
	Path   string
	Reason string
}

// Report is one gate run's outcome. Findings and Skipped are sorted by
// path; Checked counts the files parsed (with or without a finding).
type Report struct {
	Checked  int
	Findings []Finding
	Skipped  []Skipped
}

// Refused reports whether any changed file failed to parse.
func (r Report) Refused() bool { return len(r.Findings) > 0 }

// Source is one Python source for the Python checker.
type Source struct {
	Path string
	Data []byte
}

// PythonResult is the Python checker's answer for one source: OK when it
// compiles, Limit when the parser hit a resource limit, otherwise the line
// (0 when unknown) and message of its SyntaxError.
type PythonResult struct {
	OK      bool
	Limit   bool
	Line    int
	Message string
}

// PythonChecker compiles sources, answering one result per source in order.
// An error means it cannot tell.
type PythonChecker func(ctx context.Context, sources []Source) ([]PythonResult, error)

// ErrPython is a Python checker that cannot tell.
var ErrPython = errors.New("python checker unavailable")

// Language is the gate's language of a repository path, or "" when the gate
// has no parser for it.
func Language(p string) string {
	switch strings.ToLower(path.Ext(p)) {
	case ".py", ".pyi":
		return Python
	case ".go":
		return Go
	case ".json":
		return JSON
	case ".yaml", ".yml":
		return YAML
	}
	return ""
}

// fixtureDirectories are directory names whose data files may be invalid on
// purpose (parser and linter test inputs).
var fixtureDirectories = map[string]bool{"testdata": true, "fixtures": true, "__fixtures__": true}

// inDirectory reports whether one of p's directories (not its file name) is
// named one of names, compared whole.
func inDirectory(p string, names map[string]bool) bool {
	parts := strings.Split(p, "/")
	for _, part := range parts[:len(parts)-1] {
		if names[part] {
			return true
		}
	}
	return false
}

// inFixture reports the files a fixture directory may hold invalid on
// purpose: JSON and YAML data in any fixture directory, and Go files under
// testdata (the Go toolchain never builds them). A Python file is never a
// fixture: pytest imports a fixtures package like any other module.
func inFixture(language, p string) bool {
	switch language {
	case JSON, YAML:
		return inDirectory(p, fixtureDirectories)
	case Go:
		return inDirectory(p, map[string]bool{"testdata": true})
	}
	return false
}

// jsoncConfig names the TypeScript configuration files (tsconfig.json,
// tsconfig.app.json, tsconfig-base.json, jsconfig.json, ...), which tsc reads as JSON with
// comments.
var jsoncConfig = regexp.MustCompile(`^(?:ts|js)config(?:[.-][A-Za-z0-9_]+)*\.json$`)

// jsonc reports the JSON files that conventionally carry comments or
// trailing commas: TypeScript configuration, devcontainer and ESLint
// configuration, and files in a .vscode directory.
func jsonc(p string) bool {
	base := path.Base(p)
	switch {
	case jsoncConfig.MatchString(base),
		base == "devcontainer.json" || base == ".devcontainer.json" || base == ".eslintrc.json",
		inDirectory(p, map[string]bool{".vscode": true}):
		return true
	}
	return false
}

// templated reports a YAML file holding a template directive: any file
// under a Helm chart's templates directory, and a "{{" not preceded by "$"
// elsewhere. A GitHub Actions expression (${{ ... }}) is a plain YAML
// scalar and is parsed.
func templated(p string, data []byte) bool {
	if inDirectory(p, map[string]bool{"templates": true}) {
		return true
	}
	for i := bytes.Index(data, []byte("{{")); i >= 0; {
		if i == 0 || data[i-1] != '$' {
			return true
		}
		next := bytes.Index(data[i+2:], []byte("{{"))
		if next < 0 {
			break
		}
		i += 2 + next
	}
	return false
}

// Check parses files. python compiles the Python sources (nil when no
// checker is available: every Python file is then skipped as
// interpreter-unavailable). Deleted files are not passed: they have nothing
// to parse.
func Check(ctx context.Context, files []File, python PythonChecker) Report {
	var r Report
	sorted := append([]File(nil), files...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	var py []File
	total := 0
	for _, f := range sorted {
		language := Language(f.Path)
		switch {
		case language == "":
			r.Skipped = append(r.Skipped, Skipped{f.Path, SkipUnsupported})
			continue
		case inFixture(language, f.Path):
			r.Skipped = append(r.Skipped, Skipped{f.Path, SkipFixture})
			continue
		case language == JSON && jsonc(f.Path):
			r.Skipped = append(r.Skipped, Skipped{f.Path, SkipJSONC})
			continue
		case language == YAML && templated(f.Path, f.Data):
			r.Skipped = append(r.Skipped, Skipped{f.Path, SkipTemplated})
			continue
		case r.Checked >= MaxFiles || len(f.Data) > MaxFileBytes || len(f.Base) > MaxFileBytes || total+len(f.Data)+len(f.Base) > MaxTotalBytes:
			r.Skipped = append(r.Skipped, Skipped{f.Path, SkipOverLimit})
			continue
		}
		total += len(f.Data) + len(f.Base)
		r.Checked++
		if language == Python {
			py = append(py, f)
			continue
		}
		finding, limit := parse(language, f.Path, f.Data)
		switch {
		case limit:
			r.Skipped = append(r.Skipped, Skipped{f.Path, SkipParserLimit})
		case finding == nil:
		case f.HasBase && !parses(language, f.Path, f.Base):
			r.Skipped = append(r.Skipped, Skipped{f.Path, SkipBaseUnparseable})
		default:
			r.Findings = append(r.Findings, *finding)
		}
	}
	findings, skipped := checkPython(ctx, py, python)
	r.Findings, r.Skipped = append(r.Findings, findings...), append(r.Skipped, skipped...)
	r.Sort()
	return r
}

// Sort orders the findings and the skipped files by path.
func (r *Report) Sort() {
	sort.SliceStable(r.Findings, func(i, j int) bool { return r.Findings[i].Path < r.Findings[j].Path })
	sort.SliceStable(r.Skipped, func(i, j int) bool { return r.Skipped[i].Path < r.Skipped[j].Path })
}

// checkPython compiles the Python files in one checker call, and the base
// versions of those that fail in a second one: a file whose base also fails
// is skipped as base-unparseable. A checker that cannot tell, in either call,
// skips the files it was asked about as interpreter-unavailable.
func checkPython(ctx context.Context, files []File, python PythonChecker) ([]Finding, []Skipped) {
	if len(files) == 0 {
		return nil, nil
	}
	var findings []Finding
	var skipped []Skipped
	call := func(sources []Source) ([]PythonResult, bool) {
		if python == nil {
			return nil, false
		}
		results, err := python(ctx, sources)
		return results, err == nil && len(results) == len(sources)
	}
	sources := make([]Source, len(files))
	for i, f := range files {
		sources[i] = Source{Path: f.Path, Data: f.Data}
	}
	results, ok := call(sources)
	if !ok {
		for _, f := range files {
			skipped = append(skipped, Skipped{f.Path, SkipInterpreter})
		}
		return nil, skipped
	}
	var failed []int
	var bases []Source
	for i, result := range results {
		switch {
		case result.Limit:
			skipped = append(skipped, Skipped{files[i].Path, SkipParserLimit})
		case result.OK:
		default:
			failed = append(failed, i)
			if files[i].HasBase {
				bases = append(bases, Source{Path: files[i].Path, Data: files[i].Base})
			}
		}
	}
	var baseResults []PythonResult
	if len(bases) > 0 {
		if baseResults, ok = call(bases); !ok {
			for _, i := range failed {
				skipped = append(skipped, Skipped{files[i].Path, SkipInterpreter})
			}
			return findings, skipped
		}
	}
	next := 0
	for _, i := range failed {
		f, result := files[i], results[i]
		if f.HasBase {
			base := baseResults[next]
			next++
			if !base.OK {
				skipped = append(skipped, Skipped{f.Path, SkipBaseUnparseable})
				continue
			}
		}
		findings = append(findings, Finding{Path: f.Path, Language: Python, Line: boundLine(result.Line), Message: Sanitize(result.Message)})
	}
	return findings, skipped
}

func parses(language, p string, data []byte) bool {
	finding, limit := parse(language, p, data)
	return finding == nil && !limit
}

// parse parses one Go, JSON or YAML file: a finding when it does not parse,
// or limit when the parser hit a resource limit.
func parse(language, p string, data []byte) (finding *Finding, limit bool) {
	defer func() {
		// A parser panic (a stack or memory limit inside a third-party
		// parser) cannot tell: it is a limit, never a pass or a finding.
		if recover() != nil {
			finding, limit = nil, true
		}
	}()
	parseFile, ok := parsers[language]
	if !ok {
		return nil, false
	}
	line, message := parseFile(p, data)
	if message == "" {
		return nil, false
	}
	return &Finding{Path: p, Language: language, Line: boundLine(line), Message: Sanitize(message)}, false
}

// parsers are the in-process parsers by language; a variable only for tests.
var parsers = map[string]func(p string, data []byte) (int, string){
	Go:   parseGo,
	JSON: func(_ string, data []byte) (int, string) { return parseJSON(data) },
	YAML: func(_ string, data []byte) (int, string) { return parseYAML(data) },
}

func parseGo(p string, data []byte) (int, string) {
	_, err := parser.ParseFile(token.NewFileSet(), p, data, parser.SkipObjectResolution|parser.AllErrors)
	if err == nil {
		return 0, ""
	}
	var list scanner.ErrorList
	if errors.As(err, &list) && len(list) > 0 {
		list.Sort()
		return list[0].Pos.Line, list[0].Msg
	}
	return 0, err.Error()
}

func parseJSON(data []byte) (int, string) {
	if json.Valid(data) {
		return 0, ""
	}
	// The decoder names the offset of a syntax error; anything else
	// (trailing data, an empty file) is located at its end.
	decoder := json.NewDecoder(bytes.NewReader(data))
	var v json.RawMessage
	err := decoder.Decode(&v)
	offset := int64(len(data))
	var syntax *json.SyntaxError
	switch {
	case errors.As(err, &syntax):
		// The error is at the last byte read.
		offset = syntax.Offset - 1
	case err == nil:
		// Trailing data: it starts at the first non-space byte after the
		// first value.
		offset = decoder.InputOffset()
		for offset < int64(len(data)) && bytes.IndexByte([]byte(" \t\r\n"), data[offset]) >= 0 {
			offset++
		}
		err = errors.New("invalid character after top-level value")
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		err = errors.New("unexpected end of JSON input")
	}
	offset = max(0, min(offset, int64(len(data))))
	return 1 + bytes.Count(data[:offset], []byte("\n")), err.Error()
}

var yamlLine = regexp.MustCompile(`\bline ([0-9]{1,9})\b`)

func parseYAML(data []byte) (int, string) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	for {
		// A node keeps aliases unexpanded: no alias expansion bomb.
		var node yaml.Node
		err := decoder.Decode(&node)
		if errors.Is(err, io.EOF) {
			return 0, ""
		}
		if err != nil {
			message := strings.TrimPrefix(err.Error(), "yaml: ")
			line := 0
			if m := yamlLine.FindStringSubmatch(message); m != nil {
				line, _ = strconv.Atoi(m[1])
			}
			return line, message
		}
	}
}

func boundLine(line int) int {
	if line < 0 || line > MaxLine {
		return 0
	}
	return line
}

// Sanitize keeps printable ASCII (a tab or newline becomes a space), trims
// spaces and bounds the result at MaxMessageBytes; an empty result is
// "syntax error".
func Sanitize(message string) string {
	var b strings.Builder
	for i := 0; i < len(message) && b.Len() < MaxMessageBytes; i++ {
		switch c := message[i]; {
		case c == '\t' || c == '\n' || c == '\r':
			b.WriteByte(' ')
		case c >= 0x20 && c <= 0x7e:
			b.WriteByte(c)
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "syntax error"
	}
	return out
}
