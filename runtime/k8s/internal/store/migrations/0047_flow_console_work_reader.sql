-- Read-only flow console observer, generator tool calls and external review
-- repair (docs/operations/flow-console.md). Like 0039, these SELECT-only
-- policies admit the observer role to rows of tables that force row
-- security; they grant nothing by themselves. Role provisioning grants the
-- role column SELECT on state, count, lineage-identifier and time columns only
-- (store.flowConsoleColumns): never a request or summary digest, PipelineRun
-- or ConfigMap name, revision, tree, review item, comment ID, reply body
-- digest or child payload (the opaque thread ID only keys event ids). No table, column, role, grant or row is
-- added, so a configuration upgrade may apply this file (see
-- store.RelaxationMigrations).
CREATE POLICY flow_console_reader ON tool_calls FOR SELECT USING (current_user='aisdlc_flow_console');
CREATE POLICY flow_console_reader ON external_review_rounds FOR SELECT USING (current_user='aisdlc_flow_console');
CREATE POLICY flow_console_reader ON external_review_replies FOR SELECT USING (current_user='aisdlc_flow_console');
CREATE POLICY flow_console_reader ON external_repair_executions FOR SELECT USING (current_user='aisdlc_flow_console');
