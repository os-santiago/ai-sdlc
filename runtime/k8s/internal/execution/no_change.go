package execution

import (
	"context"
	"encoding/json"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/nochange"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/steptrace"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// noChangeTracer is a generation end that can read the no-change form of
// the generation's step trace (sessionEnd.NoChangeTrace).
type noChangeTracer interface {
	NoChangeTrace(context.Context) (steptrace.Trace, bool)
}

// noChangeRecordReserve is the claim time kept after the no-change trace
// read for recording the observation (RecordExecutionFailure takes at most 5
// seconds); without more than a second beyond it, the trace is not read.
const noChangeRecordReserve = 10 * time.Second

// noChangeDiagnostic classifies an initial generation's no-change stop
// (issue #1331) from the platform's model call ledger (turns and the
// allocation's call limit), its generator tool call journal (runs that
// passed on the unchanged baseline, runs that did not pass), the signed
// assignment's call limit and the
// signed profile's step limit, and the untrusted step trace with its refused
// writes. Every read is best effort and bounded: what cannot be read is
// unknown, and the diagnostic is still made. It decides nothing.
func noChangeDiagnostic(ctx context.Context, db *store.DB, l *Lifecycle, end generationEnd) nochange.Diagnostic {
	o := nochange.Observation{Turns: nochange.Unknown, BaselinePasses: nochange.Unknown, ToolFailures: nochange.Unknown,
		CallLimit: assignmentCallLimit(l.prepared.assignment), StepLimit: profileStepLimit(l.prepared.profile)}
	if calls, ok, err := db.GenerationModelCalls(ctx, l.durable.Claim.ID); err == nil && ok {
		o.Turns, o.BaselinePasses, o.ToolFailures = calls.HandedOff, calls.BaselinePasses, calls.ToolFailures
		if calls.Limit > 0 && (o.CallLimit == 0 || calls.Limit < o.CallLimit) {
			o.CallLimit = calls.Limit
		}
	}
	if tracer, ok := end.(noChangeTracer); ok {
		deadline := l.durable.Claim.Until.Add(-noChangeRecordReserve)
		if time.Until(deadline) > time.Second {
			traceCtx, cancel := context.WithDeadline(ctx, deadline)
			if trace, ok := tracer.NoChangeTrace(traceCtx); ok {
				o.Trace = &trace
			}
			cancel()
		}
	}
	return nochange.Classify(o)
}

// recordFailure records the worker-exit observation, with the no-change
// diagnostic when there is one. A diagnostic the store refuses (for example
// a role provisioned before its column grant) never costs the observation:
// it is recorded without one, exactly as before.
func recordFailure(ctx context.Context, db *store.DB, l *Lifecycle, podUID, containerID string, code int32, noChange *nochange.Diagnostic) bool {
	if noChange != nil {
		if counts := noChange.Counts.Attribute(); counts != "" &&
			db.RecordExecutionFailureDiagnosed(ctx, l.durable, podUID, containerID, code, store.NoChangeDiagnostic{Cause: noChange.Cause, Counts: counts}) == nil {
			return true
		}
	}
	return db.RecordExecutionFailure(ctx, l.durable, podUID, containerID, code) == nil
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
