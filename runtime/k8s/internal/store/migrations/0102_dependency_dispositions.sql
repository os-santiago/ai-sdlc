-- Dependency dispositions (issue #1732 stage 3, docs/architecture/
-- vulnerability-intake.md#factory-routing): before the intake records an
-- authorized dependency advisory issue for generation, the reviewed Tekton
-- catalog's maven-dependency-disposition decides it on the base revision.
-- A not_affected verdict ends the issue at intake with a terminal hold and
-- one fixed-template comment; no execution request is ever created for it.
-- Any other verdict, and every way the disposition can fail to finish,
-- releases the issue to generation with a named reason.
--
-- dependency_dispositions has one live (not superseded) row per repository,
-- issue and content revision (the intake revision's digest): a new revision
-- of the issue is decided again, and an older revision's open row is
-- superseded. A revision the issue comes back to (reopened, or edited back)
-- after its row was superseded is requested again as the next request of
-- the same revision. The intake
-- creates a row (pending) once admission accepted the held revision; the
-- worker (execution controller) claims it under a lease with a fresh nonce,
-- runs one PipelineRun and records the verdict (decided); the intake then,
-- in its recording transaction, turns a not_affected verdict into the
-- terminal hold (not-affected) and anything else into to-generation.
--
--   - pending: requested, waiting for the worker, at most until expires_at;
--   - running: claimed under a lease (lease_until, never past expires_at)
--     and a nonce that names its PipelineRun; a lapsed lease is never
--     claimed again: the intake releases it as disposition-expired;
--   - decided: the worker recorded the verdict, its reason and the
--     validated summary; the intake applies it at its next scan;
--   - not-affected: terminal; the issue stays held (reason
--     dependency-not-affected), and the comment intent is recorded in the
--     same transaction (disposition_feedback);
--   - to-generation: terminal; the issue continues to generation, released
--     with release_reason (the verdict affected or undetermined, or
--     disposition-expired, disabled, policy-changed);
--   - superseded: terminal; a newer revision of the issue was recorded,
--     admission refused the revision, or a complete scan no longer saw the
--     issue eligible.
-- Nothing here is model output: the verdict and the summary come from the
-- deterministic check (tools/vuln_disposition.py) and are validated before
-- they are stored.
-- The table is created empty and no migration fills it.
CREATE TABLE dependency_dispositions (
    repository text NOT NULL CHECK (repository ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}$'),
    issue_number integer NOT NULL CHECK (issue_number > 0),
    content_revision text NOT NULL CHECK (content_revision ~ '^[0-9a-f]{64}$'),
    request integer NOT NULL DEFAULT 1 CHECK (request BETWEEN 1 AND 1000),
    body_sha256 text NOT NULL CHECK (body_sha256 ~ '^[0-9a-f]{64}$'),
    base_revision text NOT NULL CHECK (base_revision ~ '^[0-9a-f]{40}$'),
    authority_revision text NOT NULL CHECK (authority_revision ~ '^[0-9a-f]{64}$'),
    state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'running', 'decided', 'not-affected', 'to-generation', 'superseded')),
    verdict text NOT NULL DEFAULT '' CHECK (verdict IN ('', 'not_affected', 'affected', 'undetermined')),
    -- The check's stable reason code of an undetermined verdict
    -- (vuln_disposition.REASONS, summary-too-large), '' otherwise.
    reason text NOT NULL DEFAULT '' CHECK (reason ~ '^[a-z-]{0,48}$'),
    release_reason text NOT NULL DEFAULT '' CHECK (release_reason IN ('', 'affected', 'undetermined', 'disposition-expired', 'disabled', 'policy-changed',
        'revision-changed', 'admission-refused', 'not-renewed')),
    lease_token text CHECK (lease_token IS NULL OR lease_token ~ '^[0-9a-f-]{36}$'),
    lease_until timestamptz,
    nonce text CHECK (nonce IS NULL OR nonce ~ '^[0-9a-f]{16}$'),
    pipeline_run text CHECK (pipeline_run IS NULL OR pipeline_run ~ '^[a-z0-9][a-z0-9.-]{0,62}$'),
    -- The validated step summary (at most 4 KiB of JSON); '{}' until decided.
    summary jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(summary) = 'object' AND octet_length(summary::text) <= 4096),
    requested_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    expires_at timestamptz NOT NULL,
    observed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    started_at timestamptz,
    decided_at timestamptz,
    finished_at timestamptz,
    PRIMARY KEY (repository, issue_number, content_revision, request),
    CHECK (expires_at > requested_at),
    CHECK ((state = 'running') = (lease_token IS NOT NULL AND lease_until IS NOT NULL)),
    CHECK (lease_until IS NULL OR lease_until <= expires_at),
    CHECK ((nonce IS NOT NULL) = (started_at IS NOT NULL)),
    CHECK (state NOT IN ('running', 'decided', 'not-affected') OR nonce IS NOT NULL),
    CHECK ((decided_at IS NOT NULL) = (verdict <> '')),
    CHECK (state NOT IN ('decided', 'not-affected') OR verdict <> ''),
    CHECK (state <> 'not-affected' OR verdict = 'not_affected'),
    CHECK (verdict = 'undetermined' OR reason = ''),
    CHECK ((release_reason <> '') = (state IN ('to-generation', 'superseded'))),
    CHECK (state <> 'to-generation' OR release_reason IN ('affected', 'undetermined', 'disposition-expired', 'disabled', 'policy-changed')),
    CHECK (state <> 'superseded' OR release_reason IN ('revision-changed', 'admission-refused', 'not-renewed')),
    CHECK (release_reason NOT IN ('affected', 'undetermined') OR verdict = release_reason),
    CHECK ((finished_at IS NOT NULL) = (state IN ('not-affected', 'to-generation', 'superseded')))
);
CREATE UNIQUE INDEX dependency_dispositions_live ON dependency_dispositions(repository, issue_number, content_revision) WHERE state <> 'superseded';
CREATE INDEX dependency_dispositions_due ON dependency_dispositions(repository, requested_at) WHERE state = 'pending';
CREATE INDEX dependency_dispositions_open ON dependency_dispositions(repository, issue_number) WHERE state IN ('pending', 'running', 'decided');

ALTER TABLE dependency_dispositions ENABLE ROW LEVEL SECURITY;
ALTER TABLE dependency_dispositions FORCE ROW LEVEL SECURITY;
-- The intake requests a row (pending only), applies a verdict and releases
-- or supersedes a row; the worker claims, renews and decides it. The release
-- manager reads a not-affected row to render its comment, and the flow
-- console reads rows for the funnel. Nobody deletes a row.
CREATE POLICY dependency_disposition_reader ON dependency_dispositions FOR SELECT
    USING (current_user IN ('aisdlc_intake', 'aisdlc_worker', 'aisdlc_release_manager', 'aisdlc_flow_console'));
CREATE POLICY dependency_disposition_requester ON dependency_dispositions FOR INSERT
    WITH CHECK (current_user = 'aisdlc_intake' AND state = 'pending' AND verdict = '' AND nonce IS NULL AND summary = '{}'::jsonb);
CREATE POLICY dependency_disposition_intake_updater ON dependency_dispositions FOR UPDATE
    USING (current_user = 'aisdlc_intake')
    WITH CHECK (current_user = 'aisdlc_intake' AND state IN ('pending', 'not-affected', 'to-generation', 'superseded'));
CREATE POLICY dependency_disposition_worker_updater ON dependency_dispositions FOR UPDATE
    USING (current_user = 'aisdlc_worker' AND state IN ('pending', 'running'))
    WITH CHECK (current_user = 'aisdlc_worker' AND state IN ('running', 'decided'));
REVOKE ALL ON dependency_dispositions FROM PUBLIC;

-- A disposition hold names no blocking issue and no readiness cause; it
-- names the base revision the disposition runs on. dependency-pending waits
-- for the disposition (bounded by expires_at); dependency-not-affected is
-- terminal and is never a lane blocker (no work item exists for it).
ALTER TABLE intake_lane_holds DROP CONSTRAINT intake_lane_holds_reason_check;
ALTER TABLE intake_lane_holds ADD CONSTRAINT intake_lane_holds_reason_check
    CHECK (reason IN ('repository-busy', 'repository-not-ready', 'dependency-pending', 'dependency-not-affected'));
ALTER TABLE intake_lane_holds DROP CONSTRAINT intake_lane_holds_reason_shape;
ALTER TABLE intake_lane_holds ADD CONSTRAINT intake_lane_holds_reason_shape CHECK (
    (reason = 'repository-busy' AND blocking_issue IS NOT NULL AND cause = '' AND base_revision IS NULL)
    OR (reason = 'repository-not-ready' AND blocking_issue IS NULL AND cause <> '' AND base_revision IS NOT NULL)
    OR (reason IN ('dependency-pending', 'dependency-not-affected') AND blocking_issue IS NULL AND cause = '' AND base_revision IS NOT NULL));

-- Disposition feedback: the at-most-once journal of the one fixed-template
-- comment on a not-affected issue. The intake records it (pending) in the
-- transaction that makes the hold terminal; the release manager owns the
-- send exactly as for readiness feedback: pending -> intent -> sent or
-- uncertain, with a marker in the comment so a retried send finds an
-- earlier one, or superseded when the row is no longer not-affected before
-- the forge call. The key is the issue, the issue body digest, the base
-- revision and the template: the comment is rendered only from the
-- not-affected row it names (content_revision, request), never from issue
-- text.
CREATE TABLE disposition_feedback (
    repository text NOT NULL CHECK (repository ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}$'),
    issue_number integer NOT NULL CHECK (issue_number > 0),
    body_sha256 text NOT NULL CHECK (body_sha256 ~ '^[0-9a-f]{64}$'),
    base_revision text NOT NULL CHECK (base_revision ~ '^[0-9a-f]{40}$'),
    template text NOT NULL CHECK (template IN ('not-affected-v1')),
    content_revision text NOT NULL CHECK (content_revision ~ '^[0-9a-f]{64}$'),
    request integer NOT NULL CHECK (request BETWEEN 1 AND 1000),
    state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'intent', 'sent', 'uncertain', 'superseded')),
    comment_id bigint CHECK (comment_id > 0),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    started_at timestamptz,
    finished_at timestamptz,
    PRIMARY KEY (repository, issue_number, body_sha256, base_revision, template),
    FOREIGN KEY (repository, issue_number, content_revision, request) REFERENCES dependency_dispositions(repository, issue_number, content_revision, request),
    CHECK ((comment_id IS NOT NULL) = (state = 'sent')),
    CHECK (state NOT IN ('intent', 'sent', 'uncertain') OR started_at IS NOT NULL),
    CHECK (state <> 'pending' OR started_at IS NULL),
    CHECK ((finished_at IS NOT NULL) = (state IN ('sent', 'uncertain', 'superseded')))
);
CREATE INDEX disposition_feedback_pending ON disposition_feedback(created_at) WHERE state = 'pending';

ALTER TABLE disposition_feedback ENABLE ROW LEVEL SECURITY;
ALTER TABLE disposition_feedback FORCE ROW LEVEL SECURITY;
CREATE POLICY disposition_feedback_reader ON disposition_feedback FOR SELECT
    USING (current_user IN ('aisdlc_intake', 'aisdlc_release_manager', 'aisdlc_flow_console'));
CREATE POLICY disposition_feedback_writer ON disposition_feedback FOR INSERT
    WITH CHECK (current_user = 'aisdlc_intake' AND state = 'pending');
CREATE POLICY disposition_feedback_sender ON disposition_feedback FOR UPDATE
    USING (current_user = 'aisdlc_release_manager') WITH CHECK (current_user = 'aisdlc_release_manager');
REVOKE ALL ON disposition_feedback FROM PUBLIC;
