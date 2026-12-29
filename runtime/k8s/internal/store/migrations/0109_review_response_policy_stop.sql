-- The response policy rule of an independent review stopped at its model
-- answer (issue #1856, docs/operations/review-model-guard.md#response-policy-stops).
-- Until now a review whose answer the broker's response policy refused (a
-- verdict line the parser refuses, a verdict on the first turn, a tool the
-- review does not offer, invalid read arguments, ...) stopped with the bare
-- reason 'uncertain', so the flow console, the factory and the regression
-- battery could not tell a model-format mismatch from a policy violation.
-- The review broker now stops it with 'response-policy-' and the rule that
-- refused the answer, from a fixed set (store.ReviewResponsePolicyRefusals,
-- modelbroker.ResponseRefusals). It names the rule only, never the answer.
-- Like 'uncertain' each is a safe stop without a verdict: never a refusal of
-- the work, never review feedback, never a repair, and terminal for the run
-- like every other failed reason. Stop feedback names it 'review-stopped'
-- (store.ReviewStoppedReasons), as it named the 'uncertain' stop before.
--
-- This only relaxes constraints, exactly as 0057 and 0093 did: the review
-- reason check admits more values, and every existing row satisfies it (no
-- row has a new value). It adds no table, column, role, grant or row, so
-- configuration upgrades may apply it (see store.RelaxationMigrations). A
-- broker running against a schema without it has the reason refused and
-- stops the review as 'uncertain', as before.
ALTER TABLE review_runs DROP CONSTRAINT review_runs_reason_check;
ALTER TABLE review_runs ADD CONSTRAINT review_runs_reason_check
    CHECK(reason IN ('','expired','revoked','uncertain','rejected','request-changes','review-budget-exhausted','criterion-conflict',
        'model-provider','model-provider-request-too-large','model-provider-rate-limited','model-deadline',
        'response-policy-envelope', 'response-policy-served-model', 'response-policy-finish-reason', 'response-policy-tool-count',
        'response-policy-tool-text', 'response-policy-tool-id', 'response-policy-tool-outside-surface', 'response-policy-tool-arguments',
        'response-policy-verdict-length', 'response-policy-verdict-control-character', 'response-policy-verdict-fence', 'response-policy-verdict-marker-count',
        'response-policy-verdict-html', 'response-policy-verdict-last-line', 'response-policy-fenced-verdict-tool-final', 'response-policy-verdict-on-first-turn',
        'response-policy-reask-approval', 'response-policy-reask-request', 'response-policy-forced-request', 'response-policy-observation-encoding'));
