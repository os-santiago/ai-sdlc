-- Engine self-report rows for attempts stopped before their worker exited
-- (issue #1702, docs/operations/engine-telemetry.md).
--
-- Until now the controller wrote an attempt's execution_engine_metrics row
-- (0094) only after it observed the worker's exit, so an attempt the
-- controller stopped while the worker still ran (a tool call it could not
-- publish, a lost authority, a model call stop it did not follow with an
-- export) had no row at all and was invisible in the engine totals. The
-- controller now writes, for every attempt whose worker started and that it
-- stops without a self-report row, an unavailable row with the reason
-- 'stopped-before-exit': no record (nothing was read), no runs and no valid
-- run (the launcher's record was never collected, so nothing is known about
-- them), the launcher budget 'none' and agreement 'unknown', and a
-- worker_exit_code of 0 that carries no meaning for this reason (the column
-- stays NOT NULL so a reader that predates this migration still reads it).
-- Readers show such a row's counts as unknown, never as zeros.
--
-- This only relaxes constraints: the reason check admits one more value, and
-- the consistency check admits a row without a record for it, pinned to the
-- values above; every existing row satisfies both (no row has the new
-- reason). It adds no table, column, role, grant or row, so configuration
-- upgrades may apply it (see store.RelaxationMigrations). A worker running
-- against a schema without it has such a row refused, which leaves the
-- attempt without a row, as before; nothing decides on the table.
ALTER TABLE execution_engine_metrics DROP CONSTRAINT execution_engine_metrics_reason_check;
ALTER TABLE execution_engine_metrics ADD CONSTRAINT execution_engine_metrics_reason_check
    CHECK (reason IN ('', 'no-record', 'no-line', 'read-error', 'not-started', 'held-open', 'oversize', 'partial',
        'multiple', 'invalid', 'exit-mismatch', 'timing-mismatch', 'runs-dropped', 'stopped-before-exit'));
ALTER TABLE execution_engine_metrics DROP CONSTRAINT execution_engine_metrics_consistency_check;
ALTER TABLE execution_engine_metrics ADD CONSTRAINT execution_engine_metrics_consistency_check CHECK (
    (status = 'valid') = (reason = '')
    AND (status NOT IN ('valid', 'partial') OR valid_runs > 0)
    AND (status <> 'unavailable' OR valid_runs = 0)
    AND (record IS NULL) = (reason IN ('no-record', 'stopped-before-exit'))
    AND (budget_agreement = 'unknown' OR valid_runs > 0)
    AND (reason <> 'stopped-before-exit' OR (status = 'unavailable' AND worker_exit_code = 0 AND runs = 0
        AND launcher_budget = 'none' AND engine_version = '' AND engine_revision = '' AND exit_kind = '' AND budget_kind = ''
        AND iterations = 0 AND model_calls = 0 AND failed_model_calls = 0 AND tool_calls = 0 AND tool_ok = 0 AND tool_errors = 0
        AND tool_refused = 0 AND mcp_calls = 0 AND refused_writes = 0 AND prompt_tokens = 0 AND completion_tokens = 0
        AND cached_tokens = 0 AND model_wait_ms = 0 AND run_ms = 0 AND total_ms = 0 AND max_request_bytes = 0
        AND files_written = 0 AND tools = '{}'::jsonb AND rewrites = '{}'::jsonb)));
