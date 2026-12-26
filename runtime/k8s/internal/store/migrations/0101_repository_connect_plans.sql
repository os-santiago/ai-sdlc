-- Repository connect plans: the database fencing token of `repository
-- connect` (issue #1757, stage S7a; design v4 §2.7 and v5,
-- docs/architecture/installation-modes.md §6.10).
--
-- An unbound installation (0099) serves no repository until a connect
-- binds one again. The connect runs on the operator's machine in phases
-- (mark, credentials, identities, upgrade, record, verify), and a process
-- can stall between them. The cluster marker it writes is only advisory,
-- so the decision whether a plan may still record its connection is made
-- here, atomically with the record:
--   - store.RegisterConnectPlan inserts the plan 'active'. It names the
--     unbound connection row it starts from: the newest connected-or-unbound
--     row, in state unbound, naming the parked repository. At most one plan
--     is active;
--   - store.AbortConnectPlan (rollback, abandon, clear-marker) moves an
--     active plan to 'aborted';
--   - store.ConnectRepository moves an active plan to 'connected' in the
--     transaction that writes its connected row, which it names. It refuses
--     every plan that is not active.
--
-- A plan therefore leaves 'active' once, and never returns to it: a
-- recovery that aborted a plan cannot be overtaken by the stalled process
-- recording it. Each row holds the plan digest, the two repositories,
-- whether the plan restores the parked repository, the connection rows it
-- starts from and ends with, who registered it and why, and when. It holds
-- no credential, token, URL or model content.
--
-- As for repository_connections (0092), only the maintenance identity
-- writes it (the migrator's database owner, which bypasses row security),
-- inside maintenanceTx. Row security is forced and no policy admits a
-- component role, and role provisioning grants none. The triggers allow
-- exactly the transitions above for every role, the owner included: a row
-- is inserted active, naming an unbound connection row of its source;
-- only its state, connection and update time change, and a move to
-- connected names a connected row carrying the plan's reason; it is never
-- deleted or truncated. The two connection ids carry no
-- foreign key: repository_connections is append-only and guarded against
-- TRUNCATE (0100), and a foreign key would make its guard unreachable (a
-- TRUNCATE would then be refused by the reference check first); the store
-- writes only ids it read in the same transaction.
CREATE TABLE repository_connect_plans (
    plan_digest text PRIMARY KEY CHECK (plan_digest ~ '^[a-f0-9]{64}$'),
    source text NOT NULL CHECK (source ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}$'),
    target text NOT NULL CHECK (target ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}$'),
    restore boolean NOT NULL,
    unbound_connection_id uuid NOT NULL,
    state text NOT NULL CHECK (state IN ('active', 'aborted', 'connected')),
    connection_id uuid,
    actor text NOT NULL CHECK (actor ~ '^[A-Za-z0-9][A-Za-z0-9._@-]{0,99}$'),
    reason text NOT NULL CHECK (octet_length(reason) BETWEEN 1 AND 500 AND reason !~ '[[:cntrl:]]'),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CHECK ((state = 'connected') = (connection_id IS NOT NULL)),
    CHECK (restore = (lower(source) = lower(target)))
);
CREATE UNIQUE INDEX repository_connect_plans_one_active ON repository_connect_plans ((true)) WHERE state = 'active';
ALTER TABLE repository_connect_plans ENABLE ROW LEVEL SECURITY;
ALTER TABLE repository_connect_plans FORCE ROW LEVEL SECURITY;
REVOKE ALL ON repository_connect_plans FROM PUBLIC;

CREATE FUNCTION repository_connect_plan_transition() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.state <> 'active' THEN
            RAISE EXCEPTION 'a repository connect plan is registered active';
        END IF;
        -- It starts from an unbound record naming its source.
        IF NOT EXISTS (SELECT 1 FROM public.repository_connections c WHERE c.id = NEW.unbound_connection_id
                       AND c.state = 'unbound' AND lower(c.repository) = lower(NEW.source)) THEN
            RAISE EXCEPTION 'a repository connect plan starts from an unbound record naming its source';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.state = 'active' AND NEW.state IN ('aborted', 'connected')
        AND NEW.plan_digest = OLD.plan_digest AND NEW.source = OLD.source AND NEW.target = OLD.target
        AND NEW.restore = OLD.restore AND NEW.unbound_connection_id = OLD.unbound_connection_id
        AND NEW.actor = OLD.actor AND NEW.reason = OLD.reason AND NEW.created_at = OLD.created_at
        AND NEW.updated_at >= OLD.updated_at
        -- A plan connects naming a connected record of its own reason.
        AND (NEW.state <> 'connected' OR EXISTS (SELECT 1 FROM public.repository_connections c
                                                 WHERE c.id = NEW.connection_id AND c.state = 'connected'
                                                 AND c.reason = NEW.reason)) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'a repository connect plan only moves from active to aborted or connected';
END $$;
CREATE TRIGGER repository_connect_plan_transition BEFORE INSERT OR UPDATE OR DELETE ON repository_connect_plans
    FOR EACH ROW EXECUTE FUNCTION repository_connect_plan_transition();
CREATE TRIGGER repository_connect_plan_no_truncate BEFORE TRUNCATE ON repository_connect_plans
    FOR EACH STATEMENT EXECUTE FUNCTION repository_connect_plan_transition();
REVOKE ALL ON FUNCTION repository_connect_plan_transition() FROM PUBLIC;
