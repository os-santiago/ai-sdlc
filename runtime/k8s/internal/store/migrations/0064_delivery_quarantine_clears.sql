-- Delivery quarantine clears (docs/operations/delivery-controller.md, issue
-- #1069, epic #1048 B6). A quarantined delivery run (uncertain,
-- rollback-uncertain, recovery-failed) leaves its module's production
-- Deployment in a state nobody has confirmed, so the delivery controller
-- claims no further run of that module until an operator clears the
-- quarantine. A clear is one immutable row naming the quarantined run the
-- operator reviewed, who cleared it and why; it covers every quarantine of
-- the same repository and module that finished at or before that run. A
-- later succeeded run of the module also ends an older quarantine (it proved
-- production again), so quarantines recorded before this migration do not
-- block a module that has delivered since.
--
-- The table is created empty and no migration fills it. Only an installation
-- that enables delivery provisions the aisdlc_delivery_controller role and
-- its insert-only grant (store.deliveryPrivileges): the operator runs the
-- controller's clear-quarantine subcommand in its own pod, with its own
-- database identity. No role may update or delete a clear.
CREATE TABLE delivery_quarantine_clears (
    run_id text PRIMARY KEY REFERENCES delivery_runs(id),
    actor text NOT NULL CHECK (actor ~ '^[A-Za-z0-9][A-Za-z0-9._@-]{0,99}$'),
    note text NOT NULL CHECK (octet_length(note) BETWEEN 1 AND 500 AND note !~ '[[:cntrl:]]'),
    cleared_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
ALTER TABLE delivery_quarantine_clears ENABLE ROW LEVEL SECURITY;
ALTER TABLE delivery_quarantine_clears FORCE ROW LEVEL SECURITY;
CREATE POLICY delivery_quarantine_clear_reader ON delivery_quarantine_clears FOR SELECT USING (current_user = 'aisdlc_delivery_controller');
-- Only a finished quarantined run can be cleared; the time is the database
-- clock (cleared_at is not granted).
CREATE POLICY delivery_quarantine_clear_writer ON delivery_quarantine_clears FOR INSERT
    WITH CHECK (current_user = 'aisdlc_delivery_controller'
        AND EXISTS (SELECT 1 FROM delivery_runs r WHERE r.id = run_id AND r.state = 'quarantined'));
-- The read-only flow console observer (role provisioning grants exactly the
-- run and the time; store.flowConsoleColumns). The actor and the note are
-- never granted to it.
CREATE POLICY flow_console_reader ON delivery_quarantine_clears FOR SELECT USING (current_user = 'aisdlc_flow_console');
REVOKE ALL ON delivery_quarantine_clears FROM PUBLIC;
