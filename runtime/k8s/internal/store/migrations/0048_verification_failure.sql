-- Verification failure summaries (docs/operations/verification-failure-summary.md):
-- the bounded, structured detail of a "candidate-failed" refusal (failing test
-- names, compiler error locations, a missing-dependency flag; never messages
-- or output), for a later repair generation. The table is created empty and
-- no migration fills it; only an installation that enables verification
-- failure summaries writes it.
--
-- One immutable row per refused verification, inserted by the verifier in
-- the transaction that records the refusal, under its live claim. The row is
-- bound to the signed verification command (payload_digest, checked against
-- the request when inserted), and summary_digest is the SHA-256 of the exact
-- record bytes, enforced here. No role may update or delete a row, and none
-- may read one yet.
CREATE TABLE verification_failures (
    verification_id text PRIMARY KEY REFERENCES verification_requests(id),
    payload_digest text NOT NULL CHECK (payload_digest ~ '^[a-f0-9]{64}$'),
    reason text NOT NULL CHECK (reason IN ('candidate-failed')),
    summary bytea NOT NULL CHECK (octet_length(summary) BETWEEN 1 AND 4096),
    summary_digest text NOT NULL CHECK (summary_digest ~ '^[a-f0-9]{64}$' AND summary_digest = encode(sha256(summary), 'hex')),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

ALTER TABLE verification_failures ENABLE ROW LEVEL SECURITY;
ALTER TABLE verification_failures FORCE ROW LEVEL SECURITY;
-- No role reads the table yet: a future consumer (a repair derivation) adds
-- its own reviewed SELECT policy and grant.
CREATE POLICY verification_failure_writer ON verification_failures FOR INSERT
    WITH CHECK (current_user = 'aisdlc_verifier');
REVOKE ALL ON verification_failures FROM PUBLIC;
