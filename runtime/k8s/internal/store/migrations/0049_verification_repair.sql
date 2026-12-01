-- One bounded verification repair (docs/operations/verification-repair.md).
-- Every table added here is created empty and no migration fills it; only an
-- installation that enables verification repair writes it. The columns added
-- to execution_repairs default to "a review repair", which is what every
-- existing row is.

-- The refusal fact: in the transaction that records a "candidate-failed"
-- refusal with its failure record (verification_failures, 0048), the
-- verifier also records that the refusal is repairable, with the record's
-- payload and summary digests. The verifier stays insert-only on
-- verification_failures and never reads a summary; this fact lets it queue
-- and sign a references-only handoff. The composite foreign key binds the
-- fact to the exact record (checked by the database, without a read grant).
ALTER TABLE verification_failures ADD CONSTRAINT verification_failures_binding UNIQUE (verification_id, payload_digest, summary_digest);
CREATE TABLE verification_refusals (
    verification_id text PRIMARY KEY,
    payload_digest text NOT NULL CHECK (payload_digest ~ '^[a-f0-9]{64}$'),
    failure_digest text NOT NULL CHECK (failure_digest ~ '^[a-f0-9]{64}$'),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    FOREIGN KEY (verification_id, payload_digest, failure_digest) REFERENCES verification_failures(verification_id, payload_digest, summary_digest),
    UNIQUE (verification_id, failure_digest)
);

-- One verifier decision per refusal: forwarded (a signed handoff) or a
-- terminal outcome. At most one forwarded handoff per work item.
CREATE TABLE verification_repair_handoffs (
    verification_id text PRIMARY KEY REFERENCES verification_refusals(verification_id),
    work_item_uuid uuid NOT NULL REFERENCES work_items(uuid),
    outcome text NOT NULL CHECK (outcome IN ('forwarded','not-authorized','no-test-report','expired','exhausted','stale','terminal-rejection')),
    payload bytea,
    payload_digest text,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CHECK ((outcome = 'forwarded' AND payload IS NOT NULL AND payload_digest IS NOT NULL)
        OR (outcome <> 'forwarded' AND payload IS NULL AND payload_digest IS NULL)),
    CHECK (payload IS NULL OR octet_length(payload) BETWEEN 1 AND 16384),
    CHECK (payload_digest IS NULL OR payload_digest ~ '^[a-f0-9]{64}$')
);
CREATE UNIQUE INDEX verification_repair_one_handoff ON verification_repair_handoffs(work_item_uuid) WHERE outcome = 'forwarded';

-- The signed rejection fact of a terminal outcome (or of a forwarded repair
-- whose deadline passed before its child started), for the orchestrator's
-- bounded closure.
CREATE TABLE verification_repair_stops (
    verification_id text PRIMARY KEY REFERENCES verification_repair_handoffs(verification_id),
    work_item_uuid uuid NOT NULL REFERENCES work_items(uuid),
    payload bytea NOT NULL CHECK (octet_length(payload) BETWEEN 1 AND 4096),
    payload_digest text NOT NULL CHECK (payload_digest ~ '^[a-f0-9]{64}$'),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

-- A repair child's lineage names exactly one parent: a review (existing rows)
-- or a verification refusal. The work item stays the primary key, so an issue
-- derives at most one repair of either kind.
ALTER TABLE execution_repairs ALTER COLUMN parent_review_id DROP NOT NULL;
ALTER TABLE execution_repairs
    ADD COLUMN parent_verification_id text UNIQUE REFERENCES verification_repair_handoffs(verification_id),
    ADD CONSTRAINT execution_repairs_one_parent CHECK ((parent_review_id IS NULL) <> (parent_verification_id IS NULL));

-- The summary the orchestrator re-parsed and filtered from the authenticated
-- record, for its one child, with the record's digest the child's signed
-- reference names. The worker reads it only for a live child; it
-- never reads verification_failures.
CREATE TABLE verification_repair_feedback (
    child_request_id text PRIMARY KEY REFERENCES execution_repairs(child_request_id),
    verification_id text NOT NULL UNIQUE REFERENCES execution_repairs(parent_verification_id),
    failure_digest text NOT NULL CHECK (failure_digest ~ '^[a-f0-9]{64}$'),
    summary bytea NOT NULL CHECK (octet_length(summary) BETWEEN 1 AND 4096),
    summary_digest text NOT NULL CHECK (summary_digest ~ '^[a-f0-9]{64}$' AND summary_digest = encode(sha256(summary), 'hex')),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    FOREIGN KEY (verification_id, failure_digest) REFERENCES verification_refusals(verification_id, failure_digest)
);

ALTER TABLE verification_refusals ENABLE ROW LEVEL SECURITY;
ALTER TABLE verification_refusals FORCE ROW LEVEL SECURITY;
CREATE POLICY verification_refusal_reader ON verification_refusals FOR SELECT
    USING (current_user IN ('aisdlc_verifier','aisdlc_orchestrator'));
CREATE POLICY verification_refusal_writer ON verification_refusals FOR INSERT
    WITH CHECK (current_user = 'aisdlc_verifier' AND EXISTS (SELECT 1 FROM verification_requests r WHERE r.id = verification_id
        AND r.payload_digest = verification_refusals.payload_digest AND r.state = 'claimed' AND r.claim_until > clock_timestamp() AND r.expires_at > clock_timestamp()));
ALTER TABLE verification_repair_handoffs ENABLE ROW LEVEL SECURITY;
ALTER TABLE verification_repair_handoffs FORCE ROW LEVEL SECURITY;
CREATE POLICY verification_repair_handoff_reader ON verification_repair_handoffs FOR SELECT
    USING (current_user IN ('aisdlc_verifier','aisdlc_orchestrator'));
CREATE POLICY verification_repair_handoff_writer ON verification_repair_handoffs FOR INSERT
    WITH CHECK (current_user = 'aisdlc_verifier');
ALTER TABLE verification_repair_stops ENABLE ROW LEVEL SECURITY;
ALTER TABLE verification_repair_stops FORCE ROW LEVEL SECURITY;
CREATE POLICY verification_repair_stop_reader ON verification_repair_stops FOR SELECT
    USING (current_user IN ('aisdlc_verifier','aisdlc_orchestrator'));
CREATE POLICY verification_repair_stop_writer ON verification_repair_stops FOR INSERT
    WITH CHECK (current_user = 'aisdlc_verifier');
ALTER TABLE verification_repair_feedback ENABLE ROW LEVEL SECURITY;
ALTER TABLE verification_repair_feedback FORCE ROW LEVEL SECURITY;
CREATE POLICY verification_repair_feedback_writer ON verification_repair_feedback FOR INSERT
    WITH CHECK (current_user = 'aisdlc_orchestrator');
CREATE POLICY verification_repair_feedback_reader ON verification_repair_feedback FOR SELECT
    USING (current_user = 'aisdlc_orchestrator' OR (current_user = 'aisdlc_worker' AND EXISTS (
        SELECT 1 FROM execution_requests q WHERE q.id = child_request_id AND q.state IN ('queued','claimed') AND q.expires_at > clock_timestamp())));
REVOKE ALL ON verification_refusals, verification_repair_handoffs, verification_repair_stops, verification_repair_feedback FROM PUBLIC;

-- The orchestrator, and no other role, reads a failure record, and only the
-- record of a refusal the verifier forwarded for repair. The verifier keeps
-- only its column insert (0048).
CREATE POLICY verification_failure_repair_reader ON verification_failures FOR SELECT
    USING (current_user = 'aisdlc_orchestrator' AND EXISTS (SELECT 1 FROM verification_repair_handoffs h
        WHERE h.verification_id = verification_failures.verification_id AND h.outcome = 'forwarded'));

-- The read-only flow console observer may see which repair a child generation
-- is and each handoff outcome (role provisioning grants only lineage
-- identifier, outcome and time columns; store.flowConsoleColumns).
CREATE POLICY flow_console_reader ON execution_repairs FOR SELECT USING (current_user = 'aisdlc_flow_console');
CREATE POLICY flow_console_reader ON verification_repair_handoffs FOR SELECT USING (current_user = 'aisdlc_flow_console');
