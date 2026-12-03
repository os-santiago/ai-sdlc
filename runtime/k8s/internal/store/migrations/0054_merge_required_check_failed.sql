-- A merge request the release manager stopped because a required check on
-- the pull request's head concluded as failed (issue #964). The request is
-- recorded already failed, in the transaction that inserted it, with reason
-- 'required-check-failed'; it was never queued for a claim and sent nothing.
-- Like every reason other than 'not-sent' it is terminal for the
-- publication: the partial unique index of 0040 and the attempt predicate
-- (store.mergeAttemptAllowed) admit no further request for it, so the merge
-- loop stops observing a pull request that cannot merge instead of waiting
-- until its authority expires. This only relaxes a constraint: the reason
-- check admits one more value. It adds no table, column, role, grant or
-- row, so configuration upgrades may apply it (see store.RelaxationMigrations).
ALTER TABLE merge_requests DROP CONSTRAINT merge_requests_reason_check;
ALTER TABLE merge_requests ADD CONSTRAINT merge_requests_reason_check
    CHECK(reason IN ('','expired','revoked','uncertain','rejected','not-sent','required-check-failed'));
