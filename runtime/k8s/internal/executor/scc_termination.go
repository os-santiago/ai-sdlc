package executor

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/secretscan"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/syntaxgate"
)

// SCC's original termination (issue #1030). The launcher collapses every SCC
// exit it does not pass through to code 1 (or 124 once the run ended), so it
// records what SCC actually did in the worker container's termination message
// file: the original exit code or signal, whether the run had ended, and a
// bounded, sanitized tail of SCC's stderr. The kubelet copies the file into
// the container's terminated state; the controller reads it when it observes
// the worker's failure and names it only in its operator log.
//
// Trust model: SCC, its tools and every process they start run as the same
// uid in the worker container and can write the file too, and SCC's stderr
// can carry repository or model text. The record is therefore untrusted: the
// controller accepts it only in exactly this format (ParseSCCTermination),
// sanitizes the tail again and logs it as untrusted operator output. It never
// changes a stop, its stage, a metric, a durable row or anything a model or
// reviewer sees, so a forged record can at most mislead the diagnosis of a run
// that already stopped.
const (
	// TerminationMessagePath is the worker container's termination message
	// file: the Kubernetes default, with policy File (never
	// FallbackToLogsOnError, which would copy unsanitized output).
	TerminationMessagePath = "/dev/termination-log"
	// SCCTerminationSchema is the record's first word.
	SCCTerminationSchema = "ai-sdlc.scc-termination/v1"
	// MaxSCCTailLines and MaxSCCTailBytes bound the stderr tail.
	MaxSCCTailLines = 20
	MaxSCCTailBytes = 2048
	// maxSCCTailLine bounds one sanitized tail line; maxSCCCapturedLine one
	// raw line kept before sanitizing.
	maxSCCTailLine     = 240
	maxSCCCapturedLine = 1024
	// MaxSCCTerminationBytes is the kubelet's limit for one container's
	// termination message; a record never exceeds it.
	MaxSCCTerminationBytes = 4096
)

// The labels of an SCC termination, a bounded set:
//
//   - exit:<0-255>: SCC exited with this code.
//   - signal:<name>: SCC died by this signal (one of sccSignals), or
//     signal:other.
//   - io-held: SCC exited 0, but a process it started kept its output open
//     past the launcher's wait delay, so the launcher reported a failure.
//   - output-limit: SCC wrote more than MaxProcessOutput and was killed.
//   - start-failed: SCC could not be started.
//   - wait-error: SCC's end could not be observed.
const (
	SCCIOHeld      = "io-held"
	SCCOutputLimit = "output-limit"
	SCCStartFailed = "start-failed"
	SCCWaitError   = "wait-error"
	sccSignalOther = "other"
)

// sccSignals are the signal names a label carries; any other signal is
// signal:other.
var sccSignals = []string{"SIGABRT", "SIGALRM", "SIGBUS", "SIGFPE", "SIGHUP", "SIGILL", "SIGINT", "SIGKILL", "SIGPIPE", "SIGQUIT", "SIGSEGV", "SIGSYS", "SIGTERM", "SIGTRAP", "SIGUSR1", "SIGUSR2", "SIGXCPU", "SIGXFSZ"}

// SCCTermination is SCC's original termination, parsed and sanitized.
type SCCTermination struct {
	// Label is one of the bounded labels above.
	Label string
	// RunEnded reports that the launcher's run context (the profile's
	// maxSeconds or the assignment's expiry) had ended.
	RunEnded bool
	// Tail is the sanitized last lines of SCC's stderr, "\n"-separated
	// (at most MaxSCCTailLines lines and MaxSCCTailBytes bytes), or "".
	Tail string
	// SyntaxPath and SyntaxLine locate the first changed file the final
	// syntax gate refused (issue #1831), for a syntax-refused exit only
	// (candidate.SyntaxRefusedExitCode: 29, 30 or 31): a clean repository path (ValidSyntaxLocation) and its 1-based
	// line (0 when the parser named none). SyntaxPath is "" otherwise.
	SyntaxPath string
	SyntaxLine int
}

// MaxSyntaxPathBytes bounds the termination record's syntax path.
const MaxSyntaxPathBytes = 512

// ValidSyntaxLocation reports a syntax location the record carries: a
// clean repository path (project.CleanPath) of at most MaxSyntaxPathBytes
// and a line within syntaxgate.MaxLine.
func ValidSyntaxLocation(path string, line int) bool {
	return len(path) <= MaxSyntaxPathBytes && project.CleanPath(path) == nil && line >= 0 && line <= syntaxgate.MaxLine
}

// SCCExitLabel is the label of an exit code; codes outside 0-255 are a wait
// error.
func SCCExitLabel(code int) string {
	if code < 0 || code > 255 {
		return SCCWaitError
	}
	return "exit:" + strconv.Itoa(code)
}

// SCCSignalLabel is the label of a signal name such as "SIGKILL".
func SCCSignalLabel(name string) string {
	for _, known := range sccSignals {
		if name == known {
			return "signal:" + name
		}
	}
	return "signal:" + sccSignalOther
}

var sccLabel = regexp.MustCompile(`^(?:exit:(?:0|[1-9][0-9]?|1[0-9][0-9]|2[0-4][0-9]|25[0-5])|signal:[A-Z0-9]+|signal:other|io-held|output-limit|start-failed|wait-error)$`)

// ValidSCCLabel reports a label of the bounded set.
func ValidSCCLabel(label string) bool {
	if !sccLabel.MatchString(label) {
		return false
	}
	if name, ok := strings.CutPrefix(label, "signal:"); ok && name != sccSignalOther {
		return SCCSignalLabel(name) == label
	}
	return true
}

// FormatSCCTermination is the termination message record: a header line
// "<schema> scc=<label> runEnded=<bool>", then the sanitized stderr tail lines.
// The tail is sanitized and bounded here (SanitizeSCCTail), so the record is
// printable ASCII within MaxSCCTerminationBytes. An invalid label gives nil.
func FormatSCCTermination(t SCCTermination) []byte {
	if !ValidSCCLabel(t.Label) {
		return nil
	}
	record := SCCTerminationSchema + " scc=" + t.Label + " runEnded=" + strconv.FormatBool(t.RunEnded)
	if t.SyntaxPath != "" {
		if !ValidSyntaxLocation(t.SyntaxPath, t.SyntaxLine) {
			return nil
		}
		record += " syntax=" + t.SyntaxPath + ":" + strconv.Itoa(t.SyntaxLine)
	}
	if tail := SanitizeSCCTail(t.Tail); tail != "" {
		record += "\n" + tail
	}
	return []byte(record)
}

var sccHeader = regexp.MustCompile(`^ai-sdlc\.scc-termination/v1 scc=([a-z0-9:A-Z-]+) runEnded=(true|false)(?: syntax=([A-Za-z0-9._@+/-]+):(0|[1-9][0-9]{0,7}))?$`)

// ParseSCCTermination accepts a worker container's termination message only
// in exactly FormatSCCTermination's shape: a valid header and at most
// MaxSCCTailLines non-empty printable ASCII lines, each at most
// maxSCCTailLine bytes, together at most MaxSCCTailBytes. Anything else is
// dropped whole, never echoed or truncated. The tail is sanitized again.
func ParseSCCTermination(message string) (SCCTermination, bool) {
	if message == "" || len(message) > MaxSCCTerminationBytes {
		return SCCTermination{}, false
	}
	header, tail, _ := strings.Cut(message, "\n")
	m := sccHeader.FindStringSubmatch(header)
	if m == nil || !ValidSCCLabel(m[1]) {
		return SCCTermination{}, false
	}
	t := SCCTermination{Label: m[1], RunEnded: m[2] == "true"}
	if m[3] != "" {
		line, err := strconv.Atoi(m[4])
		if err != nil || !ValidSyntaxLocation(m[3], line) {
			return SCCTermination{}, false
		}
		t.SyntaxPath, t.SyntaxLine = m[3], line
	}
	if tail == "" {
		if strings.Contains(message, "\n") {
			return SCCTermination{}, false
		}
		return t, true
	}
	lines := strings.Split(tail, "\n")
	if len(lines) > MaxSCCTailLines || len(tail) > MaxSCCTailBytes {
		return SCCTermination{}, false
	}
	for _, line := range lines {
		if line == "" || len(line) > maxSCCTailLine || line != sccPrintable(line) {
			return SCCTermination{}, false
		}
	}
	t.Tail = SanitizeSCCTail(tail)
	return t, true
}

// sccTerminalEscape matches ANSI CSI and OSC sequences and other two-byte
// escapes, as the repository-tests diagnostic does.
var sccTerminalEscape = regexp.MustCompile("\x1b(?:\\[[0-?]*[ -/]*[@-~]|\\][^\x07\x1b]*(?:\x07|\x1b\\\\)?|[@-Z\\\\-_])")

// SanitizeSCCTail removes terminal escapes, keeps printable ASCII, redacts
// credential-shaped values (secretscan.Redact) and bounds the text: each line
// at maxSCCTailLine bytes, then the last lines that fit MaxSCCTailLines and
// MaxSCCTailBytes. Empty lines are dropped. It is idempotent on its output.
func SanitizeSCCTail(text string) string {
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		line = sccPrintable(sccTerminalEscape.ReplaceAllString(strings.TrimSuffix(line, "\r"), ""))
		line = strings.TrimRight(secretscan.Redact(line), " ")
		if len(line) > maxSCCTailLine {
			line = dropPartialWord(line[:maxSCCTailLine])
		}
		if line != "" {
			lines = append(lines, line)
		}
	}
	start, used := len(lines), 0
	for start > 0 && len(lines)-start < MaxSCCTailLines && used+len(lines[start-1])+1 <= MaxSCCTailBytes+1 {
		used += len(lines[start-1]) + 1
		start--
	}
	return strings.Join(lines[start:], "\n")
}

// sccPrintable keeps printable ASCII and turns tabs into spaces.
func sccPrintable(line string) string {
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

// dropPartialWord removes the text after the last space (the whole line when
// it has none), so a cut credential's prefix is not kept.
func dropPartialWord(line string) string {
	if i := strings.LastIndexByte(line, ' '); i >= 0 {
		return strings.TrimRight(line[:i], " ")
	}
	return ""
}

// stderrTail keeps the last MaxSCCTailLines lines SCC writes to stderr, each
// cut at maxSCCCapturedLine, so memory stays bounded whatever SCC writes. A
// cut line loses its last, partial word when sanitized.
type stderrTail struct {
	line  []byte
	cut   bool
	lines []string // ring of at most MaxSCCTailLines
	next  int
}

func (t *stderrTail) Write(p []byte) (int, error) {
	for _, b := range p {
		if b == '\n' {
			t.end()
			continue
		}
		if len(t.line) < maxSCCCapturedLine {
			t.line = append(t.line, b)
		} else {
			t.cut = true
		}
	}
	return len(p), nil
}

func (t *stderrTail) end() {
	line := string(t.line)
	if t.cut {
		line = dropPartialWord(line)
	}
	t.line, t.cut = t.line[:0], false
	if len(t.lines) < MaxSCCTailLines {
		t.lines = append(t.lines, line)
		return
	}
	t.lines[t.next] = line
	t.next = (t.next + 1) % MaxSCCTailLines
}

// Text is the raw tail (unsanitized), including a last line without a
// newline.
func (t *stderrTail) Text() string {
	if len(t.line) > 0 || t.cut {
		t.end()
	}
	ordered := append(append([]string{}, t.lines[t.next:]...), t.lines[:t.next]...)
	return strings.Join(ordered, "\n")
}
