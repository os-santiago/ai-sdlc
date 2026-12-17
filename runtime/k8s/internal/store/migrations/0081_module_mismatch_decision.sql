-- The module-mismatch verification decision (issue #1353). This only relaxes
-- constraints, exactly as 0058 and 0077 did: each reason, decision or stop
-- check admits one more value. It adds no table, column, role, grant, policy
-- or row, so configuration upgrades may apply it (see
-- store.RelaxationMigrations). A component running against a schema without
-- it has the new value refused and falls back exactly as before: the
-- verifier records a plain refusal ("comparison-failed") without a failure
-- record or stop decision (so it is never repaired, and the flow console
-- names no decision), and the release manager posts no stop comment for it.
--
-- The verifier refuses a candidate that changes only modules other than the
-- one its issue explicitly declares, before any pod runs, with decision
-- 'module-mismatch'. With verification repair enabled the refusal is
-- repairable once, like a publication scope refusal: its failure record
-- carries exactly the canonical empty summary (verification_repair_feedback's
-- missing_tests_empty check already requires that of every reason other than
-- 'candidate-failed'), and its child gets fixed feedback naming the module
-- the issue declares, never a candidate path. A terminal module-mismatch
-- refusal gets its own stop comment at the verification stage.
ALTER TABLE verification_stops DROP CONSTRAINT verification_stops_decision_check;
ALTER TABLE verification_stops ADD CONSTRAINT verification_stops_decision_check
    CHECK (decision IN ('', 'incomplete-evidence', 'invalid-delta', 'harness-changed', 'test-deleted',
        'no-test-change', 'uncertain', 'candidate-failed', 'no-cross-report', 'regression', 'no-failing-test', 'baseline-failing',
        'candidate-secret', 'candidate-analysis', 'out-of-publication-scope', 'delta-too-large', 'already-satisfied',
        'candidate-dependencies-unavailable', 'verification-timeout', 'verification-out-of-memory', 'module-mismatch'));
ALTER TABLE verification_failures DROP CONSTRAINT verification_failures_reason_check;
ALTER TABLE verification_failures ADD CONSTRAINT verification_failures_reason_check
    CHECK (reason IN ('candidate-failed', 'no-test-change', 'no-failing-test', 'out-of-publication-scope', 'delta-too-large',
        'module-mismatch'));
ALTER TABLE verification_repair_feedback DROP CONSTRAINT verification_repair_feedback_reason_check;
ALTER TABLE verification_repair_feedback ADD CONSTRAINT verification_repair_feedback_reason_check
    CHECK (reason IN ('candidate-failed', 'no-test-change', 'no-failing-test', 'out-of-publication-scope', 'delta-too-large',
        'module-mismatch'));
ALTER TABLE stop_feedback DROP CONSTRAINT stop_feedback_stop_check;
ALTER TABLE stop_feedback ADD CONSTRAINT stop_feedback_stop_check
    CHECK (stop IN ('generation-no-change', 'repair-no-change', 'generation-stopped', 'verification-refused', 'verification-stopped', 'criterion-conflict',
        'already-satisfied-unconfirmed', 'module-mismatch'));
