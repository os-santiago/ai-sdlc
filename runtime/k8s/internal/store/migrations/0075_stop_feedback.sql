-- Stop feedback (docs/operations/admission-feedback.md#stop-feedback, issue
-- #1327): an at-most-once journal of the issue comment that tells an issue's
-- author that its lane stopped terminally at generation or verification, by
-- a fixed stop name, and what the author can do. The table is created empty
-- and no migration fills it; only an installation that enables admission
-- feedback writes it.
--
-- One row per issue and work item: the release manager, which already reads
-- the stage journals for publication, finds a terminal stop of the work
-- item's newest attempt and inserts the row (pending) once, then owns the
-- send: pending -> intent (before the forge call) -> sent or uncertain; a
-- pending row whose issue moved on (a new intake revision, a newer attempt
-- or another lane of the issue), or an intent whose write fence finds it
-- moved on before the forge call, is superseded and never sent. An intent is
-- never sent again: uncertain is final.
--
-- The comment is rendered only from stop, a fixed value
-- (internal/stopfeedback). No model, generator, SCC or test output, and no
-- issue text, is ever stored here or rendered.
CREATE TABLE stop_feedback (
    repository text NOT NULL CHECK (repository ~ '^[A-Za-z0-9_.-]{1,100}/[A-Za-z0-9_.-]{1,100}$'),
    issue_number integer NOT NULL CHECK (issue_number > 0),
    work_item_uuid uuid NOT NULL,
    -- The stopped attempt and the issue's intake generation when the stop
    -- was recorded: the row is current only while neither moved on.
    attempt integer NOT NULL CHECK (attempt BETWEEN 1 AND 16),
    intake_generation bigint NOT NULL CHECK (intake_generation > 0),
    stage text NOT NULL CHECK (stage IN ('generation', 'verification')),
    stop text NOT NULL CHECK (stop IN ('generation-no-change', 'repair-no-change', 'generation-stopped', 'verification-refused', 'verification-stopped')),
    stopped_at timestamptz NOT NULL,
    state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'intent', 'sent', 'uncertain', 'superseded')),
    comment_id bigint CHECK (comment_id > 0),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    started_at timestamptz,
    finished_at timestamptz,
    PRIMARY KEY (repository, issue_number, work_item_uuid),
    CHECK ((stage = 'generation') = (stop IN ('generation-no-change', 'repair-no-change', 'generation-stopped'))),
    CHECK ((comment_id IS NOT NULL) = (state = 'sent')),
    -- A send starts at intent; a superseded row may have reached intent and
    -- stopped at the write fence, before any forge call.
    CHECK (state NOT IN ('intent', 'sent', 'uncertain') OR started_at IS NOT NULL),
    CHECK (state <> 'pending' OR started_at IS NULL),
    CHECK ((finished_at IS NOT NULL) = (state IN ('sent', 'uncertain', 'superseded')))
);
CREATE INDEX stop_feedback_pending ON stop_feedback(created_at) WHERE state = 'pending';

ALTER TABLE stop_feedback ENABLE ROW LEVEL SECURITY;
ALTER TABLE stop_feedback FORCE ROW LEVEL SECURITY;
CREATE POLICY stop_feedback_reader ON stop_feedback FOR SELECT
    USING (current_user = 'aisdlc_release_manager');
CREATE POLICY stop_feedback_writer ON stop_feedback FOR INSERT
    WITH CHECK (current_user = 'aisdlc_release_manager' AND state = 'pending');
CREATE POLICY stop_feedback_sender ON stop_feedback FOR UPDATE
    USING (current_user = 'aisdlc_release_manager') WITH CHECK (current_user = 'aisdlc_release_manager');
REVOKE ALL ON stop_feedback FROM PUBLIC;

-- The stop name of a generation that ended with SCC's no-change exit needs
-- its observed exit code. This SELECT-only policy admits the release manager
-- to execution_failures rows; it grants nothing by itself. Role provisioning
-- grants only request_id and exit_code, and only when admission feedback is
-- enabled (store.stopFeedbackSenderPrivileges).
CREATE POLICY stop_feedback_reader ON execution_failures FOR SELECT
    USING (current_user = 'aisdlc_release_manager');
