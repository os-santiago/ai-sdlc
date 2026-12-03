-- Delivery journal (docs/operations/delivery-controller.md, issue #936): the
-- delivery controller builds each merged change's modules into images,
-- releases them (unsigned record), patches the production Deployment, waits
-- for the rollout, runs HTTP smoke checks and rolls back at most once.
--
-- delivery_runs: one row per (merge, module), created only for a verified
-- merged record and bound to its merge time. A run is claimed exactly once
-- (queued -> claimed under a fresh token); a claim that lapses is never
-- re-claimed: recovery stops it, or quarantines it when an effect may have
-- been sent. A newer merge of the same module stops queued older runs
-- (superseded). Terminal rows are immutable.
--
-- delivery_effects: one row per (run, kind), written as an intent under the
-- live claim before the effect is sent and completed once with its outcome.
-- The primary key makes every effect, and so the single rollback, happen at
-- most once per run. The release effect carries the unsigned release record.
--
-- Both tables are created empty and no migration fills them; only an
-- installation that enables delivery provisions the aisdlc_delivery_controller
-- role and its grants (store.deliveryPrivileges), so policies naming it admit
-- nothing before that.
CREATE TABLE delivery_runs (
    id text PRIMARY KEY CHECK (id ~ '^delivery-[a-f0-9]{64}$'),
    merge_id text NOT NULL REFERENCES merged_records(merge_id),
    module text NOT NULL CHECK (module ~ '^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$'),
    repository text NOT NULL CHECK (repository ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}$'),
    issue_number integer NOT NULL CHECK (issue_number BETWEEN 1 AND 2147483647),
    source_sha text NOT NULL CHECK (source_sha ~ '^[a-f0-9]{40}$'),
    merge_record_sha256 text NOT NULL CHECK (merge_record_sha256 ~ '^[a-f0-9]{64}$'),
    merged_at timestamptz NOT NULL,
    state text NOT NULL DEFAULT 'queued' CHECK (state IN ('queued', 'claimed', 'succeeded', 'failed', 'stopped', 'quarantined')),
    stage text NOT NULL DEFAULT 'build' CHECK (stage IN ('build', 'release', 'deploy', 'production-verify')),
    reason text NOT NULL DEFAULT '' CHECK (reason IN ('', 'superseded', 'environment-mismatch', 'registry-mismatch', 'no-changed-paths',
        'module-plan-too-long', 'module-unknown', 'module-unselected', 'source-unverified', 'deployment-unavailable', 'expired', 'uncertain', 'build-failed', 'build-timeout', 'image-push-failed', 'registry-unavailable', 'digest-mismatch',
        'revision-mismatch', 'patch-precondition', 'patch-failed', 'rolled-back', 'rollback-uncertain', 'recovery-failed')),
    -- What a rollback answered: the rollout or smoke failure it undid.
    cause text NOT NULL DEFAULT '' CHECK (cause IN ('', 'rollout-timeout', 'rollout-failed', 'smoke-failed')),
    claim_token uuid,
    claim_until timestamptz,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    finished_at timestamptz,
    UNIQUE (merge_id, module),
    CHECK ((claim_token IS NULL) = (claim_until IS NULL)),
    CHECK (state <> 'queued' OR claim_token IS NULL),
    CHECK (state <> 'claimed' OR claim_token IS NOT NULL),
    CHECK ((state IN ('queued', 'claimed')) = (finished_at IS NULL)),
    CHECK ((state IN ('failed', 'stopped', 'quarantined')) = (reason <> '')),
    CHECK (state <> 'succeeded' OR stage = 'production-verify'),
    CHECK ((cause <> '') = (reason IN ('rolled-back', 'rollback-uncertain', 'recovery-failed')))
);
CREATE INDEX delivery_runs_module ON delivery_runs (repository, module, merged_at);
-- At most one claimed run per module: two deliveries never patch the same
-- Deployment at once, even for merges with the same merge time.
CREATE UNIQUE INDEX delivery_runs_one_claim ON delivery_runs (repository, module) WHERE state = 'claimed';
CREATE TABLE delivery_effects (
    run_id text NOT NULL REFERENCES delivery_runs(id),
    kind text NOT NULL CHECK (kind IN ('pipeline-run', 'release', 'patch', 'rollout', 'smoke', 'rollback', 'recovery')),
    token uuid NOT NULL UNIQUE,
    resource_name text CHECK (resource_name ~ '^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$'),
    resource_uid uuid,
    image text CHECK (octet_length(image) BETWEEN 72 AND 512 AND image ~ '@sha256:[a-f0-9]{64}$'),
    previous_image text CHECK (octet_length(previous_image) BETWEEN 1 AND 512),
    record bytea CHECK (octet_length(record) BETWEEN 1 AND 8192),
    record_sha256 text CHECK (record_sha256 ~ '^[a-f0-9]{64}$'),
    outcome text NOT NULL DEFAULT '' CHECK (outcome IN ('', 'succeeded', 'failed', 'not-sent')),
    diagnostic text NOT NULL DEFAULT '' CHECK (diagnostic IN ('', 'build-failed', 'build-timeout', 'image-push-failed', 'registry-unavailable', 'digest-mismatch',
        'revision-mismatch', 'patch-precondition', 'patch-failed', 'rollout-timeout', 'rollout-failed', 'smoke-failed')),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    completed_at timestamptz,
    PRIMARY KEY (run_id, kind),
    CHECK ((outcome = '') = (completed_at IS NULL)),
    CHECK ((outcome = 'failed') = (diagnostic <> '')),
    CHECK ((record IS NULL) = (record_sha256 IS NULL)),
    CHECK (record IS NULL OR kind = 'release'),
    CHECK (kind <> 'release' OR outcome <> 'succeeded' OR (record IS NOT NULL AND image IS NOT NULL))
);
ALTER TABLE delivery_runs ENABLE ROW LEVEL SECURITY;
ALTER TABLE delivery_runs FORCE ROW LEVEL SECURITY;
ALTER TABLE delivery_effects ENABLE ROW LEVEL SECURITY;
ALTER TABLE delivery_effects FORCE ROW LEVEL SECURITY;
CREATE POLICY delivery_run_reader ON delivery_runs FOR SELECT USING (current_user = 'aisdlc_delivery_controller');
-- A run names a merged record and copies its merge time, its repository and
-- issue (the signed merge command) and its merge commit (the recorded merge
-- effect); it starts queued, or already stopped (superseded, or refused
-- before any effect). The controller also re-verifies the whole record, and
-- that the module is in its verified plan, before it builds anything.
CREATE POLICY delivery_run_writer ON delivery_runs FOR INSERT
    WITH CHECK (current_user = 'aisdlc_delivery_controller' AND claim_token IS NULL
        AND (state = 'queued' OR (state = 'stopped' AND reason IN ('superseded', 'environment-mismatch', 'registry-mismatch', 'no-changed-paths', 'module-plan-too-long', 'module-unknown')))
        AND EXISTS (SELECT 1 FROM merged_records f WHERE f.merge_id = delivery_runs.merge_id AND f.merged_at = delivery_runs.merged_at
            AND convert_from(f.payload, 'UTF8')::jsonb ->> 'repository' = delivery_runs.repository
            AND convert_from(f.payload, 'UTF8')::jsonb ->> 'issueNumber' = delivery_runs.issue_number::text
            AND convert_from(f.effect, 'UTF8')::jsonb -> 'Receipt' ->> 'commitSHA' = delivery_runs.source_sha));
-- Only open runs change; a finished run is history.
CREATE POLICY delivery_run_progress ON delivery_runs FOR UPDATE
    USING (current_user = 'aisdlc_delivery_controller' AND state IN ('queued', 'claimed'))
    WITH CHECK (current_user = 'aisdlc_delivery_controller');
-- The run lifecycle, enforced for every writer: queued becomes claimed (a
-- fresh token) or stopped; a claim keeps its token while it is live and ends
-- in a terminal state; a lapsed claim is never renewed or re-claimed, only
-- ended as stopped or quarantined; claimed never returns to queued; and
-- succeeded needs a succeeded smoke check. Identity columns never change.
-- The function names every table with its schema and fixes its search path
-- (pg_temp last), so a temporary table can never stand in for a journal
-- table.
CREATE FUNCTION delivery_run_transition() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    IF NEW.id <> OLD.id OR NEW.merge_id <> OLD.merge_id OR NEW.module <> OLD.module OR NEW.repository <> OLD.repository
        OR NEW.issue_number <> OLD.issue_number OR NEW.source_sha <> OLD.source_sha OR NEW.merge_record_sha256 <> OLD.merge_record_sha256
        OR NEW.merged_at <> OLD.merged_at OR NEW.created_at <> OLD.created_at THEN
        RAISE EXCEPTION 'delivery run identity is immutable';
    END IF;
    IF OLD.state NOT IN ('queued', 'claimed') THEN
        RAISE EXCEPTION 'a finished delivery run is immutable';
    END IF;
    IF OLD.state = 'queued' AND NEW.state NOT IN ('queued', 'claimed', 'stopped') THEN
        RAISE EXCEPTION 'a queued delivery run is claimed or stopped';
    END IF;
    IF OLD.state = 'claimed' THEN
        IF NEW.state = 'queued' THEN
            RAISE EXCEPTION 'a claimed delivery run never returns to the queue';
        END IF;
        IF NEW.claim_token IS DISTINCT FROM OLD.claim_token THEN
            RAISE EXCEPTION 'a delivery claim keeps its token';
        END IF;
        IF OLD.claim_until <= clock_timestamp() AND NEW.state NOT IN ('stopped', 'quarantined') THEN
            RAISE EXCEPTION 'a lapsed delivery claim only ends';
        END IF;
    END IF;
    IF NEW.state = 'succeeded' AND NOT EXISTS (SELECT 1 FROM public.delivery_effects e WHERE e.run_id = NEW.id AND e.kind = 'smoke' AND e.outcome = 'succeeded') THEN
        RAISE EXCEPTION 'a delivery run succeeds only after its smoke checks';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER delivery_run_transition BEFORE UPDATE ON delivery_runs FOR EACH ROW EXECUTE FUNCTION delivery_run_transition();
REVOKE ALL ON FUNCTION delivery_run_transition() FROM PUBLIC;
CREATE POLICY delivery_effect_reader ON delivery_effects FOR SELECT USING (current_user = 'aisdlc_delivery_controller');
-- An effect is recorded, and completed, only under its run's live claim.
CREATE POLICY delivery_effect_intent ON delivery_effects FOR INSERT
    WITH CHECK (current_user = 'aisdlc_delivery_controller' AND outcome = '' AND completed_at IS NULL
        AND EXISTS (SELECT 1 FROM delivery_runs r WHERE r.id = run_id AND r.state = 'claimed' AND r.claim_until > clock_timestamp()));
CREATE POLICY delivery_effect_outcome ON delivery_effects FOR UPDATE
    USING (current_user = 'aisdlc_delivery_controller' AND completed_at IS NULL)
    WITH CHECK (current_user = 'aisdlc_delivery_controller'
        AND EXISTS (SELECT 1 FROM delivery_runs r WHERE r.id = run_id AND r.state = 'claimed' AND r.claim_until > clock_timestamp()));
-- The controller reads verified merged records (store.ReadMergedBuildSource
-- verifies the archived authority), the merged publication's command and the
-- candidate delta it binds, whose paths select the modules; for an external
-- review republication, the round lineage back to the first publication.
CREATE POLICY delivery_reader ON merged_records FOR SELECT USING (current_user = 'aisdlc_delivery_controller');
CREATE POLICY delivery_reader ON merge_requests FOR SELECT USING (current_user = 'aisdlc_delivery_controller');
CREATE POLICY delivery_reader ON publication_requests FOR SELECT USING (current_user = 'aisdlc_delivery_controller');
CREATE POLICY delivery_reader ON execution_candidates FOR SELECT USING (current_user = 'aisdlc_delivery_controller');
CREATE POLICY delivery_reader ON external_review_rounds FOR SELECT USING (current_user = 'aisdlc_delivery_controller');
-- The read-only flow console observer (role provisioning grants only the
-- columns in store.flowConsoleColumns: never the token, resource names or
-- uids, the previous image or the release record).
CREATE POLICY flow_console_reader ON delivery_runs FOR SELECT USING (current_user = 'aisdlc_flow_console');
CREATE POLICY flow_console_reader ON delivery_effects FOR SELECT USING (current_user = 'aisdlc_flow_console');
REVOKE ALL ON delivery_runs, delivery_effects FROM PUBLIC;
