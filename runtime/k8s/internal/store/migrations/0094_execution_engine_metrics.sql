-- Engine self-reported metrics per execution attempt (issue #1670, epic
-- #1658, docs/operations/engine-telemetry.md).
--
-- SCC writes a content-free run summary v2 (sc-agent-cli #643) to a pipe the
-- launcher owns when it exits. The launcher judges each SCC run's line
-- against its own observation of the process (exactly one schema-valid line,
-- the exit code it waited for, its own clock), keeps the generation's runs in
-- a record, and the controller reads that record after the worker
-- terminated and validates it again. This table keeps one row per attempt
-- whose worker exit the controller observed: the attempt's status (valid,
-- partial, tampered or unavailable) and why (a tampered attempt may still
-- have valid runs), totals over its valid runs
-- (model calls, iterations, tool outcomes including every MCP tool under
-- '_mcp', tokens, provider wait and engine time, request bytes, files
-- written), the last run's exit kind, budget kind, no-change cause and error
-- class, and the validated record itself. It holds counts, durations, closed
-- enums, the engine's version and commit and registered tool names only:
-- never a path, argument, file content, prompt, model text or secret.
--
-- Every value is an unauthenticated self-report (self_reported is always
-- true): same-uid code in the sandbox can replace the line. It is evaluation
-- data only. No stop, retry, capture, verification, review, publication,
-- merge or budget decision reads it; the launcher's own budget inference
-- (launcher_budget, from the worker's exit code) stays authoritative and
-- budget_agreement only records whether the self-report agreed with it.
--
-- The table is created empty and no migration fills it: attempts before it
-- have no row, which is what they are. It is written once per attempt by the
-- worker, under the attempt's live claim, before the candidate capture
-- (lifecycle phase start-ready or export-ready, the observed pod); no role
-- may update or delete a row. The flow console observer reads every column
-- but the record (role provisioning grants them; store.flowConsoleColumns).
-- No other component is granted anything.
CREATE TABLE execution_engine_metrics (
    request_id text PRIMARY KEY REFERENCES execution_lifecycles(request_id),
    pod_uid uuid NOT NULL,
    worker_exit_code integer NOT NULL CHECK (worker_exit_code BETWEEN 0 AND 255),
    status text NOT NULL CHECK (status IN ('valid', 'partial', 'tampered', 'unavailable')),
    reason text NOT NULL CHECK (reason IN ('', 'no-record', 'no-line', 'read-error', 'not-started', 'held-open', 'oversize', 'partial',
        'multiple', 'invalid', 'exit-mismatch', 'timing-mismatch', 'runs-dropped')),
    runs integer NOT NULL CHECK (runs BETWEEN 0 AND 65544),
    valid_runs integer NOT NULL CHECK (valid_runs BETWEEN 0 AND 8 AND valid_runs <= runs),
    engine_version text NOT NULL CHECK (engine_version ~ '^([0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]{1,32})?)?$'),
    engine_revision text NOT NULL CHECK (engine_revision ~ '^([0-9a-f]{40}|[0-9a-f]{64})?$'),
    exit_kind text NOT NULL CHECK (exit_kind IN ('', 'success', 'no_changes', 'not_actionable', 'budget_exceeded', 'livelock',
        'provider_error', 'provider_exhausted', 'auth_error', 'error', 'interrupted')),
    budget_kind text NOT NULL CHECK (budget_kind IN ('', 'steps', 'seconds', 'tokens', 'none')),
    launcher_budget text NOT NULL CHECK (launcher_budget IN ('steps', 'seconds', 'none')),
    budget_agreement text NOT NULL CHECK (budget_agreement IN ('agree', 'disagree', 'unknown')),
    no_change_cause text NOT NULL CHECK (no_change_cause IN ('', 'not_actionable', 'blocked', 'review_completed', 'explicit_verdict',
        'writes_refused', 'writes_failed', 'no_write_attempted')),
    error_class text NOT NULL CHECK (error_class IN ('', 'timeout', 'transport', 'rate_limit', 'server_error', 'auth', 'client',
        'engine_protocol', 'aborted', 'unknown', 'empty_response')),
    iterations bigint NOT NULL CHECK (iterations BETWEEN 0 AND 9007199254740991),
    model_calls bigint NOT NULL CHECK (model_calls BETWEEN 0 AND 9007199254740991),
    failed_model_calls bigint NOT NULL CHECK (failed_model_calls BETWEEN 0 AND 9007199254740991),
    tool_calls bigint NOT NULL CHECK (tool_calls BETWEEN 0 AND 9007199254740991),
    tool_ok bigint NOT NULL CHECK (tool_ok BETWEEN 0 AND 9007199254740991),
    tool_errors bigint NOT NULL CHECK (tool_errors BETWEEN 0 AND 9007199254740991),
    tool_refused bigint NOT NULL CHECK (tool_refused BETWEEN 0 AND 9007199254740991),
    mcp_calls bigint NOT NULL CHECK (mcp_calls BETWEEN 0 AND 9007199254740991),
    refused_writes bigint NOT NULL CHECK (refused_writes BETWEEN 0 AND 9007199254740991),
    prompt_tokens bigint NOT NULL CHECK (prompt_tokens BETWEEN 0 AND 9007199254740991),
    completion_tokens bigint NOT NULL CHECK (completion_tokens BETWEEN 0 AND 9007199254740991),
    cached_tokens bigint NOT NULL CHECK (cached_tokens BETWEEN 0 AND 9007199254740991),
    model_wait_ms bigint NOT NULL CHECK (model_wait_ms BETWEEN 0 AND 9007199254740991),
    run_ms bigint NOT NULL CHECK (run_ms BETWEEN 0 AND 9007199254740991),
    total_ms bigint NOT NULL CHECK (total_ms BETWEEN 0 AND 9007199254740991),
    max_request_bytes bigint NOT NULL CHECK (max_request_bytes BETWEEN 0 AND 9007199254740991),
    files_written bigint NOT NULL CHECK (files_written BETWEEN 0 AND 9007199254740991),
    tools jsonb NOT NULL CHECK (jsonb_typeof(tools) = 'object' AND octet_length(tools::text) <= 16384),
    rewrites jsonb NOT NULL CHECK (jsonb_typeof(rewrites) = 'object' AND octet_length(rewrites::text) <= 1024),
    record jsonb CHECK (record IS NULL OR (jsonb_typeof(record) = 'object' AND octet_length(record::text) <= 1048576)),
    self_reported boolean NOT NULL DEFAULT true CHECK (self_reported),
    observed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT execution_engine_metrics_consistency_check CHECK (
        (status = 'valid') = (reason = '')
        AND (status NOT IN ('valid', 'partial') OR valid_runs > 0)
        AND (status <> 'unavailable' OR valid_runs = 0)
        AND (record IS NULL) = (reason = 'no-record')
        AND (budget_agreement = 'unknown' OR valid_runs > 0))
);
ALTER TABLE execution_engine_metrics ENABLE ROW LEVEL SECURITY;
ALTER TABLE execution_engine_metrics FORCE ROW LEVEL SECURITY;
-- The worker inserts the row of an attempt it holds: the request is claimed
-- and live, and the lifecycle names the observed pod in a phase before the
-- capture. store.RecordEngineMetrics checks the same under the claim's lock.
CREATE POLICY execution_engine_metrics_writer ON execution_engine_metrics FOR INSERT
    WITH CHECK (current_user = 'aisdlc_worker'
        AND EXISTS (SELECT 1 FROM execution_lifecycles l JOIN execution_requests r ON r.id = l.request_id
            WHERE l.request_id = execution_engine_metrics.request_id AND l.pod_uid = execution_engine_metrics.pod_uid
                AND l.phase IN ('start-ready', 'export-ready') AND r.state = 'claimed' AND r.claim_until > clock_timestamp()));
CREATE POLICY execution_engine_metrics_reader ON execution_engine_metrics FOR SELECT USING (current_user = 'aisdlc_worker');
-- The read-only flow console observer (role provisioning grants exactly the
-- columns of store.flowConsoleColumns).
CREATE POLICY flow_console_reader ON execution_engine_metrics FOR SELECT USING (current_user = 'aisdlc_flow_console');
REVOKE ALL ON execution_engine_metrics FROM PUBLIC;
