-- Intake backoff resets (docs/operations/intake-backoff.md, issue #1108).
-- An incomplete intake scan keeps its cursor and backs off exponentially (up
-- to one hour). Once an operator has fixed the cause (for example restored
-- the cluster's egress), the intake's reset-backoff subcommand makes the
-- installed repository's cursor due now and clears its failure count. A
-- reset is one immutable row naming the cursor, who reset it, why, and the
-- backoff it replaced.
--
-- The table is created empty and no migration fills it. Role provisioning
-- grants the intake role SELECT and an insert of exactly the operator's
-- columns (store.intakePrivileges): the operator runs the subcommand in the
-- intake's own pod, with its own database identity. No role may update or
-- delete a reset, and no other role reads it. A reset references no other
-- table, so emptying the intake tables never depends on it; the subcommand
-- writes it in the same transaction as the cursor update it records.
CREATE TABLE intake_backoff_resets (
    id uuid PRIMARY KEY,
    repository text NOT NULL,
    config_digest text NOT NULL,
    actor text NOT NULL CHECK (actor ~ '^[A-Za-z0-9][A-Za-z0-9._@-]{0,99}$'),
    note text NOT NULL CHECK (octet_length(note) BETWEEN 1 AND 500 AND note !~ '[[:cntrl:]]'),
    failures_before integer NOT NULL CHECK (failures_before BETWEEN 0 AND 20),
    next_poll_before timestamptz NOT NULL,
    reset_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
ALTER TABLE intake_backoff_resets ENABLE ROW LEVEL SECURITY;
ALTER TABLE intake_backoff_resets FORCE ROW LEVEL SECURITY;
CREATE POLICY intake_backoff_reset_reader ON intake_backoff_resets FOR SELECT USING (current_user = 'aisdlc_intake');
CREATE POLICY intake_backoff_reset_writer ON intake_backoff_resets FOR INSERT WITH CHECK (current_user = 'aisdlc_intake');
REVOKE ALL ON intake_backoff_resets FROM PUBLIC;
