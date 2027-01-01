-- CI-failure repair round declarations (issue #964, docs/operations/ci-failure-repair.md).
-- This only relaxes a constraint, as 0058 and 0077 did: the declaration
-- check of 0046 admits one more item ID shape. It adds no table, column,
-- role, grant, policy or row, so configuration upgrades may apply it (see
-- store.RelaxationMigrations).
--
-- A CI-failure repair round is a round of the external review lineage whose
-- items are failed required checks (cifailure.Items), not review threads.
-- Their IDs are "CHECK_" followed by 24 lowercase hex digits
-- (cifailure.ItemID), which never collide with a review thread ID
-- ("PRRT_..."). The round's child journals its declaration with its
-- candidate exactly as an external review child does; 0046 admitted only
-- PRRT_ IDs, so a child that declared the failed check addressed could not
-- capture its candidate and the round expired as required-check-failed.
-- The widened check admits either ID shape and keeps the bound of 0046: at
-- most 10 IDs. A round's items are one kind (externalreview.ItemsKind),
-- which the capture binds through the round's feedback digest, not this
-- check. Every row the replaced check admitted satisfies the new one.
--
-- The review thread replies journal (external_review_replies.thread_id)
-- stays PRRT_ only: a check item is never replied to or resolved.
ALTER TABLE execution_candidates DROP CONSTRAINT execution_candidates_external_review_addressed_check;
ALTER TABLE execution_candidates ADD CONSTRAINT execution_candidates_external_review_addressed_check
    CHECK (external_review_addressed ~ '^\[("(PRRT_[A-Za-z0-9_-]{1,96}|CHECK_[a-f0-9]{24})"(,"(PRRT_[A-Za-z0-9_-]{1,96}|CHECK_[a-f0-9]{24})"){0,9})?\]$');
