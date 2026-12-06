-- An ambiguous tree or commit write (a 5xx, a timeout or a reset after the
-- request left) is resolved within its claim by reading the expected,
-- content-addressed Git object (issue #1013). When the forge proves the
-- object absent, the release manager records the attempt not sent and
-- journals exactly one retry of the identical request as a fresh effect row
-- (docs/operations/publication-journal.md). The primary key admitted only one
-- row per request and kind, so it becomes a partial unique index: at most
-- one row per request and kind that is not known unsent (the live attempt:
-- begun, acknowledged or uncertain), exactly as before for every row the
-- journal can quarantine, acknowledge or prove. A known-unsent row no longer
-- occupies its kind. The release manager admits the retry only for tree and
-- commit effects, only after the first attempt of that kind is known unsent,
-- with the identical request, and never a third attempt (store.BeginPublicationEffect and
-- store.RecordPublicationEffectAbsent, under the request's row lock);
-- branch, pull request and republish effects keep their single attempt.
--
-- Only an absence a lookup proved unlocks the retry, never a pre-send seal
-- (store.SealPublicationNotSent): the lookup stores its absence record (the
-- kind and the expected object SHA, store.PublicationAbsence) in the
-- not-sent row's receipt column, and the retry must carry the identical
-- request digest. A receipt required an acknowledged effect; it is now also
-- admitted on a known-unsent row. Evidence, proofs and reconciliation read
-- only rows that are not known unsent, so such a record is never a receipt.
-- An acknowledged effect still requires its receipt.
--
-- This only relaxes constraints: the index admits every row set the primary
-- key admitted, and the receipt check admits every row the previous one
-- admitted, so no existing row can violate either. It adds no table, column,
-- role, grant or row (the release manager already updates receipt and
-- receipt_digest), so configuration upgrades may apply it (see
-- store.RelaxationMigrations).
ALTER TABLE publication_effects DROP CONSTRAINT publication_effects_pkey;
CREATE UNIQUE INDEX publication_effects_attempt ON publication_effects(request_id, kind) WHERE not_sent_at IS NULL;
ALTER TABLE publication_effects DROP CONSTRAINT publication_effects_check1;
ALTER TABLE publication_effects ADD CONSTRAINT publication_effects_receipt_state
    CHECK ((completed_at IS NULL OR receipt IS NOT NULL) AND (receipt IS NULL OR completed_at IS NOT NULL OR not_sent_at IS NOT NULL));
