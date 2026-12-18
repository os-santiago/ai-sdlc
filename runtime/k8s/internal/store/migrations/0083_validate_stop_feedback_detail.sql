-- Commit 0082's exclusive locks before scanning existing rows. Both
-- constraints already apply to new writes while validation runs.
ALTER TABLE verification_stops VALIDATE CONSTRAINT verification_stops_review_decision_check;
ALTER TABLE stop_feedback VALIDATE CONSTRAINT stop_feedback_stop_check;
