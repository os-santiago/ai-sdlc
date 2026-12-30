package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidateformat"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// Fixed paths of the offline repository-tests pod.
const (
	testsParent  = "/workspaces"
	testsUIDPath = "/var/run/ai-sdlc/pod/uid"
	readyWait    = repositorytests.ReadySeconds * time.Second
)

// Command repository-tests ships in the model-mailbox image (static, no
// shell). An init container copies it into the offline test pod, where it
// runs inside the repository's pinned toolchain image:
//
//	repository-tests install <dest>
//	repository-tests run <verification.json> <scratch> <source-sha> <tree-sha256> <runs> [analyze] [diagnose]
//	repository-tests format <verification.json> <scratch> <source-sha> <tree-sha256>
//
// The same binary, run inside the pinned toolchain image, copies a reviewed
// toolchain root into a volume for the generation worker:
//
//	repository-tests copy-toolchain <root> <dest>
func main() {
	var err error
	switch {
	case len(os.Args) >= 2 && os.Args[1] == "install":
		err = installRunner(os.Args[2:], "/proc/self/exe")
	case len(os.Args) >= 2 && os.Args[1] == "run":
		err = runRepositoryTests(context.Background(), os.Args[2:], os.Stdout, testsParent, testsUIDPath)
	case len(os.Args) >= 2 && os.Args[1] == "format":
		err = formatCandidate(context.Background(), os.Args[2:], os.Stdout, testsParent, testsUIDPath)
	case len(os.Args) >= 2 && os.Args[1] == "copy-toolchain":
		err = copyToolchain(os.Args[2:], defaultToolchainLimits)
	default:
		err = errors.New("usage: repository-tests install|run|format|copy-toolchain ...")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		writeTerminationCode(terminationMessagePath, err)
		var refusal *toolchainError
		if errors.As(err, &refusal) {
			os.Exit(refusal.code)
		}
		os.Exit(1)
	}
}

// terminationMessagePath is the container's termination message file
// (repositorytests.TerminationMessagePath); a variable only for tests.
var terminationMessagePath = repositorytests.TerminationMessagePath

// memoryEventsPath is the tests container's cgroup v2 memory.events file
// (repositorytests.MemoryEventsPath); a variable only for tests.
var memoryEventsPath = repositorytests.MemoryEventsPath

// runnerError is one of the runner's own failures (install or run): an
// enumerated code (repositorytests.RunnerFailure*) for the termination
// message, and the reason (or the wrapped error's text) for stderr. The reason, which can carry a wrapped
// error's text, is never written to the termination message.
type runnerError struct {
	code   string
	reason string
	cause  error
}

func (e *runnerError) Error() string {
	if e.cause != nil {
		return e.cause.Error()
	}
	return e.reason
}

func (e *runnerError) Unwrap() error { return e.cause }

// runnerFailure is a coded failure with a fixed reason.
func runnerFailure(code, reason string) error { return &runnerError{code: code, reason: reason} }

// runnerFailureWrap codes a failure from another package, keeping its text,
// unchanged, for stderr only. An error that already carries a code keeps it,
// and a Runner refusal with a finer reason (repositorytests.RefusalReason,
// such as report-parse) is coded with that reason instead of code.
func runnerFailureWrap(code string, err error) error {
	var coded *runnerError
	if errors.As(err, &coded) {
		return err
	}
	if reason := repositorytests.RefusalReason(err); repositorytests.RunnerFailureCode(repositorytests.TestsContainer, reason) != "" {
		code = reason
	}
	return &runnerError{code: code, cause: err}
}

// failureCode returns the enumerated code of a runner failure, or "" for an
// uncoded error (the top-level usage error and copy-toolchain refusals).
func failureCode(err error) string {
	var coded *runnerError
	if errors.As(err, &coded) {
		return coded.code
	}
	return ""
}

// writeTerminationCode writes only the failure's enumerated code, with no
// newline, to the termination message file, replacing anything repository
// code may have written there. The file must exist (the kubelet mounts it);
// the runner never creates one. An uncoded failure writes nothing. A write
// failure is ignored: the code is a diagnostic, never needed for the exit.
func writeTerminationCode(path string, err error) {
	code := failureCode(err)
	if code == "" {
		return
	}
	f, openErr := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC|unix.O_NOFOLLOW, 0)
	if openErr != nil {
		return
	}
	_, _ = f.WriteString(code)
	_ = f.Close()
}

// runRepositoryTests is the entrypoint copied into an offline verification
// pod. It waits for the transfer sidecar's ready marker for this pod and
// tree, checks the imported tree, runs the repository's test command <runs>
// times (each on a fresh copy of the verified tree, made before any run) and
// writes one bounded result line per run to stdout; a run the timeout or the
// out-of-memory killer killed is the last one written (issue #1303). It opens no database,
// network or cluster connection and loads no signing identity; with manifest
// services it only connects to, and closes, each service's loopback port
// to wait for it before the first run.
//
// With the analyze argument (only for settings with analysis) it then runs
// the analysis commands, after every test run has finished and its result
// is fixed, on a fresh copy of the verified tree written from memory. Their
// exit codes go on the first result line.
//
// With the diagnose argument (the baseline and candidate runs only) a failed
// test run's result line also carries a bounded, sanitized excerpt of its
// output for operators (repositorytests.Run.Diagnostic); without it the
// output is discarded.
//
// With the summarize argument (the candidate run of installations that enable
// verification failure summaries) a failed run's result line also carries a
// repositorytests.FailureSummary: failing test names with their bounded,
// sanitized failure messages, and compiler error locations with their
// bounded, sanitized compiler messages only.
//
// With the locate argument (the cross run) a failed run's result line also
// carries repositorytests.CompileErrors: the repository files the compiler
// reported errors in, which the compile-failure rule of the decision reads,
// and repositorytests.Run.CollectionErrorModules: the report's pytest collection
// errors by module key, which the collection-failure rule reads (issue
// #1870).
//
//	repository-tests run <verification.json> <scratch> <source-sha> <tree-sha256> <runs> [analyze] [diagnose] [summarize] [locate]
func runRepositoryTests(ctx context.Context, args []string, out io.Writer, parent, uidPath string) error {
	analyze, diagnose, summarize, locate, ok := runFlags(args)
	if !ok || len(args[4]) != 1 || args[4][0] < '1' || args[4][0] > '3' {
		return runnerFailure(repositorytests.RunnerFailureUsage, "usage: repository-tests run <verification.json> <scratch> <source-sha> <tree-sha256> <runs 1-3> [analyze] [diagnose] [summarize] [locate]")
	}
	runs := int(args[4][0] - '0')
	v, err := readSettings(args[0])
	if err != nil {
		return err
	}
	if (runs != 1 && runs != v.Repeat) || (analyze && v.Analysis == nil) {
		return runnerFailure(repositorytests.RunnerFailureSettings, "invalid verification settings")
	}
	uid, err := readUID(uidPath)
	if err != nil {
		return err
	}
	expected := repositorytests.Ready{Version: repositorytests.ReadyVersion, PodUID: uid, SourceSHA: args[2], TreeSHA256: args[3]}
	wait, cancel := context.WithTimeout(ctx, readyWait)
	defer cancel()
	if repositorytests.WaitReady(wait, parent, expected) != nil {
		return runnerFailure(repositorytests.RunnerFailureTreeNotReady, "imported tree not ready")
	}
	if repositorytests.VerifyTree(parent, args[2], args[3]) != nil {
		return runnerFailure(repositorytests.RunnerFailureTreeMismatch, "imported tree does not match")
	}
	// The manifest's services (native sidecars in this pod, started before
	// this container) must accept a loopback connection before any
	// repository code runs. They serve every repetition of this pod; a new
	// pod, with empty service volumes, starts each run.
	if repositorytests.WaitServices(ctx, v.Services) != nil {
		return runnerFailure(repositorytests.RunnerFailureServicesNotReady, "verification services not ready")
	}
	// A non-dumpable runner cannot be traced, and its /proc entries (and so
	// its stdout) cannot be opened, by the same-uid repository code; the flag
	// resets for the command on exec, which needs no protection.
	if unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0) != nil {
		return runnerFailure(repositorytests.RunnerFailureIsolation, "runner isolation unavailable")
	}
	// Every repetition gets its own copy of the verified tree, all made
	// before any repository code runs. A run can still alter later copies;
	// that can only make the repetitions disagree, which fails as uncertain.
	workspaces := []string{filepath.Join(parent, "repository")}
	var tree workspacebundle.Bundle
	if runs > 1 || analyze {
		if tree, err = workspacebundle.Export(parent, args[2]); err != nil {
			return runnerFailure(repositorytests.RunnerFailureTreeMismatch, "imported tree does not match")
		}
		for i := 2; i <= runs; i++ {
			copyParent := filepath.Join(args[1], ".runs", strconv.Itoa(i))
			if os.MkdirAll(copyParent, 0o700) != nil || workspacebundle.Import(copyParent, tree) != nil {
				return runnerFailure(repositorytests.RunnerFailureRunCopy, "run copy failed")
			}
			workspaces = append(workspaces, filepath.Join(copyParent, "repository"))
		}
	}
	// The tests are the primary evidence: every run completes and its result
	// is fixed in this non-dumpable process's memory before any analysis
	// command starts, so nothing an analyzer does (even one that runs
	// repository code) can change the trees the tests ran on or their
	// results.
	//
	// A repetition the timeout or the out-of-memory killer killed ends the
	// repetitions: the verification stops as an infrastructure outcome
	// whatever the others show (repositorytests.Decide, issue #1303), so
	// the pod writes only the results up to that one instead of spending
	// up to another timeout on each remaining repetition.
	results := make([]repositorytests.Run, 0, len(workspaces))
	for _, workspace := range workspaces {
		runner := repositorytests.Runner{Verification: v, Workspace: workspace, Scratch: args[1], ReapAll: os.Getpid() == 1, Diagnose: diagnose, Summarize: summarize, Locate: locate,
			MemoryEvents: memoryEventsPath}
		result, err := runner.Run(ctx)
		if err != nil {
			return runnerFailureWrap(repositorytests.RunnerFailureRunError, err)
		}
		results = append(results, result)
		if result.InfrastructureKill() != "" {
			break
		}
	}
	if analyze {
		// The analysed tree is written only now, from the verified tree held
		// in memory since before any repository code ran, into a new
		// directory with an unpredictable name: no test could have prepared
		// or altered it. The residual risks (state the tests left in the
		// scratch HOME, such as tool caches) are documented with the design.
		analysisParent, err := os.MkdirTemp(args[1], "analysis-")
		if err != nil || workspacebundle.Import(analysisParent, tree) != nil {
			return runnerFailure(repositorytests.RunnerFailureAnalysisCopy, "analysis copy failed")
		}
		// With summarize (the candidate run of an installation that enables
		// failure summaries), a failing command's known tool locations are
		// read from its output (issue #1872); otherwise it is discarded.
		runner := repositorytests.Runner{Verification: v, Workspace: filepath.Join(analysisParent, "repository"), Scratch: args[1], ReapAll: os.Getpid() == 1, Summarize: summarize}
		if results[0].Analysis, results[0].AnalysisFindings, err = runner.AnalyzeWithFindings(ctx); err != nil {
			return runnerFailureWrap(repositorytests.RunnerFailureAnalysisError, err)
		}
	}
	var lines []byte
	for _, result := range results {
		lines = append(append(lines, result.Encode()...), '\n')
	}
	// One write after every run, so a failure leaves no partial result set.
	if _, err = out.Write(lines); err != nil {
		return runnerFailureWrap(repositorytests.RunnerFailureResultWrite, err)
	}
	return nil
}

// readSettings reads and validates the verification settings document.
func readSettings(path string) (project.Verification, error) {
	var v project.Verification
	f, err := os.Open(path)
	if err != nil {
		return v, runnerFailure(repositorytests.RunnerFailureSettings, "verification settings unavailable")
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, project.MaxManifestBytes+1))
	if err != nil || len(raw) > project.MaxManifestBytes {
		return v, runnerFailure(repositorytests.RunnerFailureSettings, "verification settings unavailable")
	}
	if authority.DecodeStrict(raw, &v) != nil || v.Validate() != nil {
		return project.Verification{}, runnerFailure(repositorytests.RunnerFailureSettings, "invalid verification settings")
	}
	return v, nil
}

// formatCandidate is the entrypoint of the format pod (issue #1512). Like
// runRepositoryTests it waits for this pod's ready marker and checks the
// imported tree, then runs the manifest's formatter (project.Format) once on
// it. When the formatter exits 0 and changed tracked files, it runs it once
// more on a fresh copy of that output, written from memory into a new
// directory, to check that the formatter is idempotent. It writes exactly one
// bounded result line (candidateformat.Result) to stdout: the exit code, the
// tracked files the first run changed with their new content, the tracked
// files it removed, and whether the second run changed nothing. The
// formatter's own output is discarded; build output it writes next to the
// sources is never read. The trusted controller decides what, if anything,
// of the result to keep (candidateformat.Apply).
//
//	repository-tests format <verification.json> <scratch> <source-sha> <tree-sha256>
func formatCandidate(ctx context.Context, args []string, out io.Writer, parent, uidPath string) error {
	if len(args) != 4 {
		return runnerFailure(repositorytests.RunnerFailureUsage, "usage: repository-tests format <verification.json> <scratch> <source-sha> <tree-sha256>")
	}
	v, err := readSettings(args[0])
	if err != nil {
		return err
	}
	if v.Format == nil {
		return runnerFailure(repositorytests.RunnerFailureSettings, "verification settings declare no formatter")
	}
	uid, err := readUID(uidPath)
	if err != nil {
		return err
	}
	expected := repositorytests.Ready{Version: repositorytests.ReadyVersion, PodUID: uid, SourceSHA: args[2], TreeSHA256: args[3]}
	wait, cancel := context.WithTimeout(ctx, readyWait)
	defer cancel()
	if repositorytests.WaitReady(wait, parent, expected) != nil {
		return runnerFailure(repositorytests.RunnerFailureTreeNotReady, "imported tree not ready")
	}
	if repositorytests.VerifyTree(parent, args[2], args[3]) != nil {
		return runnerFailure(repositorytests.RunnerFailureTreeMismatch, "imported tree does not match")
	}
	if unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0) != nil {
		return runnerFailure(repositorytests.RunnerFailureIsolation, "runner isolation unavailable")
	}
	// The verified tree is held in memory before any repository code runs:
	// it is what the changes are compared with.
	tree, err := workspacebundle.Export(parent, args[2])
	if err != nil {
		return runnerFailure(repositorytests.RunnerFailureTreeMismatch, "imported tree does not match")
	}
	workspace := filepath.Join(parent, "repository")
	result, err := formatRuns(ctx, v, tree, workspace, args[1])
	if err != nil {
		return err
	}
	// One write, so a failure leaves no partial result.
	if _, err = out.Write(append(result.Encode(), '\n')); err != nil {
		return runnerFailureWrap(repositorytests.RunnerFailureResultWrite, err)
	}
	return nil
}

// formatRuns runs the formatter on workspace (an import of tree) and, when it
// changed tracked files, once more on a fresh copy of its output under
// scratch, and returns the result. A second run that times out or that the
// runner observed (a signal, a program not started) reports its own exit
// code, timeout and cause; one that exits nonzero by itself is not
// idempotent.
func formatRuns(ctx context.Context, v project.Verification, tree workspacebundle.Bundle, workspace, scratch string) (candidateformat.Result, error) {
	// The workspace directory's identity is fixed before any repository
	// code runs; a formatter that replaces it is never read
	// (candidateformat.Collect).
	root, err := candidateformat.RootOf(workspace)
	if err != nil {
		return candidateformat.Result{}, runnerFailure(repositorytests.RunnerFailureTreeMismatch, "imported tree does not match")
	}
	runner := repositorytests.Runner{Verification: v, Workspace: workspace, Scratch: scratch, ReapAll: os.Getpid() == 1}
	code, timedOut, cause, err := runner.Format(ctx)
	if err != nil {
		return candidateformat.Result{}, runnerFailureWrap(repositorytests.RunnerFailureFormatError, err)
	}
	result := candidateformat.Result{Version: candidateformat.ResultVersion, ExitCode: code, TimedOut: timedOut, Removed: []string{}, Changes: []candidateformat.Change{}, Cause: formatCause(cause)}
	if code != 0 || timedOut {
		return result, nil
	}
	result.Changes, result.Removed, result.Truncated = candidateformat.Collect(workspace, root, tree)
	if len(result.Changes) == 0 || len(result.Removed) > 0 || result.Truncated {
		// Nothing to apply, or nothing the controller would keep: a first
		// run that changed nothing already showed the output is stable.
		result.Idempotent = len(result.Changes) == 0 && len(result.Removed) == 0 && !result.Truncated
		return result, nil
	}
	formatted := candidateformat.Formatted(tree, result.Changes)
	again, err := os.MkdirTemp(scratch, "format-")
	if err != nil || workspacebundle.Import(again, formatted) != nil {
		return candidateformat.Result{}, runnerFailure(repositorytests.RunnerFailureFormatCopy, "format copy failed")
	}
	second := repositorytests.Runner{Verification: v, Workspace: filepath.Join(again, "repository"), Scratch: scratch, ReapAll: os.Getpid() == 1}
	secondRoot, err := candidateformat.RootOf(second.Workspace)
	if err != nil {
		return candidateformat.Result{}, runnerFailure(repositorytests.RunnerFailureFormatCopy, "format copy failed")
	}
	code, timedOut, cause, err = second.Format(ctx)
	if err != nil {
		return candidateformat.Result{}, runnerFailureWrap(repositorytests.RunnerFailureFormatError, err)
	}
	switch {
	case timedOut || cause != "":
		// A timeout or a runner observation (a signal, a program not
		// started) keeps its own treatment, as for a first run, instead of
		// reading as a formatter that is not idempotent.
		result.ExitCode, result.TimedOut, result.Cause = code, timedOut, formatCause(cause)
		return result, nil
	case code != 0:
		// A verdict of the second run judges the formatter's own output,
		// not the candidate the first run accepted: an unstable formatter
		// is not idempotent, and the candidate is captured unformatted,
		// never refused as format-failed (PR #1833 delta re-audit P2).
		result.Idempotent = false
		return result, nil
	}
	changes, removed, truncated := candidateformat.Collect(second.Workspace, secondRoot, formatted)
	result.Idempotent = len(changes) == 0 && len(removed) == 0 && !truncated
	return result, nil
}

// formatCause maps the runner's observation to the result's cause.
func formatCause(cause string) string {
	switch cause {
	case repositorytests.FormatCauseUnavailable:
		return candidateformat.CauseUnavailable
	case repositorytests.FormatCauseSignal:
		return candidateformat.CauseSignal
	}
	return ""
}

// runFlags reads the optional arguments after the five positional ones:
// analyze, then diagnose, then summarize, then locate, each at most once, in
// that order.
func runFlags(args []string) (analyze, diagnose, summarize, locate, ok bool) {
	if len(args) < 5 {
		return false, false, false, false, false
	}
	flags := args[5:]
	if len(flags) > 0 && flags[0] == repositorytests.AnalyzeArgument {
		analyze, flags = true, flags[1:]
	}
	if len(flags) > 0 && flags[0] == repositorytests.DiagnoseArgument {
		diagnose, flags = true, flags[1:]
	}
	if len(flags) > 0 && flags[0] == repositorytests.SummarizeArgument {
		summarize, flags = true, flags[1:]
	}
	if len(flags) > 0 && flags[0] == repositorytests.LocateArgument {
		locate, flags = true, flags[1:]
	}
	return analyze, diagnose, summarize, locate, len(flags) == 0
}

func readUID(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", runnerFailure(repositorytests.RunnerFailurePodIdentity, "pod identity unavailable")
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 129))
	if err != nil || len(raw) > 128 {
		return "", runnerFailure(repositorytests.RunnerFailurePodIdentity, "pod identity unavailable")
	}
	return strings.TrimSpace(string(raw)), nil
}

// installRunner copies this static binary to dest, which must not exist, so
// an init container of a restartPolicy Never pod (a failed copy fails the
// pod, never retries over a partial file) can place the runner into a volume
// the toolchain image mounts read-only. The mailbox image has no shell or cp.
//
//	repository-tests install <dest>
func installRunner(args []string, self string) error {
	if len(args) != 1 || !filepath.IsAbs(args[0]) || filepath.Clean(args[0]) != args[0] {
		return runnerFailure(repositorytests.RunnerFailureUsage, "usage: repository-tests install <absolute-destination>")
	}
	src, err := os.Open(self)
	if err != nil {
		return runnerFailure(repositorytests.RunnerFailureInstallSource, "runner binary unavailable")
	}
	defer src.Close()
	dst, err := os.OpenFile(args[0], os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o555)
	if err != nil {
		return runnerFailure(repositorytests.RunnerFailureInstallDestination, "runner destination unavailable")
	}
	_, copyErr := io.Copy(dst, io.LimitReader(src, maxRunnerBytes+1))
	syncErr := dst.Sync()
	closeErr := dst.Close()
	if info, err := os.Stat(args[0]); copyErr != nil || syncErr != nil || closeErr != nil || err != nil || info.Size() > maxRunnerBytes {
		os.Remove(args[0])
		return runnerFailure(repositorytests.RunnerFailureInstallCopy, "runner copy failed")
	}
	return nil
}

// maxRunnerBytes bounds the copied binary.
const maxRunnerBytes = 96 * 1024 * 1024
