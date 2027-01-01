-- Candidate-analysis verification repair (issue #1872,
-- docs/operations/verification-repair.md#analysis-refusals). A candidate
-- whose analysis command (verification.analysis, for example ruff check)
-- passed on the base and failed on the candidate is refused as
-- 'candidate-analysis'. With verification repair enabled it is now
-- repairable once: the verifier records a failure record whose summary lists
-- only the failed analysis commands (their manifest index and exit code)
-- and, for a known tool, the locations and rule codes it reported in files
-- the candidate changed, never a message; the repair child reads it.
--
-- This only relaxes constraints, as 0058 and 0081 did: the failure record's
-- and the repair feedback row's reason checks admit one more value, and the
-- feedback row's empty-summary check lets that reason carry a summary as
-- 'candidate-failed' does (its shape is checked by every reader,
-- repair.SummaryShape). Every existing row satisfies the new checks. It adds
-- no table, column, role, grant, policy or row, so configuration upgrades may
-- apply it (see store.RelaxationMigrations). A verifier running against a
-- schema without it has the record refused and records the plain refusal
-- instead, exactly as before (a summary never blocks a refusal), so the
-- refusal stays terminal.
ALTER TABLE verification_failures DROP CONSTRAINT verification_failures_reason_check;
ALTER TABLE verification_failures ADD CONSTRAINT verification_failures_reason_check
    CHECK (reason IN ('candidate-failed', 'no-test-change', 'no-failing-test', 'out-of-publication-scope', 'delta-too-large',
        'module-mismatch', 'candidate-analysis'));
ALTER TABLE verification_repair_feedback DROP CONSTRAINT verification_repair_feedback_reason_check;
ALTER TABLE verification_repair_feedback ADD CONSTRAINT verification_repair_feedback_reason_check
    CHECK (reason IN ('candidate-failed', 'no-test-change', 'no-failing-test', 'out-of-publication-scope', 'delta-too-large',
        'module-mismatch', 'candidate-analysis'));
ALTER TABLE verification_repair_feedback DROP CONSTRAINT verification_repair_feedback_missing_tests_empty;
ALTER TABLE verification_repair_feedback ADD CONSTRAINT verification_repair_feedback_missing_tests_empty
    CHECK (reason IN ('candidate-failed', 'candidate-analysis')
        OR summary = convert_to('{"failingTests":[],"compilerErrors":[],"missingDependencies":false,"truncated":false}', 'UTF8'));
