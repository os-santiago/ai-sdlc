-- Stop feedback for every terminal verification stop
-- (docs/operations/admission-feedback.md#stop-feedback, issue #1552).
--
-- A verification refusal is terminal once the verifier has decided its
-- repair hand-off with a terminal outcome (terminal-rejection for a refusal
-- of a repaired candidate, or not-authorized, no-test-report, expired,
-- exhausted or stale): no repair can be derived from it any more. The stop
-- feedback writer could not see that decision, so it waited for the
-- original request to expire or for the 30-minute verification settle, and
-- an issue whose second lane ended at terminal-rejection kept showing only
-- the first lane's stale stop comment. The release manager now reads each
-- hand-off's verification and outcome to recognize the terminal stop as
-- soon as it is decided.
--
-- The stop comment of a refused verification also carries the refusal's
-- bounded failure summary (failing test names with their bounded failure
-- messages, compiler error locations with their bounded messages and the
-- missing-dependency flag; internal/failuresummary: charset-restricted,
-- secret-scanned when recorded and again when rendered, fenced as
-- untrusted data), so the issue's author sees what failed rather than a
-- generic reason. The release manager reads the summary of a failed
-- verification only.
--
-- Both policies are SELECT-only and grant nothing by themselves: role
-- provisioning grants only the columns named in
-- store.stopFeedbackSenderPrivileges, and only when admission feedback is
-- enabled. No table, column, constraint or row changes.
CREATE POLICY stop_feedback_reader ON verification_repair_handoffs FOR SELECT
    USING (current_user = 'aisdlc_release_manager');
CREATE POLICY stop_feedback_reader ON verification_failures FOR SELECT
    USING (current_user = 'aisdlc_release_manager' AND EXISTS (SELECT 1 FROM verification_requests r
        WHERE r.id = verification_failures.verification_id AND r.state = 'failed' AND r.reason = 'comparison-failed'));
