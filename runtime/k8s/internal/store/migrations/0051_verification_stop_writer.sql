-- Ties the verifier's stop record (0050) to the stop itself (issue #902): a
-- row is admitted only in the transaction that wrote the request's failed
-- state, which is the transaction that stopped it under its claim token
-- (StopVerificationWithDecision and the failure-summary refusal update the
-- request WHERE claim_token = the claim's token and record the stop in the
-- same transaction). Under 0050 the policy checked only the request's
-- failed state and reason, so a verifier could add a stop row with a fresh
-- time for a refusal recorded long before, for example before 0050.
--
-- The request row's xmin is the transaction that last wrote it; comparing it
-- with pg_current_xact_id() admits a row only when this transaction wrote
-- the request. A plain read or a row lock (SELECT ... FOR UPDATE) does not
-- change xmin. A claim token column on the stop record would add nothing:
-- the verifier reads every request's claim token. A verifier that rewrote an
-- old request row in the same transaction could still add a row, but its
-- UPDATE grant on the request already lets it rewrite that state and reason.
--
-- Rows already recorded stay as they are; the table, its grants and the
-- reader policy are unchanged.
ALTER POLICY verification_stop_writer ON verification_stops
    WITH CHECK (current_user = 'aisdlc_verifier' AND EXISTS (SELECT 1 FROM verification_requests r WHERE r.id = verification_id
        AND r.state = 'failed' AND r.reason IN ('comparison-failed', 'uncertain', 'revoked')
        AND r.claim_token IS NOT NULL AND r.xmin = pg_current_xact_id()::xid
        AND (verification_stops.decision = '' OR r.reason = 'comparison-failed')));
