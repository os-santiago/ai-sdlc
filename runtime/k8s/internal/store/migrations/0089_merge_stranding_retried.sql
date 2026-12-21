-- Retried publications (issue #1587, docs/operations/merge-controller.md#retried-publications).
-- This only relaxes constraints, exactly as 0054 and 0080 did: the stranding
-- journal's reason checks admit one more value. It adds no table, column,
-- role, grant, policy or row, so configuration upgrades may apply it (see
-- store.RelaxationMigrations). A release manager running against a schema
-- without it has the new rows refused: its stranding observation then stops
-- safely each poll, as for any refused journal write, and nothing is sent to
-- the forge.
--
-- A retry (the trigger label removed and added again) records the issue as a
-- new intake generation, and the new generation publishes its own pull
-- request on its own branch. The earlier generation's pull request, left open
-- by a merge-stage stop such as required-check-failed, is no longer the
-- issue's current generation, so neither the merge loop nor the
-- configuration strandings of 0084 select it. Reason 'retried' records such
-- a publication once a newer generation of the same issue has published, and
-- the release manager supersedes its pull request (comment linking the new
-- one, then close) through the same journal and write fence as 0084's
-- reasons. The intake reads only the stranding's generation and state; a
-- retried row's generation is never the issue's current one, so it never
-- authorizes a re-delivery.
ALTER TABLE merge_strandings DROP CONSTRAINT merge_strandings_reason_check;
ALTER TABLE merge_strandings ADD CONSTRAINT merge_strandings_reason_check
    CHECK (reason IN ('authority', 'intake', 'execution-profile', 'review-profile', 'review-configuration', 'recipe', 'retried'));
ALTER TABLE merge_strandings DROP CONSTRAINT merge_strandings_reported_reason_check;
ALTER TABLE merge_strandings ADD CONSTRAINT merge_strandings_reported_reason_check
    CHECK (reported_reason IN ('authority', 'intake', 'execution-profile', 'review-profile', 'review-configuration', 'recipe', 'retried'));
