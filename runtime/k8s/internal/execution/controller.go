package execution

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelbroker"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/nochange"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/steptrace"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// ControllerError deliberately excludes provider bodies, credentials and source.
type ControllerError struct{ Stage string }

var errWorkerNonzero = errors.New("original worker exited nonzero")

type nonzeroWorkerExit struct{ code int32 }

func (e nonzeroWorkerExit) Error() string { return "original worker exited nonzero" }
func (e nonzeroWorkerExit) Unwrap() error { return errWorkerNonzero }

type workerFailure struct {
	code     int32
	recorded bool
	// trace is the step trace attribute (steptrace.Counts.Attribute) of a
	// step-budget or livelock run that left no change, for the log line only.
	trace string
	// stage names a worker exit with a known meaning; empty is the generic
	// worker-exit stage.
	stage string
	// exploration marks an unchanged exploration-budget stop
	// (ExplorationBudgetStop, issue #1845); rereads is its repeated
	// identical read count, -1 when it could not be read. For the log line only: the stage stays
	// worker-exit and nothing decides on either.
	exploration bool
	rereads     int
	// scc is the launcher's untrusted record of SCC's original termination
	// (zero when absent), for the operator log only.
	scc executor.SCCTermination
	// noChange is the operator-only diagnostic of an initial generation
	// that ended without proposing a change (nil for every other stop),
	// for the log line; it is also kept with the durable observation.
	noChange *nochange.Diagnostic
}

// RepairNoChangeStage is repair.NoChangeStage, the stop of a verification
// repair that exited without changing the refused candidate.
const RepairNoChangeStage = repair.NoChangeStage

// GenerationNoChangeStage is candidate.GenerationNoChangeStage, the stop of an
// initial generation that exited without proposing a change.
const GenerationNoChangeStage = candidate.GenerationNoChangeStage

// GenerationSyntaxStage is candidate.GenerationSyntaxStage, the stop of a
// generation whose candidate still held an unparseable changed file
// (candidate.SyntaxInvalidExitCode, issue #1831).
const GenerationSyntaxStage = candidate.GenerationSyntaxStage

// EngineBudgetSecondsStage and EngineBudgetStepsStage are the stops of a
// generation that ended on a launcher budget and whose candidate the syntax
// gate then refused (candidate.TimeBudgetSyntaxExitCode and
// StepBudgetSyntaxExitCode, issue #1865).
const (
	EngineBudgetSecondsStage = candidate.EngineBudgetSecondsStage
	EngineBudgetStepsStage   = candidate.EngineBudgetStepsStage
)

func (e workerFailure) Error() string {
	if e.stage != "" {
		return "execution controller stopped: " + e.stage
	}
	return "execution controller stopped: worker-exit"
}
func (e workerFailure) Unwrap() error {
	if e.stage != "" {
		return ControllerError{e.stage}
	}
	return ControllerError{"worker-exit"}
}

// workerExitStage names a nonzero worker exit of the given assignment: a
// verification repair that exited with SCC's no-change code is
// RepairNoChangeStage, an initial generation (attempt 1, no repair or
// external review reference) that did is GenerationNoChangeStage, and any
// other exit the generic worker-exit stage (""). Only the signed
// assignment's attempt and repair references are read.
func workerExitStage(assignment []byte, code int32) string {
	if stage := candidate.SyntaxRefusedStage(code); stage != "" {
		// The launcher's syntax gate refused the candidate (issue #1831),
		// for any generation: initial, repair or external review repair.
		// A generation a launcher budget ended is named by that budget
		// (issue #1865), the syntax location kept as its detail.
		return stage
	}
	if code != candidate.NoChangeExitCode {
		return ""
	}
	var a struct {
		Attempt        int                `json:"attempt"`
		Repair         *repair.Assignment `json:"repair"`
		ExternalReview json.RawMessage    `json:"externalReview"`
	}
	if json.Unmarshal(assignment, &a) != nil {
		return ""
	}
	switch {
	case a.Repair != nil && a.Repair.Reference.Verification():
		return RepairNoChangeStage
	case a.Attempt == 1 && a.Repair == nil && (len(a.ExternalReview) == 0 || string(a.ExternalReview) == "null"):
		return GenerationNoChangeStage
	}
	return ""
}

// WorkerFailureDiagnostic exposes only a finite exit code and persistence flag.
// Unknown failures remain code zero, never a claim of successful execution.
func WorkerFailureDiagnostic(err error) (int32, bool) {
	var failed workerFailure
	if errors.As(err, &failed) && failed.code >= 1 && failed.code <= 255 {
		return failed.code, failed.recorded
	}
	return 0, false
}

// SCCTerminationDiagnostic returns the launcher's record of SCC's original
// termination for a worker-exit stop (issue #1030): its bounded label, whether
// the run had ended, and the sanitized stderr tail. ok is false when the stop
// carries none (not a worker exit, a launcher failure before SCC ran, a
// worker image without the record, or a message that did not parse). The
// record is untrusted operator output: it never changes a stop, its stage, a
// metric or a durable row, and no model or reviewer ever receives it.
func SCCTerminationDiagnostic(err error) (scc executor.SCCTermination, ok bool) {
	var failed workerFailure
	if errors.As(err, &failed) && failed.scc.Label != "" {
		return failed.scc, true
	}
	return executor.SCCTermination{}, false
}

// GenerationTraceDiagnostic returns the bounded step trace summary of a
// step-budget or livelock run that stopped without a change, or of a
// generation whose capture was refused (the attribute form, only enumerated
// counts), or "" when the stop carries none.
func GenerationTraceDiagnostic(err error) string {
	var failed workerFailure
	if errors.As(err, &failed) {
		return failed.trace
	}
	var refused captureFailure
	if errors.As(err, &refused) {
		return refused.trace
	}
	return ""
}

// NoChangeDiagnostic returns the operator-only no-change diagnostic of a
// generation-no-change stop (issue #1331): its cause (nochange.Causes) and
// its counts in attribute form (nochange.Counts.Attribute). ok is false for
// every other stop. Only enumerated values and integers: no model text.
func NoChangeDiagnostic(err error) (cause, counts string, ok bool) {
	var failed workerFailure
	if !errors.As(err, &failed) || failed.noChange == nil {
		return "", "", false
	}
	counts = failed.noChange.Counts.Attribute()
	if counts == "" || !nochange.KnownCause(failed.noChange.Cause) {
		return "", "", false
	}
	return failed.noChange.Cause, counts, true
}

// GenerationSyntaxDiagnostic returns the location of the first unparseable
// changed file of a generation-syntax stop (issue #1831), or of an
// engine-budget-seconds or engine-budget-steps stop (issue #1865): a clean repository
// path and its line (0 when the parser named none), from the launcher's
// untrusted termination record. ok is false for every other stop and for a
// stop whose record carried none.
func GenerationSyntaxDiagnostic(err error) (path string, line int, ok bool) {
	var failed workerFailure
	if !errors.As(err, &failed) || !candidate.SyntaxRefusedExitCode(failed.code) || failed.stage != candidate.SyntaxRefusedStage(failed.code) || failed.scc.SyntaxPath == "" ||
		!executor.ValidSyntaxLocation(failed.scc.SyntaxPath, failed.scc.SyntaxLine) {
		return "", 0, false
	}
	return failed.scc.SyntaxPath, failed.scc.SyntaxLine, true
}

// GenerationSyntaxStopForTest is a generation-syntax stop whose termination
// record names path and line, for other packages' tests (the worker's log
// line); it grants and decides nothing.
func GenerationSyntaxStopForTest(path string, line int) error {
	return workerFailure{code: candidate.SyntaxInvalidExitCode, recorded: true, stage: GenerationSyntaxStage,
		scc: executor.SCCTermination{Label: "exit:0", SyntaxPath: path, SyntaxLine: line}}
}

// EngineBudgetSyntaxStopForTest is the stop of a syntax-refused exit code
// (candidate.SyntaxRefusedExitCode) whose termination record names path and
// line, for other packages' tests (the worker's log line); it grants and
// decides nothing.
func EngineBudgetSyntaxStopForTest(code int32, path string, line int) error {
	return workerFailure{code: code, recorded: true, stage: candidate.SyntaxRefusedStage(code),
		scc: executor.SCCTermination{Label: "exit:22", SyntaxPath: path, SyntaxLine: line}}
}

// NoChangeStopForTest is a generation-no-change stop carrying diagnostic,
// for other packages' tests (the worker's log line); it grants and decides
// nothing.
func NoChangeStopForTest(diagnostic nochange.Diagnostic) error {
	return workerFailure{code: candidate.NoChangeExitCode, recorded: true, stage: GenerationNoChangeStage, noChange: &diagnostic}
}

func (e ControllerError) Error() string { return "execution controller stopped: " + e.Stage }

// modelRequestStop is a model call stop (a model-* ControllerError) that
// names the request it stopped, for the log line only: its mailbox sequence,
// how long the controller held it (from its read to the stop) and how much of
// its mailbox window was left at the stop. Every decision sees the same
// ControllerError; these are finite numbers, never request content.
type modelRequestStop struct {
	stop             ControllerError
	sequence         uint64
	held, windowLeft time.Duration
}

func newModelRequestStop(request modelmailbox.Envelope, observed, stopped time.Time) *modelRequestStop {
	return &modelRequestStop{sequence: request.Sequence, held: stopped.Sub(observed), windowLeft: time.UnixMilli(request.ExpiresAt).Sub(stopped)}
}

func (e modelRequestStop) Error() string { return e.stop.Error() }
func (e modelRequestStop) Unwrap() error { return e.stop }

// ModelRequestStopForTest is a stopped model call at stage for other
// packages' tests (the worker's log line); it grants and decides nothing.
func ModelRequestStopForTest(stage string, sequence uint64, held, windowLeft time.Duration) error {
	return modelRequestStop{stop: ControllerError{stage}, sequence: sequence, held: held, windowLeft: windowLeft}
}

// ExplorationStopForTest is an unchanged step-budget or livelock stop named
// exploration-budget (issue #1845) with its trace attribute and repeated read
// count (-1 unknown), for other packages' tests (the worker's log line); it
// grants and decides nothing.
func ExplorationStopForTest(code int32, trace string, rereads int) error {
	return workerFailure{code: code, recorded: true, trace: trace, exploration: true, rereads: rereads}
}

// WorkerExitStopForTest is a generic worker-exit stop with the launcher's SCC
// termination record, for other packages' tests (the worker's log line); it
// grants and decides nothing.
func WorkerExitStopForTest(code int32, recorded bool, scc executor.SCCTermination) error {
	return workerFailure{code: code, recorded: recorded, scc: scc}
}

// ModelRequestDiagnostic returns the stopped model request's sequence, the
// whole seconds the controller held it and the whole seconds left of its
// mailbox window (negative once the window had passed), when err stopped a
// model call; ok is false for every other stop.
func ModelRequestDiagnostic(err error) (sequence uint64, heldSeconds, windowLeftSeconds int64, ok bool) {
	var stopped modelRequestStop
	if !errors.As(err, &stopped) || stopped.sequence < 1 || stopped.sequence > modelmailbox.MaxRequests {
		return 0, 0, 0, false
	}
	return stopped.sequence, int64(stopped.held / time.Second), int64(stopped.windowLeft / time.Second), true
}

// cleanupFailure preserves the original stop cause. Cleanup failure must not
// erase the stage that made a model call uncertain.
// step names the failed cleanup step for the diagnostic when there is no
// earlier cause, for example after a candidate was captured.
type cleanupFailure struct {
	cause error
	step  string
}

func (e cleanupFailure) Error() string { return "execution cleanup incomplete" }
func (e cleanupFailure) Unwrap() error {
	if e.cause != nil {
		return e.cause
	}
	if e.step != "" {
		return ControllerError{e.step}
	}
	return ControllerError{"cleanup"}
}

// removalStage refines a cleanup step with the bounded removal step that
// failed, for example cleanup-pod-observe-timeout.
func removalStage(step string, err error) string {
	if detail := podtransport.RemovalStep(err); podtransport.KnownRemovalStep(detail) {
		return step + "-" + detail
	}
	return step
}

func CleanupPending(err error) bool { var failed cleanupFailure; return errors.As(err, &failed) }

// DiagnosticStage returns only fixed operational categories. Never log an
// arbitrary underlying error, source text, model output or credential.
func DiagnosticStage(err error) string {
	var stopped ControllerError
	if !errors.As(err, &stopped) {
		return "authority-or-storage"
	}
	if stopped.Stage == "sandbox-runtime-class" {
		if reason := podtransport.RuntimeClassStopReason(err); reason != "" {
			return stopped.Stage + "-" + reason
		}
	}
	switch stopped.Stage {
	case "source-preflight-authority", "source-preflight-snapshot-stale", "sandbox-runtime-class", "source-rate-limited", "source-unavailable", "configuration", "ownership", "resources", "config", "pod", "readiness", "source", "model", "start", "tools", "execution", "execution-authority", "execution-authority-snapshot-stale", "execution-observe", "execution-read", "execution-sequence", "execution-exit-race", "execution-tool-read", "execution-tool-sequence", "execution-tool-publish", "worker-exit", RepairNoChangeStage, GenerationNoChangeStage, GenerationSyntaxStage, EngineBudgetSecondsStage, EngineBudgetStepsStage, "export", "capture", "cleanup", "cleanup-pod", "cleanup-config", "cleanup-confirm":
		return stopped.Stage
	}
	if strings.HasPrefix(stopped.Stage, "model-") {
		return "model-" + modelbroker.SafeFailureStage(strings.TrimPrefix(stopped.Stage, "model-"))
	}
	for _, step := range []string{"cleanup-pod-", "cleanup-config-"} {
		if detail, ok := strings.CutPrefix(stopped.Stage, step); ok && podtransport.KnownRemovalStep(detail) {
			return stopped.Stage
		}
	}
	if detail, ok := strings.CutPrefix(stopped.Stage, "readiness-"); ok && podtransport.KnownReadinessStep(detail) {
		return stopped.Stage
	}
	if detail, ok := strings.CutPrefix(stopped.Stage, "execution-read-"); ok && podtransport.KnownReadStep(detail) {
		return stopped.Stage
	}
	if detail, ok := strings.CutPrefix(stopped.Stage, "execution-tool-read-"); ok && podtransport.KnownReadStep(detail) {
		return stopped.Stage
	}
	if detail, ok := strings.CutPrefix(stopped.Stage, "export-"); ok && podtransport.KnownExportStep(detail) {
		return stopped.Stage
	}
	if detail, ok := strings.CutPrefix(stopped.Stage, "source-"); ok && podtransport.KnownImportStep(detail) {
		return stopped.Stage
	}
	// A refused capture names its reason; an unchanged repair tree is
	// repair-no-change above, never capture-repair-unchanged-tree.
	if detail, ok := strings.CutPrefix(stopped.Stage, "capture-"); ok && candidate.KnownCaptureRefusal(detail) && detail != candidate.RefusalRepairUnchangedTree {
		return stopped.Stage
	}
	return "unknown"
}

// RunController composes a freshly prepared, signed claim into one isolated
// candidate. Only trusted bootstrap code may supply dependencies. It does not
// accept work from HTTP, create claims, retry/adopt executions, validate code or
// authorize publication. A captured candidate remains unvalidated durable data.
// admission is what the preflight observed the sandbox RuntimeClass adds to
// each pod; the zero value is a class without overhead or scheduling.
func RunController(ctx context.Context, db *store.DB, load LifecycleLoader, prepared Prepared, client *podtransport.Client, admission podtransport.RuntimeClassAdmission, provider *modelbroker.Provider, model ModelPolicyLoader) (record store.CandidateRecord, err error) {
	if db == nil || load == nil || client == nil || provider == nil || model == nil {
		return record, ControllerError{"configuration"}
	}
	stage := "ownership"
	var resources *podtransport.Resources
	var l *Lifecycle
	var configUID, podUID string
	// Cleanup needs its own bounded context even after authority expires. Delete
	// only acknowledged UIDs; an uncertain create is never adopted by name.
	defer func() {
		if recover() != nil {
			err = ControllerError{stage}
		}
		if resources != nil {
			cleanup, stop := context.WithTimeout(context.Background(), 25*time.Second)
			defer stop()
			step := ""
			if podUID != "" {
				if e := resources.DeletePod(cleanup, podUID); e != nil {
					step = removalStage("cleanup-pod", e)
				}
			}
			if configUID != "" {
				if e := resources.DeleteConfig(cleanup, configUID); e != nil && step == "" {
					step = removalStage("cleanup-config", e)
				}
			}
			if step == "" && l != nil && configUID != "" && podUID != "" && db.ConfirmExecutionCleanup(cleanup, l.durable, configUID, podUID) != nil {
				step = "cleanup-confirm"
			}
			if step != "" {
				err = cleanupFailure{cause: err, step: step}
			}
		}
		if err != nil {
			record = store.CandidateRecord{}
			if l != nil {
				stopLifecycleClaim(db, l.durable.Claim)
			} else {
				stopLifecycleClaim(db, prepared.Claim())
			}
		}
	}()
	// The claim reserves the readiness budget from its own start, so the
	// readiness wait below counts the time the reservation and the config
	// and pod effects take. This instant precedes the reservation.
	claimed := controllerNow()
	l, err = OpenLifecycle(ctx, db, load, prepared)
	if err != nil {
		return record, ControllerError{stage}
	}
	if formatInstalled() {
		l.formatter = podFormatter{client: client, admission: admission, placement: l.placement}
	}
	ctx, cancel := context.WithDeadline(ctx, l.durable.Claim.Until)
	defer cancel()
	stage = "resources"
	resources, err = podtransport.PlanResources(client, podtransport.Binding{Namespace: l.placement.Namespace, WorkerImage: l.placement.WorkerImage, MailboxImage: l.placement.MailboxImage, RuntimeClass: l.placement.SandboxRuntimeClass(), Admission: admission, Assignment: prepared.Assignment(), Profile: prepared.Profile(), ADev: prepared.ADev()})
	if err != nil {
		return record, ControllerError{stage}
	}
	stage = "config"
	if err = l.RunEffect(ctx, stage, func(ctx context.Context, _ EffectInput) (store.LifecycleResult, error) {
		var e error
		configUID, e = resources.CreateConfig(ctx)
		return store.LifecycleResult{UID: configUID}, e
	}); err != nil {
		return record, ControllerError{stage}
	}
	stage = "pod"
	if err = l.RunEffect(ctx, stage, func(ctx context.Context, in EffectInput) (store.LifecycleResult, error) {
		var e error
		podUID, e = resources.CreatePodObserved(ctx, in.ConfigUID)
		return store.LifecycleResult{UID: podUID}, e
	}); err != nil {
		return record, ControllerError{stage}
	}
	stage = "readiness"
	readyCtx, stopReady := context.WithDeadline(ctx, readinessDeadline(claimed, resources.ReadinessBudget()))
	session, err := resources.WaitRunning(readyCtx, podUID)
	stopReady()
	if err != nil {
		// A refused toolchain copy is named, for example
		// readiness-toolchain-dynamic for a dynamically linked toolchain.
		if step := podtransport.ReadinessStep(err); podtransport.KnownReadinessStep(step) {
			stage = "readiness-" + step
		}
		return record, ControllerError{stage}
	}
	stage = "source"
	// RunEffect returns ErrAuthority for any operation error, so the import's
	// own named step is kept from inside the operation, for example
	// source-helper-upgrade when the exec upgrade was refused (#1168).
	var importErr error
	if err = l.RunEffect(ctx, stage, func(ctx context.Context, in EffectInput) (store.LifecycleResult, error) {
		importErr = session.ImportSource(ctx, in.Source)
		return store.LifecycleResult{UID: in.PodUID, Digest: workspacebundle.Digest(in.Source), Bytes: len(in.Source)}, importErr
	}); err != nil {
		if step := podtransport.ImportStep(importErr); podtransport.KnownImportStep(step) {
			stage = "source-" + step
		}
		return record, ControllerError{stage}
	}
	stage = "model"
	scope, err := l.ActivateModel(ctx, model)
	if err != nil {
		return record, ControllerError{stage}
	}
	stage = "tools"
	tools, err := generatorTools(ctx, prepared, load, session, func() (tektontasks.Cluster, error) { return client.TektonCluster() },
		newToolJournal(db, scope.AllocationID), func(ctx context.Context) error { _, e := l.Authorize(ctx, scope); return e })
	if err != nil {
		return record, ControllerError{stage}
	}
	stage = "start"
	if err = l.RunEffect(ctx, stage, func(ctx context.Context, in EffectInput) (store.LifecycleResult, error) {
		return store.LifecycleResult{UID: in.PodUID}, session.Start(ctx)
	}); err != nil {
		return record, ControllerError{stage}
	}
	// Every attempt whose worker started and that stops without an engine
	// self-report row gets one from the launcher's own knowledge (issue
	// #1702): stopped before its exit, or its observed exit. It runs before
	// the claim is released and the pod deleted, is bounded by the claim,
	// and changes nothing the run returns.
	defer func() {
		if err != nil {
			recordEngineFallback(ctx, db, l, sessionEnd{session}, claimDeadline(ctx, l))
		}
	}()
	stage = "execution"
	dispatcher := modelbroker.Dispatcher{DB: db, Provider: provider, Mailbox: session, Authority: l}
	var stoppedRequest *modelRequestStop
	modelFailed := false
	if err = driveGeneration(ctx, session, func(ctx context.Context) error { _, e := l.Authorize(ctx, scope); return e }, func(ctx context.Context, request modelmailbox.Envelope) error {
		observed := controllerNow()
		result, e := dispatcher.Deliver(ctx, scope.AllocationID, prepared.Profile(), request)
		if e != nil || !result.HandoffConfirmed {
			stage = "model-" + modelbroker.SafeFailureStage(result.FailureStage)
			stoppedRequest = newModelRequestStop(request, observed, controllerNow())
			modelFailed = errors.Is(e, modelbroker.ErrUncertain) && modelbroker.ModelFailureStage(result.FailureStage)
			return ErrAuthority
		}
		return nil
	}, tools); err != nil && !errors.Is(err, errWorkerNonzero) {
		var stopped driveStop
		if stage == "execution" && errors.As(err, &stopped) {
			stage = stopped.stage
		}
		if stoppedRequest != nil && strings.HasPrefix(stage, "model-") {
			stoppedRequest.stop = ControllerError{stage}
			if modelFailed {
				return finishAfterModelFailure(ctx, db, l, sessionEnd{session}, *stoppedRequest, &stage)
			}
			return record, *stoppedRequest
		}
		return record, ControllerError{stage}
	}
	return finishGeneration(ctx, db, l, sessionEnd{session}, err, &stage)
}

// generationEnd is the part of the original executor session that ends a
// generation: the bounded worker-exit observation and the candidate export.
type generationEnd interface {
	WorkerFailure(context.Context) (podUID, containerID string, code int32, scc executor.SCCTermination, err error)
	Export(context.Context) (raw []byte, code int32, err error)
	// Trace reads the generation's content-free step trace after the
	// export; false when it could not be read.
	Trace(context.Context) (steptrace.Trace, bool)
}

// stoppableEnd is a generationEnd whose running worker can be stopped and
// whose exit can be observed: the original executor session after a failed
// model call (finishAfterModelFailure).
type stoppableEnd interface {
	generationEnd
	StopWorker(context.Context) error
	WorkerExit(context.Context) (code int32, exited bool, err error)
}

type sessionEnd struct{ session *podtransport.Session }

func (e sessionEnd) StopWorker(ctx context.Context) error { return e.session.StopWorker(ctx) }

func (e sessionEnd) WorkerExit(ctx context.Context) (int32, bool, error) {
	return e.session.WorkerExit(ctx)
}

func (e sessionEnd) WorkerFailure(ctx context.Context) (string, string, int32, executor.SCCTermination, error) {
	return e.session.WorkerFailure(ctx)
}

func (e sessionEnd) Trace(ctx context.Context) (steptrace.Trace, bool) {
	trace, err := e.session.ExportTrace(ctx)
	return trace, err == nil
}

// ExplorationTrace reads the exploration form of the generation's step trace
// (steptrace.DecodeExploration): false when it could not be read.
func (e sessionEnd) ExplorationTrace(ctx context.Context) (steptrace.Trace, bool) {
	trace, err := e.session.ExportExplorationTrace(ctx)
	return trace, err == nil
}

// NoChangeTrace reads the no-change form of the generation's step trace
// (steptrace.DecodeNoChange): false when it could not be read.
func (e sessionEnd) NoChangeTrace(ctx context.Context) (steptrace.Trace, bool) {
	trace, err := e.session.ExportNoChangeTrace(ctx)
	return trace, err == nil
}

func (e sessionEnd) Export(ctx context.Context) ([]byte, int32, error) {
	exported, err := e.session.ExportCandidate(ctx)
	return exported.Bytes(), exported.WorkerExitCode(), err
}

// modelFailureExit is the driven end of a generation the launcher stopped on
// the controller's request after a model call failed (finishAfterModelFailure):
// the worker exited with candidate.ModelFailureExitCode, and stop is the model
// call stop that the run returns whenever the workspace is not captured.
type modelFailureExit struct{ stop modelRequestStop }

func (e modelFailureExit) Error() string { return e.stop.Error() }

// modelFailureStopBound bounds the wait for the worker's exit after the stop:
// the launcher polls for the marker every 100 ms, kills SCC's process group
// and exits; the rest is the kubelet reporting the terminated container. A
// variable only for tests.
var modelFailureStopBound = 30 * time.Second

// modelFailurePoll is the pause between worker exit observations after the
// stop; a variable only for tests.
var modelFailurePoll = 500 * time.Millisecond

// finishAfterModelFailure follows a model call that failed at the provider or
// its deadline (modelbroker.ModelFailureStage) instead of stopping at once
// (#1054). The broker abandoned that call before any response existed, so
// nothing is published to the worker for it, and the generation loop has
// returned, so no other request is read or answered and no tool call runs.
// The worker, still waiting for the failed call, is stopped (StopWorker), and
// only an observed exit with the launcher's model-failure code goes on, to
// finishGeneration: the observation is retained, the terminated worker's
// workspace is exported and, when it differs from its base (for a repair, the
// refused candidate), captured for the same independent verification and
// review as any candidate. Every other outcome (the stop refused, no exit
// within modelFailureStopBound or the claim, another exit code, an unchanged
// workspace, no room for the capture) returns stop, the stop the run made
// before #1054.
func finishAfterModelFailure(ctx context.Context, db *store.DB, l *Lifecycle, end stoppableEnd, stop modelRequestStop, stage *string) (store.CandidateRecord, error) {
	if end.StopWorker(ctx) != nil {
		return store.CandidateRecord{}, stop
	}
	waitCtx, cancel := context.WithTimeout(ctx, modelFailureStopBound)
	defer cancel()
	for {
		// A failed observation is repeated within the bound; only the exit
		// of the originally bound worker instance counts.
		if code, exited, err := end.WorkerExit(waitCtx); err == nil && exited {
			l.observeWorkerExit(code)
			if code != candidate.ModelFailureExitCode {
				return store.CandidateRecord{}, stop
			}
			break
		}
		timer := time.NewTimer(modelFailurePoll)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return store.CandidateRecord{}, stop
		case <-timer.C:
		}
	}
	return finishGeneration(ctx, db, l, end, modelFailureExit{stop}, stage)
}

// finishGeneration decides, after the original worker exited, whether its
// workspace is exported and captured. driven is nil for exit zero or the
// nonzero exit driveModel observed. A nonzero exit stops before export, with
// four exceptions (candidate.ExportedExitCode): the launcher's budget codes,
// the step budget and the time budget, SCC's livelock code and the launcher's
// unbuilt-final-edit code (issue #1097). Once such an
// exit's observation is retained (that row is the candidate's durable
// marker), the run goes through the same export and capture as exit zero,
// with every bound, and then the same independent verification and review.
// The original worker has exited before the export starts: the launcher kills
// SCC's process group before it exits, and the export requires the worker's
// terminated state.
//
// A step-budget, livelock or unbuilt-final-edit run that left no change (its
// tree equals the source, or for a repair the refused candidate) stops as the
// worker exit it is, as before. A time-budget run that left no change goes to
// the capture, which refuses it with its named reason (capture-no-change, or
// repair-no-change for a repair whose net tree is unchanged) and its trace
// counts. A time-budget run ends close to the claim's end, so its export is
// cut to keep the capture's own bound (captureBound) before the claim, or the
// command, ends; when no room is left it stops as capture-claim-lapsed
// without exporting.
//
// A worker the controller stopped after a failed model call (driven is a
// modelFailureExit, from finishAfterModelFailure) goes the same way with the
// launcher's model-failure code, which is exported only then: its export is
// cut like a time-budget run's, and a missing observation, no room for the
// capture or an unchanged workspace returns the model call stop instead.
func finishGeneration(ctx context.Context, db *store.DB, l *Lifecycle, end generationEnd, driven error, stage *string) (record store.CandidateRecord, err error) {
	ended := int32(0)
	if driven == nil {
		// The worker exited zero (driveGeneration observed it).
		l.observeWorkerExit(0)
	}
	// modelStop is set only for a worker the controller itself stopped after
	// a failed model call (modelFailureExit): it is what the run returns when
	// the workspace is not captured.
	var modelStop error
	if driven != nil {
		var failure nonzeroWorkerExit
		var modelFailed modelFailureExit
		if errors.As(driven, &modelFailed) {
			failure, modelStop = nonzeroWorkerExit{candidate.ModelFailureExitCode}, modelFailed.stop
		} else if !errors.As(driven, &failure) {
			return record, ControllerError{*stage}
		}
		uid, container, code, scc, observationErr := end.WorkerFailure(ctx)
		observed := observationErr == nil && code == failure.code
		if observed {
			l.observeWorkerExit(code)
		}
		exitStage := workerExitStage(l.prepared.assignment, failure.code)
		// An initial generation that proposed no change gets the
		// operator-only no-change diagnostic (issue #1331), kept with the
		// observation. It is read before the observation is recorded, and
		// it changes neither the stop nor whether the observation is kept.
		var noChange *nochange.Diagnostic
		if observed && modelStop == nil && exitStage == GenerationNoChangeStage {
			if d, ok := noChangeDiagnostic(ctx, db, l, end); ok {
				noChange = &d
			}
		}
		// A worker the controller stopped after a failed model call keeps
		// that call's stop with the observation (issue #1634), so the stop
		// comment and the flow console can name the model provider.
		// A syntax-refused exit (issue #1831; a budget's own code since
		// issue #1865) keeps the location of its first unparseable file,
		// from the launcher's termination record, with the observation:
		// diagnostic only, like the no-change cause.
		var syntax *store.SyntaxLocation
		if observed && candidate.SyntaxRefusedExitCode(code) && scc.SyntaxPath != "" {
			syntax = &store.SyntaxLocation{Path: scc.SyntaxPath, Line: scc.SyntaxLine}
		}
		recorded := observed && recordFailure(ctx, db, l, uid, container, code, noChange, modelStopOf(modelStop), syntax)
		// The engine self-report (issue #1670) of a worker whose exit was
		// observed and that is not exported: an exported one is recorded
		// with its export below. Evaluation data only, before the stop.
		if observed && !(recorded && (candidate.ExportedExitCode(failure.code) || modelStop != nil)) {
			recordEngineTelemetry(ctx, db, l, end, failure.code, claimDeadline(ctx, l).Add(-captureBound))
		}
		if modelStop != nil && !recorded {
			return record, modelStop
		}
		// The model-failure code is exported only for the controller's own
		// stop; a worker that exits with it otherwise stops as that exit.
		if !(candidate.ExportedExitCode(failure.code) || modelStop != nil) || !recorded {
			if observationErr != nil || code != failure.code {
				scc = executor.SCCTermination{}
			}
			return record, workerFailure{code: failure.code, recorded: recorded, stage: exitStage, scc: scc, noChange: noChange}
		}
		ended = failure.code
	}
	// The capture's deadline: the claim, or ctx (the command's lifetime) when
	// it ends first.
	deadline := l.durable.Claim.Until
	if effective, ok := ctx.Deadline(); ok && effective.Before(deadline) {
		deadline = effective
	}
	reserve := deadline.Add(-captureBound)
	// A stopped generation can end anywhere in the claim: like a time-budget
	// run its export keeps the capture's bound, and without room for it the
	// run stops as before, without exporting.
	if modelStop != nil && time.Until(reserve) < time.Second {
		return record, modelStop
	}
	// An unbuilt-final-edit exit can also end near the claim's end: a
	// build-check continuation cut by the run's own time is salvaged after
	// its snapshot is restored (issue #1097), so it is bounded the same way.
	cut := ended == candidate.TimeBudgetExitCode || ended == candidate.UnbuiltFinalEditExitCode
	if cut && time.Until(reserve) < time.Second {
		failure := captureFailure{reason: candidate.RefusalClaimLapsed}
		l.stopped = true
		stopRefusedCapture(db, l.durable.Claim, failure.reason)
		*stage = failure.stage()
		return record, failure
	}
	*stage = "export"
	var exported []byte
	// RunEffect returns ErrAuthority for any operation error, so the export's
	// own named step is kept from inside the operation.
	var exportErr error
	if err = l.RunEffect(ctx, *stage, func(ctx context.Context, in EffectInput) (store.LifecycleResult, error) {
		exportCtx := ctx
		if cut || modelStop != nil {
			var cancel context.CancelFunc
			exportCtx, cancel = context.WithDeadline(ctx, reserve)
			defer cancel()
		}
		raw, code, e := end.Export(exportCtx)
		exported, exportErr = raw, e
		return store.LifecycleResult{UID: in.PodUID, Digest: workspacebundle.Digest(raw), Bytes: len(raw), ExitCode: &code}, e
	}); err != nil {
		if step := podtransport.ExportStep(exportErr); podtransport.KnownExportStep(step) {
			*stage = "export-" + step
		}
		return record, ControllerError{*stage}
	}
	// The step trace is best effort: a trace that cannot be read leaves the
	// candidate without one and changes nothing else. It is read only while
	// the claim and ctx (the command's lifetime, which can end first) keep
	// the capture's own bound after it, so it never costs the capture margin.
	var trace *steptrace.Trace
	if time.Until(reserve) > time.Second {
		traceCtx, cancel := context.WithDeadline(ctx, reserve)
		if t, ok := end.Trace(traceCtx); ok {
			trace = &t
		}
		cancel()
	}
	// The engine self-report (issue #1670), best effort like the trace and
	// within the same reserve: it never costs the capture margin.
	recordEngineTelemetry(ctx, db, l, end, ended, reserve)
	// A stopped generation that left no change stops as the failed model
	// call it is, as before.
	if modelStop != nil && l.Unchanged(exported) {
		return record, modelStop
	}
	if (ended == candidate.StepBudgetExitCode || ended == candidate.LivelockExitCode || ended == candidate.UnbuiltFinalEditExitCode) && l.Unchanged(exported) {
		failure := workerFailure{code: ended, recorded: true}
		if trace != nil {
			counts := steptrace.Record{Trace: *trace, TestFiles: 0}.Counts()
			failure.trace = counts.Attribute()
			switch {
			case ended == candidate.StepBudgetExitCode && counts.Exploration():
				// The step budget ran out while the run only explored.
				failure.exploration = true
				failure.rereads, _ = explorationDetail(ctx, end, reserve)
			case ended == candidate.LivelockExitCode:
				// SCC's exit 23 is a tool livelock or its exploration guard:
				// only the guard's own stop event names it.
				if rereads, stopped := explorationDetail(ctx, end, reserve); stopped {
					failure.exploration, failure.rereads = true, rereads
				}
			}
		}
		return record, failure
	}
	// The format step (format.go) runs within the claim before capture's own
	// bound, and only on an export capture would keep; it never stops the run.
	*stage = "format"
	l.format = l.formatCandidate(ctx, exported, reserve)
	*stage = "capture"
	record, err = l.CaptureCandidateTraced(ctx, exported, trace)
	if err != nil {
		// A refused capture names its reason (also for a time-budget run
		// that left no change) and, like a step-budget run that left no
		// change, carries the trace counts for the log line.
		// Its test files are not counted: the delta may not exist.
		failure := captureFailure{reason: CaptureRefusalReason(err)}
		if trace != nil {
			failure.trace = steptrace.Record{Trace: *trace, TestFiles: steptrace.UnknownTestFiles}.Counts().Attribute()
		}
		*stage = failure.stage()
		return store.CandidateRecord{}, failure
	}
	return record, nil
}

// explorationTracer is a generation end that can read the exploration form
// of its step trace (sessionEnd.ExplorationTrace, issue #1845).
type explorationTracer interface {
	ExplorationTrace(context.Context) (steptrace.Trace, bool)
}

// explorationDetail reads the exploration form of the generation's trace
// through the exploration helper within reserve: the repeated identical read
// count (-1 when it cannot be read: no room, an earlier helper, an invalid
// answer) and whether SCC logged its exploration guard stop (false then).
// Best effort and for the log line only.
func explorationDetail(ctx context.Context, end generationEnd, reserve time.Time) (rereads int, guardStop bool) {
	tracer, ok := end.(explorationTracer)
	if !ok || time.Until(reserve) <= time.Second {
		return -1, false
	}
	ctx, cancel := context.WithDeadline(ctx, reserve)
	defer cancel()
	trace, ok := tracer.ExplorationTrace(ctx)
	if !ok {
		return -1, false
	}
	return trace.RepeatReads, trace.GuardStop
}

// ExplorationBudgetStop is the name the worker log gives a run that left no
// change and spent its budget reading (issue #1845): a step-budget run (25)
// with an exploration-only trace, or an SCC exit 23 whose audit log holds the
// exploration guard's stop event (a tool livelock, also 23, is never named).
// The stage stays worker-exit.
const ExplorationBudgetStop = "exploration-budget"

// GenerationExplorationDiagnostic reports an exploration-budget stop (issue
// #1845) and its repeated identical read count (-1 when unknown). ok is false
// for every other stop.
func GenerationExplorationDiagnostic(err error) (rereads int, ok bool) {
	var failed workerFailure
	if !errors.As(err, &failed) || !failed.exploration {
		return 0, false
	}
	return failed.rereads, true
}

// captureFailure is a refused candidate capture: its enumerated reason
// (candidate.CaptureRefusals, "" when unnamed) and the step trace attribute
// of the generation, for the log line only.
type captureFailure struct {
	reason string
	trace  string
}

// stage is the capture refusal's diagnostic stage: repair-no-change for a
// repair whose net tree is unchanged (the same outcome as a verification
// repair that exits without a change), capture-<reason> for any other named
// reason, and the generic capture stage otherwise.
func (e captureFailure) stage() string {
	switch {
	case e.reason == candidate.RefusalRepairUnchangedTree:
		return RepairNoChangeStage
	case candidate.KnownCaptureRefusal(e.reason):
		return "capture-" + e.reason
	}
	return "capture"
}

func (e captureFailure) Error() string { return "execution controller stopped: " + e.stage() }
func (e captureFailure) Unwrap() error { return ControllerError{e.stage()} }

func sameRequest(a, b modelmailbox.Envelope) bool {
	return a.Version == b.Version && a.RequestSHA256 == b.RequestSHA256 && a.Attempt == b.Attempt && a.PodUID == b.PodUID && a.ExpiresAt == b.ExpiresAt && a.Kind == b.Kind && a.Status == b.Status && a.Sequence == b.Sequence && modelmailbox.Digest(a.Payload) == modelmailbox.Digest(b.Payload)
}

// driveStop names why driveModel stopped, for the safe diagnostic only. It is
// still ErrAuthority: every cause stops the run the same, fail-closed way.
type driveStop struct{ stage string }

func (e driveStop) Error() string        { return ErrAuthority.Error() }
func (e driveStop) Is(target error) bool { return target == ErrAuthority }

type modelSession interface {
	WorkerExit(context.Context) (int32, bool, error)
	ReadRequest(context.Context) (modelmailbox.Envelope, error)
}

// driveModel waits for the original worker's exit rather than a prescribed
// response count. Every idle cycle rechecks authority. A duplicate observation
// is allowed only for the exact last request; sequence gaps/rebinding stop it.
//
// Authority refused only because the issue evidence is stale (snapshot-stale)
// is checked again, without observing, reading or delivering anything, until
// the refusal's own bound; then it stops as execution-authority-snapshot-stale.
// Any other refusal, and the end of ctx (the claim), stop at once as before.
//
// A transient request read failure (podtransport.TransientRead) is read again
// on the next cycle, up to maxConsecutiveReadFailures in a row and within
// modelReadStreakBound; nothing is delivered for it. Any other read failure
// stops at once as execution-read-<step>.
func driveModel(ctx context.Context, session modelSession, authorize func(context.Context) error, deliver func(context.Context, modelmailbox.Envelope) error) error {
	return driveGeneration(ctx, session, authorize, deliver, nil)
}

// driveGeneration is driveModel that also answers generator tool calls when
// tools is set: after each authorized cycle without a new model request, one
// pending tool call is run and answered (see toolDispatch).
func driveGeneration(ctx context.Context, session modelSession, authorize func(context.Context) error, deliver func(context.Context, modelmailbox.Envelope) error, tools func(context.Context) error) error {
	var previous modelmailbox.Envelope
	// carried is a new request a tolerated read returned without handing it
	// off (an after-observation failure): it is read again next cycle, but
	// until it is delivered a zero exit must not pass it unanswered.
	var carried modelmailbox.Envelope
	var staleUntil time.Time
	reads := readTolerance{path: "generator model read", bound: modelReadStreakBound}
	for {
		if ctx.Err() != nil {
			return driveStop{"execution-authority"}
		}
		if err := authorize(ctx); err != nil {
			var stale interface{ EvidenceWait() time.Duration }
			if !errors.As(err, &stale) || stale.EvidenceWait() <= 0 || ctx.Err() != nil {
				return driveStop{"execution-authority"}
			}
			now := time.Now()
			if staleUntil.IsZero() {
				staleUntil = now.Add(min(stale.EvidenceWait(), intake.MaxEvidenceRefreshWait))
			}
			if !now.Before(staleUntil) {
				return driveStop{"execution-authority-snapshot-stale"}
			}
			if !pauseDrive(ctx) {
				return driveStop{"execution-authority"}
			}
			continue
		}
		staleUntil = time.Time{}
		code, exited, err := session.WorkerExit(ctx)
		if err != nil {
			return driveStop{"execution-observe"}
		}
		if exited {
			if code != 0 {
				return nonzeroWorkerExit{code}
			}
			if carried.Sequence != 0 {
				return driveStop{"execution-sequence"}
			}
			return nil
		}
		started := controllerNow()
		request, err := session.ReadRequest(ctx)
		if err != nil && !errors.Is(err, modelmailbox.ErrPending) {
			if !errors.Is(err, podtransport.ErrWorkerExited) {
				// A transient failure observed nothing (a request it returned
				// with an after-observation failure was not delivered): read
				// again next cycle, within the streak bounds (#1008).
				if ctx.Err() == nil && reads.tolerate(err, started) {
					// A carried request has no confirmed handoff either: it
					// keeps the unanswered-request guard until delivered.
					if request.Sequence != 0 && (previous.Sequence == 0 || !sameRequest(request, previous)) {
						// Keep the first carried request: a later read at its
						// sequence must be the same request, never replace it.
						if carried.Sequence != 0 {
							if request.Sequence != carried.Sequence || !sameRequest(request, carried) {
								return driveStop{"execution-sequence"}
							}
						} else {
							carried = request
							carried.Payload = append([]byte(nil), request.Payload...)
						}
					}
					if !pauseDrive(ctx) {
						return driveStop{"execution-authority"}
					}
					continue
				}
				if step := readStep(err); step != "" {
					return driveStop{"execution-read-" + step}
				}
				return driveStop{"execution-read"}
			}
			// An observed request at exit must already have a confirmed handoff.
			// Never hide a new request, sequence gap or substituted duplicate
			// behind the writer's zero exit. Pending/pre-read exit is empty.
			if carried.Sequence != 0 || (request.Sequence != 0 && (previous.Sequence == 0 || !sameRequest(request, previous))) {
				return driveStop{"execution-sequence"}
			}
			// The writer can exit between ReadRequest's before/after observations.
			// Export/capture still require zero exit, no outstanding model call and a
			// nonempty independently reconstructed delta. Never retry a failed delivery.
			code, exited, exitErr := session.WorkerExit(ctx)
			if exitErr == nil && exited && ctx.Err() == nil {
				if code != 0 {
					return nonzeroWorkerExit{code}
				}
				return nil
			}
			return driveStop{"execution-exit-race"}
		}
		reads.reset()
		if err == nil {
			if request.Sequence == previous.Sequence && previous.Sequence != 0 {
				if !sameRequest(request, previous) {
					return driveStop{"execution-sequence"}
				}
			} else {
				if request.Sequence != previous.Sequence+1 {
					return driveStop{"execution-sequence"}
				}
				// The carried request is answered only by delivering the same
				// request at its sequence: refuse a substitute before it
				// reaches the model.
				if carried.Sequence != 0 && (carried.Sequence != request.Sequence || !sameRequest(carried, request)) {
					return driveStop{"execution-sequence"}
				}
				if deliver(ctx, request) != nil {
					return ErrAuthority
				}
				previous = request
				previous.Payload = append([]byte(nil), request.Payload...)
				carried = modelmailbox.Envelope{}
			}
		} else if tools != nil {
			if err := tools(ctx); err != nil {
				return err
			}
		}
		if !pauseDrive(ctx) {
			return driveStop{"execution-authority"}
		}
	}
}

// pauseDrive waits one driveModel cycle; false when ctx ended first.
func pauseDrive(ctx context.Context) bool {
	timer := time.NewTimer(100 * time.Millisecond)
	select {
	case <-ctx.Done():
		timer.Stop()
		return false
	case <-timer.C:
		return true
	}
}

// controllerNow is the controller's clock; tests replace it.
var controllerNow = time.Now

// readinessDeadline ends the Pod's readiness wait the readiness budget after
// the lifecycle claim was opened, not after the Pod was created: the claim
// reserves exactly that budget (store.ClaimReadinessSeconds, plus a
// toolchain's start), so the time the reservation, the config and the pod
// effects took is deducted and the capture margin stays whole.
func readinessDeadline(claimed time.Time, budget time.Duration) time.Time {
	return claimed.Add(budget)
}
