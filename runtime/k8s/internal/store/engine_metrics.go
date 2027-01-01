package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"
	"slices"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/enginetelemetry"
)

// EngineMetricsNoRecord is the reason of an attempt whose engine self-report
// record the controller could not read or validate (migration 0094).
const EngineMetricsNoRecord = "no-record"

// EngineMetricsStoppedBeforeExit is the reason of an attempt whose worker
// started but which the controller stopped before it observed the worker's
// exit (migration 0095, issue #1702): nothing of the engine was read, so the
// row has no record, no runs and no counts, and readers show its counts as
// unknown, never as zeros.
const EngineMetricsStoppedBeforeExit = "stopped-before-exit"

// StoppedBeforeExitMetrics are the Metrics of an EngineMetricsStoppedBeforeExit
// row: unavailable, without runs, the launcher budget "none" (no exit to
// infer one from) and the unknown agreement.
func StoppedBeforeExitMetrics() enginetelemetry.Metrics {
	return enginetelemetry.Metrics{Status: enginetelemetry.AttemptUnavailable, Reason: EngineMetricsStoppedBeforeExit, LauncherBudget: "none", Agreement: enginetelemetry.BudgetUnknown}
}

// EngineMetrics is one attempt's engine self-report as the controller stores
// it (execution_engine_metrics, migration 0094, issue #1670): the launcher's
// exit code, the attempt's Metrics and its validated record (nil when the
// controller had none, with Reason EngineMetricsNoRecord). Every value is an
// unauthenticated self-report kept for evaluation only.
type EngineMetrics struct {
	WorkerExitCode int32
	Metrics        enginetelemetry.Metrics
	Record         *enginetelemetry.Record
}

// engineMetricsStatuses and engineMetricsReasons mirror the table's checks.
var (
	engineMetricsStatuses = []string{enginetelemetry.AttemptValid, enginetelemetry.AttemptPartial, enginetelemetry.AttemptTampered, enginetelemetry.AttemptUnavailable}
	engineMetricsReasons  = append(append([]string{"", EngineMetricsNoRecord, EngineMetricsStoppedBeforeExit, enginetelemetry.ReasonRunsDropped}, enginetelemetry.UnavailableReasons...), enginetelemetry.TamperedReasons...)
)

// RecordEngineMetrics stores an attempt's engine self-report once, under the
// lifecycle's live claim, for the lifecycle's pod, whose worker exit the
// controller observed, before the capture (phase start-ready, or
// export-ready after the export), or, with EngineMetricsStoppedBeforeExit,
// whose worker started and which the controller stopped before observing
// its exit. A repeated insert keeps the row first
// written. The row grants and decides nothing: no stop, retry, capture, verification, review,
// publication, merge or budget decision reads it.
func (db *DB) RecordEngineMetrics(ctx context.Context, l Lifecycle, e EngineMetrics) error {
	m := e.Metrics
	if e.WorkerExitCode < 0 || e.WorkerExitCode > 255 || !slices.Contains(engineMetricsStatuses, m.Status) || !slices.Contains(engineMetricsReasons, m.Reason) || (e.Record == nil) != (m.Reason == EngineMetricsNoRecord || m.Reason == EngineMetricsStoppedBeforeExit) {
		return ErrExecution
	}
	// A stopped-before-exit row is exactly StoppedBeforeExitMetrics with the
	// placeholder exit code 0 (the table's consistency check, 0095).
	if m.Reason == EngineMetricsStoppedBeforeExit && (e.WorkerExitCode != 0 || !reflect.DeepEqual(m, StoppedBeforeExitMetrics())) {
		return ErrExecution
	}
	tools, err := json.Marshal(nonNilTools(m.ByTool))
	if err != nil {
		return ErrExecution
	}
	rewrites, err := json.Marshal(nonNilRewrites(m.Rewrites))
	if err != nil {
		return ErrExecution
	}
	var record sql.NullString
	if e.Record != nil {
		raw, err := e.Record.Encode()
		if err != nil {
			return ErrExecution
		}
		record = sql.NullString{String: string(raw), Valid: true}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		phase, _, podUID, err := lockLifecycle(ctx, tx, l)
		if err != nil || (phase != "start-ready" && phase != "export-ready") || !lifecycleUUID.MatchString(podUID) {
			return ErrExecution
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO execution_engine_metrics(request_id,pod_uid,worker_exit_code,status,reason,runs,valid_runs,
 engine_version,engine_revision,exit_kind,budget_kind,launcher_budget,budget_agreement,no_change_cause,error_class,
 iterations,model_calls,failed_model_calls,tool_calls,tool_ok,tool_errors,tool_refused,mcp_calls,refused_writes,
 prompt_tokens,completion_tokens,cached_tokens,model_wait_ms,run_ms,total_ms,max_request_bytes,files_written,tools,rewrites,record)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,$31,$32,$33::jsonb,$34::jsonb,$35::jsonb)
 ON CONFLICT(request_id) DO NOTHING`,
			l.Claim.ID, podUID, e.WorkerExitCode, m.Status, m.Reason, m.Runs, m.ValidRuns,
			m.EngineVersion, m.EngineRevision, m.ExitKind, m.BudgetKind, m.LauncherBudget, m.Agreement, m.NoChangeCause, m.ErrorClass,
			m.Iterations, m.ModelCalls, m.FailedModelCalls, m.ToolCalls, m.ToolOK, m.ToolErrors, m.ToolRefused, m.MCPCalls, m.RefusedWrites,
			m.PromptTokens, m.CompletionTokens, m.CachedTokens, m.ModelWaitMs, m.RunMs, m.TotalMs, m.MaxRequestBytes, m.FilesWritten,
			string(tools), string(rewrites), record); err != nil {
			return ErrExecution
		}
		return lifecycleCurrent(ctx, tx, l.Claim)
	})
}

func nonNilTools(m map[string]enginetelemetry.ToolCounts) map[string]enginetelemetry.ToolCounts {
	if m == nil {
		return map[string]enginetelemetry.ToolCounts{}
	}
	return m
}

func nonNilRewrites(m map[string]int64) map[string]int64 {
	if m == nil {
		return map[string]int64{}
	}
	return m
}
