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
// what the self-report's budgetKind is only compared with.
func launcherBudget(workerExit int32) string {
	switch workerExit {
	case candidate.StepBudgetExitCode:
		return "steps"
	case candidate.TimeBudgetExitCode:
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
