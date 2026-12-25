-- Repository connection state 'unbound' (issue #1757, stage S4,
-- docs/architecture/installation-modes.md §6.7, unbound primitives).
--
-- Until now an installation could leave a repository only by rebinding to
-- another one first: store.DisconnectRepository refuses unless the newest
-- connection record names a different repository. A disconnect-only
-- operation leaves the installation bound to no repository at all, with its
-- last policy kept in place but frozen and the intake and every delivery
-- Deployment scaled to zero (chart value runtime.unbound). That end state is
-- recorded by one more row state, 'unbound', written only by
-- store.UnbindRepository in the maintenance transaction that ends the
-- repository's work. The row names the repository it left and the frozen
-- policy revision, so a later connect or restore knows what was parked.
--
-- This only relaxes constraints: the state check admits one more value, and
-- every existing row satisfies it (no row has the new value). It adds no
-- table, column, role, grant or row, and the table stays append-only with
-- row security forced and no component policy, so configuration upgrades
-- may apply it (see store.RelaxationMigrations).
ALTER TABLE repository_connections DROP CONSTRAINT repository_connections_state_check;
ALTER TABLE repository_connections ADD CONSTRAINT repository_connections_state_check
    CHECK (state IN ('connected', 'disconnected', 'unbound'));
