-- External review repair, derivation and push (docs/operations/external-review-repair.md).
-- Every table added here is created empty and no migration fills it; only an
-- installation that enables external review repair writes it. Columns added to
-- external_review_rounds default to "not handed off / no result", which is
-- what every existing round is (no earlier release pushes a round). The
-- publication effect kind check is widened by one kind that only a republish
-- writes.

-- A round is handed off at most once (the signed derivation command ID, set
-- in the release manager's outbox transaction), and a pushed round records
-- the repaired publication and the Git tree of its pushed commit, next to the
-- result head 0043 already records.
ALTER TABLE external_review_rounds
    ADD COLUMN handoff_id text UNIQUE CHECK (handoff_id ~ '^external-repair-command-[a-f0-9]{64}$'),
    ADD COLUMN republication_id text UNIQUE REFERENCES publication_requests(id),
    ADD COLUMN result_tree text NOT NULL DEFAULT '' CHECK (result_tree = '' OR result_tree ~ '^[a-f0-9]{40}$');
ALTER TABLE external_review_rounds
    ADD CONSTRAINT external_review_rounds_pushed_result CHECK ((state = 'pushed') = (result_tree <> '')),
    ADD CONSTRAINT external_review_rounds_pushed_lineage CHECK (state <> 'pushed' OR (handoff_id IS NOT NULL AND republication_id IS NOT NULL));

-- The orchestrator reads a round to derive it; the worker reads only the
-- round a live child generation names (its sanitized items): the child's
-- execution request is queued (checked before its claim) or claimed, and
-- unexpired. Neither can write a round (policy below, after
-- external_repair_executions).

-- One child generation per round, derived by the orchestrator in the signed
-- inbox transaction. The child starts from the start candidate's tree; its
-- delta stays cumulative against the original source.
CREATE TABLE external_repair_executions (
    child_request_id text PRIMARY KEY CHECK (child_request_id ~ '^execution-[a-f0-9]{64}$'),
    round_id text NOT NULL UNIQUE REFERENCES external_review_rounds(id),
    work_item_uuid uuid NOT NULL REFERENCES model_budgets(work_item_uuid),
    start_candidate_id text NOT NULL REFERENCES execution_candidates(request_id),
    child_allocation_id uuid NOT NULL UNIQUE,
    attempt integer NOT NULL CHECK (attempt BETWEEN 2 AND 5),
    handoff_digest text NOT NULL CHECK (handoff_digest ~ '^[a-f0-9]{64}$'),
    child_payload bytea NOT NULL CHECK (octet_length(child_payload) BETWEEN 1 AND 16384),
    expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (work_item_uuid, child_allocation_id),
    UNIQUE (work_item_uuid, attempt),
    CHECK (expires_at > created_at),
    CHECK (start_candidate_id <> child_request_id)
);

-- The child's model allowance. The orchestrator inserts it once; the worker
-- consumes and stops it, never replacing its allocation, limits or expiry.
-- At most one child allowance of a work item is live at a time.
CREATE TABLE external_repair_model_budgets (
    allocation_id uuid PRIMARY KEY,
    work_item_uuid uuid NOT NULL,
    max_calls integer NOT NULL CHECK (max_calls BETWEEN 1 AND 32),
    max_input_bytes bigint NOT NULL CHECK (max_input_bytes BETWEEN 1 AND 4194304),
    max_output_bytes bigint NOT NULL CHECK (max_output_bytes BETWEEN 1 AND 8388608),
    response_limit integer NOT NULL CHECK (response_limit BETWEEN 1 AND 262144),
    reserved_calls integer NOT NULL DEFAULT 0 CHECK (reserved_calls BETWEEN 0 AND max_calls),
    reserved_input_bytes bigint NOT NULL DEFAULT 0 CHECK (reserved_input_bytes BETWEEN 0 AND max_input_bytes),
    reserved_output_bytes bigint NOT NULL DEFAULT 0 CHECK (reserved_output_bytes BETWEEN 0 AND max_output_bytes),
    expires_at timestamptz NOT NULL,
    state text NOT NULL DEFAULT 'reserved' CHECK (state IN ('reserved','active','stopped')),
    stop_reason text NOT NULL DEFAULT '' CHECK (length(stop_reason) <= 64),
    FOREIGN KEY (work_item_uuid, allocation_id) REFERENCES external_repair_executions(work_item_uuid, child_allocation_id),
    CHECK (max_output_bytes >= response_limit)
);
CREATE UNIQUE INDEX external_repair_one_live_budget ON external_repair_model_budgets(work_item_uuid) WHERE state IN ('reserved','active');

ALTER TABLE external_repair_executions ENABLE ROW LEVEL SECURITY;
ALTER TABLE external_repair_executions FORCE ROW LEVEL SECURITY;
CREATE POLICY external_repair_lineage_reader ON external_repair_executions FOR SELECT
    USING (current_user IN ('aisdlc_orchestrator','aisdlc_worker','aisdlc_verifier','aisdlc_release_manager'));
CREATE POLICY external_repair_lineage_writer ON external_repair_executions FOR INSERT
    WITH CHECK (current_user = 'aisdlc_orchestrator');
ALTER TABLE external_repair_model_budgets ENABLE ROW LEVEL SECURITY;
ALTER TABLE external_repair_model_budgets FORCE ROW LEVEL SECURITY;
CREATE POLICY external_review_round_reader ON external_review_rounds FOR SELECT
    USING (current_user = 'aisdlc_orchestrator' OR (current_user = 'aisdlc_worker' AND EXISTS (
        SELECT 1 FROM external_repair_executions x JOIN execution_requests q ON q.id = x.child_request_id
        WHERE x.round_id = external_review_rounds.id AND q.state IN ('queued','claimed') AND q.expires_at > clock_timestamp())));
CREATE POLICY external_repair_budget_reader ON external_repair_model_budgets FOR SELECT
    USING (current_user IN ('aisdlc_orchestrator','aisdlc_worker','aisdlc_verifier','aisdlc_release_manager'));
CREATE POLICY external_repair_budget_writer ON external_repair_model_budgets FOR INSERT
    WITH CHECK (current_user = 'aisdlc_orchestrator');
CREATE POLICY external_repair_budget_consumer ON external_repair_model_budgets FOR UPDATE
    USING (current_user = 'aisdlc_worker') WITH CHECK (current_user = 'aisdlc_worker');
REVOKE ALL ON external_repair_executions, external_repair_model_budgets FROM PUBLIC;

-- A republish fast-forwards the round's pull request branch to the repaired
-- commit (tree, commit, republish), in place of branch and pull request.
ALTER TABLE publication_effects DROP CONSTRAINT publication_effects_kind_check;
ALTER TABLE publication_effects ADD CONSTRAINT publication_effects_kind_check
    CHECK (kind IN ('tree','commit','branch','pull-request','republish'));

-- A sent reply records the node ID of the comment it posted. Only that
-- comment, unedited, is ever taken as ai-sdlc's own: the publication login
-- can be a person's account, who could post, edit or replace comments under
-- it. Existing rows keep no ID, so they vouch for no comment.
ALTER TABLE external_review_replies
    ADD COLUMN comment_id text CHECK (comment_id ~ '^[A-Za-z0-9_=-]{1,200}$'),
    ADD CONSTRAINT external_review_replies_comment_sent CHECK (comment_id IS NULL OR state = 'sent');
