-- When the verifier stopped a claimed verification and, for a decision
-- refusal ("comparison-failed"), which repository-tests or candidate rule
-- refused it (docs/operations/flow-console.md, issue #898). The request row
-- keeps its state and reason exactly as before: the verifier stays
-- insert-only here, never chooses the time (stopped_at defaults to the
-- database clock and is not granted) and cannot record a decision for any
-- other stop. The table is created empty and no migration fills it; rows
-- written before it exist nowhere, so readers fall back to the request's
-- recorded times.
CREATE TABLE verification_stops (
    verification_id text PRIMARY KEY REFERENCES verification_requests(id),
    decision text NOT NULL DEFAULT '' CHECK (decision IN ('', 'incomplete-evidence', 'invalid-delta', 'harness-changed', 'test-deleted',
        'no-test-change', 'uncertain', 'candidate-failed', 'no-cross-report', 'regression', 'no-failing-test', 'baseline-failing',
        'candidate-secret', 'candidate-analysis')),
    stopped_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
ALTER TABLE verification_stops ENABLE ROW LEVEL SECURITY;
ALTER TABLE verification_stops FORCE ROW LEVEL SECURITY;
-- Written in the stop's own transaction, after the request turned failed: a
-- decision only on a decision refusal, never on an expiry or rejection
-- (those are not the verifier's stops of a claim).
CREATE POLICY verification_stop_writer ON verification_stops FOR INSERT
    WITH CHECK (current_user = 'aisdlc_verifier' AND EXISTS (SELECT 1 FROM verification_requests r WHERE r.id = verification_id
        AND r.state = 'failed' AND r.reason IN ('comparison-failed', 'uncertain', 'revoked')
        AND (verification_stops.decision = '' OR r.reason = 'comparison-failed')));
-- The read-only flow console observer (role provisioning grants exactly
-- these three columns; store.flowConsoleColumns).
CREATE POLICY flow_console_reader ON verification_stops FOR SELECT USING (current_user = 'aisdlc_flow_console');
REVOKE ALL ON verification_stops FROM PUBLIC;
