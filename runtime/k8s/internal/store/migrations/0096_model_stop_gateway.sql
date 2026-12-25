-- Model call stop 'gateway' of a model-failure exit (issue #1747,
-- docs/operations/executor-failure-diagnostics.md#model-failure-exit-27).
--
-- A generation stopped after a failed model call used to name the model
-- provider ('provider') for every failure of the broker's gateway request,
-- including a call the worker's model gateway refused before forwarding it
-- (unauthenticated, still benchmarking, busy, a malformed request) and a
-- request that never reached the gateway (a refused connection, or a
-- deadline or cancellation before it was written). The provider never saw
-- those calls and the gateway logged no failed call for them, so the stop
-- comment blamed a provider with no record of a failure. The broker now
-- names them 'gateway' (modelbroker.ModelFailureStage, store.ModelStops);
-- 'provider' stays for a call the gateway forwarded.
--
-- This only relaxes constraints: the model_stop check admits one more value,
-- and every existing row satisfies it (no row has the new value). It adds no
-- table, column, role, grant or row, so configuration upgrades may apply it
-- (see store.RelaxationMigrations). A worker running against a schema without
-- it has such an observation refused, which leaves the stop without a named
-- model call stop, read as before (worker-exit-27, no cause line); nothing
-- decides on the column.
ALTER TABLE execution_failures DROP CONSTRAINT execution_failures_model_stop_check;
ALTER TABLE execution_failures ADD CONSTRAINT execution_failures_model_stop_check
    CHECK (model_stop IN ('provider', 'provider-request-too-large', 'provider-rate-limited', 'deadline', 'gateway'));
