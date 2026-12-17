-- A required check that failed on infrastructure (issue #1358,
-- docs/operations/merge-controller.md#infrastructure-retry): a registry rate
-- limit, a lost runner or an artifact transfer error, named by a versioned
-- signature table (internal/checkretry), not by a defect of the candidate.
--
-- 'required-check-infra-retry' is the journal record of the one re-run of
-- the failed jobs the release manager may request for a pull request head.
-- Like a required-check-failed refusal it is a signed command bound to the
-- gate observation of the failed check, inserted already failed in one
-- transaction: never claimable, no merge effect, nothing sent. Unlike every
-- other reason but 'not-sent' it does not end the publication: the merge
-- controller observes the re-run and merges when it passes. The record is
-- written before the forge call, so a restart never re-runs the head again
-- (store.MergeJournal.RecordInfraRetry admits one per head).
--
-- 'required-check-infra' is the terminal refusal after the re-run failed
-- again on infrastructure: a platform stop, which the flow console and the
-- delivery funnel keep apart from a candidate defect (required-check-failed).
--
-- This only relaxes constraints: the reason check admits two more values,
-- and the partial unique index of 0040 (one request per publication that may
-- have sent) is replaced by one over fewer rows, which admits every row set
-- the old index admitted, exactly as 0040 narrowed the full key. It adds no
-- table, column, role, grant or row, so configuration upgrades may apply it
-- (see store.RelaxationMigrations). An older release reading a retry record
-- treats its publication as stopped (every reason but 'not-sent' was
-- terminal), the safe direction.
DROP INDEX merge_requests_publication_attempt;
CREATE UNIQUE INDEX merge_requests_publication_attempt ON merge_requests(publication_id)
    WHERE reason NOT IN ('not-sent', 'required-check-infra-retry');
ALTER TABLE merge_requests DROP CONSTRAINT merge_requests_reason_check;
ALTER TABLE merge_requests ADD CONSTRAINT merge_requests_reason_check
    CHECK(reason IN ('','expired','revoked','uncertain','rejected','not-sent','required-check-failed',
        'required-check-infra-retry','required-check-infra'));
