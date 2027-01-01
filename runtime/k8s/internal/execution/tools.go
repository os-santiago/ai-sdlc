package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/generatortools"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// toolSession is the part of the executor session that carries generator tool
// calls: the fixed read-tool and respond-tool mailbox helpers.
type toolSession interface {
	ReadToolRequest(context.Context) (modelmailbox.Envelope, error)
	PublishToolResponse(context.Context, modelmailbox.Envelope) error
}

// ToolRunner runs one authorized-shape tool call, normally
// tektontasks.InvokeTool bound to the manifest, the generation's base revision,
// its budget and journal, and the sandbox runtime class.
type ToolRunner func(context.Context, tektontasks.ToolCall) (tektontasks.ToolResult, error)

// toolDispatch answers the generator's tool calls in order. A call is run at
// most once: the exact last request may be observed again until the mailbox
// consumes its answer. Sequences may skip forward (the mailbox, the only
// writer of these files, numbers calls that ended unread, for example after
// their window passed); a repeated, rewritten or earlier sequence stops the run.
type toolDispatch struct {
	session toolSession
	run     ToolRunner
	// authorize is rechecked while a tool runs; a refusal cancels the run.
	authorize func(context.Context) error
	previous  modelmailbox.Envelope
	// reads tolerates a bounded streak of transient read failures.
	reads readTolerance
	// window is the profile's tool window (tools.seconds): the mailbox
	// expires a request that long after the generator sent it.
	window time.Duration
}

// toolAnswerMargin is how long before the request expires the controller
// stops a run, so its answer (or failure) reaches the mailbox in time.
const toolAnswerMargin = 10 * time.Second

// toolRunMargin is how long before the request expires a tool run's
// deadline falls: the answer margin plus the bounded last read the run makes
// after its deadline (tektontasks.FinalObserveTimeout), so that read never
// eats into the time left for the cancellation and the answer (#1703).
const toolRunMargin = toolAnswerMargin + tektontasks.FinalObserveTimeout

// toolAuthorizeEvery is how often authority is rechecked while a tool runs.
var toolAuthorizeEvery = 10 * time.Second

// poll answers one pending tool call, if any. The generator waits for the
// answer, so no model request is pending while a tool runs.
//
// A transient read failure (podtransport.TransientRead) observed nothing and
// counts as "nothing pending" this poll: the read is idempotent, and a call
// is run only after a successful read, so tolerating it never runs a call
// twice. A streak of maxConsecutiveReadFailures, or one that outlasts
// toolReadStreakBound, stops as execution-tool-read-<step>; any other read
// failure stops at once.
//
// A worker exit observed before the read (podtransport.ErrWorkerExited) is
// not a read failure: the read helper never ran, so nothing was observed and
// no call is pending for a generator that can no longer wait for an answer.
// It counts as "nothing pending", and the drive loop's next cycle observes
// the exit and decides on its code exactly as for the model read (#1203): a
// generator that finishes right after its last tool answer must not stop the
// run as a failed tool read.
func (d *toolDispatch) poll(ctx context.Context) error {
	started := controllerNow()
	request, err := d.session.ReadToolRequest(ctx)
	if errors.Is(err, podtransport.ErrWorkerExited) {
		d.reads.reset()
		readLog("generator tool read deferred: step=worker-exited (the drive observes the exit next cycle)")
		return nil
	}
	if err != nil && !errors.Is(err, modelmailbox.ErrPending) {
		d.reads.path, d.reads.bound = "generator tool read", toolReadStreakBound
		if ctx.Err() == nil && d.reads.tolerate(err, started) {
			return nil
		}
		if step := readStep(err); step != "" {
			return driveStop{"execution-tool-read-" + step}
		}
		return driveStop{"execution-tool-read"}
	}
	d.reads.reset()
	if err != nil {
		return nil
	}
	if d.previous.Sequence != 0 && request.Sequence == d.previous.Sequence {
		if !sameRequest(request, d.previous) {
			return driveStop{"execution-tool-sequence"}
		}
		return nil
	}
	if request.Sequence <= d.previous.Sequence {
		return driveStop{"execution-tool-sequence"}
	}
	runCtx, cancel := context.WithDeadline(ctx, time.UnixMilli(request.ExpiresAt).Add(-toolRunMargin))
	defer cancel()
	lost := d.watchAuthority(runCtx, cancel)
	status, text, passed := 200, "", false
	call, err := tektontasks.ParseToolCall(request.Payload)
	if err == nil {
		var result tektontasks.ToolResult
		result, err = d.run(runCtx, call)
		text, passed = result.Text(), toolPassed(result)
	}
	cancel()
	if lost() || ctx.Err() != nil {
		return driveStop{"execution-authority"}
	}
	var timeout *tektontasks.ToolTimeoutError
	if errors.As(err, &timeout) {
		elapsed, deadline := timeout.Elapsed, timeout.Deadline
		if deadline <= 0 {
			elapsed, deadline = d.elapsed(request, started), d.window
		}
		status, text, passed = 504, toolTimeoutText(call, timeout.PipelineRun, elapsed, deadline, timeout.Unconfirmed), false
		seen := timeout.Observations
		readLog("generator tool run timed out: sequence=%d elapsedSeconds=%d budgetSeconds=%d reads=%d readFailures=%d lastReadFailure=%s lastCondition=%s cancellation=%s",
			request.Sequence, int64(elapsed/time.Second), int64(deadline/time.Second), seen.Reads, seen.ReadFailures, orNone(seen.LastFailure), orNone(seen.LastCondition),
			map[bool]string{true: "unconfirmed", false: "requested"}[timeout.Unconfirmed])
	} else if err != nil {
		status, text = toolFailure(err)
		passed = false
	}
	if !time.Now().Before(time.UnixMilli(request.ExpiresAt)) {
		// The answer is ready only after the request expired (a slow
		// cancellation or journal entry): the mailbox already answered the
		// generator 504 when the window passed and removed the request, so
		// the call ended unanswered, as for ErrToolNotPending. An expired
		// envelope cannot be published (it fails validation), and that is
		// not a publication failure (#1703).
		readLog("generator tool answer expired before publication: sequence=%d status=%d", request.Sequence, status)
		d.previous = request
		d.previous.Payload = append([]byte(nil), request.Payload...)
		return nil
	}
	response := modelmailbox.Envelope{Version: modelmailbox.Version, Kind: "tool-response", Attempt: request.Attempt, PodUID: request.PodUID,
		Sequence: request.Sequence, RequestSHA256: request.RequestSHA256, ExpiresAt: request.ExpiresAt, Status: status, Payload: toolPayload(text, passed)}
	if err := d.session.PublishToolResponse(ctx, response); err != nil && !errors.Is(err, podtransport.ErrToolNotPending) {
		// The step is a fixed name (helper-transport, helper-exit-<code>,
		// receipt), never the error's text (#1703).
		step := "unclassified"
		var staged interface{ PublicationStage() string }
		if errors.As(err, &staged) {
			step = staged.PublicationStage()
		}
		readLog("generator tool answer not published: sequence=%d status=%d step=%s", request.Sequence, status, step)
		return driveStop{"execution-tool-publish"}
	}
	// A call no longer pending already ended for the generator (504).
	d.previous = request
	d.previous.Payload = append([]byte(nil), request.Payload...)
	return nil
}

// orNone is value, or "none" when it is empty.
func orNone(value string) string {
	if value == "" {
		return "none"
	}
	return value
}

// watchAuthority rechecks authority while a tool runs and cancels the run
// when it is refused. Evidence that is only stale is tolerated here as in the
// drive loop's own wait; any other refusal stops. It reports whether
// authority was lost; the watcher ends with ctx.
func (d *toolDispatch) watchAuthority(ctx context.Context, cancel context.CancelFunc) func() bool {
	var lost atomic.Bool
	if d.authorize == nil {
		return lost.Load
	}
	go func() {
		ticker := time.NewTicker(toolAuthorizeEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				err := d.authorize(ctx)
				var stale interface{ EvidenceWait() time.Duration }
				if err != nil && ctx.Err() == nil && !(errors.As(err, &stale) && stale.EvidenceWait() > 0) {
					lost.Store(true)
					cancel()
					return
				}
			}
		}
	}()
	return lost.Load
}

// elapsed is how long ago the generator sent request: the window minus what
// was left of it, or, without a window, since the controller read it.
func (d *toolDispatch) elapsed(request modelmailbox.Envelope, read time.Time) time.Duration {
	now := controllerNow()
	if d.window <= 0 {
		return now.Sub(read)
	}
	return max(d.window-time.UnixMilli(request.ExpiresAt).Sub(now), 0)
}

// toolTimeoutText tells the generator that a tool run was cancelled at its
// deadline (#1194): the build did not finish, which is neither a build
// failure nor a refused call. deadline is the bound the call actually had
// (the tool window, or less when the generation had less time left);
// unconfirmed says the cancellation request failed. Every value is
// controller-held or a declared tool and target name (ParseToolCall and
// authorizeToolCall bound them), so the text is bounded and carries no run
// output.
func toolTimeoutText(call tektontasks.ToolCall, pipelineRun string, elapsed, deadline time.Duration, unconfirmed bool) string {
	raw, _ := json.Marshal(struct {
		Status         string `json:"status"`
		Tool           string `json:"tool"`
		Target         string `json:"target"`
		PipelineRun    string `json:"pipelineRun,omitempty"`
		ElapsedSeconds int64  `json:"elapsedSeconds"`
		BudgetSeconds  int64  `json:"budgetSeconds,omitempty"`
		Cancellation   string `json:"cancellation,omitempty"`
	}{"timeout", call.Tool, call.Target, pipelineRun, int64(elapsed / time.Second), int64(deadline / time.Second),
		map[bool]string{true: "unconfirmed"}[unconfirmed]})
	bound := "its bound"
	if deadline > 0 {
		bound = fmt.Sprintf("its %d s deadline", int64(deadline/time.Second))
	}
	what := fmt.Sprintf("it was cancelled after %d s, at %s, before the build finished", int64(elapsed/time.Second), bound)
	if unconfirmed {
		what = fmt.Sprintf("deadline reached; cancellation not confirmed (it ran %d s of %s and the build had not finished)", int64(elapsed/time.Second), bound)
	}
	return "The tool run timed out: " + what + ". " +
		"This is not a build or test failure and says nothing about the change. Calling the same tool again will likely time out too; " +
		"continue without this result, or call it on a smaller target if one is declared.\n" + string(raw)
}

// authorizeToolCall checks a call against the assignment's tool spec on the
// controller side: the in-sandbox tools server filters the same way, but the
// generator can reach the mailbox route directly. The tool must be declared,
// offered (generatortools.Offered) and called with a declared target.
func authorizeToolCall(spec *generatortools.Spec, call tektontasks.ToolCall) error {
	if spec == nil {
		return tektontasks.ErrRequest
	}
	for _, tool := range spec.Tools {
		if tool.Name != call.Tool {
			continue
		}
		if !generatortools.Offered(tool.Kind) || !slices.Contains(tool.Targets, call.Target) {
			return tektontasks.ErrRequest
		}
		return nil
	}
	return tektontasks.ErrRequest
}

// toolFailure maps a refused or failed call to a fixed status and message.
// It never forwards an underlying error, cluster detail or log.
func toolFailure(err error) (int, string) {
	switch {
	case errors.Is(err, tektontasks.ErrToolBusy):
		return 429, "Another tool call of this generation is still running. Tools run one at a time: wait for its result, then call again if needed."
	case errors.Is(err, tektontasks.ErrToolBudget):
		return 429, "The tool budget of this generation is exhausted; finish without further tool calls."
	case errors.Is(err, tektontasks.ErrCandidate):
		return 400, "The candidate change does not apply to the tree this generation started from, or the cumulative change against the base revision exceeds 768 KiB. Make the change smaller, then call again."
	case errors.Is(err, tektontasks.ErrRequest):
		return 403, "The tool call is outside the reviewed manifest scope (tool, target, packages or candidate change)."
	case errors.Is(err, tektontasks.ErrDeadline), errors.Is(err, context.DeadlineExceeded):
		return 504, "The tool run did not finish within its bound."
	}
	return 500, "The tool run failed before producing a result."
}

// toolPassed is the controller's verdict on a run for the in-sandbox build
// record (issue #1097): the run passed, or it stopped at dependency
// resolution and its base-dependency check passed, which compiled and tested
// every change but the pom.xml files the tool cannot resolve.
func toolPassed(r tektontasks.ToolResult) bool {
	return r.Passed || (r.BaseDependencies != nil && r.BaseDependencies.Passed)
}

// toolPayload encodes text within the mailbox tool response bound, with the
// trusted passed member when the run passed. A result with a base-dependency
// check carries two summaries, and the encoding escapes the text a second
// time, so the text can reach the bound; it is then cut and the trusted
// truncated member set, so the tools server can say the end is missing
// (#1086). The generator sees only text; the tools server records passed
// (generatortools.BuildRecord).
func toolPayload(text string, passed bool) []byte {
	for limit := len(text); ; limit -= 1024 {
		if limit < 0 {
			limit = 0
		}
		payload := map[string]any{"text": text[:limit]}
		if passed {
			payload["passed"] = true
		}
		if limit < len(text) {
			payload["truncated"] = true
		}
		raw, _ := json.Marshal(payload)
		if len(raw) <= modelmailbox.MaxToolResponseBytes || limit == 0 {
			return raw
		}
	}
}

// toolPoll is how often a running tool's PipelineRun is observed.
const toolPoll = 10 * time.Second

// generatorTools returns the drive loop's tool hook for a generation, or nil
// when the generation offers no tools (the profile has no tool budget or the
// assignment's manifest declares none). The manifest is the one the current
// policy binds, and its tool spec must be exactly the assignment's: a reload
// that changed the declared tools refuses rather than runs other tools.
func generatorTools(ctx context.Context, prepared Prepared, load LifecycleLoader, session toolSession, cluster func() (tektontasks.Cluster, error), journal tektontasks.ToolJournal, authorize func(context.Context) error) (func(context.Context) error, error) {
	assignmentRaw := prepared.Assignment()
	a, err := executor.ParseAssignment(assignmentRaw, workspacebundle.Digest(assignmentRaw), time.Now())
	if err != nil {
		return nil, ErrAuthority
	}
	p, err := executor.ParseProfile(prepared.Profile(), a.ProfileSHA256)
	if err != nil {
		return nil, ErrAuthority
	}
	if !executor.ToolsEnabled(p, a.Tools) {
		return nil, nil
	}
	inputs, placement, err := load(ctx)
	if err != nil {
		return nil, ErrAuthority
	}
	// build-test, the only catalog task that runs candidate code, runs in the
	// sandbox class the CI namespace's admission requires: the installation's
	// configured class (ai-sdlc-offline on kind, the platform class such as
	// kata on OpenShift), the same value the installer templates the CI
	// admission policy with (#1172).
	runtimeClass := placement.SandboxRuntimeClass()
	if !executor.ValidRuntimeClass(runtimeClass) {
		return nil, ErrAuthority
	}
	m, ok := project.BoundOrNone(a.Repository, inputs.Policy.ProjectSHA256)
	declared, _ := json.Marshal(ToolSpecOf(m))
	assigned, _ := json.Marshal(a.Tools)
	if !ok || !bytes.Equal(declared, assigned) {
		return nil, ErrAuthority
	}
	if journal == nil {
		return nil, ErrAuthority
	}
	c, err := cluster()
	if err != nil {
		return nil, err
	}
	budget := &tektontasks.ToolBudget{MaxCalls: p.Tools.Calls, MaxSeconds: p.MaxSeconds}
	var rebase tektontasks.Rebase
	if a.Repair != nil || a.ExternalReview != nil {
		rebase = repairToolRebase(prepared, a.TreeSHA256)
	}
	dispatch := &toolDispatch{session: session, authorize: authorize, window: time.Duration(p.Tools.Seconds) * time.Second, run: func(ctx context.Context, call tektontasks.ToolCall) (tektontasks.ToolResult, error) {
		if err := authorizeToolCall(a.Tools, call); err != nil {
			return tektontasks.ToolResult{}, err
		}
		return tektontasks.InvokeRebasedTool(ctx, c, journal, budget, m, call, rebase, a.SourceSHA, runtimeClass, toolPoll)
	}}
	return dispatch.poll, nil
}

// repairToolRebase is the tool rebase of a repair or external review
// generation (#988). Its workspace started from the parent candidate's tree,
// so the generator's diff is against that tree, while the catalog applies the
// candidate to the base revision. Like candidate capture, the tool sends the
// cumulative change against the original source: the diff is applied
// strictly to the starting tree (which must be the assignment's tree), and
// the result is rendered as one patch from the original source, within the
// catalog's candidate bound. The trees are the prepared, controller-held
// ones; nothing is read from the workspace, so the candidate is a pure
// function of the call. A diff that does not apply, or a result over the
// bound, is tektontasks.ErrCandidate (400 to the generator); unusable
// prepared trees are ErrAuthority, a controller fault (500).
func repairToolRebase(prepared Prepared, startTree string) tektontasks.Rebase {
	return func(diff string) (string, error) {
		original, err := workspacebundle.Decode(prepared.originalSource)
		if err != nil {
			return "", ErrAuthority
		}
		start, err := workspacebundle.Decode(prepared.source)
		if err != nil {
			return "", ErrAuthority
		}
		if tree, err := start.TreeDigest(); err != nil || tree != startTree {
			return "", ErrAuthority
		}
		current, err := candidate.ApplyGitDiff(start, diff)
		if err != nil {
			return "", tektontasks.ErrCandidate
		}
		patch, err := candidate.Patch(original, current, tektontasks.MaxCandidateBytes)
		if err != nil {
			return "", tektontasks.ErrCandidate
		}
		return patch, nil
	}
}

// storeToolJournal implements tektontasks.ToolJournal over the store's
// tool_calls journal for one model allocation.
type storeToolJournal struct {
	db           *store.DB
	allocationID string
}

func newToolJournal(db *store.DB, allocationID string) tektontasks.ToolJournal {
	if db == nil || allocationID == "" {
		return nil
	}
	return storeToolJournal{db: db, allocationID: allocationID}
}

func (j storeToolJournal) Begin(ctx context.Context, requestDigest string) (int, error) {
	return j.db.BeginToolCall(ctx, j.allocationID, requestDigest)
}

func (j storeToolJournal) Created(ctx context.Context, sequence int, pipelineRun, configMap string) error {
	return j.db.RecordToolCallObjects(ctx, j.allocationID, sequence, pipelineRun, configMap)
}

// Finish records the outcome with the run's catalog pipeline. A store that
// refuses the pipeline (a schema before migration 0076, or a worker role
// provisioned before its column grant) still gets the outcome, without it:
// the journal's outcome never depends on the diagnostic's column. A refusal
// rolled the update back, so the second update is the only one; an update
// that committed while reporting an error is refused by it, as by the
// caller's own retry.
func (j storeToolJournal) Finish(ctx context.Context, sequence int, r tektontasks.ToolRecord) error {
	record := store.ToolCallRecord{PipelineRun: r.PipelineRun, ConfigMap: r.ConfigMap, Revision: r.Revision,
		Tree: r.Tree, SummarySHA256: r.SummarySHA256, State: r.State, Pipeline: r.Pipeline}
	err := j.db.FinishToolCall(ctx, j.allocationID, sequence, record)
	if err != nil && record.Pipeline != "" {
		record.Pipeline = ""
		err = j.db.FinishToolCall(ctx, j.allocationID, sequence, record)
	}
	return err
}
