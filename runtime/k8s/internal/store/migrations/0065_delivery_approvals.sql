-- Delivery approval gate (docs/operations/delivery-controller.md#approval-gate,
-- issue #1077, epic #1048 B8). With the installation's optional approval gate
-- (chart value delivery.approval.required, off by default), a run that built
-- and released its image does not patch production on its own: under its live
-- claim it records the effect 'approval' (intent: the released image, the
-- hold start) at stage deploy and parks in the new state 'awaiting-approval',
-- which holds no claim. Nothing is patched while it waits, other modules keep
-- delivering, and the hold survives controller restarts.
--
-- An operator approves exactly that run and image with the controller's
-- approve-delivery subcommand, run in the controller's own pod with its own
-- database identity: one immutable delivery_approvals row (actor, note,
-- image, database time). The next poll claims the run again under a fresh
-- token and resumes it at the deploy patch. A hold that no approval answers
-- before the installation's deadline is claimed the same way and stopped
-- safely with reason 'approval-expired' (effect diagnostic 'approval-expired').
-- A newer merge of the module supersedes a held run like a queued one.
--
-- The journal itself refuses a patch of a held run without an approval of
-- exactly the image its release produced, or once a newer run of the module
-- was claimed, held or finished after a claim (so an older approval can never
-- roll production back), and an approval effect that succeeds without an
-- approval. An effect's image never changes once recorded.
--
-- This is not only a relaxation: it replaces the run lifecycle function and
-- three policies (run progress, effect intent, effect outcome), and adds a
-- table and an effect trigger (store.DeliveryApprovalMigrations). Every
-- existing row keeps its meaning: no run is awaiting approval before this
-- migration, and the new transitions start only from a live claim.
ALTER TABLE delivery_runs DROP CONSTRAINT delivery_runs_state_check;
ALTER TABLE delivery_runs ADD CONSTRAINT delivery_runs_state_check
    CHECK (state IN ('queued', 'claimed', 'awaiting-approval', 'succeeded', 'failed', 'stopped', 'quarantined'));
-- (0052's unnamed check of open runs.)
ALTER TABLE delivery_runs DROP CONSTRAINT delivery_runs_check3;
ALTER TABLE delivery_runs ADD CONSTRAINT delivery_runs_open_check
    CHECK ((state IN ('queued', 'claimed', 'awaiting-approval')) = (finished_at IS NULL));
ALTER TABLE delivery_runs ADD CONSTRAINT delivery_runs_hold_check
    CHECK (state <> 'awaiting-approval' OR (claim_token IS NULL AND stage = 'deploy'));
ALTER TABLE delivery_runs DROP CONSTRAINT delivery_runs_reason_check;
ALTER TABLE delivery_runs ADD CONSTRAINT delivery_runs_reason_check
    CHECK (reason IN ('', 'superseded', 'environment-mismatch', 'registry-mismatch', 'no-changed-paths',
        'module-plan-too-long', 'module-unknown', 'module-unselected', 'source-unverified', 'deployment-unavailable', 'expired',
        'uncertain', 'build-failed', 'build-timeout', 'image-push-failed', 'registry-unavailable', 'digest-mismatch', 'revision-mismatch',
        'patch-precondition', 'patch-failed', 'rolled-back', 'rollback-uncertain', 'recovery-failed', 'dependency-refresh-failed',
        'dependency-refresh-timeout', 'approval-expired'));
ALTER TABLE delivery_effects DROP CONSTRAINT delivery_effects_kind_check;
ALTER TABLE delivery_effects ADD CONSTRAINT delivery_effects_kind_check
    CHECK (kind IN ('pipeline-run', 'release', 'patch', 'rollout', 'smoke', 'rollback', 'recovery',
        'dependency-refresh', 'dependency-refresh-browser', 'soak', 'approval'));
ALTER TABLE delivery_effects DROP CONSTRAINT delivery_effects_diagnostic_check;
ALTER TABLE delivery_effects ADD CONSTRAINT delivery_effects_diagnostic_check
    CHECK (diagnostic IN ('', 'build-failed', 'build-timeout', 'image-push-failed', 'registry-unavailable', 'digest-mismatch',
        'revision-mismatch', 'patch-precondition', 'patch-failed', 'rollout-timeout', 'rollout-failed', 'smoke-failed',
        'dependency-refresh-failed', 'dependency-refresh-timeout', 'soak-smoke-failed', 'soak-restart', 'soak-unready',
        'approval-expired'));
-- The approval effect names the released image it holds.
ALTER TABLE delivery_effects ADD CONSTRAINT delivery_effects_approval_check
    CHECK (kind <> 'approval' OR image IS NOT NULL);

CREATE TABLE delivery_approvals (
    run_id text PRIMARY KEY REFERENCES delivery_runs(id),
    image text NOT NULL CHECK (octet_length(image) BETWEEN 72 AND 512 AND image ~ '@sha256:[a-f0-9]{64}$'),
    actor text NOT NULL CHECK (actor ~ '^[A-Za-z0-9][A-Za-z0-9._@-]{0,99}$'),
    note text NOT NULL CHECK (octet_length(note) BETWEEN 1 AND 500 AND note !~ '[[:cntrl:]]'),
    approved_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
ALTER TABLE delivery_approvals ENABLE ROW LEVEL SECURITY;
ALTER TABLE delivery_approvals FORCE ROW LEVEL SECURITY;
CREATE POLICY delivery_approval_reader ON delivery_approvals FOR SELECT USING (current_user = 'aisdlc_delivery_controller');
-- Only a held run is approved, and only for the image its hold names; the
-- time is the database clock (approved_at is not granted).
CREATE POLICY delivery_approval_writer ON delivery_approvals FOR INSERT
    WITH CHECK (current_user = 'aisdlc_delivery_controller'
        AND EXISTS (SELECT 1 FROM delivery_runs r WHERE r.id = run_id AND r.state = 'awaiting-approval')
        AND EXISTS (SELECT 1 FROM delivery_effects e WHERE e.run_id = delivery_approvals.run_id AND e.kind = 'approval'
            AND e.outcome = '' AND e.image = delivery_approvals.image));
-- The flow console is granted nothing here: it reads the hold and its end
-- from the approval effect (delivery_effects), never who approved or why.
REVOKE ALL ON delivery_approvals FROM PUBLIC;

-- A held run is open: the controller may claim it again or supersede it.
DROP POLICY delivery_run_progress ON delivery_runs;
CREATE POLICY delivery_run_progress ON delivery_runs FOR UPDATE
    USING (current_user = 'aisdlc_delivery_controller' AND state IN ('queued', 'claimed', 'awaiting-approval'))
    WITH CHECK (current_user = 'aisdlc_delivery_controller');

-- A held run is patched only with the image its approval names, and never
-- once a newer run of the module was claimed, held or finished (a newer
-- queued run is not one: it was recorded after this run resumed and follows
-- it).
DROP POLICY delivery_effect_intent ON delivery_effects;
CREATE POLICY delivery_effect_intent ON delivery_effects FOR INSERT
    WITH CHECK (current_user = 'aisdlc_delivery_controller' AND outcome = '' AND completed_at IS NULL
        AND EXISTS (SELECT 1 FROM delivery_runs r WHERE r.id = run_id AND r.state = 'claimed' AND r.claim_until > clock_timestamp())
        AND (kind <> 'patch'
            OR NOT EXISTS (SELECT 1 FROM delivery_effects a WHERE a.run_id = delivery_effects.run_id AND a.kind = 'approval')
            OR (EXISTS (SELECT 1 FROM delivery_approvals p WHERE p.run_id = delivery_effects.run_id AND p.image = delivery_effects.image)
                AND NOT EXISTS (SELECT 1 FROM delivery_runs r, delivery_runs n WHERE r.id = delivery_effects.run_id
                    AND n.repository = r.repository AND n.module = r.module AND n.merged_at > r.merged_at
                    AND n.state IN ('claimed', 'awaiting-approval', 'succeeded', 'failed', 'quarantined')))));
-- An approval effect succeeds only with a recorded approval.
DROP POLICY delivery_effect_outcome ON delivery_effects;
CREATE POLICY delivery_effect_outcome ON delivery_effects FOR UPDATE
    USING (current_user = 'aisdlc_delivery_controller' AND completed_at IS NULL)
    WITH CHECK (current_user = 'aisdlc_delivery_controller'
        AND EXISTS (SELECT 1 FROM delivery_runs r WHERE r.id = run_id AND r.state = 'claimed' AND r.claim_until > clock_timestamp())
        AND (kind <> 'approval' OR outcome <> 'succeeded'
            OR EXISTS (SELECT 1 FROM delivery_approvals p WHERE p.run_id = delivery_effects.run_id)));

-- The run lifecycle of 0052, plus the hold: a live claim at stage deploy,
-- with a succeeded release and an open approval effect, may release its
-- token and park as awaiting-approval; a held run is claimed again (a fresh
-- token) or superseded, nothing else.
CREATE OR REPLACE FUNCTION delivery_run_transition() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    IF NEW.id <> OLD.id OR NEW.merge_id <> OLD.merge_id OR NEW.module <> OLD.module OR NEW.repository <> OLD.repository
        OR NEW.issue_number <> OLD.issue_number OR NEW.source_sha <> OLD.source_sha OR NEW.merge_record_sha256 <> OLD.merge_record_sha256
        OR NEW.merged_at <> OLD.merged_at OR NEW.created_at <> OLD.created_at THEN
        RAISE EXCEPTION 'delivery run identity is immutable';
    END IF;
    IF OLD.state NOT IN ('queued', 'claimed', 'awaiting-approval') THEN
        RAISE EXCEPTION 'a finished delivery run is immutable';
    END IF;
    IF OLD.state = 'queued' AND NEW.state NOT IN ('queued', 'claimed', 'stopped') THEN
        RAISE EXCEPTION 'a queued delivery run is claimed or stopped';
    END IF;
    IF OLD.state = 'awaiting-approval' THEN
        IF NOT (NEW.state IN ('awaiting-approval', 'claimed') OR (NEW.state = 'stopped' AND NEW.reason = 'superseded')) THEN
            RAISE EXCEPTION 'a held delivery run is claimed again or superseded';
        END IF;
        IF NEW.stage <> OLD.stage THEN
            RAISE EXCEPTION 'a held delivery run resumes at its stage';
        END IF;
    END IF;
    IF OLD.state = 'claimed' THEN
        IF NEW.state = 'queued' THEN
            RAISE EXCEPTION 'a claimed delivery run never returns to the queue';
        END IF;
        IF NEW.state = 'awaiting-approval' THEN
            IF OLD.claim_until <= clock_timestamp() OR NEW.claim_token IS NOT NULL OR NEW.stage <> 'deploy'
                OR NOT EXISTS (SELECT 1 FROM public.delivery_effects a JOIN public.delivery_effects e ON e.run_id = a.run_id AND e.kind = 'release'
                    AND e.outcome = 'succeeded' AND e.image = a.image WHERE a.run_id = NEW.id AND a.kind = 'approval' AND a.outcome = '')
                OR EXISTS (SELECT 1 FROM public.delivery_effects e WHERE e.run_id = NEW.id AND e.kind = 'patch') THEN
                RAISE EXCEPTION 'only a live claim with an open approval hold of its released image waits for approval';
            END IF;
        ELSE
            IF NEW.claim_token IS DISTINCT FROM OLD.claim_token THEN
                RAISE EXCEPTION 'a delivery claim keeps its token';
            END IF;
            IF OLD.claim_until <= clock_timestamp() AND NEW.state NOT IN ('stopped', 'quarantined') THEN
                RAISE EXCEPTION 'a lapsed delivery claim only ends';
            END IF;
        END IF;
    END IF;
    IF NEW.state = 'succeeded' AND NOT EXISTS (SELECT 1 FROM public.delivery_effects e WHERE e.run_id = NEW.id AND e.kind = 'smoke' AND e.outcome = 'succeeded') THEN
        RAISE EXCEPTION 'a delivery run succeeds only after its smoke checks';
    END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION delivery_run_transition() FROM PUBLIC;

-- An effect's image, once recorded, never changes (the approval, patch and
-- release name the same digest for their whole life).
CREATE FUNCTION delivery_effect_image_immutable() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    IF OLD.image IS NOT NULL AND NEW.image IS DISTINCT FROM OLD.image THEN
        RAISE EXCEPTION 'a delivery effect image is immutable';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER delivery_effect_image_immutable BEFORE UPDATE ON delivery_effects FOR EACH ROW EXECUTE FUNCTION delivery_effect_image_immutable();
REVOKE ALL ON FUNCTION delivery_effect_image_immutable() FROM PUBLIC;
