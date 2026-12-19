-- Stranded publications (issue #1508, docs/operations/merge-controller.md#stranded-publications).
-- A published, unmerged pull request whose passed review, generation or
-- verification was recorded under another configuration than the release
-- manager's current one (an upgrade changed the authority, the intake
-- configuration, the execution or review profile, the review configuration,
-- which binds the worker and mailbox images, or the verification recipe) is
-- never selected by the merge loop again. Before this table nothing recorded
-- it: the merge loop returned no work, the intake kept the repository busy
-- for up to its merge wait, and the issue was never delivered again.
--
-- The release manager, which evaluates the merge selection, records each
-- such publication once (state stranded) with a reason from a closed set,
-- logs it once, and removes the row again while it is still only stranded
-- if the publication becomes selectable again (a rollback) or leaves the
-- merge loop's reach (merged, withdrawn, superseded by a new generation).
-- After a settle period it supersedes the pull request: stranded -> intent
-- (before any forge call) -> superseded (commented and closed, or already
-- closed by a person), merged (merged outside, nothing written) or uncertain
-- (a send whose outcome is unknown, final). A send that stopped before any
-- forge request returns to stranded. An intent is never sent again.
--
-- The intake reads only the publication, state and finish time: a stranded
-- publication no longer keeps its repository busy, and a superseded one
-- lets the intake deliver its issue again as a new generation. The table
-- is created empty and no migration fills it.
CREATE TABLE merge_strandings (
    publication_id text PRIMARY KEY REFERENCES publication_requests(id),
    repository text NOT NULL CHECK (repository ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}$'),
    issue_number integer NOT NULL CHECK (issue_number BETWEEN 1 AND 2147483647),
    pull_request integer NOT NULL CHECK (pull_request BETWEEN 1 AND 2147483647),
    branch text NOT NULL CHECK (branch ~ '^ai-sdlc/issue-[1-9][0-9]{0,9}-[a-f0-9]{32}$'),
    reason text NOT NULL CHECK (reason IN ('authority', 'intake', 'execution-profile', 'review-profile', 'review-configuration', 'recipe')),
    state text NOT NULL DEFAULT 'stranded' CHECK (state IN ('stranded', 'intent', 'superseded', 'merged', 'uncertain')),
    comment_id bigint CHECK (comment_id > 0),
    first_observed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    observed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    started_at timestamptz,
    finished_at timestamptz,
    CHECK (observed_at >= first_observed_at),
    CHECK (comment_id IS NULL OR state = 'superseded'),
    CHECK ((started_at IS NULL) = (state = 'stranded')),
    CHECK ((finished_at IS NOT NULL) = (state IN ('superseded', 'merged', 'uncertain')))
);
CREATE INDEX merge_strandings_stranded ON merge_strandings(first_observed_at) WHERE state = 'stranded';

ALTER TABLE merge_strandings ENABLE ROW LEVEL SECURITY;
ALTER TABLE merge_strandings FORCE ROW LEVEL SECURITY;
CREATE POLICY merge_stranding_reader ON merge_strandings FOR SELECT USING (current_user = 'aisdlc_release_manager');
CREATE POLICY merge_stranding_writer ON merge_strandings FOR INSERT WITH CHECK (current_user = 'aisdlc_release_manager' AND state = 'stranded');
CREATE POLICY merge_stranding_updater ON merge_strandings FOR UPDATE USING (current_user = 'aisdlc_release_manager') WITH CHECK (current_user = 'aisdlc_release_manager');
-- Only a row that never reached intent may be removed: every send keeps its record.
CREATE POLICY merge_stranding_remover ON merge_strandings FOR DELETE USING (current_user = 'aisdlc_release_manager' AND state = 'stranded');
CREATE POLICY intake_lane_reader ON merge_strandings FOR SELECT USING (current_user = 'aisdlc_intake');
CREATE POLICY flow_console_reader ON merge_strandings FOR SELECT USING (current_user = 'aisdlc_flow_console');
REVOKE ALL ON merge_strandings FROM PUBLIC;
