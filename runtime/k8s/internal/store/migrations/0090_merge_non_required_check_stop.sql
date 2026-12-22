-- A head held only by failed checks that are not required, under the
-- manifest's strictChecks (issues #1502 and #1589,
-- docs/operations/merge-controller.md#a-check-that-is-not-required-failed).
-- Waiting never turns such a head ready, and before this migration nothing
-- bounded the wait, so the issue's lane stayed held.
--
-- 'non-required-check-infra-failure': every such check failed on
-- infrastructure (internal/checkretry signatures) and the head's one re-run
-- could not clear it: the forge cannot re-run the workflow run (CodeQL
-- default setup answers 403 "This workflow run cannot be retried"), the
-- credential lacks the Actions write permission, or the re-run failed again.
-- 'non-required-check-failed': such a check failed without an
-- infrastructure signature (a real finding) and stayed failed for the merge
-- controller's bounded wait. Like 'required-check-failed', each is a signed
-- command bound to the terminal gate observation, inserted already failed in
-- one transaction: never claimable, no merge effect, nothing sent, and
-- terminal for the publication, so the lane is freed.
--
-- This only relaxes a constraint: the reason check admits two more values.
-- The partial unique index of 0080 already counts both as attempts (it
-- leaves out only 'not-sent' and 'required-check-infra-retry'). It adds no
-- table, column, role, grant or row, so configuration upgrades may apply it
-- (see store.RelaxationMigrations). An older release reads either reason as
-- a stop of its publication (every reason but 'not-sent' and
-- 'required-check-infra-retry' is terminal), the safe direction.
ALTER TABLE merge_requests DROP CONSTRAINT merge_requests_reason_check;
ALTER TABLE merge_requests ADD CONSTRAINT merge_requests_reason_check
    CHECK(reason IN ('','expired','revoked','uncertain','rejected','not-sent','required-check-failed',
        'required-check-infra-retry','non-required-check-infra-failure','non-required-check-failed'));
