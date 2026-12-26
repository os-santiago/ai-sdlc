-- Repository allowlist revisions (issue #1757 S1,
-- docs/architecture/installation-modes.md#68-repository-allowlist-store-1757-s1).
--
-- The operator allowlist names the repositories, beyond the built-in default
-- (the home repository and the ai-sdlc-eval-* rule), that an installation may
-- connect to, each pinned to its project manifest digest and an optional
-- delivery grant. Each change is one immutable revision: the whole public
-- document (format ai-sdlc.repository-allowlist/v1, canonical JSON of at most
-- 32 KiB: no credential, token, URL or model content), its SHA-256 digest,
-- the digest of the revision it replaces (64 zeros for the first one), who
-- made the change (gh:<login>), why, and when. The revisions form a hash
-- chain: tampering with an earlier document breaks the digest of that row or
-- the link of the next one. That is tamper evidence, not forgery resistance:
-- an identity that can disable the triggers below can also rewrite the chain.
--
-- The table is created empty and no migration fills it; an empty chain means
-- the built-in default only. It is written only by the maintenance identity
-- (the migrator's database owner, which bypasses row security) through
-- store.RecordRepositoryAllowlist, which compares and swaps on the head
-- digest. Row security is forced and no policy admits a component role, so
-- no component role reads or writes it, and role provisioning grants none.
-- The immutability trigger keeps it append-only for every role, the owner
-- included, and the chain trigger admits a row only as the next revision of
-- the current head, so even the maintenance identity cannot fork or rewind
-- the chain through an INSERT.
CREATE TABLE repository_allowlist_revisions (
    revision bigint PRIMARY KEY CHECK (revision >= 1),
    document text NOT NULL CHECK (octet_length(document) BETWEEN 2 AND 32768 AND document !~ '[[:cntrl:]]'
        AND (document::jsonb)->>'version' = 'ai-sdlc.repository-allowlist/v1'),
    digest text NOT NULL CHECK (digest ~ '^[a-f0-9]{64}$' AND digest = encode(sha256(convert_to(document, 'UTF8')), 'hex')),
    previous_digest text NOT NULL CHECK (previous_digest ~ '^[a-f0-9]{64}$'),
    actor text NOT NULL CHECK (actor ~ '^gh:[A-Za-z0-9][A-Za-z0-9-]{0,38}$'),
    reason text NOT NULL CHECK (octet_length(reason) BETWEEN 1 AND 500 AND reason !~ '[[:cntrl:]]'),
    at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CHECK ((revision = 1) = (previous_digest = repeat('0', 64)))
);
ALTER TABLE repository_allowlist_revisions ENABLE ROW LEVEL SECURITY;
ALTER TABLE repository_allowlist_revisions FORCE ROW LEVEL SECURITY;
REVOKE ALL ON repository_allowlist_revisions FROM PUBLIC;

CREATE FUNCTION repository_allowlist_revision_immutable() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    RAISE EXCEPTION 'a repository allowlist revision is immutable';
END $$;
CREATE TRIGGER repository_allowlist_revision_immutable BEFORE UPDATE OR DELETE ON repository_allowlist_revisions
    FOR EACH ROW EXECUTE FUNCTION repository_allowlist_revision_immutable();
REVOKE ALL ON FUNCTION repository_allowlist_revision_immutable() FROM PUBLIC;

-- A revision extends the chain head: it is the next revision number and
-- names the head's digest (64 zeros on an empty chain). Two concurrent
-- writers that read the same head collide on the primary key.
CREATE FUNCTION repository_allowlist_revision_chain() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    head_revision bigint := 0;
    head_digest text := repeat('0', 64);
BEGIN
    SELECT r.revision, r.digest INTO head_revision, head_digest FROM public.repository_allowlist_revisions r ORDER BY r.revision DESC LIMIT 1;
    IF NOT FOUND THEN
        head_revision := 0;
        head_digest := repeat('0', 64);
    END IF;
    IF NEW.revision <> head_revision + 1 OR NEW.previous_digest <> head_digest THEN
        RAISE EXCEPTION 'a repository allowlist revision must extend the chain head';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER repository_allowlist_revision_chain BEFORE INSERT ON repository_allowlist_revisions
    FOR EACH ROW EXECUTE FUNCTION repository_allowlist_revision_chain();
REVOKE ALL ON FUNCTION repository_allowlist_revision_chain() FROM PUBLIC;
