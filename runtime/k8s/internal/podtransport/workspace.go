package podtransport

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// Candidate is an untrusted artifact collected after the bound writer exited.
// Neither an exit code nor a valid bundle establishes acceptance or authority.
type Candidate struct {
	raw      []byte
	exitCode int32
}

// ExportBound bounds the candidate export: the 30 s export and the
// after-inspect keep their time (the reserve), and a quick failure of the
// first inspect can still be retried for about 5 s instead of losing a
// finished candidate (battery 30). It fits the lifecycle claim's capture
// margin (store.ClaimCaptureSeconds).
const ExportBound = 46 * time.Second

func (c Candidate) Bytes() []byte         { return append([]byte(nil), c.raw...) }
func (c Candidate) WorkerExitCode() int32 { return c.exitCode }

// Summary inspects the candidate in place, without the copy Bytes makes: its
// tree digest, file count and named source commit, all untrusted.
func (c Candidate) Summary() (workspacebundle.Summary, error) { return workspacebundle.Inspect(c.raw) }

// exportFrames bounds the messages (WebSocket) or reads (SPDY) of one export
// that carry no bytes. Messages with data are bounded by MaxWireBytes itself, so no
// minimum chunk size is assumed for the API server's relay.
const exportFrames = 8192

// WorkerExit observes only the originally bound worker instance. It invokes no
// helper and does not make a candidate trustworthy or grant execution authority.
func (s *Session) WorkerExit(ctx context.Context) (code int32, exited bool, err error) {
	if s == nil {
		return 0, false, ErrTransport
	}
	observed, err := s.inspect(ctx, true)
	if err != nil {
		return 0, false, err
	}
	if observed.workerExitCode == nil {
		return 0, false, nil
	}
	return *observed.workerExitCode, true, nil
}

// WorkerFailure is an observation of the original non-restarted container only.
// It never invokes a helper, exports workspace data or authorizes another run.
// scc is the launcher's record of SCC's original termination from the same
// terminated instance's termination message, when it parses
// (executor.ParseSCCTermination); it is untrusted and for operator
// diagnostics only, and its absence never fails the observation.
func (s *Session) WorkerFailure(ctx context.Context) (podUID, containerID string, code int32, scc executor.SCCTermination, err error) {
	if s == nil {
		return "", "", 0, scc, ErrTransport
	}
	o, err := s.inspect(ctx, true)
	if err != nil || o.workerExitCode == nil || *o.workerExitCode < 1 || *o.workerExitCode > 255 || o.workerTerminalID != o.instances["worker"].ID {
		return "", "", 0, scc, ErrTransport
	}
	scc, _ = executor.ParseSCCTermination(o.workerMessage)
	return s.identity.PodUID, o.instances["worker"].ID, *o.workerExitCode, scc, nil
}

// ImportSource accepts only the exact source/tree bound by the assignment.
// It does not renew execution authority or authorize a later start. An uncertain
// import must be reconciled by a durable controller, never automatically retried.
// A failure names its bounded step (ImportStep).
func (s *Session) ImportSource(ctx context.Context, source []byte) error {
	if s == nil || len(source) == 0 || len(source) > workspacebundle.MaxWireBytes {
		return sourceFailure("input", ErrTransport)
	}
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	// The private copy is the exact bytes inspected and sent. Inspect
	// validates them as Decode does and binds the tree without a decoded copy.
	source = append([]byte(nil), source...)
	digest := workspacebundle.Digest(source)
	summary, err := workspacebundle.Inspect(source)
	if err != nil || summary.SourceSHA != s.sourceSHA || summary.TreeDigest != s.treeSHA {
		return sourceFailure("input", ErrTransport)
	}
	if _, err = s.observe(withReadReserve(ctx, 30*time.Second+readAttemptBound), false); err != nil {
		return sourceFailure("before", err)
	}
	raw, code, err := s.exchangeFixed(ctx, helperOperation{
		command:    []string{"/workspace-transfer", "import", "--pod-uid", s.identity.PodUID, "--source-sha", s.sourceSHA, "--digest", digest},
		inputLimit: workspacebundle.MaxWireBytes, outputLimit: 2048, frames: 1024, timeout: 30 * time.Second, stdin: true,
	}, source)
	if err != nil {
		return sourceFailure(helperStep(err), err)
	}
	if code != 0 {
		return sourceFailure(helperExitStep(code), ErrTransport)
	}
	var receipt struct {
		Imported     *bool   `json:"imported"`
		Files        *int    `json:"files"`
		SourceSHA    *string `json:"sourceSHA"`
		BundleSHA256 *string `json:"bundleSHA256"`
	}
	if authority.DecodeStrict(raw, &receipt) != nil || receipt.Imported == nil || !*receipt.Imported || receipt.Files == nil || *receipt.Files != summary.Files || receipt.SourceSHA == nil || *receipt.SourceSHA != s.sourceSHA || receipt.BundleSHA256 == nil || *receipt.BundleSHA256 != digest {
		return sourceFailure("receipt", ErrTransport)
	}
	if _, err = s.observe(ctx, false); err != nil {
		return sourceFailure("after", err)
	}
	return nil
}

// importError names the bounded source import step that failed (see
// importSteps), for example helper-upgrade when the cluster refused the exec
// upgrade on both protocols (#1168), where the stop named only "source". It
// unwraps to the original transport or permission error, so every caller
// stops the same way.
type importError struct {
	step  string
	cause error
}

func (e importError) Error() string { return "source import failed at " + e.step }
func (e importError) Unwrap() error { return e.cause }

func sourceFailure(step string, err error) error { return importError{step: step, cause: err} }

var importSteps = regexp.MustCompile(`^(input|before|helper-upgrade|helper-transport|helper-exit(-([1-9][0-9]?|1[0-9][0-9]|2[0-4][0-9]|25[0-5]))?|receipt|after)$`)

// ImportStep returns the named source import step, or "" for any other error.
func ImportStep(err error) string {
	var failed importError
	if errors.As(err, &failed) {
		return failed.step
	}
	return ""
}

// KnownImportStep reports whether step is one of the bounded import steps.
func KnownImportStep(step string) bool { return importSteps.MatchString(step) }

// ImportFailureForTest builds a named import failure for other packages'
// tests; production code never calls it.
func ImportFailureForTest(step string) error { return sourceFailure(step, ErrTransport) }

// Start publishes the exclusive fixed marker. The launcher independently checks
// source identity before executing SCC. Current signed authority and durable
// ownership remain caller duties, including on failure or lost acknowledgement.
func (s *Session) Start(ctx context.Context) error {
	if s == nil {
		return ErrTransport
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if _, err := s.observe(withReadReserve(ctx, readAttemptBound+time.Second), false); err != nil {
		return err
	}
	raw, code, err := s.exchangeFixed(ctx, helperOperation{
		command:     []string{"/executor-control", "start", s.identity.PodUID, s.assignmentDigest, s.treeSHA},
		outputLimit: 0, frames: 1024, timeout: 5 * time.Second,
	}, nil)
	if err != nil {
		return err
	}
	if code != 0 || len(raw) != 0 {
		return ErrTransport
	}
	_, err = s.observe(ctx, true)
	return err
}

// StopWorker asks the launcher to stop the running generation (#1054): the
// fixed helper publishes the stop marker bound to this Pod and assignment
// (executor.Stop), and the launcher kills SCC's process group and exits with
// executor.ModelFailureExitCode. The controller calls it only after the model
// call SCC is waiting for failed, when no response will ever answer it. It
// observes the originally bound instances first and is never repeated; the
// caller still has to observe the worker's exit, and a worker that has already
// exited only makes the helper's marker unused.
func (s *Session) StopWorker(ctx context.Context) error {
	if s == nil {
		return ErrTransport
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if _, err := s.observe(withReadReserve(ctx, readAttemptBound+time.Second), true); err != nil {
		return err
	}
	raw, code, err := s.exchangeFixed(ctx, helperOperation{
		command:     []string{"/executor-control", "stop", s.identity.PodUID, s.assignmentDigest},
		outputLimit: 0, frames: 1024, timeout: 5 * time.Second,
	}, nil)
	if err != nil {
		return err
	}
	if code != 0 || len(raw) != 0 {
		return ErrTransport
	}
	return nil
}

// ExportCandidate requires the same terminated worker before and after the
// bounded export. It accepts nonzero exits for diagnostic inspection; callers
// must independently evaluate exit status, content, tests and policy.
func (s *Session) ExportCandidate(ctx context.Context) (Candidate, error) {
	if s == nil {
		return Candidate{}, ErrTransport
	}
	ctx, cancel := context.WithTimeout(ctx, ExportBound)
	defer cancel()
	before, err := s.inspect(withReadReserve(ctx, 30*time.Second+readAttemptBound), true)
	if err != nil {
		return Candidate{}, exportFailure("before", err)
	}
	if before.workerExitCode == nil {
		return Candidate{}, exportFailure("before-running", ErrTransport)
	}
	raw, code, err := s.exchangeFixed(ctx, helperOperation{
		command:     []string{"/workspace-transfer", "export", "--pod-uid", s.identity.PodUID, "--source-sha", s.sourceSHA},
		outputLimit: workspacebundle.MaxWireBytes, frames: exportFrames, timeout: 30 * time.Second,
	}, nil)
	if err != nil {
		return Candidate{}, exportFailure(helperStep(err), err)
	}
	if code != 0 {
		return Candidate{}, exportFailure(helperExitStep(code), ErrTransport)
	}
	summary, err := workspacebundle.Inspect(raw)
	if err != nil || summary.SourceSHA != s.sourceSHA {
		return Candidate{}, exportFailure("decode", ErrTransport)
	}
	after, err := s.inspect(ctx, true)
	if err != nil {
		return Candidate{}, exportFailure("after", err)
	}
	if after.workerExitCode == nil || *after.workerExitCode != *before.workerExitCode {
		return Candidate{}, exportFailure("after-identity", ErrTransport)
	}
	return Candidate{raw: raw, exitCode: *after.workerExitCode}, nil
}

// exportError names the bounded export step that failed (see exportSteps).
// Evaluation battery 30 lost a step-budget candidate at "export" two seconds
// into the export, and the stop named no step. It unwraps to the original
// transport or permission error, so every caller stops the same way.
type exportError struct {
	step  string
	cause error
}

func (e exportError) Error() string { return "candidate export failed at " + e.step }
func (e exportError) Unwrap() error { return e.cause }

func exportFailure(step string, err error) error { return exportError{step: step, cause: err} }

// helperExitStep names a nonzero export helper exit by its bounded code.
func helperExitStep(code int) string {
	if code > 0 && code <= 255 {
		return "helper-exit-" + strconv.Itoa(code)
	}
	return "helper-exit"
}

var exportSteps = regexp.MustCompile(`^(before|before-running|helper-upgrade|helper-transport|helper-exit(-([1-9][0-9]?|1[0-9][0-9]|2[0-4][0-9]|25[0-5]))?|decode|after|after-identity)$`)

// ExportFailureForTest builds a named export failure for other packages'
// tests; production code never calls it.
func ExportFailureForTest(step string) error { return exportFailure(step, ErrTransport) }

// ExportStep returns the named export step, or "" for any other error.
func ExportStep(err error) string {
	var failed exportError
	if errors.As(err, &failed) {
		return failed.step
	}
	return ""
}

// KnownExportStep reports whether step is one of the bounded export steps.
func KnownExportStep(step string) bool { return exportSteps.MatchString(step) }
