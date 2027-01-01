-- Model call stop of a model-failure exit (issue #1634,
-- docs/operations/executor-failure-diagnostics.md#model-failure-exit-27).
-- When a generation's model call fails at the model provider or its
-- deadline, the controller stops the worker itself and the launcher exits
-- 27 (candidate.ModelFailureExitCode). The observation now keeps which
-- model call stop it followed, from a fixed set (store.ModelStops, the
-- modelbroker.ModelFailureStage values): 'provider-rate-limited' (the
-- provider still answered HTTP 429 once the gateway's retry window or the
-- call's budget was spent), 'provider' (any other provider failure, or a
-- gateway deadline), 'provider-request-too-large' (a request the upstream
-- cannot take) and 'deadline' (the call's deadline left no time to dispatch
-- it). It holds no text, status line, header or model content.
--
-- The column is NULL for every existing observation, which is what such an
-- observation is (no earlier release records the stop), for every exit
-- other than 27, and for any observation written by a worker of an earlier
-- release or one whose role predates its column grant. It is written once,
-- in the worker's existing insert; no role may update execution_failures.
-- It grants and decides nothing: no stop, retry, capture, verification,
-- review, publication or merge reads it. The flow console names the stop
-- (model-provider-rate-limited, ...) instead of worker-exit-27, and the stop
-- comment of a generation-stopped stop names the model provider as its
-- cause; without it both read as before. Role provisioning extends the
-- worker's column insert grant and the release manager's and the flow
-- console observer's column read grants; this adds no table, role or
-- policy.
ALTER TABLE execution_failures
    ADD COLUMN model_stop text
        CHECK (model_stop IN ('provider', 'provider-request-too-large', 'provider-rate-limited', 'deadline')),
    ADD CONSTRAINT execution_failures_model_stop_exit_check
        CHECK (model_stop IS NULL OR exit_code = 27);
