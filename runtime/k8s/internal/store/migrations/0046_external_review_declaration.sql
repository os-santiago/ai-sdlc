-- External review repair, per-item addressing (docs/operations/external-review-repair.md).
-- An external review repair child journals, with its candidate, the round's
-- sanitized items and the IDs of the items its generator declared addressed.
-- The independent review judges each declared item, and the release manager
-- resolves only items both declared and approved. Both columns stay NULL for
-- every other candidate, which is what every existing candidate is: no
-- earlier release records a declaration, and only an installation that
-- enables external review repair derives a child. The columns are written
-- once, in the capture insert; no role may update execution_candidates.
ALTER TABLE execution_candidates
    ADD COLUMN external_review_items bytea CHECK (octet_length(external_review_items) BETWEEN 2 AND 16384),
    ADD COLUMN external_review_addressed text
        CHECK (external_review_addressed ~ '^\[("PRRT_[A-Za-z0-9_-]{1,96}"(,"PRRT_[A-Za-z0-9_-]{1,96}"){0,9})?\]$');
ALTER TABLE execution_candidates
    ADD CONSTRAINT execution_candidates_external_review_declaration
        CHECK ((external_review_items IS NULL) = (external_review_addressed IS NULL));
