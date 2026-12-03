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

// Bounds of a JUnit report read from the workspace.
const (
	MaxReportBytes = 4 * 1024 * 1024
	MaxSuiteDepth  = 16
	MaxNameBytes   = 1024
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
func (r Runner) Run(ctx context.Context) (Run, error) {
	v := r.Verification
	var output *outputTail
	var failure *failureCollector
	if r.Summarize {
		failure = newFailureCollector(r.Workspace, SecretLiterals(v.Env))
	}
	if r.Diagnose || r.Summarize {
		output = &outputTail{failure: failure}
	}
	code, found, err := r.execute(ctx, v.Command, time.Duration(v.TimeoutSeconds)*time.Second, output)
	if err != nil {
		return Run{}, err
	}
	result := Run{ExitCode: code}
	if code != 0 && r.Diagnose {
		// Operator-only: see MaxDiagnosticBytes for the trust boundary.
		result.Diagnostic = output.Diagnostic(SecretLiterals(v.Env))
	}
	if found && v.Result.JUnitPath != "" {
		var failing func(classname, name string)
		if code != 0 && failure != nil {
			failing = failure.failingCase
		}
		tests, err := readReport(r.Workspace, v.Result.JUnitPath, failing)
		if err != nil {
			return Run{}, err
		}
		result.Tests = tests
	}
	if code != 0 && failure != nil {
		// A command that could not be found has no report: the summary
		// then holds only what its output showed.
		output.flush()
		result.Failure = failure.summary()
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
		code, _, err := r.execute(ctx, command, time.Duration(a.TimeoutSeconds)*time.Second, nil)
		if err != nil {
			return nil, err
		}
		codes = append(codes, code)
	}
	return codes, nil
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
// the reviewed PATH (exit code 125, nothing ran). With output, the command's
// stdout and stderr go to it (one pipe, read by this process); otherwise to
// /dev/null.
func (r Runner) execute(ctx context.Context, argv []string, timeout time.Duration, output *outputTail) (code int, found bool, err error) {
	v := r.Verification
	if len(argv) == 0 || !filepath.IsAbs(r.Workspace) || !filepath.IsAbs(r.Scratch) {
		return 0, false, refuse(RunnerFailureSetup)
	}
	dir := r.Workspace
	if v.WorkingDir != "" {
		if project.CleanPath(v.WorkingDir) != nil || noSymlinks(r.Workspace, v.WorkingDir) != nil {
			return 0, false, refuse(RunnerFailureWorkingDir)
		}
		dir = filepath.Join(r.Workspace, filepath.FromSlash(v.WorkingDir))
	}
	program := argv[0]
	if !strings.Contains(program, "/") {
		if program = r.lookup(argv[0]); program == "" {
			return 125, false, nil
		}
	}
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
		return 0, true, refuse(RunnerFailureLeftoverProcess)
	}
	if err == nil {
		return 0, true, nil
	}
	// The process's own status decides, not the output pipe or the clock: a
	// leftover process that held the pipe past WaitDelay (exec.ErrWaitDelay),
	// even while the deadline passed, does not change the exit code of a
	// command that had already exited. A command the timeout killed did not
	// exit (it was signalled) and is a timeout.
	if state := cmd.ProcessState; state != nil && state.Exited() && state.ExitCode() >= 0 && state.ExitCode() <= 255 {
		return state.ExitCode(), true, nil
	}
	if ctx.Err() != nil {
		return 124, true, nil // timed out
	}
	return 125, true, nil // could not run, or killed by a signal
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
// it is a regular file within the size bound. A missing report yields no
// tests. Each refusal carries its enumerated reason (report-*).
func readReport(workspace, rel string, failing func(classname, name string)) (map[string]string, error) {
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
	case info.Size() > MaxReportBytes:
		return nil, refuse(RunnerFailureReportTooLarge)
	}
	raw, err := readBounded(f)
	if err != nil {
		return nil, err
	}
	return parseJUnitBytes(raw, failing)
}

// readBounded reads at most MaxReportBytes; a longer input (a report that
// grew after its size was checked) is report-too-large.
func readBounded(r io.Reader) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, MaxReportBytes+1))
	if err != nil {
		return nil, refuse(RunnerFailureReportUnreadable)
	}
	if len(raw) > MaxReportBytes {
		return nil, refuse(RunnerFailureReportTooLarge)
	}
	return raw, nil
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

type junitCase struct {
	Name      string    `xml:"name,attr"`
	Classname string    `xml:"classname,attr"`
	Failure   *struct{} `xml:"failure"`
	Error     *struct{} `xml:"error"`
	Skipped   *struct{} `xml:"skipped"`
}

type junitSuite struct {
	Name   string       `xml:"name,attr"`
	Cases  []junitCase  `xml:"testcase"`
	Suites []junitSuite `xml:"testsuite"`
}

// ParseJUnit maps each test case to its status, keyed by a sha256 over the
// length-prefixed suite path, class and name (no two different triples share
// an identity). Duplicate identities resolve to the worst status. More than
// MaxTests cases (counted with duplicates), suites deeper than MaxSuiteDepth
// or names longer than MaxNameBytes are refused.
func ParseJUnit(r io.Reader) (map[string]string, error) {
	raw, err := readBounded(r)
	if err != nil {
		return nil, err
	}
	return parseJUnitBytes(raw, nil)
}

// parseJUnitBytes is ParseJUnit on a bounded report that also reports each
// failing case's class and name to failing, when set, after the bounds above
// were checked for it.
//
// Characters XML 1.0 does not allow are first replaced (neutralizeIllegal),
// so control characters in captured output or failure messages, which the
// verdict never reads, no longer refuse the whole report. The verdict reads
// only suite, class and case names and statuses. A replaced character in a
// name could make two different names equal, so when anything was replaced,
// a suite, class or case name that contains the placeholder refuses the
// report (report-name-illegal), even if that placeholder was in the original
// report: names are never compared after a replacement.
func parseJUnitBytes(raw []byte, failing func(classname, name string)) (map[string]string, error) {
	raw, replaced := neutralizeIllegal(raw)
	illegalName := func(names ...string) bool {
		if !replaced {
			return false
		}
		for _, name := range names {
			if strings.Contains(name, illegalPlaceholder) {
				return true
			}
		}
		return false
	}
	decoder := xml.NewDecoder(bytes.NewReader(raw))
	decoder.Strict = true
	decoder.Entity = map[string]string{}
	var root struct {
		XMLName xml.Name
		junitSuite
	}
	if err := decoder.Decode(&root); err != nil || (root.XMLName.Local != "testsuites" && root.XMLName.Local != "testsuite") {
		return nil, refuse(RunnerFailureReportParse)
	}
	out := map[string]string{}
	rank := map[string]int{Pass: 0, Skip: 1, Fail: 2}
	cases := 0
	var walk func(junitSuite, [32]byte, int) error
	walk = func(s junitSuite, parent [32]byte, depth int) error {
		switch {
		case depth > MaxSuiteDepth:
			return refuse(RunnerFailureReportTooDeep)
		case len(s.Name) > MaxNameBytes:
			return refuse(RunnerFailureReportNameTooLong)
		case illegalName(s.Name):
			return refuse(RunnerFailureReportNameIllegal)
		}
		// A fixed-size digest per level keeps memory constant in depth.
		scope := sha256.Sum256(append(append(parent[:], framed(s.Name)...), 's'))
		for _, c := range s.Cases {
			cases++
			switch {
			case cases > MaxTests:
				return refuse(RunnerFailureReportTooManyTests)
			case len(c.Name) > MaxNameBytes || len(c.Classname) > MaxNameBytes:
				return refuse(RunnerFailureReportNameTooLong)
			case illegalName(c.Name, c.Classname):
				return refuse(RunnerFailureReportNameIllegal)
			}
			status := Pass
			if c.Failure != nil || c.Error != nil {
				status = Fail
				if failing != nil {
					failing(c.Classname, c.Name)
				}
			} else if c.Skipped != nil {
				status = Skip
			}
			sum := sha256.Sum256(append(append(append(scope[:0:0], scope[:]...), framed(c.Classname)...), framed(c.Name)...))
			key := hex.EncodeToString(sum[:])
			if previous, ok := out[key]; !ok || rank[status] > rank[previous] {
				out[key] = status
			}
		}
		for _, child := range s.Suites {
			if err := walk(child, scope, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(root.junitSuite, [32]byte{}, 0); err != nil {
		return nil, err
	}
	return out, nil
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
