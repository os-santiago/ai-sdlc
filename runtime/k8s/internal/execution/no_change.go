package execution

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/nochange"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/steptrace"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// noChangeTracer is a generation end that can read the no-change form of
// the generation's step trace (sessionEnd.NoChangeTrace).
type noChangeTracer interface {
	NoChangeTrace(context.Context) (steptrace.Trace, bool)
}

// noChangeRecordReserve is the claim time kept after every no-change
// diagnostic read (the journal reads and the trace read) for recording the
// observation: recordFailure spends at most noChangeDiagnosedInsert on the
// diagnosed insert and 5 seconds (RecordExecutionFailure's own bound) on the
// plain fallback. Without more than a second beyond it, no diagnostic is
// made and the observation is recorded as before.
const noChangeRecordReserve = 10 * time.Second

// noChangeDiagnosedInsert bounds the diagnosed insert, so that its refusal
// still leaves the plain insert its whole 5 seconds within the reserve.
const noChangeDiagnosedInsert = 4 * time.Second

// noChangeDiagnostic classifies an initial generation's no-change stop
// (issue #1331) from the platform's model call ledger (turns and the
// allocation's call limit), its generator tool call journal (runs that
// passed on the unchanged baseline, runs that did not pass), the signed
// assignment's call limit and the
// signed profile's step limit, and the untrusted step trace with its refused
// writes. Every read is best effort and bounded by the claim, keeping
// noChangeRecordReserve for the record: what cannot be read is unknown, and
// the diagnostic is still made. With too little claim time left, none is
// made (ok false), so the reads can never cost the observation. It decides
// nothing.
func noChangeDiagnostic(ctx context.Context, db *store.DB, l *Lifecycle, end generationEnd) (nochange.Diagnostic, bool) {
	deadline := l.durable.Claim.Until.Add(-noChangeRecordReserve)
	if time.Until(deadline) <= time.Second {
		return nochange.Diagnostic{}, false
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	o := nochange.Observation{Turns: nochange.Unknown, BaselinePasses: nochange.Unknown, ToolFailures: nochange.Unknown,
		CallLimit: assignmentCallLimit(l.prepared.assignment), StepLimit: profileStepLimit(l.prepared.profile)}
	if calls, ok, err := db.GenerationModelCalls(ctx, l.durable.Claim.ID); err == nil && ok {
		o.Turns, o.BaselinePasses, o.ToolFailures = calls.HandedOff, calls.BaselinePasses, calls.ToolFailures
		if calls.Limit > 0 && (o.CallLimit == 0 || calls.Limit < o.CallLimit) {
			o.CallLimit = calls.Limit
		}
	}
	if tracer, ok := end.(noChangeTracer); ok && ctx.Err() == nil {
		if trace, ok := tracer.NoChangeTrace(ctx); ok {
			o.Trace = &trace
		}
	}
	return nochange.Classify(o), true
}

// recordFailure records the worker-exit observation, with the no-change
// diagnostic when there is one, or with the model call stop (modelStop, one
// of store.ModelStops, issue #1634) of a worker the controller stopped after
// a failed model call. A diagnostic the store refuses (for example a role
// provisioned before its column grant) never costs the observation: it is
// recorded without one, exactly as before. The diagnosed insert gets
// noChangeDiagnosedInsert, so both inserts fit noChangeRecordReserve. A
// syntax-refused exit (candidate.SyntaxRefusedExitCode: 29, issue #1831, or
// a budget's 30 or 31, issue #1865) keeps
// the location of its first unparseable file (syntax, from the launcher's
// untrusted termination record; nil when it carries none) the same way.
func recordFailure(ctx context.Context, db *store.DB, l *Lifecycle, podUID, containerID string, code int32, noChange *nochange.Diagnostic, modelStop string, syntax *store.SyntaxLocation) bool {
	if syntax != nil && candidate.SyntaxRefusedExitCode(code) {
		insertCtx, cancel := context.WithTimeout(ctx, noChangeDiagnosedInsert)
		err := db.RecordExecutionFailureSyntax(insertCtx, l.durable, podUID, containerID, code, *syntax)
		cancel()
		if err == nil {
			return true
		}
	} else if noChange != nil {
		if counts := noChange.Counts.Attribute(); counts != "" {
			insertCtx, cancel := context.WithTimeout(ctx, noChangeDiagnosedInsert)
			err := db.RecordExecutionFailureDiagnosed(insertCtx, l.durable, podUID, containerID, code, store.NoChangeDiagnostic{Cause: noChange.Cause, Counts: counts})
			cancel()
			if err == nil {
				return true
			}
		}
	} else if modelStop != "" && code == candidate.ModelFailureExitCode {
		insertCtx, cancel := context.WithTimeout(ctx, noChangeDiagnosedInsert)
		err := db.RecordExecutionFailureModelStop(insertCtx, l.durable, podUID, containerID, code, modelStop)
		cancel()
		if err == nil {
			return true
		}
	}
	return db.RecordExecutionFailure(ctx, l.durable, podUID, containerID, code) == nil
}

// modelStopOf is the model call stop (store.ModelStops) a stopped model
// call's stage names ("model-" and a modelbroker.ModelFailureStage value),
// or "" for any other stop.
func modelStopOf(stop error) string {
	var stopped ControllerError
	if !errors.As(stop, &stopped) {
		return ""
	}
	if name, ok := strings.CutPrefix(stopped.Stage, "model-"); ok && slices.Contains(store.ModelStops, name) {
		return name
	}
	return ""
}

// assignmentCallLimit is the signed assignment's first-attempt model call
// allocation (executor.Assignment.ModelCalls, the mailbox's call limit), or
// 0 when it names none.
func assignmentCallLimit(assignment []byte) int {
	var a struct {
		ModelCalls int `json:"modelCalls"`
	}
	if json.Unmarshal(assignment, &a) != nil || a.ModelCalls < 0 || a.ModelCalls > nochange.MaxTurns {
		return 0
	}
	return a.ModelCalls
}

// profileStepLimit is the signed profile's tool step budget
// (executor.Profile.MaxSteps), or 0 when it names none.
func profileStepLimit(profile []byte) int {
	var p struct {
		MaxSteps int `json:"maxSteps"`
	}
	if json.Unmarshal(profile, &p) != nil || p.MaxSteps < 0 || p.MaxSteps > steptrace.MaxTotal {
		return 0
	}
	return p.MaxSteps
}
