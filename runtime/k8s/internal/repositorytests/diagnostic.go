package repositorytests

import (
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/secretscan"
)

// A failed test command's diagnostic: a bounded, sanitized excerpt of its
// output (the first [ERROR] lines and the last lines) for operators only.
//
// Trust boundary: the text is written by repository code, the candidate's
// included, so it is untrusted. It never becomes evidence (Decide ignores
// it, the summary and the proof never carry it), it is never stored, and it
// never reaches a model or the independent reviewer: the verifier writes it
// only to its own log, quoted on one line. Sanitizing is done twice, by the
// runner before it leaves the pod and by the verifier before it is logged:
// printable ASCII only, terminal escape sequences removed, credential-shaped
// values and the manifest's secret-named env values redacted, every line and
// the whole text bounded.
const (
	MaxDiagnosticBytes = 4096
	// maxDiagnosticLine bounds one sanitized line.
	maxDiagnosticLine = 240
	// maxErrorLines and maxLastLines bound the excerpt's two parts.
	maxErrorLines = 12
	maxLastLines  = 24
	// maxCapturedLine bounds one raw line kept for the excerpt; longer lines
	// are cut there, before sanitizing.
	maxCapturedLine = 1024
	// diagnosticOmitted separates the error lines from the last lines.
	diagnosticOmitted = "..."
)

// errorLine is a Maven error line (and Gradle's, and many tools'): the part
// operators read first, because the last lines of a failed build are often
// only its summary.
func errorLine(line string) bool {
	if strings.IndexByte(line, 0x1b) >= 0 {
		line = terminalEscape.ReplaceAllString(line, "")
	}
	return strings.HasPrefix(line, "[ERROR]")
}

// outputTail is the test command's stdout and stderr, as one writer: it keeps
// only the first error lines and a ring of the last lines, each cut at
// maxCapturedLine, so memory stays bounded whatever the repository writes.
// It never fails a write, so the command never sees a broken pipe.
type outputTail struct {
	line      []byte
	cut       bool // the current line exceeded maxCapturedLine
	errors    []capturedLine
	last      []capturedLine // ring of at most maxLastLines
	next      int            // ring position of the oldest line once full
	sawOutput bool
	// failure, when set, inspects every line for a FailureSummary.
	failure *failureCollector
	// analysis, when set, inspects every line of an analysis command for
	// its tool's locations (issue #1872).
	analysis *analysisCollector
	// progress records the last test-runner progress percentage (0..100)
	// observed in output (issue #1832).
	progress    int
	hasProgress bool
}

// progressPattern matches pytest-style progress indicators such as "[ 49%]" or "[100%]".
var progressPattern = regexp.MustCompile(`\[\s*([0-9]{1,3})%\]`)

// lineProgress extracts the last valid percentage (0..100) from a line.
func lineProgress(text string) (int, bool) {
	matches := progressPattern.FindAllStringSubmatch(text, -1)
	for i := len(matches) - 1; i >= 0; i-- {
		n, err := strconv.Atoi(matches[i][1])
		if err == nil && n >= 0 && n <= 100 {
			return n, true
		}
	}
	return 0, false
}

// DiagnosticProgress extracts the last valid progress percentage (0..100) from
// a sanitized diagnostic excerpt, or returns (0, false) if none is present.
func DiagnosticProgress(text string) (int, bool) {
	best, ok := 0, false
	for _, line := range strings.Split(text, "\n") {
		if n, found := lineProgress(line); found {
			best, ok = n, true
		}
	}
	return best, ok
}

type capturedLine struct {
	text string
	cut  bool
}

func (t *outputTail) Write(p []byte) (int, error) {
	for _, b := range p {
		t.sawOutput = true
		if b == '\n' {
			t.end()
			continue
		}
		if len(t.line) < maxCapturedLine {
			t.line = append(t.line, b)
		} else {
			t.cut = true
		}
	}
	return len(p), nil
}

// end finishes the current line.
func (t *outputTail) end() {
	line := capturedLine{text: strings.TrimSuffix(string(t.line), "\r"), cut: t.cut}
	t.line, t.cut = t.line[:0], false
	if n, ok := lineProgress(line.text); ok {
		t.progress, t.hasProgress = n, true
	}
	// A line cut at the capture bound is inspected only for its compiler
	// file: its tail is gone.
	if t.failure != nil || t.analysis != nil {
		text := line.text
		if strings.IndexByte(text, 0x1b) >= 0 {
			text = terminalEscape.ReplaceAllString(text, "")
		}
		if t.failure != nil {
			t.failure.line(text, line.cut)
		}
		if t.analysis != nil {
			t.analysis.line(text, line.cut)
		}
	}
	if errorLine(line.text) && len(t.errors) < maxErrorLines {
		t.errors = append(t.errors, line)
	}
	if len(t.last) < maxLastLines {
		t.last = append(t.last, line)
		return
	}
	t.last[t.next] = line
	t.next = (t.next + 1) % maxLastLines
}

// flush finishes a last line without a newline, once.
func (t *outputTail) flush() {
	if len(t.line) > 0 || t.cut {
		t.end()
	}
}

// Diagnostic returns the sanitized excerpt, or "" when the command wrote
// nothing. literals are values to redact wherever they occur (see
// SecretLiterals).
func (t *outputTail) Diagnostic(literals []string) string {
	if !t.sawOutput {
		return ""
	}
	t.flush()
	clean := func(lines []capturedLine) []string {
		out := make([]string, 0, len(lines))
		for _, l := range lines {
			if s := sanitizeLine(l.text, l.cut, literals); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	last := append(append([]capturedLine{}, t.last[t.next:]...), t.last[:t.next]...)
	return compose(clean(t.errors), clean(last))
}

// compose joins the error lines and the last lines within
// MaxDiagnosticBytes. The error lines get at most half when there are last
// lines; the last lines keep their end. A last line already among the error
// lines that is shown is not repeated.
func compose(errors, last []string) string {
	budget := MaxDiagnosticBytes
	if len(last) > 0 {
		budget = MaxDiagnosticBytes / 2
	}
	head, used := []string{}, 0
	seen := map[string]bool{}
	for _, e := range errors {
		if used+len(e)+1 > budget {
			break
		}
		head, used = append(head, e), used+len(e)+1
		seen[e] = true
	}
	// Only lines the head shows are dropped from the tail: an error line
	// that did not fit must still appear among the last lines.
	tail := make([]string, 0, len(last))
	for _, l := range last {
		if !seen[l] {
			tail = append(tail, l)
		}
	}
	if len(head) > 0 && len(tail) > 0 {
		head, used = append(head, diagnosticOmitted), used+len(diagnosticOmitted)+1
	}
	start := len(tail)
	for start > 0 && used+len(tail[start-1])+1 <= MaxDiagnosticBytes+1 {
		used += len(tail[start-1]) + 1
		start--
	}
	if start == len(tail) && len(head) > 0 && head[len(head)-1] == diagnosticOmitted {
		head = head[:len(head)-1]
	}
	// Each line counted its separator, so the joined text (one separator
	// fewer) fits MaxDiagnosticBytes.
	return strings.Join(append(head, tail[start:]...), "\n")
}

// terminalEscape matches ANSI CSI and OSC sequences and other two-byte
// escapes, which could rewrite what an operator's terminal shows.
var terminalEscape = regexp.MustCompile("\x1b(?:\\[[0-?]*[ -/]*[@-~]|\\][^\x07\x1b]*(?:\x07|\x1b\\\\)?|[@-Z\\\\-_])")

// sanitizeLine keeps printable ASCII, redacts credentials and literals, and
// bounds the line. Literals are replaced after removing terminal escapes and
// the byte filter, both of which could split them, in their filtered form,
// so a non-ASCII value still matches. A line cut at the
// capture bound loses its last, partial word and any trailing prefix of a
// literal, because a cut credential (even one with spaces) no longer matches
// its redaction.
func sanitizeLine(line string, cut bool, literals []string) string {
	line = printable(terminalEscape.ReplaceAllString(line, ""))
	// After the filter, with the literals filtered the same way: a literal
	// split by escapes or control bytes is whole only now, and a non-ASCII
	// literal matches the bytes the filter kept of it.
	for _, literal := range printableLiterals(literals) {
		line = strings.ReplaceAll(line, literal, secretscan.Redacted)
	}
	if cut {
		line = dropPartialWord(line)
		line = redactLiteralPrefix(line, printableLiterals(literals))
	}
	line = strings.TrimRight(secretscan.Redact(line), " ")
	if len(line) > maxDiagnosticLine {
		// Literals were replaced whole before this cut, so it cannot leave
		// one's prefix.
		line = dropPartialWord(line[:maxDiagnosticLine])
	}
	return line
}

// printable keeps printable ASCII and turns tabs into spaces.
func printable(line string) string {
	var b strings.Builder
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case c == '\t':
			b.WriteByte(' ')
		case c >= 0x20 && c <= 0x7e:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func printableLiterals(literals []string) []string {
	out := make([]string, 0, len(literals))
	for _, literal := range literals {
		if p := printable(literal); len(p) >= 2 {
			out = append(out, p)
		}
	}
	return out
}

// redactLiteralPrefix replaces the longest trailing part of line that begins
// any literal (at least two bytes, shorter than the literal), as a cut leaves
// it: the longest across all literals, so a shorter match of one literal
// cannot leave the rest of another's prefix.
func redactLiteralPrefix(line string, literals []string) string {
	best := 0
	for _, literal := range literals {
		for k := len(literal) - 1; k >= 2 && k > best; k-- {
			if strings.HasSuffix(line, literal[:k]) {
				best = k
				break
			}
		}
	}
	if best == 0 {
		return line
	}
	return line[:len(line)-best] + secretscan.Redacted
}

// dropPartialWord removes the text after the last space (the whole line when
// it has none).
func dropPartialWord(line string) string {
	if i := strings.LastIndexByte(line, ' '); i >= 0 {
		return line[:i]
	}
	return ""
}

// SanitizeDiagnostic applies the runner's sanitizing again to a diagnostic
// received from a pod: every line, then the bound. It is idempotent on the
// runner's output.
func SanitizeDiagnostic(text string, literals []string) string {
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if s := sanitizeLine(line, false, literals); s != "" {
			out = append(out, s)
		}
	}
	// Redaction can lengthen a line, so the bound applies again: whole lines
	// from the start (the error lines come first) while they fit.
	kept, used := []string{}, 0
	for _, line := range out {
		if used+len(line) > MaxDiagnosticBytes {
			break
		}
		kept, used = append(kept, line), used+len(line)+1
	}
	return strings.Join(kept, "\n")
}

// secretName matches env names whose values are credentials.
// The long credential words also count as a name's suffix (PGPASSWORD,
// CLIENTSECRET, SIGNINGKEY); the short ones (PASS, PWD, KEY) only as a whole
// '_' segment, so KEYSTORE_TYPE or MONKEY_COUNT do not.
var secretName = regexp.MustCompile(`(?i)(?:(?:^|_)(?:pass|password|passwd|pwd|secret|token|credential|key|apikey)(?:_|$)|(?:password|passwd|secret|token|credential|apikey|(?:signing|private|secret|access|api|encryption|master)key)$)`)

// plainEnvValue is a boolean or a short number (three digits at most): a flag
// such as TOKEN_ENABLED=true or DB_PASSWORD_RETRIES=3, not a credential, and
// too common to redact. A longer number can be a credential.
var plainEnvValue = regexp.MustCompile(`(?i)^(?:true|false|yes|no|on|off|[0-9]{1,3})$`)

// SecretLiterals are the manifest env values to redact from a diagnostic:
// those of variables with a secret-named segment (QUARKUS_DATASOURCE_PASSWORD,
// DB_PASS, SIGNING_KEY, not KEYSTORE_TYPE), other than booleans and numbers,
// at least four bytes long (shorter values would match common words, so such
// a value printed on its own can appear in an excerpt), longest first so a
// value inside another goes after it.
func SecretLiterals(env map[string]string) []string {
	var out []string
	for name, value := range env {
		if secretName.MatchString(name) && len(value) >= 4 && !plainEnvValue.MatchString(value) {
			out = append(out, value)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

// validDiagnostic is the shape ParseRun accepts: bounded printable ASCII
// lines, none empty.
func validDiagnostic(text string) bool {
	if len(text) > MaxDiagnosticBytes {
		return false
	}
	for _, line := range strings.Split(text, "\n") {
		if line == "" || len(line) > maxDiagnosticLine {
			return false
		}
		for i := 0; i < len(line); i++ {
			if line[i] < 0x20 || line[i] > 0x7e {
				return false
			}
		}
	}
	return true
}
