-- Model call stop 'answer-truncated' of a model-failure exit (issue #1846,
-- docs/operations/executor-failure-diagnostics.md#model-failure-exit-27).
--
-- A model answer the upstream cut at its token limit (finish_reason
-- "length") used to stop the whole generation as 'provider', even with most
-- of its window and steps left. The broker now hands the engine a fixed,
-- content-free truncated turn in its place, at most
-- modelbroker.MaxTruncatedTurns times per generation allocation, so the
-- engine can answer again in smaller steps; the next cut answer stops the
-- generation, and the stop is named 'answer-truncated'
-- (modelbroker.ModelFailureStage, store.ModelStops) instead of 'provider'.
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
    CHECK (model_stop IN ('provider', 'provider-request-too-large', 'provider-rate-limited', 'deadline', 'gateway', 'answer-truncated'));
