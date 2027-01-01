-- An independent review stopped by its model provider (issue #1650,
-- docs/operations/review-model-guard.md#model-provider-stops). Until now a
-- review call that failed at the model provider stopped the review with the
-- bare reason 'uncertain', so the flow console recorded the verdict as
-- uncertain, the factory counted it as a review rejection and the regression
-- battery could not tell it from a reviewer that never answered. The review
-- broker now stops it with the model call stop it followed, from the fixed
-- set of migration 0091 (store.ModelStops) prefixed 'model-':
-- 'model-provider-rate-limited' (the provider still answered HTTP 429 once
-- the gateway's retry window or the call's budget was spent),
-- 'model-provider' (any other provider failure, or a gateway deadline),
-- 'model-provider-request-too-large' (a request the upstream cannot take)
-- and 'model-deadline' (the call's deadline left no time to dispatch it).
-- Like 'uncertain' and 'review-budget-exhausted' each is a safe stop without
-- a verdict: never a refusal of the work, never review feedback, and
-- terminal for the run like every other failed reason.
--
-- Stop feedback (0075) may now name every review stop without a verdict
-- (uncertain, expired, review-budget-exhausted and the model stops above;
-- never revoked): the stop 'review-stopped' at the review stage, beside
-- 'criterion-conflict' and 'review-changes-requested'. Its comment names the
-- model provider as the cause when a model stop caused it.
--
-- This only relaxes constraints: the review reason check and the stop
-- feedback stop check admit more values, and the review pairing check admits
-- one more review stop; every existing row satisfies them. It adds no table,
-- column, role, grant or row, so configuration upgrades may apply it (see
-- store.RelaxationMigrations). A broker running against a schema without it
-- has the reason refused and stops the review as 'uncertain', as before.
ALTER TABLE review_runs DROP CONSTRAINT review_runs_reason_check;
ALTER TABLE review_runs ADD CONSTRAINT review_runs_reason_check
    CHECK(reason IN ('','expired','revoked','uncertain','rejected','request-changes','review-budget-exhausted','criterion-conflict',
        'model-provider','model-provider-request-too-large','model-provider-rate-limited','model-deadline'));

ALTER TABLE stop_feedback DROP CONSTRAINT stop_feedback_stop_check;
ALTER TABLE stop_feedback ADD CONSTRAINT stop_feedback_stop_check
    CHECK (stop IN ('generation-no-change', 'repair-no-change', 'generation-stopped', 'verification-refused', 'verification-stopped', 'criterion-conflict',
        'already-satisfied-unconfirmed', 'already-satisfied-unconfirmed-modified', 'module-mismatch', 'review-changes-requested', 'review-stopped'));
ALTER TABLE stop_feedback DROP CONSTRAINT stop_feedback_review_stop_check;
ALTER TABLE stop_feedback ADD CONSTRAINT stop_feedback_review_stop_check
    CHECK ((stage = 'review') = (stop IN ('criterion-conflict', 'review-changes-requested', 'review-stopped')));
