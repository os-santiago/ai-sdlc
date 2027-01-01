package execution

import (
	"context"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/enginetelemetry"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// engineReporter is a generation end that can read the generation's engine
// self-report record (sessionEnd.EngineTelemetry, issue #1670).
type engineReporter interface {
	EngineTelemetry(context.Context) (enginetelemetry.Record, bool)
}

// EngineTelemetry reads the generation's engine self-report record after the
// original worker exited: false when it could not be read or validated.
func (e sessionEnd) EngineTelemetry(ctx context.Context) (enginetelemetry.Record, bool) {
	record, err := e.session.ExportEngineTelemetry(ctx)
	return record, err == nil
}

// engineTelemetryRoom is the least time a read and store of the self-report
// must have before its deadline; with less it is skipped.
var engineTelemetryRoom = 2 * time.Second

// engineStoreRoom is the part of that room kept for the store: the read
// must end that long before the deadline.
var engineStoreRoom = time.Second

// launcherBudget is the budget the launcher's own exit code names (its
// inference from its clocks, executor.budgetExitCode): authoritative, and
// what the self-report's budgetKind is only compared with. A budget run
// whose final candidate the syntax gate refused keeps its budget in its
// syntax-refused code (issue #1865): before those codes it exited 29 and
// read "none", so its engine row disagreed with SCC's own report.
func launcherBudget(workerExit int32) string {
	switch workerExit {
	case candidate.StepBudgetExitCode, candidate.StepBudgetSyntaxExitCode:
		return "steps"
	case candidate.TimeBudgetExitCode, candidate.TimeBudgetSyntaxExitCode:
		return "seconds"
	}
	return "none"
}

// recordEngineTelemetry stores the attempt's engine self-report (issue
// #1670) once its worker exit was observed: the validated record and its
// Metrics, or, when the record cannot be read, an unavailable row
// (no-record). It is evaluation data: it runs only while deadline leaves
// engineTelemetryRoom, every failure is ignored, and nothing the run does
// next depends on it.
func recordEngineTelemetry(ctx context.Context, db *store.DB, l *Lifecycle, end generationEnd, workerExit int32, deadline time.Time) {
	reporter, ok := end.(engineReporter)
	if !ok || db == nil || l == nil || time.Until(deadline) < engineTelemetryRoom {
		return
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	// The read ends engineStoreRoom before the deadline, so a read that runs
	// out of time still leaves the store room to record it as no-record.
	readCtx, cancelRead := context.WithDeadline(ctx, deadline.Add(-engineStoreRoom))
	defer cancelRead()
	l.engine.attempted = true
	budget := launcherBudget(workerExit)
	e := store.EngineMetrics{WorkerExitCode: workerExit}
	if record, ok := reporter.EngineTelemetry(readCtx); ok {
		e.Record, e.Metrics = &record, enginetelemetry.Summarize(record, budget)
	} else {
		e.Metrics = enginetelemetry.Metrics{Status: enginetelemetry.AttemptUnavailable, Reason: store.EngineMetricsNoRecord, LauncherBudget: budget, Agreement: enginetelemetry.BudgetUnknown}
	}
	_ = db.RecordEngineMetrics(ctx, l.durable, e)
}

// claimDeadline is the claim's end, or ctx's when it ends first.
func claimDeadline(ctx context.Context, l *Lifecycle) time.Time {
	deadline := l.durable.Claim.Until
	if effective, ok := ctx.Deadline(); ok && effective.Before(deadline) {
		deadline = effective
	}
	return deadline
}

// engineProgress is an attempt's engine self-report progress (issue #1702):
// exited is the worker exit the controller observed (nil before), and
// attempted is set once a row was attempted (recordEngineTelemetry had room
// to try), whatever its outcome.
type engineProgress struct {
	exited    *int32
	attempted bool
}

// observeWorkerExit notes the worker exit the controller observed.
func (l *Lifecycle) observeWorkerExit(code int32) { l.engine.exited = &code }

// recordEngineFallback gives an attempt whose worker started, and which ends
// without an attempted engine self-report row, the row the launcher's own
// knowledge allows (issue #1702): with an observed worker exit, the
// self-report record read as recordEngineTelemetry reads it (no-record when
// it cannot be read); without one, an unavailable stopped-before-exit row
// with no runs and no counts, never zeros. Like every engine row it is
// evaluation data: it runs only while deadline leaves engineTelemetryRoom,
// its failure is ignored, and nothing the run returns depends on it.
func recordEngineFallback(ctx context.Context, db *store.DB, l *Lifecycle, end generationEnd, deadline time.Time) {
	if db == nil || l == nil || l.engine.attempted {
		return
	}
	if l.engine.exited != nil {
		recordEngineTelemetry(ctx, db, l, end, *l.engine.exited, deadline)
		return
	}
	if time.Until(deadline) < engineTelemetryRoom {
		return
	}
	l.engine.attempted = true
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	_ = db.RecordEngineMetrics(ctx, l.durable, store.EngineMetrics{Metrics: store.StoppedBeforeExitMetrics()})
}
