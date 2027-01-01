-- Missing-tests verification repair (docs/operations/verification-repair.md,
-- issue #975). With verification repair enabled, a "no-test-change" or
-- "no-failing-test" refusal is repairable once, like "candidate-failed". The
-- verifier records its failure record (with the empty summary) and refusal
-- fact in the refusal's transaction exactly as for "candidate-failed"; the
-- repair child gets fixed, trusted feedback selected by the reason, never
-- anything derived from the candidate.
--
-- No row is added or changed: every existing record and feedback row is a
-- "candidate-failed" one, which is what the new column defaults to.

-- The failure record admits the two missing-tests reasons.
ALTER TABLE verification_failures DROP CONSTRAINT verification_failures_reason_check;
ALTER TABLE verification_failures ADD CONSTRAINT verification_failures_reason_check
    CHECK (reason IN ('candidate-failed', 'no-test-change', 'no-failing-test'));
-- A unique binding over columns the record already has (its primary key is
-- part of it, so no row can violate it), for the feedback's reason below.
ALTER TABLE verification_failures ADD CONSTRAINT verification_failures_reason_binding UNIQUE (verification_id, reason);

-- The child's feedback names the refusal's reason, bound by the database to
-- the reason of the failure record it was derived from. A missing-tests
-- reason carries exactly the canonical empty summary, so its child can read
-- nothing candidate-derived.
ALTER TABLE verification_repair_feedback
    ADD COLUMN reason text NOT NULL DEFAULT 'candidate-failed'
        CHECK (reason IN ('candidate-failed', 'no-test-change', 'no-failing-test')),
    ADD CONSTRAINT verification_repair_feedback_reason_binding
        FOREIGN KEY (verification_id, reason) REFERENCES verification_failures(verification_id, reason),
    ADD CONSTRAINT verification_repair_feedback_missing_tests_empty
        CHECK (reason = 'candidate-failed' OR summary = convert_to('{"failingTests":[],"compilerErrors":[],"missingDependencies":false,"truncated":false}', 'UTF8'));
