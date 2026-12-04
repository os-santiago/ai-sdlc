-- An independent review that reached its step budget without a verdict
-- (issue #978). The review broker stops it with reason
-- 'review-budget-exhausted' instead of a bare 'uncertain', so the flow console
-- names why the candidate was never judged. Like 'uncertain' it is a safe
-- stop without a verdict: never a refusal of the work, never review feedback,
-- and terminal for the run like every other failed reason. This only relaxes
-- a constraint: the reason check admits one more value. It adds no table,
-- column, role, grant or row, so configuration upgrades may apply it (see
-- store.RelaxationMigrations). A broker running against a schema without it
-- has the reason refused and stops the review as 'uncertain'.
ALTER TABLE review_runs DROP CONSTRAINT review_runs_reason_check;
ALTER TABLE review_runs ADD CONSTRAINT review_runs_reason_check
    CHECK(reason IN ('','expired','revoked','uncertain','rejected','request-changes','review-budget-exhausted'));
