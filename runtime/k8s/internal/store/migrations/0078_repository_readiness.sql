-- Repository readiness (docs/operations/repository-readiness.md, issues
-- #1339 and #1332): before the intake records an eligible issue, the
-- repository's base revision must be ready. A red baseline, an
-- incomplete CI dependency cache or a build that cannot run offline makes
-- every issue fail for reasons that are not the issue's; such an issue is held
-- at intake with a named reason instead of being dispatched.
--
-- repository_readiness is one record per repository and base revision. The
-- intake requests it (pending) when it is about to record an eligible issue
-- on a base revision without a record, and at most every 30 minutes for the
-- base-branch head. The worker (execution controller) claims the newest
-- pending record of the repository (one attempt of a repository at a time),
-- runs the reviewed Tekton catalog's maven-build-test per declared module on
-- the base revision (a second time when the first run did not pass), without
-- a candidate, and records a named result: ready, or not-ready with one
-- cause. Tests whose result differs between two runs are recorded as
-- known-flaky on a ready record; they are not a cause.
-- Nothing in this table is model output; the rules that name the cause are
-- deterministic (internal/readiness).
--
--   - pending: requested, or returned for a bounded retry after an
--     infrastructure error (next_attempt_at);
--   - running: claimed under a lease (lease_until); a lapsed lease is claimed
--     again, which counts as an attempt;
--   - ready / not-ready: the named result (cause baseline-red,
--     cache-incomplete or verification-unrunnable). A cache-incomplete
--     result is requested again by the intake after 30 minutes, at most 4
--     times (auto_rechecks), since the CI cache fill may still be running
--     (also when such a re-check ended in error, which keeps
--     cache-incomplete as the effective result);
--   - error: every attempt (at most 3) ended in an infrastructure error. The
--     intake then records issues with a warning (fail open) instead of
--     holding them on evidence it does not have;
--   - superseded: a newer base revision of the repository was requested
--     before this one was claimed (or after its attempt yielded to the newer
--     one), so it is never run.
--
-- An operator re-check (the intake's recheck-readiness subcommand) returns
-- the existing record of a base revision to pending and records who asked
-- and why; a revision without a record is refused.
-- The table is created empty and no migration fills it.
CREATE TABLE repository_readiness (
    repository text NOT NULL CHECK (repository ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}$'),
    base_revision text NOT NULL CHECK (base_revision ~ '^[0-9a-f]{40}$'),
    state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'running', 'ready', 'not-ready', 'error', 'superseded')),
    cause text NOT NULL DEFAULT '' CHECK (cause IN ('', 'baseline-red', 'cache-incomplete', 'verification-unrunnable', 'infrastructure')),
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts BETWEEN 0 AND 3),
    auto_rechecks integer NOT NULL DEFAULT 0 CHECK (auto_rechecks BETWEEN 0 AND 4),
    -- The effective result of this base revision (docs/operations/
    -- repository-readiness.md, "Effective result"): written only when an
    -- attempt records a result, never by a request, a re-check or a
    -- supersede. ready or a not-ready cause is the recorded result; an error
    -- (every attempt failed on infrastructure) keeps an earlier not-ready
    -- cause, otherwise infrastructure; '' while the revision never finished.
    -- So a re-checked or superseded revision keeps its last known result:
    -- the gate holds under a not-ready one and never inherits across it.
    effective_result text NOT NULL DEFAULT '' CHECK (effective_result IN ('', 'ready', 'baseline-red', 'cache-incomplete', 'verification-unrunnable', 'infrastructure')),
    next_attempt_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    lease_token text CHECK (lease_token IS NULL OR lease_token ~ '^[0-9a-f-]{36}$'),
    lease_until timestamptz,
    -- Known-flaky tests (their result differed between two runs) as
    -- "class.name", at most 10, each matching a strict name charset; the
    -- failing test count of the first run of every module.
    flaky_tests jsonb NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(flaky_tests) = 'array' AND jsonb_array_length(flaky_tests) <= 10),
    failing_tests integer NOT NULL DEFAULT 0 CHECK (failing_tests BETWEEN 0 AND 100000),
    -- The PipelineRuns of the latest attempt: catalog pipeline, module, run
    -- (1 or 2), PipelineRun name and state, at most 32 entries.
    pipeline_runs jsonb NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(pipeline_runs) = 'array' AND jsonb_array_length(pipeline_runs) <= 32),
    requested_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    -- The first request of this base revision, never updated: the order of
    -- base revisions for inheritance (requested_at moves with re-requests).
    first_requested_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    started_at timestamptz,
    finished_at timestamptz,
    recheck_actor text CHECK (recheck_actor IS NULL OR recheck_actor ~ '^[A-Za-z0-9][A-Za-z0-9._@-]{0,63}$'),
    recheck_note text CHECK (recheck_note IS NULL OR char_length(recheck_note) BETWEEN 1 AND 200),
    rechecked_at timestamptz,
    PRIMARY KEY (repository, base_revision),
    CHECK ((state = 'not-ready') = (cause IN ('baseline-red', 'cache-incomplete', 'verification-unrunnable'))),
    CHECK ((state = 'error') = (cause = 'infrastructure')),
    CHECK (CASE state WHEN 'ready' THEN effective_result = 'ready' WHEN 'not-ready' THEN effective_result = cause
        WHEN 'error' THEN effective_result IN ('infrastructure', 'baseline-red', 'cache-incomplete', 'verification-unrunnable') ELSE true END),
    CHECK ((state = 'running') = (lease_token IS NOT NULL AND lease_until IS NOT NULL)),
    CHECK ((finished_at IS NOT NULL) = (state IN ('ready', 'not-ready', 'error', 'superseded'))),
    CHECK ((recheck_actor IS NULL) = (rechecked_at IS NULL) AND (recheck_actor IS NULL) = (recheck_note IS NULL))
);
CREATE INDEX repository_readiness_due ON repository_readiness(repository, requested_at DESC) WHERE state IN ('pending', 'running');

ALTER TABLE repository_readiness ENABLE ROW LEVEL SECURITY;
ALTER TABLE repository_readiness FORCE ROW LEVEL SECURITY;
CREATE POLICY repository_readiness_reader ON repository_readiness FOR SELECT
    USING (current_user IN ('aisdlc_intake', 'aisdlc_worker'));
-- The intake requests a record (pending only) and returns one to pending for
-- an operator re-check or to supersede an older request; the worker claims,
-- renews and finishes it. Neither may delete a record.
CREATE POLICY repository_readiness_requester ON repository_readiness FOR INSERT
    WITH CHECK (current_user = 'aisdlc_intake' AND state = 'pending' AND attempts = 0);
CREATE POLICY repository_readiness_intake_updater ON repository_readiness FOR UPDATE
    USING (current_user = 'aisdlc_intake') WITH CHECK (current_user = 'aisdlc_intake' AND state IN ('pending', 'superseded'));
CREATE POLICY repository_readiness_worker_updater ON repository_readiness FOR UPDATE
    USING (current_user = 'aisdlc_worker') WITH CHECK (current_user = 'aisdlc_worker' AND state <> 'superseded');
REVOKE ALL ON repository_readiness FROM PUBLIC;

-- A hold for readiness (reason repository-not-ready) waits for no other
-- issue: it names the cause (checking while the record is pending or running)
-- and the base revision it was evaluated on. A lane hold (repository-busy)
-- keeps naming its blocking issue and has no cause.
ALTER TABLE intake_lane_holds ALTER COLUMN blocking_issue DROP NOT NULL;
ALTER TABLE intake_lane_holds DROP CONSTRAINT intake_lane_holds_reason_check;
ALTER TABLE intake_lane_holds ADD CONSTRAINT intake_lane_holds_reason_check
    CHECK (reason IN ('repository-busy', 'repository-not-ready'));
ALTER TABLE intake_lane_holds ADD COLUMN cause text NOT NULL DEFAULT ''
    CHECK (cause IN ('', 'checking', 'baseline-red', 'cache-incomplete', 'verification-unrunnable'));
ALTER TABLE intake_lane_holds ADD COLUMN base_revision text
    CHECK (base_revision IS NULL OR base_revision ~ '^[0-9a-f]{40}$');
-- The start of a readiness hold's continuous checking period, kept across
-- base revisions: the gate bounds a hold per issue with it, so a base branch
-- that moves faster than one attempt never holds an issue forever.
ALTER TABLE intake_lane_holds ADD COLUMN checking_since timestamptz;
ALTER TABLE intake_lane_holds ADD CONSTRAINT intake_lane_holds_checking_since
    CHECK ((cause = 'checking') = (checking_since IS NOT NULL));
-- The first observation of the hold's current cause: readiness feedback
-- settles from it, not from the start of the whole hold.
ALTER TABLE intake_lane_holds ADD COLUMN cause_since timestamptz;
ALTER TABLE intake_lane_holds ADD CONSTRAINT intake_lane_holds_cause_since
    CHECK ((reason = 'repository-not-ready') = (cause_since IS NOT NULL));
ALTER TABLE intake_lane_holds ADD CONSTRAINT intake_lane_holds_reason_shape CHECK (
    (reason = 'repository-busy' AND blocking_issue IS NOT NULL AND cause = '' AND base_revision IS NULL)
    OR (reason = 'repository-not-ready' AND blocking_issue IS NULL AND cause <> '' AND base_revision IS NOT NULL));

-- Readiness feedback: an at-most-once journal of the one issue comment that
-- tells a held issue's author that the repository is not ready, by a fixed
-- cause, and that the issue starts by itself once it is (docs/operations/
-- admission-feedback.md#readiness-feedback). One live (not superseded) row per hold: the issue and
-- the hold's start (held_since), so a hold that continues across base
-- revisions gets one comment. The release manager records it (pending) for a
-- hold with a definitive cause (never checking) and owns the send, exactly as
-- for stop feedback: pending -> intent -> sent or uncertain, or superseded
-- when the hold ended or changed before the forge call. Only an installation
-- that enables admission feedback writes it. The comment is rendered only
-- from cause, a fixed value (internal/readinessfeedback).
CREATE TABLE readiness_feedback (
    repository text NOT NULL CHECK (repository ~ '^[A-Za-z0-9_.-]{1,100}/[A-Za-z0-9_.-]{1,100}$'),
    issue_number integer NOT NULL CHECK (issue_number > 0),
    held_since timestamptz NOT NULL,
    cause text NOT NULL CHECK (cause IN ('baseline-red', 'cache-incomplete', 'verification-unrunnable')),
    state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'intent', 'sent', 'uncertain', 'superseded')),
    comment_id bigint CHECK (comment_id > 0),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    started_at timestamptz,
    finished_at timestamptz,
    PRIMARY KEY (repository, issue_number, held_since, created_at),
    CHECK ((comment_id IS NOT NULL) = (state = 'sent')),
    CHECK (state NOT IN ('intent', 'sent', 'uncertain') OR started_at IS NOT NULL),
    CHECK (state <> 'pending' OR started_at IS NULL),
    CHECK ((finished_at IS NOT NULL) = (state IN ('sent', 'uncertain', 'superseded')))
);
CREATE INDEX readiness_feedback_pending ON readiness_feedback(created_at) WHERE state = 'pending';
-- At most one comment per hold: one row that is not superseded. A pending
-- row superseded before its send (the cause changed, or the hold ended)
-- leaves room for a later definitive cause of the same hold.
CREATE UNIQUE INDEX readiness_feedback_one_per_hold ON readiness_feedback(repository, issue_number, held_since) WHERE state <> 'superseded';

ALTER TABLE readiness_feedback ENABLE ROW LEVEL SECURITY;
ALTER TABLE readiness_feedback FORCE ROW LEVEL SECURITY;
CREATE POLICY readiness_feedback_reader ON readiness_feedback FOR SELECT
    USING (current_user = 'aisdlc_release_manager');
CREATE POLICY readiness_feedback_writer ON readiness_feedback FOR INSERT
    WITH CHECK (current_user = 'aisdlc_release_manager' AND state = 'pending');
CREATE POLICY readiness_feedback_sender ON readiness_feedback FOR UPDATE
    USING (current_user = 'aisdlc_release_manager') WITH CHECK (current_user = 'aisdlc_release_manager');
REVOKE ALL ON readiness_feedback FROM PUBLIC;

-- The release manager finds readiness holds to comment on. This SELECT-only
-- policy admits it to intake_lane_holds rows; it grants nothing by itself.
-- Role provisioning grants only the hold's identity, reason, cause and times,
-- and only when admission feedback is enabled
-- (store.readinessFeedbackSenderPrivileges).
CREATE POLICY readiness_feedback_reader ON intake_lane_holds FOR SELECT
    USING (current_user = 'aisdlc_release_manager');
