-- The infrastructure kill stop decisions (repositorytests decide/v9,
-- verification-timeout and verification-out-of-memory, issue #1303). This
-- only relaxes constraints, exactly as 0069 did: the decision check of the
-- verification stop record admits two more values, and its writer policy
-- admits them on an uncertain stop besides every row it admitted before. It
-- adds no table, column, role, grant or row, so configuration upgrades may
-- apply it (see store.RelaxationMigrations). A verifier running against a
-- schema without it has the stop record refused inside its savepoint and
-- still records the stop itself ("uncertain"), exactly as before: the flow
-- console then names no decision for it.
--
-- The verifier stops a verification whose baseline, cross or candidate run
-- the runner observed being killed, by the verification timeout or by the
-- out-of-memory killer, as uncertain, not as a refusal: no failure record
-- or refusal fact exists for it, so it is never repaired. The stop record
-- names the cause so the flow console can too. Every other uncertain stop
-- still records no decision, and no infrastructure decision is ever
-- admitted on a refusal.
ALTER TABLE verification_stops DROP CONSTRAINT verification_stops_decision_check;
ALTER TABLE verification_stops ADD CONSTRAINT verification_stops_decision_check
    CHECK (decision IN ('', 'incomplete-evidence', 'invalid-delta', 'harness-changed', 'test-deleted',
        'no-test-change', 'uncertain', 'candidate-failed', 'no-cross-report', 'regression', 'no-failing-test', 'baseline-failing',
        'candidate-secret', 'candidate-analysis', 'out-of-publication-scope', 'delta-too-large', 'already-satisfied',
        'candidate-dependencies-unavailable', 'verification-timeout', 'verification-out-of-memory'));
ALTER POLICY verification_stop_writer ON verification_stops
    WITH CHECK (current_user = 'aisdlc_verifier' AND EXISTS (SELECT 1 FROM verification_requests r WHERE r.id = verification_id
        AND r.state = 'failed' AND r.reason IN ('comparison-failed', 'uncertain', 'revoked')
        AND r.claim_token IS NOT NULL AND r.xmin = pg_current_xact_id()::xid
        AND (verification_stops.decision = ''
            OR (r.reason = 'comparison-failed' AND verification_stops.decision NOT IN ('candidate-dependencies-unavailable',
                'verification-timeout', 'verification-out-of-memory'))
            OR (r.reason = 'uncertain' AND verification_stops.decision IN ('candidate-dependencies-unavailable',
                'verification-timeout', 'verification-out-of-memory')))));
