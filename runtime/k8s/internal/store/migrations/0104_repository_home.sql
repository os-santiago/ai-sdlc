-- The installation's home repository as a database record (issue #1757,
-- stage S8a; design v1 comment 8090646303 with v1.1-v1.3,
-- docs/architecture/installation-modes.md §6.12).
--
-- Until now the home repository was recorded only in the operator's local
-- state (repository-home.json), so editing that file, or the configuration
-- once the file was gone, changed which repositories were built-in. Here the
-- home is an append-only hash chain with an epoch:
--   - repository_home_revisions: epoch 1 is the genesis (store.RecordHomeGenesis);
--     each later epoch is one `repository set-home` (store.SetRepositoryHome).
--     A revision names the repository, its kind, the set-home plan it
--     completes (none for the genesis), the digest of the configuration's
--     home-only options (audit only), the connection row that shows the
--     repository served (none for a genesis before any connection record),
--     the previous revision's digest (64 zeros for the genesis), who and why.
--     Its digest covers every one of those columns, so editing an earlier
--     row breaks that row's digest or the next row's link. That is tamper
--     evidence, not forgery resistance, as for the allowlist (0098);
--   - repository_home_plans: the fencing token of `repository set-home`, as
--     repository_connect_plans (0101) is for `repository connect`. A plan is
--     registered active, naming the head it starts from and the connected
--     row of its target; store.AbortHomePlan moves it to aborted;
--     store.SetRepositoryHome moves it to done in the transaction that
--     appends its revision. It never returns to active.
--
-- A set-home plan and a connect plan never run together: the triggers below
-- refuse to register either while the other kind is active (design v1.1
-- C6), so neither can record against a binding the other is changing.
--
-- Only the maintenance identity writes either table (the migrator's database
-- owner, which bypasses row security), inside maintenanceTx. Row security is
-- forced, no policy admits a component role and role provisioning grants
-- none. The triggers apply to every role, the owner included: revisions are
-- immutable and only extend the chain head; plans only move active ->
-- aborted or active -> done; neither table can be truncated. The connection
-- ids carry no foreign key, for the reason 0101 gives (repository_connections
-- is guarded against TRUNCATE, which a reference check would pre-empt); the
-- store writes only ids it read in the same transaction. Neither table holds
-- a credential, token, URL or model content.
CREATE TABLE repository_home_revisions (
    epoch bigint PRIMARY KEY CHECK (epoch >= 1),
    repository text NOT NULL CHECK (repository ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}$'),
    kind text NOT NULL CHECK (kind IN ('genesis', 'set-home')),
    plan_digest text CHECK (plan_digest ~ '^[a-f0-9]{64}$'),
    options_digest text NOT NULL CHECK (options_digest ~ '^[a-f0-9]{64}$'),
    connection_id uuid,
    previous_digest text NOT NULL CHECK (previous_digest ~ '^[a-f0-9]{64}$'),
    digest text NOT NULL CHECK (digest ~ '^[a-f0-9]{64}$'),
    actor text NOT NULL CHECK (actor ~ '^gh:[A-Za-z0-9][A-Za-z0-9-]{0,38}$'),
    reason text NOT NULL CHECK (octet_length(reason) BETWEEN 1 AND 500 AND reason !~ '[[:cntrl:]]'),
    at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CHECK ((epoch = 1) = (kind = 'genesis')),
    CHECK ((kind = 'genesis') = (plan_digest IS NULL)),
    CHECK ((epoch = 1) = (previous_digest = repeat('0', 64))),
    CHECK (kind = 'genesis' OR connection_id IS NOT NULL),
    -- The digest covers every column but at, one value per line.
    CONSTRAINT repository_home_revisions_digest CHECK (digest = encode(sha256(convert_to(concat_ws(E'\n', 'ai-sdlc.repository-home/v1', epoch::text, repository, kind,
        COALESCE(plan_digest, ''), options_digest, COALESCE(connection_id::text, ''), previous_digest, actor, reason), 'UTF8')), 'hex'))
);
ALTER TABLE repository_home_revisions ENABLE ROW LEVEL SECURITY;
ALTER TABLE repository_home_revisions FORCE ROW LEVEL SECURITY;
REVOKE ALL ON repository_home_revisions FROM PUBLIC;

CREATE TABLE repository_home_plans (
    plan_digest text PRIMARY KEY CHECK (plan_digest ~ '^[a-f0-9]{64}$'),
    source_home text NOT NULL CHECK (source_home ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}$'),
    target text NOT NULL CHECK (target ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}$'),
    head_digest text NOT NULL CHECK (head_digest ~ '^[a-f0-9]{64}$'),
    connection_id uuid NOT NULL,
    state text NOT NULL CHECK (state IN ('active', 'aborted', 'done')),
    home_epoch bigint,
    actor text NOT NULL CHECK (actor ~ '^gh:[A-Za-z0-9][A-Za-z0-9-]{0,38}$'),
    reason text NOT NULL CHECK (octet_length(reason) BETWEEN 1 AND 500 AND reason !~ '[[:cntrl:]]'),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CHECK ((state = 'done') = (home_epoch IS NOT NULL)),
    CHECK (lower(source_home) <> lower(target))
);
CREATE UNIQUE INDEX repository_home_plans_one_active ON repository_home_plans ((true)) WHERE state = 'active';
ALTER TABLE repository_home_plans ENABLE ROW LEVEL SECURITY;
ALTER TABLE repository_home_plans FORCE ROW LEVEL SECURITY;
REVOKE ALL ON repository_home_plans FROM PUBLIC;

CREATE FUNCTION repository_home_revision_immutable() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    RAISE EXCEPTION 'a repository home revision is immutable';
END $$;
CREATE TRIGGER repository_home_revision_immutable BEFORE UPDATE OR DELETE ON repository_home_revisions
    FOR EACH ROW EXECUTE FUNCTION repository_home_revision_immutable();
CREATE TRIGGER repository_home_revision_no_truncate BEFORE TRUNCATE ON repository_home_revisions
    FOR EACH STATEMENT EXECUTE FUNCTION repository_home_revision_immutable();
REVOKE ALL ON FUNCTION repository_home_revision_immutable() FROM PUBLIC;

-- A revision extends the chain head. The genesis needs an empty chain, no
-- active connect plan, and either no connection record at all (a never
-- rotated installation) or, as its connection, the newest
-- connected-or-unbound record: connected and naming the repository. A
-- set-home revision completes the active plan that names it: the same
-- target, connection and head.
CREATE FUNCTION repository_home_revision_chain() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    head_epoch bigint := 0;
    head_digest text := repeat('0', 64);
    newest_id uuid;
    newest_state text;
    newest_repository text;
BEGIN
    SELECT r.epoch, r.digest INTO head_epoch, head_digest FROM public.repository_home_revisions r ORDER BY r.epoch DESC LIMIT 1;
    IF NOT FOUND THEN
        head_epoch := 0;
        head_digest := repeat('0', 64);
    END IF;
    IF NEW.epoch <> head_epoch + 1 OR NEW.previous_digest <> head_digest THEN
        RAISE EXCEPTION 'a repository home revision must extend the chain head';
    END IF;
    IF EXISTS (SELECT 1 FROM public.repository_connect_plans WHERE state = 'active') THEN
        RAISE EXCEPTION 'a repository home revision is refused while a repository connect plan is active';
    END IF;
    SELECT c.id, c.state, c.repository INTO newest_id, newest_state, newest_repository FROM public.repository_connections c
        WHERE c.state IN ('connected', 'unbound') ORDER BY c.at DESC, c.id DESC LIMIT 1;
    IF NEW.kind = 'genesis' THEN
        IF NEW.connection_id IS NULL THEN
            IF EXISTS (SELECT 1 FROM public.repository_connections) THEN
                RAISE EXCEPTION 'a repository home genesis without a connection needs no connection record';
            END IF;
        ELSIF newest_id IS DISTINCT FROM NEW.connection_id OR newest_state <> 'connected'
            OR lower(newest_repository) <> lower(NEW.repository) THEN
            RAISE EXCEPTION 'a repository home genesis names the newest connection record, connected to its repository';
        END IF;
        RETURN NEW;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM public.repository_home_plans p WHERE p.plan_digest = NEW.plan_digest AND p.state = 'active'
                   AND lower(p.target) = lower(NEW.repository) AND p.connection_id = NEW.connection_id
                   AND p.head_digest = NEW.previous_digest) THEN
        RAISE EXCEPTION 'a repository home revision completes the active set-home plan that names it';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER repository_home_revision_chain BEFORE INSERT ON repository_home_revisions
    FOR EACH ROW EXECUTE FUNCTION repository_home_revision_chain();
REVOKE ALL ON FUNCTION repository_home_revision_chain() FROM PUBLIC;

-- A plan is registered active from the current head, naming its source home
-- (the head's repository) and a connected record of its target, while no
-- connect plan is active. It moves once: to aborted, or to done naming the
-- revision of its own plan digest and target.
CREATE FUNCTION repository_home_plan_transition() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    head_repository text;
    head_digest text;
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.state <> 'active' THEN
            RAISE EXCEPTION 'a repository set-home plan is registered active';
        END IF;
        SELECT r.repository, r.digest INTO head_repository, head_digest FROM public.repository_home_revisions r ORDER BY r.epoch DESC LIMIT 1;
        IF NOT FOUND OR NEW.head_digest <> head_digest OR lower(NEW.source_home) <> lower(head_repository) THEN
            RAISE EXCEPTION 'a repository set-home plan starts from the home chain head';
        END IF;
        IF NOT EXISTS (SELECT 1 FROM public.repository_connections c WHERE c.id = NEW.connection_id
                       AND c.state = 'connected' AND lower(c.repository) = lower(NEW.target)) THEN
            RAISE EXCEPTION 'a repository set-home plan names a connected record of its target';
        END IF;
        IF EXISTS (SELECT 1 FROM public.repository_connect_plans WHERE state = 'active') THEN
            RAISE EXCEPTION 'a repository set-home plan is refused while a repository connect plan is active';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.state = 'active' AND NEW.state IN ('aborted', 'done')
        AND NEW.plan_digest = OLD.plan_digest AND NEW.source_home = OLD.source_home AND NEW.target = OLD.target
        AND NEW.head_digest = OLD.head_digest AND NEW.connection_id = OLD.connection_id
        AND NEW.actor = OLD.actor AND NEW.reason = OLD.reason AND NEW.created_at = OLD.created_at
        AND NEW.updated_at >= OLD.updated_at
        AND (NEW.state <> 'done' OR EXISTS (SELECT 1 FROM public.repository_home_revisions r WHERE r.epoch = NEW.home_epoch
                                            AND r.plan_digest = NEW.plan_digest AND lower(r.repository) = lower(NEW.target))) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'a repository set-home plan only moves from active to aborted or done';
END $$;
CREATE TRIGGER repository_home_plan_transition BEFORE INSERT OR UPDATE OR DELETE ON repository_home_plans
    FOR EACH ROW EXECUTE FUNCTION repository_home_plan_transition();
CREATE TRIGGER repository_home_plan_no_truncate BEFORE TRUNCATE ON repository_home_plans
    FOR EACH STATEMENT EXECUTE FUNCTION repository_home_plan_transition();
REVOKE ALL ON FUNCTION repository_home_plan_transition() FROM PUBLIC;

-- The reverse of the exclusion: no connect plan is registered while a
-- set-home plan is active (0101's own transition trigger is unchanged).
CREATE FUNCTION repository_connect_plan_home_exclusion() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.repository_home_plans WHERE state = 'active') THEN
        RAISE EXCEPTION 'a repository connect plan is refused while a repository set-home plan is active';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER repository_connect_plan_home_exclusion BEFORE INSERT ON repository_connect_plans
    FOR EACH ROW EXECUTE FUNCTION repository_connect_plan_home_exclusion();
REVOKE ALL ON FUNCTION repository_connect_plan_home_exclusion() FROM PUBLIC;
