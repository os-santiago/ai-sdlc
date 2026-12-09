-- The infrastructure stop decision (repositorytests decide/v6,
-- candidate-dependencies-unavailable, issue #1092). This only relaxes
-- constraints: the decision check of the verification stop record admits one
-- more value, and its writer policy admits that one value on an uncertain
-- stop as well as the decisions it already admitted on a refusal. It adds no
-- table, column, role, grant or row, so configuration upgrades may apply it
-- (see store.RelaxationMigrations). A verifier running against a schema
-- without it has the stop record refused inside its savepoint and still
-- records the stop itself ("uncertain"), exactly as before: the flow console
-- then names no decision for it.
--
-- The verifier stops a candidate whose runs failed only because the offline
-- cache lacks an artifact its dependency version update needs as uncertain,
-- not as a refusal: no failure record or refusal fact exists for it, so it is
-- never repaired. Before this migration its reason survived only in the
-- operator log and the stop metric; the stop record now names it so the flow
-- console can too. Every other uncertain stop still records no decision, and
-- the infrastructure decision is never admitted on a refusal.
ALTER TABLE verification_stops DROP CONSTRAINT verification_stops_decision_check;
ALTER TABLE verification_stops ADD CONSTRAINT verification_stops_decision_check
    CHECK (decision IN ('', 'incomplete-evidence', 'invalid-delta', 'harness-changed', 'test-deleted',
        'no-test-change', 'uncertain', 'candidate-failed', 'no-cross-report', 'regression', 'no-failing-test', 'baseline-failing',
        'candidate-secret', 'candidate-analysis', 'out-of-publication-scope', 'delta-too-large', 'already-satisfied',
        'candidate-dependencies-unavailable'));
ALTER POLICY verification_stop_writer ON verification_stops
    WITH CHECK (current_user = 'aisdlc_verifier' AND EXISTS (SELECT 1 FROM verification_requests r WHERE r.id = verification_id
        AND r.state = 'failed' AND r.reason IN ('comparison-failed', 'uncertain', 'revoked')
        AND r.claim_token IS NOT NULL AND r.xmin = pg_current_xact_id()::xid
        AND (verification_stops.decision = ''
            OR (r.reason = 'comparison-failed' AND verification_stops.decision <> 'candidate-dependencies-unavailable')
            OR (r.reason = 'uncertain' AND verification_stops.decision = 'candidate-dependencies-unavailable'))));
