-- Model call cap 48 (#968): a generation allocation may now make up to 48
-- model calls instead of 32. Since the repair reserve (#955), the 32-call
-- maximum was split between the first attempt (24) and the repair (8), which
-- was too tight for medium Java changes. 48 calls split 36 / 12.
--
-- Every call's request is at most 128 KiB (modelmailbox.MaxRequestBytes) and
-- reserves one response limit of at most 256 KiB (MaxResponseBytes), so the
-- per-allocation byte bounds were exactly 32 calls' worth (4 MiB in, 8 MiB
-- out). They scale with the calls, to 6 MiB in and 12 MiB out
-- (modelmailbox.MaxAllocationInputBytes and MaxAllocationOutputBytes), so the
-- byte bounds never bind before the call bound does. The work item budget
-- (model_budgets: 128 calls, 16 MiB in, 32 MiB out) already admits them and
-- is unchanged.
--
-- This only widens upper bounds of existing checks: every existing row
-- satisfies the narrower check and so the wider one, it adds no table,
-- column, role, grant or row, and no historical record changes meaning. A
-- configuration upgrade may apply it (see store.RelaxationMigrations).
-- Like every migration here it has no down migration: narrowing the checks
-- again would refuse rows recorded under the wider bounds.
ALTER TABLE model_allocations DROP CONSTRAINT model_allocations_max_calls_check;
ALTER TABLE model_allocations ADD CONSTRAINT model_allocations_max_calls_check
    CHECK (max_calls BETWEEN 1 AND 48);
ALTER TABLE model_allocations DROP CONSTRAINT model_allocations_max_input_bytes_check;
ALTER TABLE model_allocations ADD CONSTRAINT model_allocations_max_input_bytes_check
    CHECK (max_input_bytes BETWEEN 1 AND 6291456);
ALTER TABLE model_allocations DROP CONSTRAINT model_allocations_max_output_bytes_check;
ALTER TABLE model_allocations ADD CONSTRAINT model_allocations_max_output_bytes_check
    CHECK (max_output_bytes BETWEEN 1 AND 12582912);
ALTER TABLE model_calls DROP CONSTRAINT model_calls_sequence_check;
ALTER TABLE model_calls ADD CONSTRAINT model_calls_sequence_check
    CHECK (sequence BETWEEN 1 AND 48);
ALTER TABLE repair_model_budgets DROP CONSTRAINT repair_model_budgets_max_calls_check;
ALTER TABLE repair_model_budgets ADD CONSTRAINT repair_model_budgets_max_calls_check
    CHECK (max_calls BETWEEN 1 AND 48);
ALTER TABLE repair_model_budgets DROP CONSTRAINT repair_model_budgets_max_input_bytes_check;
ALTER TABLE repair_model_budgets ADD CONSTRAINT repair_model_budgets_max_input_bytes_check
    CHECK (max_input_bytes BETWEEN 1 AND 6291456);
ALTER TABLE repair_model_budgets DROP CONSTRAINT repair_model_budgets_max_output_bytes_check;
ALTER TABLE repair_model_budgets ADD CONSTRAINT repair_model_budgets_max_output_bytes_check
    CHECK (max_output_bytes BETWEEN 1 AND 12582912);
ALTER TABLE external_repair_model_budgets DROP CONSTRAINT external_repair_model_budgets_max_calls_check;
ALTER TABLE external_repair_model_budgets ADD CONSTRAINT external_repair_model_budgets_max_calls_check
    CHECK (max_calls BETWEEN 1 AND 48);
ALTER TABLE external_repair_model_budgets DROP CONSTRAINT external_repair_model_budgets_max_input_bytes_check;
ALTER TABLE external_repair_model_budgets ADD CONSTRAINT external_repair_model_budgets_max_input_bytes_check
    CHECK (max_input_bytes BETWEEN 1 AND 6291456);
ALTER TABLE external_repair_model_budgets DROP CONSTRAINT external_repair_model_budgets_max_output_bytes_check;
ALTER TABLE external_repair_model_budgets ADD CONSTRAINT external_repair_model_budgets_max_output_bytes_check
    CHECK (max_output_bytes BETWEEN 1 AND 12582912);
