-- The budget cause of a generation the syntax gate refused (issue #1865,
-- docs/operations/executor-failure-diagnostics.md#engine-budget-exits-30-and-31).
-- SCC checks its time and step budgets only between steps, so a budget can
-- end a generation in the middle of a multi-step edit and leave a changed
-- file that does not parse. The launcher's final syntax gate (issue #1831)
-- then replaced the budget's exit code (25 or 26) with 29, and the stop was
-- named generation-syntax: the budget, its cause, was lost. The launcher now
-- exits 30 for such a time-budget run and 31 for such a step-budget run
-- (candidate.TimeBudgetSyntaxExitCode and StepBudgetSyntaxExitCode). Like 29
-- neither is ever exported, captured or verified; the controller stops the
-- attempt as engine-budget-seconds or engine-budget-steps, and keeps the
-- first unparseable file's location with the observation as it does for 29.
--
-- This only relaxes constraints, as 0107 did: the syntax location check
-- admits a location for exit codes 30 and 31 as well as 29, and every
-- existing row satisfies it (no row has a location with another code). It
-- adds no table, column, role, grant or row, so configuration upgrades may
-- apply it (see store.RelaxationMigrations). A worker running against a
-- schema without it has the location refused for 30 and 31 and records the
-- observation without one, as for any diagnostic the store refuses.
ALTER TABLE execution_failures DROP CONSTRAINT execution_failures_syntax_check;
ALTER TABLE execution_failures ADD CONSTRAINT execution_failures_syntax_check
    CHECK ((syntax_path IS NULL) = (syntax_line IS NULL) AND (syntax_path IS NULL OR exit_code IN (29, 30, 31)));
