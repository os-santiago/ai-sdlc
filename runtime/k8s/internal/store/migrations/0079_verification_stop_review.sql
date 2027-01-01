-- Stop feedback for an unconfirmed already-satisfied decision (issue #1371,
-- docs/operations/admission-feedback.md#stop-feedback). Since issue #1337
-- an already-satisfied decision that the independent reviewer did not
-- confirm (it disagreed, gave no usable answer, or was not asked) is
-- refused as "no-failing-test": tests written for the acceptance criteria
-- already pass on the base code. The stop comment for that refusal must not
-- tell the author to make the criteria observable, so the verifier's stop
-- record keeps the two enumerated values the stop log already prints
-- ("review=disagreed evidence=new-tests"), and the release manager selects
-- a dedicated fixed template from them.
--
-- review is the reviewer's outcome (confirmed, disagreed, uncertain or
-- not-asked) and evidence the decision's evidence kind (new-tests or
-- modified-files). Both are '' for every existing stop record, which is
-- what such a record is (no earlier release records them), for every
-- decision other than no-failing-test and already-satisfied, and for any
-- record written by a verifier role provisioned before its column grant
-- (the verifier then records the stop without them). An empty value renders
-- the comment exactly as before. Neither column holds text from the
-- reviewer, the issue or a test run.
--
-- The SELECT-only policy admits the release manager to stop records; it
-- grants nothing by itself. Role provisioning grants only verification_id,
-- decision, review and evidence, and only when admission feedback is
-- enabled (store.stopFeedbackSenderPrivileges). The stop feedback journal
-- admits the one new stop, already-satisfied-unconfirmed, at the
-- verification stage (the stage checks of 0075 and 0077 already exclude it
-- from the generation and review stages).
ALTER TABLE verification_stops
    ADD COLUMN review text NOT NULL DEFAULT '' CHECK (review IN ('', 'confirmed', 'disagreed', 'uncertain', 'not-asked')),
    ADD COLUMN evidence text NOT NULL DEFAULT '' CHECK (evidence IN ('', 'new-tests', 'modified-files')),
    ADD CONSTRAINT verification_stops_review_decision_check
        CHECK ((review = '' OR decision IN ('no-failing-test', 'already-satisfied')) AND (evidence = '' OR review <> ''));

CREATE POLICY stop_feedback_reader ON verification_stops FOR SELECT USING (current_user = 'aisdlc_release_manager');

ALTER TABLE stop_feedback DROP CONSTRAINT stop_feedback_stop_check;
ALTER TABLE stop_feedback ADD CONSTRAINT stop_feedback_stop_check
    CHECK (stop IN ('generation-no-change', 'repair-no-change', 'generation-stopped', 'verification-refused', 'verification-stopped', 'criterion-conflict',
        'already-satisfied-unconfirmed'));
