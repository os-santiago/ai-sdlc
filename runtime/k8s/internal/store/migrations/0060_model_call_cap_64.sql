-- Model call cap 64 (#1003): a generation allocation may now make up to 64
-- model calls instead of 48 (0053, #968). With the unchanged repair reserve
-- (a quarter, at least 6, at most half; store.RepairReserve) the 48-call cap
-- split 36 / 12, and a live run on a medium Java change ended both its first
-- attempt (35 of 35 steps) and its review repair (12 of 12) on their step
-- budgets. 64 calls split 48 / 16.
--
-- Every call's request is at most 128 KiB (modelmailbox.MaxRequestBytes) and
-- reserves one response limit of at most 256 KiB (MaxResponseBytes), so the
-- per-allocation byte bounds stay exactly the cap's worth of calls: 8 MiB in
-- and 16 MiB out (modelmailbox.MaxAllocationInputBytes and
-- MaxAllocationOutputBytes), and they never bind before the call bound does.
-- The work item budget (model_budgets: 128 calls, 16 MiB in, 32 MiB out)
-- already admits them and is unchanged.
--
-- A generation's step trace keeps the first steptrace.MaxSteps steps, the
-- launcher's step clamp, which follows the cap: the generation_trace check
-- (0056) admits up to 64 four-character steps instead of 48.
--
-- This only widens upper bounds of existing checks: every existing row
-- satisfies the narrower check and so the wider one, it adds no table,
-- column, role, grant or row, and no historical record changes meaning. A
-- configuration upgrade may apply it (see store.RelaxationMigrations).
-- Like every migration here it has no down migration: narrowing the checks
-- again would refuse rows recorded under the wider bounds.
ALTER TABLE model_allocations DROP CONSTRAINT model_allocations_max_calls_check;
ALTER TABLE model_allocations ADD CONSTRAINT model_allocations_max_calls_check
    CHECK (max_calls BETWEEN 1 AND 64);
ALTER TABLE model_allocations DROP CONSTRAINT model_allocations_max_input_bytes_check;
ALTER TABLE model_allocations ADD CONSTRAINT model_allocations_max_input_bytes_check
    CHECK (max_input_bytes BETWEEN 1 AND 8388608);
ALTER TABLE model_allocations DROP CONSTRAINT model_allocations_max_output_bytes_check;
ALTER TABLE model_allocations ADD CONSTRAINT model_allocations_max_output_bytes_check
    CHECK (max_output_bytes BETWEEN 1 AND 16777216);
ALTER TABLE model_calls DROP CONSTRAINT model_calls_sequence_check;
ALTER TABLE model_calls ADD CONSTRAINT model_calls_sequence_check
    CHECK (sequence BETWEEN 1 AND 64);
ALTER TABLE repair_model_budgets DROP CONSTRAINT repair_model_budgets_max_calls_check;
ALTER TABLE repair_model_budgets ADD CONSTRAINT repair_model_budgets_max_calls_check
    CHECK (max_calls BETWEEN 1 AND 64);
ALTER TABLE repair_model_budgets DROP CONSTRAINT repair_model_budgets_max_input_bytes_check;
ALTER TABLE repair_model_budgets ADD CONSTRAINT repair_model_budgets_max_input_bytes_check
    CHECK (max_input_bytes BETWEEN 1 AND 8388608);
ALTER TABLE repair_model_budgets DROP CONSTRAINT repair_model_budgets_max_output_bytes_check;
ALTER TABLE repair_model_budgets ADD CONSTRAINT repair_model_budgets_max_output_bytes_check
    CHECK (max_output_bytes BETWEEN 1 AND 16777216);
ALTER TABLE external_repair_model_budgets DROP CONSTRAINT external_repair_model_budgets_max_calls_check;
ALTER TABLE external_repair_model_budgets ADD CONSTRAINT external_repair_model_budgets_max_calls_check
    CHECK (max_calls BETWEEN 1 AND 64);
ALTER TABLE external_repair_model_budgets DROP CONSTRAINT external_repair_model_budgets_max_input_bytes_check;
ALTER TABLE external_repair_model_budgets ADD CONSTRAINT external_repair_model_budgets_max_input_bytes_check
    CHECK (max_input_bytes BETWEEN 1 AND 8388608);
ALTER TABLE external_repair_model_budgets DROP CONSTRAINT external_repair_model_budgets_max_output_bytes_check;
ALTER TABLE external_repair_model_budgets ADD CONSTRAINT external_repair_model_budgets_max_output_bytes_check
    CHECK (max_output_bytes BETWEEN 1 AND 16777216);
ALTER TABLE execution_candidates DROP CONSTRAINT execution_candidates_generation_trace_check;
ALTER TABLE execution_candidates ADD CONSTRAINT execution_candidates_generation_trace_check
    CHECK (generation_trace ~ '^(0|[1-9][0-9]{0,3}):(-|0|[1-9][0-9]?):([rlsqebho][kf][0-4][0-4]){0,64}$');
