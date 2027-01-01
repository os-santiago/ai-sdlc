-- Delivery failure drills (docs/operations/delivery-controller.md#failure-drill,
-- issue #1094, epic #1048 B5). A failure drill proves the automatic rollback
-- path on a real installation without breaking the product by hand. An
-- operator arms a one-shot drill for a module with the controller's
-- arm-drill subcommand, run in the controller's own pod with its own
-- database identity: one immutable delivery_drills row (repository, module,
-- kind 'smoke', actor, note, database time, an expiry at most seven days
-- later).
--
-- The next run of that module whose real production smoke checks pass, before
-- the drill expires, consumes it: under its live claim, in one transaction,
-- the controller records one immutable delivery_drill_uses row (the drill and
-- the run, each at most once) and the effect 'drill', failed with the
-- diagnostic 'drill-smoke-failed'. It then takes the real, bounded rollback
-- (the patch back to the previous image by digest, its rollout and real smoke
-- checks against the restored revision) and ends the run with the cause
-- 'drill-smoke-failed' (reason rolled-back, or rollback-uncertain /
-- recovery-failed when the rollback itself fails, which quarantines the
-- module as any rollback failure does).
--
-- The journal itself keeps a drill honest: the real smoke effect keeps its
-- real outcome; a drill is used only by a live claimed run at
-- production-verify whose smoke effect succeeded and that has no soak,
-- rollback or drill effect yet (a real smoke failure always wins: it ends the
-- run first and the drill stays armed); a drill effect exists only with a
-- use; it never succeeds; the cause 'drill-smoke-failed' needs a failed drill
-- effect, a run with a failed drill effect ends with no other cause, and a
-- drilled run never succeeds.
--
-- This is not only a relaxation: it adds two tables with their owner
-- policies and three triggers, plus (through role provisioning, only when the
-- installation enables delivery) the delivery controller's insert-only
-- grants (store.DeliveryDrillMigrations). The flow console is granted
-- nothing new: it reads the drill from the effect and the run cause it
-- already reads. Every existing row keeps its meaning: no existing effect is
-- of kind 'drill' and no run has the new cause.
ALTER TABLE delivery_effects DROP CONSTRAINT delivery_effects_kind_check;
ALTER TABLE delivery_effects ADD CONSTRAINT delivery_effects_kind_check
    CHECK (kind IN ('pipeline-run', 'release', 'patch', 'rollout', 'smoke', 'rollback', 'recovery',
        'dependency-refresh', 'dependency-refresh-browser', 'soak', 'approval', 'drill'));
ALTER TABLE delivery_effects DROP CONSTRAINT delivery_effects_diagnostic_check;
ALTER TABLE delivery_effects ADD CONSTRAINT delivery_effects_diagnostic_check
    CHECK (diagnostic IN ('', 'build-failed', 'build-timeout', 'image-push-failed', 'registry-unavailable', 'digest-mismatch',
        'revision-mismatch', 'patch-precondition', 'patch-failed', 'rollout-timeout', 'rollout-failed', 'smoke-failed',
        'dependency-refresh-failed', 'dependency-refresh-timeout', 'soak-smoke-failed', 'soak-restart', 'soak-unready',
        'approval-expired', 'drill-smoke-failed'));
-- A drill effect is open or failed with its own diagnostic, which no other
-- effect carries.
ALTER TABLE delivery_effects ADD CONSTRAINT delivery_effects_drill_check
    CHECK ((kind = 'drill' AND outcome IN ('', 'failed') AND diagnostic IN ('', 'drill-smoke-failed'))
        OR (kind <> 'drill' AND diagnostic <> 'drill-smoke-failed'));
ALTER TABLE delivery_runs DROP CONSTRAINT delivery_runs_cause_check;
ALTER TABLE delivery_runs ADD CONSTRAINT delivery_runs_cause_check
    CHECK (cause IN ('', 'rollout-timeout', 'rollout-failed', 'smoke-failed', 'soak-smoke-failed', 'soak-restart', 'soak-unready',
        'drill-smoke-failed'));

CREATE TABLE delivery_drills (
    id uuid PRIMARY KEY,
    repository text NOT NULL CHECK (repository ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}$'),
    module text NOT NULL CHECK (module ~ '^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$'),
    kind text NOT NULL CHECK (kind = 'smoke'),
    actor text NOT NULL CHECK (actor ~ '^[A-Za-z0-9][A-Za-z0-9._@-]{0,99}$'),
    note text NOT NULL CHECK (octet_length(note) BETWEEN 1 AND 500 AND note !~ '[[:cntrl:]]'),
    -- The arming statement's start: store.ArmDeliveryDrill computes
    -- expires_at from the same instant, so the maximum expiry is exact.
    armed_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    expires_at timestamptz NOT NULL,
    CHECK (expires_at > armed_at AND expires_at - armed_at <= interval '7 days')
);
CREATE INDEX delivery_drills_module ON delivery_drills (repository, module, armed_at);
ALTER TABLE delivery_drills ENABLE ROW LEVEL SECURITY;
ALTER TABLE delivery_drills FORCE ROW LEVEL SECURITY;
CREATE POLICY delivery_drill_reader ON delivery_drills FOR SELECT USING (current_user = 'aisdlc_delivery_controller');
REVOKE ALL ON delivery_drills FROM PUBLIC;

CREATE TABLE delivery_drill_uses (
    drill_id uuid PRIMARY KEY REFERENCES delivery_drills(id),
    run_id text NOT NULL UNIQUE REFERENCES delivery_runs(id),
    used_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
ALTER TABLE delivery_drill_uses ENABLE ROW LEVEL SECURITY;
ALTER TABLE delivery_drill_uses FORCE ROW LEVEL SECURITY;
CREATE POLICY delivery_drill_use_reader ON delivery_drill_uses FOR SELECT USING (current_user = 'aisdlc_delivery_controller');
-- A drill is used once, before it expires, by one live claimed run of its
-- repository and module at production-verify whose real smoke checks passed
-- and that has not soaked, rolled back or drilled yet.
CREATE POLICY delivery_drill_use_writer ON delivery_drill_uses FOR INSERT
    WITH CHECK (current_user = 'aisdlc_delivery_controller'
        AND EXISTS (SELECT 1 FROM delivery_runs r JOIN delivery_drills d ON d.repository = r.repository AND d.module = r.module
            WHERE r.id = run_id AND d.id = drill_id AND r.state = 'claimed' AND r.claim_until > clock_timestamp()
            AND r.stage = 'production-verify' AND d.expires_at > clock_timestamp())
        AND EXISTS (SELECT 1 FROM delivery_effects e WHERE e.run_id = delivery_drill_uses.run_id AND e.kind = 'smoke' AND e.outcome = 'succeeded')
        AND NOT EXISTS (SELECT 1 FROM delivery_effects e WHERE e.run_id = delivery_drill_uses.run_id AND e.kind IN ('soak', 'rollback', 'drill')));
REVOKE ALL ON delivery_drill_uses FROM PUBLIC;

-- The time is the database clock (armed_at is not granted); at most one
-- drill of a module is armed (unused and unexpired) at a time
-- (store.ArmDeliveryDrill serializes arming per module).
CREATE POLICY delivery_drill_writer ON delivery_drills FOR INSERT
    WITH CHECK (current_user = 'aisdlc_delivery_controller' AND expires_at > clock_timestamp()
        AND NOT EXISTS (SELECT 1 FROM delivery_drills a WHERE a.repository = delivery_drills.repository AND a.module = delivery_drills.module
            AND a.expires_at > clock_timestamp() AND NOT EXISTS (SELECT 1 FROM delivery_drill_uses u WHERE u.drill_id = a.id)));

-- Arming is serialized per repository and module (a transaction advisory
-- lock, the key store.ArmDeliveryDrill also takes), and a second armed drill
-- of the module is refused after the lock, from a fresh snapshot: the row
-- policy alone cannot see a concurrent uncommitted insert.
CREATE FUNCTION delivery_drill_one_armed() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('ai-sdlc.delivery-drill/' || NEW.repository || '/' || NEW.module, 0));
    IF EXISTS (SELECT 1 FROM public.delivery_drills a WHERE a.repository = NEW.repository AND a.module = NEW.module AND a.id <> NEW.id
        AND a.expires_at > clock_timestamp() AND NOT EXISTS (SELECT 1 FROM public.delivery_drill_uses u WHERE u.drill_id = a.id)) THEN
        RAISE EXCEPTION 'a delivery drill of the module is already armed';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER delivery_drill_one_armed BEFORE INSERT ON delivery_drills FOR EACH ROW EXECUTE FUNCTION delivery_drill_one_armed();
REVOKE ALL ON FUNCTION delivery_drill_one_armed() FROM PUBLIC;

-- A drill effect exists only for a run that used a drill.
CREATE FUNCTION delivery_effect_drill() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    IF NEW.kind = 'drill' AND NOT EXISTS (SELECT 1 FROM public.delivery_drill_uses u WHERE u.run_id = NEW.run_id) THEN
        RAISE EXCEPTION 'a delivery drill effect needs a used drill';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER delivery_effect_drill BEFORE INSERT OR UPDATE ON delivery_effects FOR EACH ROW EXECUTE FUNCTION delivery_effect_drill();
REVOKE ALL ON FUNCTION delivery_effect_drill() FROM PUBLIC;

-- A run ends with the cause drill-smoke-failed exactly when it failed a
-- drill, and a drilled run never succeeds.
CREATE FUNCTION delivery_run_drill() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    drilled boolean;
BEGIN
    IF NEW.cause IS NOT DISTINCT FROM OLD.cause AND NEW.state IS NOT DISTINCT FROM OLD.state THEN
        RETURN NEW;
    END IF;
    drilled := EXISTS (SELECT 1 FROM public.delivery_effects e WHERE e.run_id = NEW.id AND e.kind = 'drill' AND e.outcome = 'failed');
    IF NEW.cause = 'drill-smoke-failed' AND NOT drilled THEN
        RAISE EXCEPTION 'a delivery run answers a drill only after a failed drill';
    END IF;
    IF drilled AND NEW.cause NOT IN ('', 'drill-smoke-failed') THEN
        RAISE EXCEPTION 'a drilled delivery run answers its drill';
    END IF;
    IF drilled AND NEW.state = 'succeeded' THEN
        RAISE EXCEPTION 'a drilled delivery run never succeeds';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER delivery_run_drill BEFORE UPDATE ON delivery_runs FOR EACH ROW EXECUTE FUNCTION delivery_run_drill();
REVOKE ALL ON FUNCTION delivery_run_drill() FROM PUBLIC;
