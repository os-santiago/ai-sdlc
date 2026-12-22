-- Repository connections (issue #1641, epic #1639,
-- docs/operations/merge-controller.md#repository-scope).
--
-- An installation serves one repository at a time, but an audited rotation
-- (epic #1639 v1) disconnects it from its home repository, connects it to an
-- evaluation repository and returns, keeping the database. Each connection
-- change is one immutable row: the repository, whether it was connected or
-- disconnected, the binding it names (the signed authority policy's revision,
-- the project manifest digest and the intake configuration digest, each a
-- public SHA-256 digest), who made the change, why, and when. It holds no
-- credential, token, URL or model content.
--
-- The table is created empty and no migration fills it. It is written only
-- by the maintenance identity (the migrator's database owner, which bypasses
-- row security) through store.RecordRepositoryConnection and
-- store.DisconnectRepository, in the transaction that makes the change it
-- records. Row security is forced and no policy admits a component role, so
-- no component role reads or writes it, and role provisioning grants none.
-- The trigger keeps it append-only for every role, the owner included: a
-- recorded change is never updated or deleted.
CREATE TABLE repository_connections (
    id uuid PRIMARY KEY,
    repository text NOT NULL CHECK (repository ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}$'),
    state text NOT NULL CHECK (state IN ('connected', 'disconnected')),
    authority_revision text NOT NULL CHECK (authority_revision ~ '^[a-f0-9]{64}$'),
    project_sha256 text NOT NULL CHECK (project_sha256 ~ '^[a-f0-9]{64}$'),
    intake_digest text NOT NULL CHECK (intake_digest ~ '^[a-f0-9]{64}$'),
    actor text NOT NULL CHECK (actor ~ '^[A-Za-z0-9][A-Za-z0-9._@-]{0,99}$'),
    reason text NOT NULL CHECK (octet_length(reason) BETWEEN 1 AND 500 AND reason !~ '[[:cntrl:]]'),
    at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX repository_connections_latest ON repository_connections(repository, at DESC);
ALTER TABLE repository_connections ENABLE ROW LEVEL SECURITY;
ALTER TABLE repository_connections FORCE ROW LEVEL SECURITY;
REVOKE ALL ON repository_connections FROM PUBLIC;

CREATE FUNCTION repository_connection_immutable() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    RAISE EXCEPTION 'a repository connection record is immutable';
END $$;
CREATE TRIGGER repository_connection_immutable BEFORE UPDATE OR DELETE ON repository_connections
    FOR EACH ROW EXECUTE FUNCTION repository_connection_immutable();
REVOKE ALL ON FUNCTION repository_connection_immutable() FROM PUBLIC;

-- Disconnecting a repository terminally stops its queued generations with
-- the stop reason 'repository-disconnected' (store.DisconnectRepository).
-- The check only admits one more value; every existing row satisfies it.
ALTER TABLE execution_requests DROP CONSTRAINT execution_requests_stop_reason_check;
ALTER TABLE execution_requests ADD CONSTRAINT execution_requests_stop_reason_check
    CHECK (stop_reason IN ('', 'aborted', 'expired', 'authority-revoked', 'uncertain', 'candidate-captured',
        'capture-lifecycle', 'capture-export-size', 'capture-bundle', 'capture-prepared-input', 'capture-claim-lapsed',
        'capture-timeout', 'capture-canceled', 'capture-proof-phase', 'capture-no-change', 'capture-repair-unchanged-tree',
        'capture-external-review-declaration', 'capture-external-review-scope', 'capture-delta-build', 'capture-store',
        'capture-internal', 'repository-disconnected'));
