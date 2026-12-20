-- A terminal request for changes made visible (issue #1504,
-- docs/operations/independent-review-controller.md#enumerated-findings and
-- docs/operations/admission-feedback.md#stop-feedback).
--
-- The independent reviewer's request for changes is private model text
-- (review_feedback, readable only by the verifier and the repair stages).
-- The operator could not tell why a review refused a candidate without
-- crossing that boundary. The reviewer now lists each problem as a fixed
-- line (reviewresult.FindingLine); the verifier records only the
-- enumerated values of those lines here, in the transaction that records
-- the rejection: the acceptance criterion index (0 for none), a category
-- and a severity, each from a closed set. No text from the reviewer, the
-- issue or the candidate is stored. The flow console observer reads these
-- rows; review_feedback keeps its readers.
--
-- The table is created empty and no migration fills it: reviews recorded
-- before it have no findings, and a review whose reviewer wrote no finding
-- line has none either.
CREATE TABLE review_findings (
    review_id text NOT NULL REFERENCES review_feedback(review_id),
    ordinal smallint NOT NULL CHECK (ordinal BETWEEN 1 AND 8),
    criterion smallint NOT NULL CHECK (criterion BETWEEN 0 AND 99),
    category text NOT NULL CHECK (category IN ('criterion-unmet', 'missing-test', 'test-not-executed', 'regression', 'scope', 'security', 'defect', 'other')),
    severity text NOT NULL CHECK (severity IN ('blocking', 'major', 'minor')),
    PRIMARY KEY (review_id, ordinal)
);
ALTER TABLE review_findings ENABLE ROW LEVEL SECURITY;
ALTER TABLE review_findings FORCE ROW LEVEL SECURITY;
-- Written only in the transaction that stopped the review run as a request
-- for changes, so findings can never be added to an older review. The run's
-- xmin alone is not enough: it names the run row's latest update, and the
-- verifier may later update the run's cleanup fields, which gives the row
-- the xmin of that later transaction. The review_feedback row is
-- insert-only (no role may update it) and is inserted by the rejecting
-- transaction itself, so its xmin is that transaction for good; both must
-- be the current transaction (as for the verification stop record of 0051).
CREATE POLICY review_findings_writer ON review_findings FOR INSERT
    WITH CHECK (current_user = 'aisdlc_verifier'
        AND EXISTS (SELECT 1 FROM review_runs r WHERE r.id = review_findings.review_id
            AND r.state = 'failed' AND r.reason IN ('request-changes', 'criterion-conflict') AND r.xmin = pg_current_xact_id()::xid)
        AND EXISTS (SELECT 1 FROM review_feedback f WHERE f.review_id = review_findings.review_id
            AND f.xmin = pg_current_xact_id()::xid));
CREATE POLICY review_findings_reader ON review_findings FOR SELECT USING (current_user = 'aisdlc_verifier');
-- The read-only flow console observer (role provisioning grants exactly the
-- enumerated columns; store.flowConsoleColumns).
CREATE POLICY flow_console_reader ON review_findings FOR SELECT USING (current_user = 'aisdlc_flow_console');
REVOKE ALL ON review_findings FROM PUBLIC;

-- Stop feedback (0075) names a terminal request for changes: the stop
-- 'review-changes-requested' at the review stage, beside
-- 'criterion-conflict'. Both checks only admit one more value; every
-- existing row satisfies them.
ALTER TABLE stop_feedback DROP CONSTRAINT stop_feedback_stop_check;
ALTER TABLE stop_feedback ADD CONSTRAINT stop_feedback_stop_check
    CHECK (stop IN ('generation-no-change', 'repair-no-change', 'generation-stopped', 'verification-refused', 'verification-stopped', 'criterion-conflict',
        'already-satisfied-unconfirmed', 'already-satisfied-unconfirmed-modified', 'module-mismatch', 'review-changes-requested'));
ALTER TABLE stop_feedback DROP CONSTRAINT stop_feedback_review_stop_check;
ALTER TABLE stop_feedback ADD CONSTRAINT stop_feedback_review_stop_check
    CHECK ((stage = 'review') = (stop IN ('criterion-conflict', 'review-changes-requested')));
