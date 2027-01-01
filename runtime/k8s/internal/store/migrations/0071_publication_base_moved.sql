-- A moved base stops publication as a known outcome (issue #1265). This only
-- relaxes a constraint: the publication request reason check admits one
-- more value. It adds no table, column, role, grant or row, so configuration
-- upgrades may apply it (see store.RelaxationMigrations).
--
-- A candidate is built on the source the intake read from main. When another
-- change merges first, main no longer equals that source, and the candidate
-- can never merge as is (the merge expects the unchanged base as the first
-- parent, and external review pins it). The release manager reads main
-- before the claim and refuses such a request at once with 'base-moved',
-- before any forge write. When main moves after that check, the forge
-- creates the planned pull request on the new tip of main: that effect is
-- known, it is acknowledged, and the claimed request stops with
-- 'base-moved' instead of 'uncertain', so it never quarantines publication.
--
-- A release manager running against a schema without this migration has the
-- new value refused and falls back exactly as before: a queued request stays
-- queued until it expires, and a claimed request stops as 'uncertain' (its
-- pull request effect is still acknowledged, so it does not quarantine).
ALTER TABLE publication_requests DROP CONSTRAINT publication_requests_reason_check;
ALTER TABLE publication_requests ADD CONSTRAINT publication_requests_reason_check
    CHECK (reason IN ('', 'expired', 'revoked', 'uncertain', 'rejected',
        'out-of-publication-scope', 'delta-too-large', 'tree-plan-refused', 'source-unavailable', 'base-moved'));
