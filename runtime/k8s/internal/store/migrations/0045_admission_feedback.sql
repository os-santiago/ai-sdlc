-- Admission feedback (docs/operations/admission-feedback.md): an at-most-once
-- journal of the issue comment that tells an issue's author why admission did
-- not start work. The table is created empty and no migration fills it; only
-- an installation that enables admission feedback writes it.
--
-- One row per issue content revision: the admission controller inserts it
-- (pending) in the signed transaction that records the decision, so a
-- revision evaluated again (a redelivery, or a new authority revision with the
-- same issue content) never adds a second comment. generation is the first
-- generation that evaluated the revision. The release manager owns
-- the send: pending -> intent (before the forge call) -> sent or uncertain;
-- a pending row whose issue moved on, or an intent whose write fence finds it
-- moved on before the forge call, is superseded and never sent. An intent is
-- never sent again: uncertain is final.
--
-- The comment is rendered only from decision and codes, which are fixed values
-- (internal/admissionfeedback). reasons binds a row to the exact decision
-- for the supersede check. It is a copy of admissions.reasons and can contain
-- issue text (for example a section heading quoted in a reviewability
-- reason); it is never rendered into the comment.
CREATE TABLE admission_feedback (
    repository text NOT NULL CHECK (repository ~ '^[A-Za-z0-9_.-]{1,100}/[A-Za-z0-9_.-]{1,100}$'),
    issue_number integer NOT NULL CHECK (issue_number > 0),
    revision text NOT NULL CHECK (revision ~ '^[a-f0-9]{64}$'),
    generation bigint NOT NULL CHECK (generation > 0),
    decision text NOT NULL CHECK (decision IN ('needs-clarification','requires-decomposition','rejected')),
    codes text NOT NULL CHECK (codes ~ '^[a-z][a-z-]{0,39}(,[a-z][a-z-]{0,39}){0,15}$'),
    -- The decision's reasons exactly as admissions records them: the row is
    -- current only while the newest decision has the same reasons (and so
    -- the same codes). Never shown on the issue.
    reasons jsonb NOT NULL CHECK (jsonb_typeof(reasons) = 'array' AND octet_length(reasons::text) <= 65536),
    state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','intent','sent','uncertain','superseded')),
    comment_id bigint CHECK (comment_id > 0),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    started_at timestamptz,
    finished_at timestamptz,
    PRIMARY KEY (repository, issue_number, revision),
    CHECK ((comment_id IS NOT NULL) = (state = 'sent')),
    -- A send starts at intent; a superseded row may have reached intent and
    -- stopped at the write fence, before any forge call.
    CHECK (state NOT IN ('intent','sent','uncertain') OR started_at IS NOT NULL),
    CHECK (state <> 'pending' OR started_at IS NULL),
    CHECK ((finished_at IS NOT NULL) = (state IN ('sent','uncertain','superseded')))
);
CREATE INDEX admission_feedback_pending ON admission_feedback(created_at) WHERE state = 'pending';

ALTER TABLE admission_feedback ENABLE ROW LEVEL SECURITY;
ALTER TABLE admission_feedback FORCE ROW LEVEL SECURITY;
CREATE POLICY admission_feedback_reader ON admission_feedback FOR SELECT
    USING (current_user IN ('aisdlc_admission_controller','aisdlc_release_manager'));
CREATE POLICY admission_feedback_writer ON admission_feedback FOR INSERT
    WITH CHECK (current_user = 'aisdlc_admission_controller' AND state = 'pending');
CREATE POLICY admission_feedback_sender ON admission_feedback FOR UPDATE
    USING (current_user = 'aisdlc_release_manager') WITH CHECK (current_user = 'aisdlc_release_manager');
REVOKE ALL ON admission_feedback FROM PUBLIC;
