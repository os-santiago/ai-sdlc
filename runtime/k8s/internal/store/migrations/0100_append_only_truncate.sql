-- TRUNCATE guards for the append-only repository records (issue #1757, the
-- S1 carry-over; docs/architecture/installation-modes.md §6.8).
--
-- repository_connections (0092) and the repository_allowlist_revisions hash
-- chain (0098) are append-only through BEFORE UPDATE OR DELETE row triggers,
-- but a row trigger never fires for TRUNCATE: the table owner (the
-- maintenance identity) could still empty either table in one statement,
-- erasing the connection history or resetting the allowlist chain to its
-- built-in default with no revision recorded. A statement-level BEFORE
-- TRUNCATE trigger on each table refuses it for every role, the owner
-- included, with the same immutability function and message as the row
-- trigger. As before, an identity that can disable triggers (the owner,
-- with ALTER TABLE) can still rewrite either table: this closes the one
-- statement that bypassed the triggers, it is not forgery resistance.
--
-- It adds no table, column, role, grant, policy or row, and no component
-- truncates either table (only the maintenance identity writes them, and
-- never by TRUNCATE), so configuration upgrades may apply it (see
-- store.AppendOnlyGuardMigrations).
CREATE TRIGGER repository_connection_no_truncate BEFORE TRUNCATE ON repository_connections
    FOR EACH STATEMENT EXECUTE FUNCTION repository_connection_immutable();
CREATE TRIGGER repository_allowlist_revision_no_truncate BEFORE TRUNCATE ON repository_allowlist_revisions
    FOR EACH STATEMENT EXECUTE FUNCTION repository_allowlist_revision_immutable();
