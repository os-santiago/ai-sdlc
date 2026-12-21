-- Retried publications (issues #1587 and #1360,
-- docs/operations/merge-controller.md#retried-publications).
--
-- A retry (the trigger label removed and added again) records the issue as a
-- new intake generation, and the new generation publishes its own pull
-- request on its own branch. The earlier generation's pull request, left open
-- by a merge-stage stop such as required-check-failed, is no longer the
-- issue's current generation, so neither the merge loop nor the
-- configuration strandings of 0084 select it, and it stayed open with its
-- branch.
--
-- Reason 'retried' records such a publication once a newer generation of the
-- same issue has published. The release manager supersedes its pull request
-- (a comment linking the new one, then close) through the same journal and
-- write fence as 0084's reasons, then deletes its publication branch:
-- branch_state is 'pending' once the release manager itself closed the pull
-- request, then 'deleted' (deleted by a conditional ref update bound to the
-- proven head), 'absent' (already gone) or 'kept' (the branch moved, or the
-- pull request was reopened or merged: not the work the journal proved, so
-- it is left alone). A deletion that failed stays pending and is tried again
-- no earlier than branch_retry_at; the ref update is conditional on the
-- proven head, so trying it again can never delete anything else.
--
-- The intake reads only the stranding's generation and state; a retried
-- row's generation is never the issue's current one, so it never authorizes
-- a re-delivery. The new columns are added empty, existing rows keep their
-- meaning, and role provisioning grants the release manager UPDATE on them
-- (store.MergeGrants). The flow console reads neither.
ALTER TABLE merge_strandings DROP CONSTRAINT merge_strandings_reason_check;
ALTER TABLE merge_strandings ADD CONSTRAINT merge_strandings_reason_check
    CHECK (reason IN ('authority', 'intake', 'execution-profile', 'review-profile', 'review-configuration', 'recipe', 'retried'));
ALTER TABLE merge_strandings DROP CONSTRAINT merge_strandings_reported_reason_check;
ALTER TABLE merge_strandings ADD CONSTRAINT merge_strandings_reported_reason_check
    CHECK (reported_reason IN ('authority', 'intake', 'execution-profile', 'review-profile', 'review-configuration', 'recipe', 'retried'));
ALTER TABLE merge_strandings ADD COLUMN branch_state text
    CONSTRAINT merge_strandings_branch_state_check CHECK (branch_state IN ('pending', 'deleted', 'absent', 'kept'));
ALTER TABLE merge_strandings ADD COLUMN branch_retry_at timestamptz;
-- Only a retried pull request the release manager closed (with its comment)
-- has a branch to delete; a retry time belongs to a pending deletion only.
ALTER TABLE merge_strandings ADD CONSTRAINT merge_strandings_branch_owner
    CHECK (branch_state IS NULL OR (reason = 'retried' AND state = 'superseded' AND comment_id IS NOT NULL));
-- IS NOT DISTINCT FROM: a retry time with a NULL branch_state must fail the
-- check, not pass it as UNKNOWN.
ALTER TABLE merge_strandings ADD CONSTRAINT merge_strandings_branch_retry
    CHECK (branch_retry_at IS NULL OR branch_state IS NOT DISTINCT FROM 'pending');
CREATE INDEX merge_strandings_branch_pending ON merge_strandings(finished_at) WHERE branch_state = 'pending';
