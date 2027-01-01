-- Superseded stop comments (issue #1744,
-- docs/operations/admission-feedback.md#superseded-stop-comments).
--
-- A lane that stopped terminally gets one stop comment, which asks the
-- reporter to retry. When a later attempt of the same work item (an
-- automatic retry) or a later lane of the same issue (a manual retry) then
-- opened a pull request, the stop comment stayed the issue's only, and
-- current, ai-sdlc word, so a delivered issue kept asking for a retry. The
-- release manager now posts one short note that supersedes the issue's newest
-- stop comment and names the pull request, through the same writer and the
-- same single forge effect (creating one comment); it never edits a comment.
--
-- The note is journaled on the stop comment's own row, at most once: these
-- columns are NULL for every existing row, which is what such a row is (no
-- note was ever posted), and the release manager moves a note through
-- pending -> intent (before the forge call) -> sent or uncertain, or
-- superseded when the stop row stopped being the issue's newest stop comment
-- before the send. The note is rendered only from fixed text and journal
-- values (the stop row's identity and the pull request number recorded in
-- the publication's proof); no model, generator, SCC or test output, and no
-- issue text, is stored here or rendered.
--
-- It adds no table, role or policy: the existing release manager policies
-- cover the row, and role provisioning extends its column update grant only
-- when admission feedback is enabled (store.stopFeedbackSenderPrivileges).
-- A release manager without the grant fails the note step, counted and
-- logged; stop comments are sent as before.
ALTER TABLE stop_feedback
    ADD COLUMN note_state text CHECK (note_state IN ('pending', 'intent', 'sent', 'uncertain', 'superseded')),
    ADD COLUMN note_pull_request integer CHECK (note_pull_request BETWEEN 1 AND 2147483647),
    ADD COLUMN note_comment_id bigint CHECK (note_comment_id > 0),
    ADD COLUMN note_created_at timestamptz,
    ADD COLUMN note_started_at timestamptz,
    ADD COLUMN note_finished_at timestamptz,
    -- A note supersedes a stop comment that was posted or may have been.
    ADD CONSTRAINT stop_feedback_note_stop_check CHECK (note_state IS NULL OR state IN ('sent', 'uncertain')),
    ADD CONSTRAINT stop_feedback_note_shape_check CHECK (
        (note_state IS NULL) = (note_pull_request IS NULL)
        AND (note_state IS NULL) = (note_created_at IS NULL)
        AND (note_comment_id IS NOT NULL) = (note_state IS NOT DISTINCT FROM 'sent')
        AND (note_state IS NULL OR note_state NOT IN ('intent', 'sent', 'uncertain') OR note_started_at IS NOT NULL)
        AND (note_state IS NOT DISTINCT FROM 'pending') <= (note_started_at IS NULL)
        AND (note_finished_at IS NOT NULL) = COALESCE(note_state IN ('sent', 'uncertain', 'superseded'), false));
CREATE INDEX stop_feedback_note_pending ON stop_feedback(note_created_at) WHERE note_state = 'pending';
-- The note candidate scan reads only recent stop rows without a note
-- (store.StopFeedbackNoteStopAge).
CREATE INDEX stop_feedback_note_candidates ON stop_feedback(repository, stopped_at) WHERE note_state IS NULL AND state IN ('sent', 'uncertain');
