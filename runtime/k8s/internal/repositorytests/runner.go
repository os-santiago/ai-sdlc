package repositorytests

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

// Bounds of a JUnit report read from the workspace. The report is decoded as
// a stream (issue 961): MaxReportStreamBytes bounds the bytes read,
// MaxElementDepth the decoder's stack of open elements, which, unlike the
// suites, ignored elements could otherwise grow with the report (see
// parseJUnit), and MaxTagBytes the bytes of one tag that lie outside its
// attribute quotes, which bound the tag's attribute count (issue 963): the
// decoder allocates per attribute, so an attribute-dense tag of the stream
// bound's size could otherwise allocate several times the stream bound.
const (
	MaxReportStreamBytes = 64 * 1024 * 1024
	MaxSuiteDepth        = 16
	MaxElementDepth      = 256
	MaxNameBytes         = 1024
	MaxTagBytes          = 1 << 20
	// MaxOpenNamespaces bounds the namespace declarations (xmlns
	// attributes) of the open elements together: the decoder keeps each
	// one until its element closes, so nested tags each under MaxTagBytes
	// could otherwise still bind millions of prefixes (issue 963).
	MaxOpenNamespaces = 1024
)

// searchPath is the PATH the command and its lookup use unless the reviewed
// settings declare one. It covers the official toolchain images' locations.
var searchPath = []string{"/usr/local/go/bin", "/usr/local/cargo/bin", "/opt/java/openjdk/bin", "/usr/local/bin", "/usr/bin", "/bin"}

// Runner executes a manifest's test command in an already prepared, offline
// workspace and produces exactly one bounded Run. It inherits no environment:
// the command sees only a fixed PATH, HOME and TMPDIR inside the workspace.
type Runner struct {
	Verification project.Verification
	Workspace    string // absolute path of the checked-out tree
	Scratch      string // absolute, writable path for HOME and TMPDIR
	// ReapAll kills every other process of the pid namespace once the
	// command ends, before the report is read, so nothing the repository
	// started (even outside its process group) can still change it. Set only
	// when the runner is the namespace's init process.
	ReapAll bool
	// Diagnose keeps a failed test run's output excerpt (Run.Diagnostic).
	// Set only for the runs whose failure refuses the candidate (Diagnoses).
	Diagnose bool
	// Summarize gives a failed run a FailureSummary (Run.Failure). Set only
	// for the candidate run of installations that enable it (Summarizes).
	Summarize bool
	// Locate gives a failed run CompileErrors (Run.CompileErrors) and every
	// run with a report Classes (Run.Classes). Set only for the cross and
	// candidate runs (Locates).
	Locate bool
	// MemoryEvents is the absolute path of the tests container's cgroup v2
	// memory.events file (MemoryEventsPath in the pod), or "" to observe no
	// out-of-memory kill. Run reads its oom_kill counter before and after
	// the command: a failed run during which it grew gets Run.OutOfMemory.
	// An unreadable counter observes nothing, so the run is decided as
	// before (issue #1303).
	MemoryEvents string
}

// MemoryEventsPath is the cgroup v2 memory.events file of the container's
// own cgroup, as a container with a private cgroup namespace sees it. Its
// oom_kill counter counts the processes of the cgroup and its descendants
// that any out-of-memory killer killed (the cgroup's limit or the whole
// node's or sandbox VM's memory).
const MemoryEventsPath = "/sys/fs/cgroup/memory.events"

// maxMemoryEventsBytes bounds the read of memory.events (a handful of short
// counter lines).
const maxMemoryEventsBytes = 4096

// oomKills reads the oom_kill counter of a cgroup v2 memory.events file, or
// reports false when it is unavailable or malformed.
func oomKills(path string) (uint64, bool) {
	if path == "" || !filepath.IsAbs(path) {
		return 0, false
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxMemoryEventsBytes+1))
	if err != nil || len(raw) > maxMemoryEventsBytes {
		return 0, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		name, value, ok := strings.Cut(line, " ")
		if !ok || name != "oom_kill" {
			continue
		}
		n, err := strconv.ParseUint(value, 10, 64)
		return n, err == nil
	}
	return 0, false
}

var errRunner = errors.New("repository test runner refused its input")

// runnerRefusal is errRunner with an enumerated reason (a RunnerFailure*
// code) the runner writes to its termination message. It still matches
// errRunner with errors.Is.
type runnerRefusal struct{ reason string }

func (e runnerRefusal) Error() string        { return errRunner.Error() + ": " + e.reason }
func (e runnerRefusal) Is(target error) bool { return target == errRunner }

func refuse(reason string) error { return runnerRefusal{reason: reason} }

// RefusalReason returns the enumerated reason (a RunnerFailure* code) of a
// Runner refusal, or "" for any other error.
func RefusalReason(err error) string {
	var refusal runnerRefusal
	if errors.As(err, &refusal) {
		return refusal.reason
	}
	return ""
}

// Run executes the command once. A non-zero exit or a timeout is a result,
// not an error; only an invalid setup or an unreadable report is an error.
// A run the timeout killed has Run.TimedOut, and a failed run during which
// the out-of-memory killer killed a process has Run.OutOfMemory.
func (r Runner) Run(ctx context.Context) (Run, error) {
	v := r.Verification
	var output *outputTail
	var failure *failureCollector
	if r.Summarize || r.Locate {
		failure = newFailureCollector(r.Workspace, SecretLiterals(v.Env))
		failure.locate, failure.workingDir = r.Locate, v.WorkingDir
	}
	if r.Diagnose || failure != nil {
		output = &outputTail{failure: failure}
	}
	killsBefore, observed := oomKills(r.MemoryEvents)
	code, found, timedOut, err := r.execute(ctx, v.Command, time.Duration(v.TimeoutSeconds)*time.Second, output)
	if err != nil {
		return Run{}, err
	}
	result := Run{ExitCode: code, TimedOut: timedOut}
	// Read after execute, which (with ReapAll) already killed and waited
	// for every leftover process, so no kill of this run is still to come.
	if killsAfter, ok := oomKills(r.MemoryEvents); observed && ok && code != 0 && killsAfter > killsBefore {
		result.OutOfMemory = true
	}
	if code != 0 && r.Diagnose {
		// Operator-only: see MaxDiagnosticBytes for the trust boundary.
		result.Diagnostic = output.Diagnostic(SecretLiterals(v.Env))
	}
	if found && v.Result.JUnitPath != "" {
		var failing func(classname, name string, failure caseFailure)
		if code != 0 && r.Summarize {
			failing = failure.failingCase
		}
		var classes, collections map[string]string
		if r.Locate {
			classes, collections = map[string]string{}, map[string]string{}
		}
		tests, err := readReportClasses(r.Workspace, v.Result.JUnitPath, failing, classes, collections)
		if err != nil {
			return Run{}, err
		}
		result.Tests = tests
		if len(classes) > 0 {
			result.Classes = classes
		}
		// Only a failed run explains itself (issue #1870): a pytest
		// collection error interrupts the session, so pytest exits 2.
		if code != 0 && len(collections) > 0 {
			result.CollectionErrorModules = collections
		}
	}
	if code != 0 && failure != nil {
		output.flush()
	}
	if code != 0 && r.Summarize {
		// A command that could not be found has no report: the summary
		// then holds only what its output showed.
		result.Failure = failure.summary()
	}
	if code != 0 && r.Locate {
		result.CompileErrors = failure.compileErrors()
		result.MissingDependencies = failure.missingDependencies()
	}
	return result, nil
}

// Analyze executes each reviewed analysis command once, in order, each with
// the analysis timeout, and returns their exit codes (124 for a timeout, 125
// for a command that could not run). Their output is discarded, and a
// failing command is a result, not an error.
func (r Runner) Analyze(ctx context.Context) ([]int, error) {
	a := r.Verification.Analysis
	if a == nil || len(a.Commands) == 0 {
		return nil, refuse(RunnerFailureSetup)
	}
	codes := make([]int, 0, len(a.Commands))
	for _, command := range a.Commands {
		code, _, _, err := r.execute(ctx, command, time.Duration(a.TimeoutSeconds)*time.Second, nil)
		if err != nil {
			return nil, err
		}
		codes = append(codes, code)
	}
	return codes, nil
}

// FormatNotFoundExitCode is Format's exit code for a formatter whose bare
// program name is not on the reviewed PATH (nothing ran): a shell's 127
// for "command not found", kept apart from 125, a command killed by a
// signal (issue #1831), so the format step can name either.
const FormatNotFoundExitCode = 127

// Format causes: why a formatter produced no verdict of its own (issue
// #1831). They come from the runner's own observation of the process, never
// from the exit code alone, so a formatter that exits 125 or 200 by itself
// is still a verdict.
const (
	// FormatCauseUnavailable: the program is not on the reviewed PATH, or
	// could not be started (nothing ran).
	FormatCauseUnavailable = "unavailable"
	// FormatCauseSignal: the process did not exit; a signal killed it (an
	// out-of-memory kill, say).
	FormatCauseSignal = "signal"
)

// Format executes the manifest's formatter (project.Format) once in the
// workspace with the format timeout and returns its exit code: 124 for a
// timeout, FormatNotFoundExitCode (127) for a program not on the reviewed
// PATH, 125 for a command that could not start or was killed by a signal.
// cause names the runner's observation behind a code that is no verdict of
// the formatter (FormatCauseUnavailable or FormatCauseSignal), "" for a
// process that exited by itself or timed out. Its output is discarded, and
// a failing formatter is a result, not an error (issue #1512).
func (r Runner) Format(ctx context.Context) (code int, timedOut bool, cause string, err error) {
	f := r.Verification.Format
	if f == nil || len(f.Command) == 0 {
		return 0, false, "", refuse(RunnerFailureSetup)
	}
	code, found, cause, timedOut, err := r.executeObserved(ctx, f.Command, time.Duration(f.TimeoutSeconds)*time.Second, nil)
	if err == nil && !found {
		return FormatNotFoundExitCode, false, FormatCauseUnavailable, nil
	}
	return code, timedOut, cause, err
}

// lookup resolves a bare program name with the reviewed PATH, never the
// runner's own environment, or returns "".
func (r Runner) lookup(name string) string {
	for _, d := range r.searchPath() {
		if info, err := os.Stat(filepath.Join(d, name)); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			return filepath.Join(d, name)
		}
	}
	return ""
}

func (r Runner) searchPath() []string {
	if reviewed := r.Verification.SearchPath(); reviewed != nil {
		return reviewed
	}
	return searchPath
}

// execute runs one reviewed argv in the workspace with the fixed environment
// and returns its exit code: 124 for a timeout, 125 when it could not run or
// was killed by a signal. found is false when a bare program name is not on
// the reviewed PATH (exit code 125, nothing ran). timedOut is set only with
// 124, when this runner's own timeout killed the command, never for a
// command that exited 124 by itself. With output, the command's stdout and
// stderr go to it (one pipe, read by this process); otherwise to /dev/null.
func (r Runner) execute(ctx context.Context, argv []string, timeout time.Duration, output *outputTail) (code int, found, timedOut bool, err error) {
	code, found, _, timedOut, err = r.executeObserved(ctx, argv, timeout, output)
	return code, found, timedOut, err
}

// executeObserved is execute that also names the cause of a 125 the runner
// itself produced: FormatCauseUnavailable for a command that could not be
// started, FormatCauseSignal for one a signal killed; "" otherwise (an exit
// of the command's own, a timeout, a refusal).
func (r Runner) executeObserved(ctx context.Context, argv []string, timeout time.Duration, output *outputTail) (code int, found bool, cause string, timedOut bool, err error) {
	v := r.Verification
	if len(argv) == 0 || !filepath.IsAbs(r.Workspace) || !filepath.IsAbs(r.Scratch) {
		return 0, false, "", false, refuse(RunnerFailureSetup)
	}
	dir := r.Workspace
	if v.WorkingDir != "" {
		if project.CleanPath(v.WorkingDir) != nil || noSymlinks(r.Workspace, v.WorkingDir) != nil {
			return 0, false, "", false, refuse(RunnerFailureWorkingDir)
		}
		dir = filepath.Join(r.Workspace, filepath.FromSlash(v.WorkingDir))
	}
	program := argv[0]
	if !strings.Contains(program, "/") {
		if program = r.lookup(argv[0]); program == "" {
			return 125, false, FormatCauseUnavailable, false, nil
		}
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, argv[1:]...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + strings.Join(r.searchPath(), ":"), "HOME=" + r.Scratch, "TMPDIR=" + r.Scratch, "LC_ALL=C.UTF-8", "TZ=UTC", "CI=1"}
	names := make([]string, 0, len(v.Env))
	for name := range v.Env {
		if name != "PATH" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		cmd.Env = append(cmd.Env, name+"="+v.Env[name])
	}
	// Repository output is untrusted and never becomes evidence: it goes to
	// /dev/null, or, for the test command, to the bounded operator-only
	// excerpt. That pipe's read end stays in this non-dumpable process, and
	// WaitDelay bounds how long a leftover process holding its write end can
	// keep the runner waiting.
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil
	if output != nil {
		// The same comparable writer for both: one pipe, one reader.
		cmd.Stdout, cmd.Stderr = output, output
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	err = cmd.Run()
	if r.ReapAll && reapAll(5*time.Second) != nil {
		// Something the repository started survived: its result is untrusted.
		return 0, true, "", false, refuse(RunnerFailureLeftoverProcess)
	}
	if err == nil {
		return 0, true, "", false, nil
	}
	// The process's own status decides, not the output pipe or the clock: a
	// leftover process that held the pipe past WaitDelay (exec.ErrWaitDelay),
	// even while the deadline passed, does not change the exit code of a
	// command that had already exited. A command the timeout killed did not
	// exit (it was signalled) and is a timeout.
	if state := cmd.ProcessState; state != nil && state.Exited() && state.ExitCode() >= 0 && state.ExitCode() <= 255 {
		return state.ExitCode(), true, "", false, nil
	}
	if ctx.Err() != nil {
		// Timed out. Only this runner's own deadline is a timeout of the
		// command; a cancelled parent (the runner being stopped) is not.
		return 124, true, "", errors.Is(ctx.Err(), context.DeadlineExceeded) && parent.Err() == nil, nil
	}
	// Could not run (the process never started), or killed by a signal.
	if cmd.ProcessState == nil {
		return 125, true, FormatCauseUnavailable, false, nil
	}
	return 125, true, FormatCauseSignal, false, nil
}

// noSymlinks reports whether every component of rel under root exists and
// none is a symbolic link.
func noSymlinks(root, rel string) error {
	path := root
	for _, part := range strings.Split(rel, "/") {
		path = filepath.Join(path, part)
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return errRunner
		}
	}
	return nil
}

// readReport opens a JUnit report component by component beneath the
// workspace with O_NOFOLLOW (no symlink anywhere, no race between check and
// open) and O_NONBLOCK (a FIFO or device cannot block), and reads it only if
// it is a regular file within MaxReportStreamBytes, which parseJUnit
// enforces again on the bytes it reads. A missing report yields no tests.
// Each refusal carries its enumerated reason (report-*).
func readReport(workspace, rel string, failing func(classname, name string)) (map[string]string, error) {
	return readReportClasses(workspace, rel, withoutFailure(failing), nil, nil)
}

// readReportClasses is readReport that also records each case's ClassKey in
// classes, when set (see Run.Classes), each pytest collection error's
// module key in collections, when set (see Run.CollectionErrorModules), and
// reports each failing case's caseFailure.
func readReportClasses(workspace, rel string, failing func(classname, name string, failure caseFailure), classes, collections map[string]string) (map[string]string, error) {
	if project.CleanPath(rel) != nil {
		return nil, refuse(RunnerFailureReportPath)
	}
	dir, err := unix.Open(workspace, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, refuse(RunnerFailureReportUnreadable)
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts[:len(parts)-1] {
		next, err := unix.Openat(dir, part, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		unix.Close(dir)
		if err == unix.ENOENT {
			return map[string]string{}, nil
		}
		if err != nil {
			return nil, refuse(RunnerFailureReportPath)
		}
		dir = next
	}
	fd, err := unix.Openat(dir, parts[len(parts)-1], unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	unix.Close(dir)
	if err == unix.ENOENT {
		return map[string]string{}, nil
	}
	if err == unix.ELOOP {
		return nil, refuse(RunnerFailureReportPath)
	}
	if err != nil {
		return nil, refuse(RunnerFailureReportUnreadable)
	}
	f := os.NewFile(uintptr(fd), rel)
	defer f.Close()
	info, err := f.Stat()
	switch {
	case err != nil:
		return nil, refuse(RunnerFailureReportUnreadable)
	case !info.Mode().IsRegular():
		return nil, refuse(RunnerFailureReportNotRegular)
	case info.Size() > MaxReportStreamBytes:
		return nil, refuse(RunnerFailureReportTooLarge)
	}
	return parseJUnitReport(f, neutralizeChunk, failing, classes, collections)
}

// illegalPlaceholder replaces a character XML 1.0 does not allow.
const illegalPlaceholder = "\uFFFD"

// neutralizeIllegal replaces, with illegalPlaceholder, every character XML
// 1.0 does not allow that Go's strict decoder would refuse (issue 960): raw
// C0 controls other than tab, LF and CR, U+FFFE, U+FFFF, invalid UTF-8
// (lone surrogates included), and numeric character references to any of
// them, decimal or hex (for example &#27; or &#x1b;, which Surefire writes
// for the ANSI escape in captured test output). It reports whether anything
// was replaced. Every other byte is kept, so a report without such
// characters parses exactly as before.
func neutralizeIllegal(raw []byte) ([]byte, bool) {
	var out []byte
	replaced := false
	flush := func(i int) {
		if out == nil {
			out = make([]byte, 0, len(raw)+64)
			out = append(out, raw[:i]...)
		}
	}
	for i := 0; i < len(raw); {
		if raw[i] == '&' && i+2 < len(raw) && raw[i+1] == '#' {
			if end, value, ok := charReference(raw[i:]); ok {
				if !xmlChar(value) {
					flush(i)
					out = append(out, illegalPlaceholder...)
					replaced = true
				} else if out != nil {
					out = append(out, raw[i:i+end]...)
				}
				i += end
				continue
			}
		}
		r, size := utf8.DecodeRune(raw[i:])
		if (r == utf8.RuneError && size == 1) || !xmlChar(r) {
			flush(i)
			out = append(out, illegalPlaceholder...)
			replaced = true
		} else if out != nil {
			out = append(out, raw[i:i+size]...)
		}
		i += size
	}
	if out == nil {
		return raw, false
	}
	return out, replaced
}

// neutralizeChunk is how many bytes neutralizingReader reads at a time.
const neutralizeChunk = 32 * 1024

// maxOpenReference is the longest numeric reference neutralizingReader
// holds back verbatim while waiting for its end. A longer one (leading
// zeros, or digits past the largest character) is consumed digit by digit
// in constant memory (longReference).
const maxOpenReference = 64

// neutralizingReader streams neutralizeIllegal. For every input whose
// numeric references are at most maxOpenReference bytes long, its output is
// byte for byte neutralizeIllegal of the whole input, whatever the chunk
// boundaries: it applies the same bytewise replacement, never parses or
// rewrites markup, and ends a chunk only where neutralizeIllegal cannot
// depend on the bytes that follow (safeCut). The tail, a numeric reference
// or UTF-8 sequence that may still be incomplete, waits for the next chunk.
// A longer reference is rewritten to an equivalent short form (see
// longReference), so memory stays bounded.
type neutralizingReader struct {
	src      io.Reader
	chunk    int            // bytes read at a time
	pending  []byte         // read, not yet neutralized
	long     *longReference // an open reference past maxOpenReference
	buf      []byte         // backing store of out
	out      []byte         // neutralized, not yet returned
	tag      tagBound       // the open tag's bytes outside quotes
	err      error          // io.EOF once src is exhausted, or src's read error
	replaced bool           // whether anything was replaced so far
}

func (n *neutralizingReader) Read(p []byte) (int, error) {
	for len(n.out) == 0 {
		if n.err != nil {
			return 0, n.err
		}
		n.fill()
	}
	c := copy(p, n.out)
	n.out = n.out[c:]
	return c, nil
}

// fill reads one chunk and neutralizes what is safe. Any read error other
// than io.EOF, even one returned with data, is kept and ends the stream.
func (n *neutralizingReader) fill() {
	have := len(n.pending)
	n.pending = slices.Grow(n.pending, n.chunk)[:have+n.chunk]
	m, err := readFull(n.src, n.pending[have:])
	n.pending = n.pending[:have+m]
	eof := err == io.EOF
	if err != nil && !eof {
		n.err = err
		return
	}
	n.buf = n.buf[:0]
	rest := n.pending
	if n.long != nil {
		rest = n.continueLong(rest, eof)
	}
	if n.long == nil {
		cut := len(rest)
		if !eof {
			cut = safeCut(rest)
		}
		chunk, replaced := neutralizeIllegal(rest[:cut])
		n.replaced = n.replaced || replaced
		n.buf = append(n.buf, chunk...)
		rest = rest[cut:]
		if len(rest) > maxOpenReference {
			n.long = newLongReference(rest)
			rest = nil
		}
	}
	n.pending = append(n.pending[:0], rest...)
	// The emitted bytes are scanned for the tag bound too: neutralization
	// never adds or removes a '<', '>' or quote, so what the decoder sees
	// is bounded the same either way.
	if n.tag.feed(n.buf) {
		n.err = errTagBound
		return
	}
	n.out = n.buf
	if eof {
		n.err = io.EOF
	}
}

// readFull fills p unless src ends or fails first, and returns src's own
// error (io.EOF only for a real end), unlike io.ReadFull.
func readFull(src io.Reader, p []byte) (int, error) {
	n := 0
	for n < len(p) {
		m, err := src.Read(p[n:])
		if n += m; err != nil {
			return n, err
		}
	}
	return n, nil
}

// longReference is an open numeric reference longer than maxOpenReference:
// "&#" or "&#x" followed only by digits so far. Only its base and its value,
// saturated above the largest character, are kept. When it ends it is
// written in a short form the decoder treats exactly like the original:
// U+FFFD for a reference neutralizeIllegal replaces, "&#<decimal>;" for a
// legal one (the same character where references are decoded), and
// "&#0" or "&#x0" before the byte that ended an unterminated one (still
// not a reference where references are decoded, and inert text inside
// comments, CDATA, processing instructions and declarations, which digits
// cannot end).
type longReference struct {
	base  int
	value uint64
}

func newLongReference(b []byte) *longReference {
	l := &longReference{base: 10}
	digits := b[2:]
	if digits[0] == 'x' {
		l.base, digits = 16, digits[1:]
	}
	l.add(digits)
	return l
}

// add consumes the leading digits of b and returns how many there were.
func (l *longReference) add(b []byte) int {
	for i, c := range b {
		d, ok := digitValue(c, l.base)
		if !ok {
			return i
		}
		if l.value = l.value*uint64(l.base) + uint64(d); l.value > unicode.MaxRune {
			l.value = unicode.MaxRune + 1
		}
	}
	return len(b)
}

// continueLong consumes the open long reference's digits from b, writes its
// short form once it ends, and returns the bytes after it.
func (n *neutralizingReader) continueLong(b []byte, eof bool) []byte {
	l := n.long
	i := l.add(b)
	if i == len(b) && !eof {
		return nil
	}
	n.long = nil
	switch {
	case i < len(b) && b[i] == ';' && l.value <= unicode.MaxRune && xmlChar(rune(l.value)):
		n.buf = append(append(append(n.buf, "&#"...), strconv.FormatUint(l.value, 10)...), ';')
		return b[i+1:]
	case i < len(b) && b[i] == ';':
		n.buf = append(n.buf, illegalPlaceholder...)
		n.replaced = true
		return b[i+1:]
	case l.base == 16:
		n.buf = append(n.buf, "&#x0"...)
	default:
		n.buf = append(n.buf, "&#0"...)
	}
	return b[i:]
}

// errTagBound ends the stream when one tag holds more than MaxTagBytes
// outside its attribute quotes.
var errTagBound = errors.New("a tag exceeds MaxTagBytes outside its quotes")

// States of tagBound.
const (
	tagText       = iota // outside markup
	tagOpen              // just after '<'
	tagMarkup            // after '<!'
	tagDash              // after '<!-'
	tagMaybeCDATA        // inside '<![', matching "CDATA["
	tagComment           // inside '<!--', ends at '-->'
	tagCDATA             // inside '<![CDATA[', ends at ']]>'
	tagPI                // inside '<?', ends at '?>'
	tagDecl              // inside '<!' other than the above, ends at '>'
	tagInside            // inside a '<' tag, outside quotes
	tagQuote             // inside a tag quote
)

// tagBound bounds the bytes of one tag that lie outside its attribute
// quotes: element names, attribute names, '=', separators and the quote
// characters themselves. Every attribute needs some of them (a name and
// '='), so the bound caps the attribute count the decoder materializes per
// tag, where the 64 MiB stream bound alone let one tag allocate about 16
// times that (issue 963). Bytes inside quotes are attribute values and are
// not counted: they cost the decoder only their own length, already covered
// by the stream bound, and an honest report may carry a large failure
// message attribute.
//
// It is not an XML parser and never validates markup; it only needs to know
// where tags are. Comments, CDATA sections, processing instructions and
// other '<!' markup are skipped because the decoder never builds attribute
// lists inside them either, so a '<' or a long run of text there (captured
// output in a CDATA section, say) must not count against the bound.
type tagBound struct {
	state uint8
	quote byte // the quote that opened, in state tagQuote
	marks int  // '-' seen in a comment, ']' in CDATA, '?' in a PI, matched prefix in tagMaybeCDATA
	count int  // bytes of the open tag outside its quotes
}

// feed consumes emitted bytes and reports whether the bound was exceeded.
func (t *tagBound) feed(b []byte) bool {
	for _, c := range b {
		if t.step(c) {
			return true
		}
	}
	return false
}

func (t *tagBound) step(c byte) bool {
	switch t.state {
	case tagText:
		if c == '<' {
			t.state = tagOpen
		}
	case tagOpen:
		switch c {
		case '!':
			t.state = tagMarkup
		case '?':
			t.state, t.marks = tagPI, 0
		default:
			// A start or end tag: this byte is the first counted one.
			t.state, t.count = tagInside, 0
			return t.countByte(c)
		}
	case tagMarkup:
		switch c {
		case '-':
			t.state = tagDash
		case '[':
			t.state, t.marks = tagMaybeCDATA, 0
		default:
			t.state = tagDecl
		}
	case tagDash:
		if c == '-' {
			t.state, t.marks = tagComment, 0
		} else {
			t.state = tagDecl
		}
	case tagMaybeCDATA:
		// Any '<![' that is not literally '<![CDATA[' is other markup
		// (a DTD conditional section), skipped until '>' like a decl.
		if c == "CDATA["[t.marks] {
			if t.marks++; t.marks == len("CDATA[") {
				t.state, t.marks = tagCDATA, 0
			}
		} else {
			t.state = tagDecl
		}
	case tagComment:
		switch c {
		case '-':
			t.marks = min(t.marks+1, 2)
		case '>':
			if t.marks >= 2 {
				t.state = tagText
			}
			t.marks = 0
		default:
			t.marks = 0
		}
	case tagCDATA:
		switch c {
		case ']':
			t.marks = min(t.marks+1, 2)
		case '>':
			if t.marks >= 2 {
				t.state = tagText
			}
			t.marks = 0
		default:
			t.marks = 0
		}
	case tagPI:
		switch c {
		case '?':
			t.marks = 1
		case '>':
			if t.marks == 1 {
				t.state = tagText
			}
			t.marks = 0
		default:
			t.marks = 0
		}
	case tagDecl:
		if c == '>' {
			t.state = tagText
		}
	case tagInside:
		return t.countByte(c)
	case tagQuote:
		if c == t.quote {
			t.state = tagInside
			t.count++
		}
	}
	return t.count > MaxTagBytes
}

// countByte counts one byte of the open tag that lies outside its quotes.
func (t *tagBound) countByte(c byte) bool {
	t.count++
	switch c {
	case '>':
		t.state = tagText
	case '"', '\'':
		t.quote, t.state = c, tagQuote
	}
	return t.count > MaxTagBytes
}

// safeCut returns the length of a prefix of b that
// neutralizeIllegal treats the same whatever follows b. It excludes a
// trailing '&' that may still start a numeric reference (the last '&' is
// the only one that can, as a reference holds no other '&') and a trailing
// incomplete UTF-8 sequence. A reference is ASCII and an incomplete
// sequence ends in non-ASCII bytes, so at most one applies.
func safeCut(b []byte) int {
	if amp := bytes.LastIndexByte(b, '&'); amp >= 0 && openReference(b[amp:]) {
		return amp
	}
	for i := len(b) - 1; i >= 0 && i > len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				return i
			}
			break
		}
	}
	return len(b)
}

// openReference reports whether b, which starts with '&', is a prefix of a
// numeric reference that has not ended yet: "&", "&#", "&#x", or one of
// these followed only by digits of its base. charReference decides any
// longer input without reading further.
func openReference(b []byte) bool {
	if len(b) < 2 {
		return true
	}
	if b[1] != '#' {
		return false
	}
	i, base := 2, 10
	if i < len(b) && b[i] == 'x' {
		i, base = 3, 16
	}
	for ; i < len(b); i++ {
		if _, ok := digitValue(b[i], base); !ok {
			return false
		}
	}
	return true
}

// charReference parses a numeric character reference at the start of b
// (&#ddd; or &#xhh;, the forms Go's decoder reads) and returns its length
// and value; a value above the largest character is -1. ok is false for anything else, which is left to the decoder.
func charReference(b []byte) (end int, value rune, ok bool) {
	i, base := 2, 10
	if i < len(b) && b[i] == 'x' {
		i, base = 3, 16
	}
	start := i
	var v uint64
	for ; i < len(b); i++ {
		d, isDigit := digitValue(b[i], base)
		if !isDigit {
			break
		}
		// Saturate above the largest character: any longer value is
		// out of range anyway.
		if v = v*uint64(base) + uint64(d); v > unicode.MaxRune {
			v = unicode.MaxRune + 1
		}
	}
	if i == start || i >= len(b) || b[i] != ';' {
		return 0, 0, false
	}
	if v > unicode.MaxRune {
		return i + 1, -1, true
	}
	return i + 1, rune(v), true
}

func digitValue(c byte, base int) (int, bool) {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0'), true
	case base == 16 && c >= 'a' && c <= 'f':
		return int(c-'a') + 10, true
	case base == 16 && c >= 'A' && c <= 'F':
		return int(c-'A') + 10, true
	}
	return 0, false
}

// xmlChar reports whether r is an XML 1.0 Char (the range Go's decoder
// accepts).
func xmlChar(r rune) bool {
	return r == 0x09 || r == 0x0A || r == 0x0D ||
		r >= 0x20 && r <= 0xD7FF || r >= 0xE000 && r <= 0xFFFD || r >= 0x10000 && r <= 0x10FFFF
}

// ParseJUnit maps each test case to its status, keyed by a sha256 over the
// length-prefixed suite path, class and name (no two different triples share
// an identity). Duplicate identities resolve to the worst status. More than
// MaxTests cases (counted with duplicates), suites deeper than MaxSuiteDepth,
// names longer than MaxNameBytes, a tag with more than MaxTagBytes outside
// its attribute quotes, or more than MaxReportStreamBytes are refused.
func ParseJUnit(r io.Reader) (map[string]string, error) {
	return parseJUnit(r, nil)
}

// parseJUnit is ParseJUnit that also reports each failing case's class and
// name to failing, when set, after the bounds above were checked for it.
//
// It decodes the report as a stream of tokens (issue 961) and keeps only
// suite, class and case names, statuses, and one digest per open suite. The
// character data of system-out, system-err, failure and error bodies,
// properties and any other element is discarded token by token, except that
// a summarizing parse (parseJUnitClasses with a failing callback) keeps at
// most MaxFailureCaptureBytes of a failing case's first failure element. The
// decoder still holds one token at a time: a verbose report costs memory for
// its largest single token, bounded by MaxReportStreamBytes, never for the
// whole report — except that one tag holds at most MaxTagBytes outside its
// attribute quotes (tagBound, issue 963), which caps the attribute count the
// decoder materializes per tag. It reads exactly what the former
// whole-document parser read: the root element, then the rest of the report
// only to enforce the byte bound and to learn whether anything was
// replaced. Every report that parsed before yields the same map, unless its
// elements nest past MaxElementDepth.
//
// Characters XML 1.0 does not allow are replaced on the fly
// (neutralizingReader), so control characters in captured output or failure
// messages, which the verdict never reads, no longer refuse the whole
// report. A replaced character in a name could make two different names
// equal, so when anything was replaced anywhere in the report, a suite,
// class or case name that contains the placeholder refuses the report
// (report-name-illegal), even if that placeholder was in the original
// report: names are never compared after a replacement.
//
// A report with several faults is refused with one of them: an unreadable
// or over-size report first, then malformed XML (unless elements nest past
// MaxElementDepth before it), then a name with the placeholder seen before
// any other bound was exceeded, then the first bound exceeded in document
// order. Parsing stops tracking names at the first bound, so a placeholder
// name after it does not change the reason.
func parseJUnit(r io.Reader, failing func(classname, name string)) (map[string]string, error) {
	return parseJUnitChunk(r, neutralizeChunk, failing)
}

// parseJUnitChunk is parseJUnit that reads the report in chunks of chunk
// bytes, for tests that vary the chunk boundaries.
func parseJUnitChunk(r io.Reader, chunk int, failing func(classname, name string)) (map[string]string, error) {
	return parseJUnitClassesChunk(r, chunk, withoutFailure(failing), nil)
}

// withoutFailure adapts a failing-case callback that does not read the
// failure; nil stays nil, so nothing is captured.
func withoutFailure(failing func(classname, name string)) func(string, string, caseFailure) {
	if failing == nil {
		return nil
	}
	return func(classname, name string, _ caseFailure) { failing(classname, name) }
}

// MaxFailureCaptureBytes bounds what a parse with a failing callback keeps of
// a failing case's first failure or error element (issue 1019): its type
// attribute, its message attribute and the start of its character data, each
// cut at this many bytes. The rest is discarded token by token like any other
// ignored content, so a parse holds at most one case's capture.
const MaxFailureCaptureBytes = 8 * 1024

// caseFailure is the bounded capture of a failing case's first failure or
// error element: its type and message attributes and the start of its body
// (a stack trace, usually), as reported. It is untrusted repository output;
// the failure collector cleans and bounds it (testFailure) before anything
// keeps it. cut reports that a value was cut at MaxFailureCaptureBytes.
type caseFailure struct {
	kind, message, body string
	cut                 bool
}

// cutCapture bounds one captured value and reports whether it cut it.
func cutCapture(s string) (string, bool) {
	return strings.Clone(s[:min(len(s), MaxFailureCaptureBytes)]), len(s) > MaxFailureCaptureBytes
}

// parseJUnitClasses is parseJUnit that also records, when classes is set,
// each case's ClassKey by its identity. It is filled only from cases that
// passed every bound, and is meaningful only when the parse succeeds. A
// failing callback also receives each failing case's caseFailure.
func parseJUnitClasses(r io.Reader, failing func(classname, name string, failure caseFailure), classes map[string]string) (map[string]string, error) {
	return parseJUnitClassesChunk(r, neutralizeChunk, failing, classes)
}

// parseJUnitClassesChunk is parseJUnitClasses that reads the report in
// chunks of chunk bytes.
func parseJUnitClassesChunk(r io.Reader, chunk int, failing func(classname, name string, failure caseFailure), classes map[string]string) (map[string]string, error) {
	return parseJUnitReport(r, chunk, failing, classes, nil)
}

// CollectionFailureMessage is the message attribute of the error element
// pytest's junitxml plugin writes for a module it could not collect
// (_NodeReporter.append_collect_error), for example a test module whose
// import fails on the base code. The case has an empty classname and the
// module's dotted path as its name ("tests.test_autoupdate" for
// tests/test_autoupdate.py, relative to pytest's rootdir).
const CollectionFailureMessage = "collection failure"

// parseJUnitReport is parseJUnitClassesChunk that also records, when
// collections is set, each pytest collection error (issue #1870) by its
// identity: a case with an empty classname whose first failure or error
// element is an error with the message CollectionFailureMessage, keyed to
// the ClassKey of its name (the module path with '.' read as '/', so
// "tests.test_autoupdate" has the key of "tests/test_autoupdate"). Like
// classes it is filled only from cases that passed every bound, and is
// meaningful only when the parse succeeds.
func parseJUnitReport(r io.Reader, chunk int, failing func(classname, name string, failure caseFailure), classes, collections map[string]string) (map[string]string, error) {
	limited := &io.LimitedReader{R: r, N: MaxReportStreamBytes + 1}
	clean := &neutralizingReader{src: limited, chunk: chunk}
	decoder := xml.NewDecoder(clean)
	decoder.Strict = true
	decoder.Entity = map[string]string{}
	stream := junitStream{failing: failing, out: map[string]string{}, classes: classes, collections: collections}
	syntaxErr := stream.decode(decoder)
	// The rest is read, not parsed, as before: it still counts toward the
	// byte bound and its replacements toward the name rule.
	_, _ = io.Copy(io.Discard, clean)
	switch {
	case clean.err != io.EOF && !errors.Is(clean.err, errTagBound):
		return nil, refuse(RunnerFailureReportUnreadable)
	case limited.N <= 0:
		return nil, refuse(RunnerFailureReportTooLarge)
	case syntaxErr != nil && !errors.Is(syntaxErr, errTagBound):
		return nil, refuse(RunnerFailureReportParse)
	case stream.placeholderName && clean.replaced:
		return nil, refuse(RunnerFailureReportNameIllegal)
	case stream.refusal != nil:
		return nil, stream.refusal
	case errors.Is(clean.err, errTagBound):
		// The tag bound ended the stream (clean.err, and syntaxErr when
		// the decoder met it). It ranks like any other bound in
		// document order: everything the decoder recorded precedes it.
		return nil, refuse(RunnerFailureReportTagTooLarge)
	}
	return stream.out, nil
}

// junitFrame is an open testsuite (with its digest) or testcase element.
type junitFrame struct {
	suite           bool
	scope           [32]byte
	classname, name string
	fail, skip      bool
	// collection: the case's first failure or error element is a pytest
	// collection error (CollectionFailureMessage).
	collection bool
	// failure and body capture the case's first failure or error element,
	// only with a failing callback.
	failure caseFailure
	body    []byte
}

// junitStream is the state of one streaming parse.
type junitStream struct {
	failing         func(classname, name string, failure caseFailure)
	capturing       bool // inside a case's first failure or error element
	out             map[string]string
	classes         map[string]string // ClassKey by identity, when set
	collections     map[string]string // collection error module key by identity, when set
	frames          []junitFrame      // open suites, then at most one case
	cases           int
	placeholderName bool  // a name contains illegalPlaceholder
	refusal         error // the first bound exceeded
}

var statusRank = map[string]int{Pass: 0, Skip: 1, Fail: 2}

// decode reads tokens up to the end of the root element and returns the
// decoder's error, if any. After a refusal it keeps reading, without
// tracking anything, so that malformed XML still refuses as report-parse,
// except past MaxElementDepth, where it stops at once (report-too-deep).
// The elements the verdict ignores, and everything inside them, are only
// counted.
func (s *junitStream) decode(d *xml.Decoder) error {
	open, ignored := 0, 0
	// The namespace declarations of each open element, and their sum: past
	// MaxOpenNamespaces the parse stops at once (report-tag-too-large), as
	// past MaxElementDepth, so the decoder binds no more prefixes.
	var declared [MaxElementDepth]int
	namespaces := 0
	for {
		token, err := d.Token()
		if err != nil {
			return err
		}
		switch t := token.(type) {
		case xml.StartElement:
			if open++; open > MaxElementDepth {
				if s.refusal == nil {
					s.refusal = refuse(RunnerFailureReportTooDeep)
				}
				return nil
			}
			declared[open-1] = 0
			for _, a := range t.Attr {
				if a.Name.Space == "xmlns" || (a.Name.Space == "" && a.Name.Local == "xmlns") {
					declared[open-1]++
				}
			}
			if namespaces += declared[open-1]; namespaces > MaxOpenNamespaces {
				if s.refusal == nil {
					s.refusal = refuse(RunnerFailureReportTagTooLarge)
				}
				return nil
			}
			if s.refusal == nil && (ignored > 0 || !s.start(t)) {
				ignored++
			}
		case xml.CharData:
			// Only the failure element's own text, never a nested element's.
			if s.capturing && ignored == 1 && s.refusal == nil {
				top := &s.frames[len(s.frames)-1]
				room := MaxFailureCaptureBytes - len(top.body)
				top.body = append(top.body, t[:min(room, len(t))]...)
				if len(t) > room {
					top.failure.cut = true
				}
			}
		case xml.EndElement:
			namespaces -= declared[open-1]
			if open--; open == 0 {
				return nil
			}
			switch {
			case s.refusal != nil:
			case ignored > 0:
				if ignored--; ignored == 0 {
					s.capturing = false
				}
			default:
				s.end()
			}
		}
	}
}

// start opens the root, a suite or a case, or records a case's status, and
// reports whether it opened a frame; false means the element and its
// content are ignored.
func (s *junitStream) start(t xml.StartElement) bool {
	if len(s.frames) == 0 {
		if t.Name.Local != "testsuites" && t.Name.Local != "testsuite" {
			s.refusal = refuse(RunnerFailureReportParse)
			return true
		}
		s.openSuite(t, [32]byte{})
		return true
	}
	top := &s.frames[len(s.frames)-1]
	if !top.suite {
		switch t.Name.Local {
		case "failure", "error":
			if !top.fail {
				top.collection = t.Name.Local == "error" && attribute(t, "message") == CollectionFailureMessage
			}
			if !top.fail && s.failing != nil {
				kind, kindCut := cutCapture(attribute(t, "type"))
				message, messageCut := cutCapture(attribute(t, "message"))
				top.failure = caseFailure{kind: kind, message: message, cut: kindCut || messageCut}
				s.capturing = true
			}
			top.fail = true
		case "skipped":
			top.skip = true
		}
		return false
	}
	switch t.Name.Local {
	case "testsuite":
		s.openSuite(t, top.scope)
		return true
	case "testcase":
		s.openCase(t)
		return true
	}
	return false
}

func (s *junitStream) openSuite(t xml.StartElement, parent [32]byte) {
	name := attribute(t, "name")
	switch {
	case len(s.frames) > MaxSuiteDepth:
		s.refusal = refuse(RunnerFailureReportTooDeep)
		return
	case len(name) > MaxNameBytes:
		s.refusal = refuse(RunnerFailureReportNameTooLong)
		return
	}
	s.noteNames(name)
	// A fixed-size digest per level keeps memory constant in depth.
	s.frames = append(s.frames, junitFrame{suite: true, scope: sha256.Sum256(append(append(parent[:], framed(name)...), 's'))})
}

func (s *junitStream) openCase(t xml.StartElement) {
	classname, name := attribute(t, "classname"), attribute(t, "name")
	s.cases++
	switch {
	case s.cases > MaxTests:
		s.refusal = refuse(RunnerFailureReportTooManyTests)
		return
	case len(name) > MaxNameBytes || len(classname) > MaxNameBytes:
		s.refusal = refuse(RunnerFailureReportNameTooLong)
		return
	}
	s.noteNames(classname, name)
	s.frames = append(s.frames, junitFrame{classname: classname, name: name})
}

// end closes the innermost frame; a closed case gets its status.
func (s *junitStream) end() {
	c := s.frames[len(s.frames)-1]
	s.frames = s.frames[:len(s.frames)-1]
	if c.suite {
		return
	}
	status := Pass
	if c.fail {
		status = Fail
		if s.failing != nil {
			c.failure.body = string(c.body)
			s.failing(c.classname, c.name, c.failure)
		}
	} else if c.skip {
		status = Skip
	}
	scope := s.frames[len(s.frames)-1].scope
	sum := sha256.Sum256(append(append(append(scope[:0:0], scope[:]...), framed(c.classname)...), framed(c.name)...))
	key := hex.EncodeToString(sum[:])
	if previous, ok := s.out[key]; !ok || statusRank[status] > statusRank[previous] {
		s.out[key] = status
	}
	// The class is part of the identity, so duplicates share one key.
	if s.classes != nil {
		if class := ClassKey(c.classname); class != "" {
			s.classes[key] = class
		}
	}
	// A collection error has no class, so its identity is never in
	// classes: the two maps stay disjoint.
	if s.collections != nil && c.collection && c.classname == "" {
		if module := ClassKey(c.name); module != "" {
			s.collections[key] = module
		}
	}
}

// noteNames records whether a name contains the placeholder, which refuses
// the report once anything anywhere in it was replaced.
func (s *junitStream) noteNames(names ...string) {
	for _, name := range names {
		if strings.Contains(name, illegalPlaceholder) {
			s.placeholderName = true
		}
	}
}

// attribute returns the value of the last attribute with this local name, in
// any namespace, as the former struct decoding did; "" when there is none.
func attribute(t xml.StartElement, local string) string {
	value := ""
	for _, a := range t.Attr {
		if a.Name.Local == local {
			value = a.Value
		}
	}
	return value
}

// framed length-prefixes a name so concatenations are unambiguous.
func framed(name string) []byte {
	return append([]byte(strconv.Itoa(len(name))+":"), name...)
}

// Encode renders a Run as the single result line ParseRun accepts. HTML
// escaping is off, so a diagnostic's '<', '>' and '&' take one byte each and
// the worst-case line stays within MaxResultBytes.
func (r Run) Encode() []byte {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(r)
	return bytes.TrimSuffix(out.Bytes(), []byte("\n"))
}

// reapAll kills and waits for every other process of the pid namespace (the
// runner is its init, so orphans are its children) until none is left. A
// process created during the cleanup gets the signal again on the next pass.
func reapAll(bound time.Duration) error {
	return reap(bound, func() { _ = syscall.Kill(-1, syscall.SIGKILL) })
}

// waitChildren waits, without signalling, until the caller has no children.
func waitChildren(bound time.Duration) error { return reap(bound, func() {}) }

func reap(bound time.Duration, signal func()) error {
	deadline := time.Now().Add(bound)
	for {
		signal()
		var status syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &status, syscall.WNOHANG, nil)
		switch {
		case err == syscall.ECHILD:
			return nil
		case err != nil && err != syscall.EINTR:
			return err
		case pid > 0:
			continue
		}
		if time.Now().After(deadline) {
			return errRunner
		}
		time.Sleep(10 * time.Millisecond)
	}
}
