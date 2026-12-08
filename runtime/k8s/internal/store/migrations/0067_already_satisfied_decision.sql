-- The already-satisfied verification decision (repositorytests decide/v7,
-- issue #1100). This only relaxes a constraint: the decision check of the
-- verification stop record admits one more value. It adds no table, column,
-- role, grant or row, so configuration upgrades may apply it (see
-- store.RelaxationMigrations). A verifier running against a schema without
-- it has the stop record refused inside its savepoint and still records the
-- refusal itself ("comparison-failed"), exactly as for a verifier whose
-- grants predate 0050: the flow console then names no decision for it.
--
-- The verifier refuses a test-only candidate whose new tests already pass on
-- the base code with decision 'already-satisfied'. It records no failure
-- record (verification_failures keeps its reasons), so the refusal is never
-- repairable.
ALTER TABLE verification_stops DROP CONSTRAINT verification_stops_decision_check;
ALTER TABLE verification_stops ADD CONSTRAINT verification_stops_decision_check
    CHECK (decision IN ('', 'incomplete-evidence', 'invalid-delta', 'harness-changed', 'test-deleted',
        'no-test-change', 'uncertain', 'candidate-failed', 'no-cross-report', 'regression', 'no-failing-test', 'baseline-failing',
        'candidate-secret', 'candidate-analysis', 'out-of-publication-scope', 'delta-too-large', 'already-satisfied'));
