-- Publication scope is checked before verification and stops publication at
-- once (issue #982). This only relaxes constraints: each reason or decision
-- check admits more values. It adds no table, column, role, grant or row, so
-- configuration upgrades may apply it (see store.RelaxationMigrations). A
-- component running against a schema without it has the new value refused
-- and falls back exactly as before: the verifier records a plain refusal
-- without a failure record or stop decision, and the release manager leaves
-- the request queued until it expires.
--
-- The verifier refuses a candidate outside the bound manifest's publication
-- policy before any pod runs, with decision 'out-of-publication-scope' or
-- 'delta-too-large'. With verification repair enabled the refusal is
-- repairable once, like a missing-tests refusal: its failure record carries
-- exactly the canonical empty summary (verification_repair_feedback's
-- missing_tests_empty check already requires that of every reason other
-- than 'candidate-failed'), and its child gets fixed feedback naming the
-- reason class and the manifest's own patterns, never a candidate path.
ALTER TABLE verification_stops DROP CONSTRAINT verification_stops_decision_check;
ALTER TABLE verification_stops ADD CONSTRAINT verification_stops_decision_check
    CHECK (decision IN ('', 'incomplete-evidence', 'invalid-delta', 'harness-changed', 'test-deleted',
        'no-test-change', 'uncertain', 'candidate-failed', 'no-cross-report', 'regression', 'no-failing-test', 'baseline-failing',
        'candidate-secret', 'candidate-analysis', 'out-of-publication-scope', 'delta-too-large'));
ALTER TABLE verification_failures DROP CONSTRAINT verification_failures_reason_check;
ALTER TABLE verification_failures ADD CONSTRAINT verification_failures_reason_check
    CHECK (reason IN ('candidate-failed', 'no-test-change', 'no-failing-test', 'out-of-publication-scope', 'delta-too-large'));
ALTER TABLE verification_repair_feedback DROP CONSTRAINT verification_repair_feedback_reason_check;
ALTER TABLE verification_repair_feedback ADD CONSTRAINT verification_repair_feedback_reason_check
    CHECK (reason IN ('candidate-failed', 'no-test-change', 'no-failing-test', 'out-of-publication-scope', 'delta-too-large'));

-- The release manager stops a queued, never claimed publication at once when
-- its refusal is deterministic: the delta is outside the publication policy
-- ('out-of-publication-scope', 'delta-too-large'), its tree plan is refused
-- for another reason ('tree-plan-refused'), or its pinned source could not be
-- fetched within the bounded attempts ('source-unavailable'). Like 'expired'
-- these are terminal for the request and leave no effect.
ALTER TABLE publication_requests DROP CONSTRAINT publication_requests_reason_check;
ALTER TABLE publication_requests ADD CONSTRAINT publication_requests_reason_check
    CHECK (reason IN ('', 'expired', 'revoked', 'uncertain', 'rejected',
        'out-of-publication-scope', 'delta-too-large', 'tree-plan-refused', 'source-unavailable'));
