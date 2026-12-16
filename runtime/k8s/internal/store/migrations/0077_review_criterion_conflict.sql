-- An independent review that judged the issue's acceptance criteria
-- contradictory or unsatisfiable under the project's verification (issue
-- #1022). The reviewer marks its request for changes with the fixed
-- CRITERION-CONFLICT line; the verifier records the feedback as for any
-- rejection and stops the run with reason 'criterion-conflict' instead of
-- 'request-changes', so no review repair reads it and the work stops without
-- spending a repair. Like every failed reason it is terminal for the run.
--
-- Stop feedback (0075) may name that stop on the issue: the stage 'review'
-- and the stop 'criterion-conflict', which belong together.
--
-- This only relaxes constraints: the review reason check and the stop
-- feedback stage and stop checks admit one more value each, and the new
-- pairing check holds for every row the replaced checks admitted (none had
-- the review stage or the criterion-conflict stop). It adds no table, column,
-- role, grant or row, so configuration upgrades may apply it (see
-- store.RelaxationMigrations). A verifier running against a schema without it
-- has the reason refused, and the review stops at rejection-commit, again
-- without a repair.
ALTER TABLE review_runs DROP CONSTRAINT review_runs_reason_check;
ALTER TABLE review_runs ADD CONSTRAINT review_runs_reason_check
    CHECK(reason IN ('','expired','revoked','uncertain','rejected','request-changes','review-budget-exhausted','criterion-conflict'));

ALTER TABLE stop_feedback DROP CONSTRAINT stop_feedback_stage_check;
ALTER TABLE stop_feedback ADD CONSTRAINT stop_feedback_stage_check
    CHECK (stage IN ('generation', 'verification', 'review'));
ALTER TABLE stop_feedback DROP CONSTRAINT stop_feedback_stop_check;
ALTER TABLE stop_feedback ADD CONSTRAINT stop_feedback_stop_check
    CHECK (stop IN ('generation-no-change', 'repair-no-change', 'generation-stopped', 'verification-refused', 'verification-stopped', 'criterion-conflict'));
ALTER TABLE stop_feedback ADD CONSTRAINT stop_feedback_review_stop_check
    CHECK ((stage = 'review') = (stop = 'criterion-conflict'));
