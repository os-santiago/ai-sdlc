package syntaxgate

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"time"
)

// PythonScript is the Python checker's program. It reads a JSON list of
// {"path", "data"} (data base64) from stdin and writes one JSON list of
// results to stdout. compile() builds a code object in memory: it writes no
// bytecode file, imports nothing from the repository and runs none of the
// compiled code. Full compilation (not only the AST) also reports the
// SyntaxErrors the compiler raises after parsing ('return' outside a
// function, a misplaced nonlocal), which pytest collection raises too. Each
// message is bounded before it is written, as Sanitize would keep it
// (printable ASCII and whitespace, its first MaxMessageBytes characters), so
// one long message (a 175,000-character identifier) never pushes the answer
// past maxPythonOutput and loses every other file's result.
const PythonScript = `import base64, json, sys
def bounded(m):
    return "".join(c for c in m if " " <= c <= "~" or c in "\t\n\r")[:200]
out = []
for item in json.load(sys.stdin):
    try:
        compile(base64.b64decode(item["data"]), item["path"], "exec", dont_inherit=True)
        out.append({"ok": True, "limit": False, "line": 0, "msg": ""})
    except SyntaxError as e:
        out.append({"ok": False, "limit": False, "line": int(e.lineno or 0), "msg": bounded(str(e.msg))})
    except (RecursionError, MemoryError):
        out.append({"ok": False, "limit": True, "line": 0, "msg": ""})
    except (ValueError, UnicodeError) as e:
        out.append({"ok": False, "limit": False, "line": 0, "msg": bounded(type(e).__name__ + ": " + str(e))})
json.dump(out, sys.stdout)
`

// PythonBound bounds one Python checker call.
const PythonBound = 30 * time.Second

// maxPythonOutput bounds the checker's answer: MaxFiles results with
// bounded messages (PythonScript's bounded: at most 200 ASCII characters,
// each at most two bytes escaped) fit well within it.
const maxPythonOutput = 1 << 20

// CommandPython is the Python checker that runs interpreter (an absolute
// path) as "-I -B -S -c PythonScript" in dir, with an empty environment, the
// sources on stdin and at most PythonBound. Isolated mode (-I) ignores
// PYTHON* variables, the user site and the script's directory; -S skips the
// site module; -B writes no bytecode. Any failure (missing interpreter,
// nonzero exit, timeout, output over its bound or outside the protocol) is
// ErrPython: the gate cannot tell.
func CommandPython(interpreter, dir string) PythonChecker {
	return func(ctx context.Context, sources []Source) ([]PythonResult, error) {
		type item struct {
			Path string `json:"path"`
			Data []byte `json:"data"`
		}
		items := make([]item, len(sources))
		for i, s := range sources {
			// An empty source (an empty __init__.py, an empty base blob)
			// may arrive as nil, which JSON encodes as null; the checker
			// must see an empty string and compile it.
			data := s.Data
			if data == nil {
				data = []byte{}
			}
			items[i] = item{s.Path, data}
		}
		input, err := json.Marshal(items)
		if err != nil {
			return nil, ErrPython
		}
		ctx, cancel := context.WithTimeout(ctx, PythonBound)
		defer cancel()
		command := exec.CommandContext(ctx, interpreter, "-I", "-B", "-S", "-c", PythonScript)
		command.Dir, command.Env = dir, []string{"LC_ALL=C.UTF-8"}
		command.Stdin = bytes.NewReader(input)
		var out bytes.Buffer
		command.Stdout = &boundedBuffer{buffer: &out, limit: maxPythonOutput}
		command.WaitDelay = 5 * time.Second
		if err := command.Run(); err != nil || out.Len() > maxPythonOutput {
			return nil, ErrPython
		}
		return DecodePythonResults(out.Bytes(), len(sources))
	}
}

// DecodePythonResults decodes the checker's answer strictly: exactly n
// results, each with only the protocol's fields.
func DecodePythonResults(raw []byte, n int) ([]PythonResult, error) {
	type result struct {
		OK    *bool   `json:"ok"`
		Limit *bool   `json:"limit"`
		Line  *int    `json:"line"`
		Msg   *string `json:"msg"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var results []result
	if decoder.Decode(&results) != nil || decoder.More() || len(results) != n {
		return nil, ErrPython
	}
	out := make([]PythonResult, n)
	for i, r := range results {
		if r.OK == nil || r.Limit == nil || r.Line == nil || r.Msg == nil || (*r.OK && *r.Limit) {
			return nil, ErrPython
		}
		out[i] = PythonResult{OK: *r.OK, Limit: *r.Limit, Line: boundLine(*r.Line), Message: *r.Msg}
	}
	return out, nil
}

// boundedBuffer keeps at most limit+1 bytes, so an oversized answer is
// detected without holding it.
type boundedBuffer struct {
	buffer *bytes.Buffer
	limit  int
}

func (w *boundedBuffer) Write(p []byte) (int, error) {
	if room := w.limit + 1 - w.buffer.Len(); room > 0 {
		if len(p) > room {
			w.buffer.Write(p[:room])
		} else {
			w.buffer.Write(p)
		}
	}
	return len(p), nil
}
