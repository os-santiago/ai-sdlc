-- Follow-ups of the stop feedback detail audit (issue #1374).
--
-- The 0079 review decision check admitted review='confirmed' together with
-- decision='no-failing-test', a combination the flow never produces: since
-- issue #1337 a confirmed review records the already-satisfied decision,
-- and only an unconfirmed one (disagreed, uncertain or not-asked) records
-- no-failing-test. The tightened check admits 'confirmed' only with
-- 'already-satisfied' and keeps every other pairing the replaced check
-- admitted; it holds for every existing stop record, which can carry the
-- refused combination only if a verifier wrote it (none does).
--
-- The same migration admits the already-satisfied-unconfirmed-modified
-- stop of the stop feedback journal: the same unconfirmed
-- already-satisfied refusal, but one whose stop record names
-- evidence='modified-files' (the candidate only updated existing test
-- files), which gets its own fixed comment wording instead of the
-- new-tests one.
ALTER TABLE verification_stops DROP CONSTRAINT verification_stops_review_decision_check;
ALTER TABLE verification_stops ADD CONSTRAINT verification_stops_review_decision_check
    CHECK ((review = '' OR decision = 'already-satisfied' OR (decision = 'no-failing-test' AND review <> 'confirmed'))
        AND (evidence = '' OR review <> '')) NOT VALID;

ALTER TABLE stop_feedback DROP CONSTRAINT stop_feedback_stop_check;
ALTER TABLE stop_feedback ADD CONSTRAINT stop_feedback_stop_check
    CHECK (stop IN ('generation-no-change', 'repair-no-change', 'generation-stopped', 'verification-refused', 'verification-stopped', 'criterion-conflict',
        'already-satisfied-unconfirmed', 'already-satisfied-unconfirmed-modified', 'module-mismatch')) NOT VALID;
