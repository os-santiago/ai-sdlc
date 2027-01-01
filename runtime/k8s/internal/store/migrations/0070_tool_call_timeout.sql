-- The generator tool timeout state (issue #1194). This only relaxes a
-- constraint: the tool call state check admits one more finished state. It
-- adds no table, column, role, grant or row, so configuration upgrades may
-- apply it (see store.RelaxationMigrations).
--
-- A tool run whose PipelineRun the controller cancelled because the deadline
-- passed (the tool window, or the generation's remaining time) is journaled
-- as timeout instead of error, so the flow console can tell a run that did
-- not finish from one that failed for another reason. A timeout carries what
-- an error carries: at most the object names, never an outcome. A controller
-- running against a schema without this migration has the timeout refused
-- and journals the run as error, exactly as before.
ALTER TABLE tool_calls DROP CONSTRAINT tool_calls_state_check;
ALTER TABLE tool_calls ADD CONSTRAINT tool_calls_state_check
    CHECK (state IN ('started','passed','failed','error','abandoned','timeout'));
