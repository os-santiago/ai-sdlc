-- Guards for the dependency disposition record (issue #1806, the #1796
-- delta audit of #1732 stage 3 part 2a). 0102 stays as applied.
--
-- 1. A summary or a run name only with a verdict. The worker may write
--    summary and pipeline_run (its column grants), and the transition
--    trigger's observe shortcut admits a same-state write that leaves the
--    lease, claim, verdict and release untouched: a running row, even under
--    a lapsed lease, could otherwise carry evidence no verdict stands
--    behind. The worker writes both with the verdict (DecideDisposition).
--
-- 2. History is never deleted. dependency_dispositions records why an issue
--    was held, released or never dispatched, and disposition_feedback the
--    comment it was sent; no component deletes either (row security has no
--    DELETE policy). A BEFORE DELETE row trigger and a BEFORE TRUNCATE
--    statement trigger refuse both statements for every role, the owner
--    included. As for 0100, an identity that can disable triggers (the
--    owner, with ALTER TABLE) can still rewrite them: this closes the plain
--    statements, it is not forgery resistance.
--
-- It adds no table, column, role, grant, policy or row, and only refuses
-- writes no component issues, so configuration upgrades may apply it (see
-- store.DispositionGuardMigrations).
ALTER TABLE dependency_dispositions ADD CONSTRAINT dependency_dispositions_summary_needs_verdict
    CHECK (verdict <> '' OR (summary = '{}'::jsonb AND pipeline_run IS NULL));

CREATE FUNCTION dependency_disposition_history() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    RAISE EXCEPTION 'dependency disposition history is never deleted';
END $$;
REVOKE ALL ON FUNCTION dependency_disposition_history() FROM PUBLIC;
CREATE TRIGGER dependency_disposition_no_delete BEFORE DELETE ON dependency_dispositions
    FOR EACH ROW EXECUTE FUNCTION dependency_disposition_history();
CREATE TRIGGER dependency_disposition_no_truncate BEFORE TRUNCATE ON dependency_dispositions
    FOR EACH STATEMENT EXECUTE FUNCTION dependency_disposition_history();
CREATE TRIGGER disposition_feedback_no_delete BEFORE DELETE ON disposition_feedback
    FOR EACH ROW EXECUTE FUNCTION dependency_disposition_history();
CREATE TRIGGER disposition_feedback_no_truncate BEFORE TRUNCATE ON disposition_feedback
    FOR EACH STATEMENT EXECUTE FUNCTION dependency_disposition_history();
