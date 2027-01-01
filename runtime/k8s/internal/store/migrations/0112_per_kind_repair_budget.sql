-- Per-kind repair budgets (issue #1876, docs/operations/verification-repair.md
-- and docs/operations/review-repair.md). A generation profile with
-- maxRepairs 2 allows one verification repair and one review repair per
-- issue: the second repairs the first repair's child, and a repair never
-- follows a repair of the same kind. A profile with maxRepairs 1 keeps the
-- shared budget: one repair of either kind.
--
-- Until now the work item was execution_repairs' primary key, so a work item
-- held one repair. Here the lineage row records its attempt (2, or 3 for a
-- second repair), the profile's repair budget it was derived under (1 or 2)
-- and, for a second repair, the first repair's child it chains onto. Every
-- existing row reads as what it is: attempt 2, budget 1, no chain. The
-- database keeps the old bound for every budget-1 row: an attempt-3 row must
-- chain (composite foreign key) onto an attempt-2 row of the same work item
-- that itself carries budget 2 (the shape check names the chain column
-- explicitly NOT NULL: a NULL there would leave both the check and the
-- foreign key unevaluated; and the row may not chain onto itself, which
-- the chain key would otherwise satisfy with its own child), and the work
-- item holds one row per attempt
-- and one per kind. So a work item with a budget-1 row holds exactly one
-- repair, and a work item never holds two repairs of the same kind or a
-- third repair.
--
-- The child allowance is keyed by its allocation, which is already unique;
-- its composite foreign key to the lineage (work item, child allocation) is
-- unchanged.
--
-- External review repair rounds start one attempt later after two repairs:
-- their attempt check admits 6 (3 plus the unchanged 3 rounds).
--
-- The flow console observer and the stop feedback sender (release manager)
-- gain inert SELECT policies on the review repair hand-offs, so they can
-- name a review refusal whose repair budget was spent and recognize a
-- terminal one; role provisioning grants their columns.
ALTER TABLE repair_model_budgets DROP CONSTRAINT repair_model_budgets_work_item_uuid_fkey;
ALTER TABLE repair_model_budgets DROP CONSTRAINT repair_model_budgets_pkey;
ALTER TABLE repair_model_budgets ALTER COLUMN work_item_uuid SET NOT NULL;
ALTER TABLE repair_model_budgets ADD CONSTRAINT repair_model_budgets_pkey PRIMARY KEY (allocation_id);
CREATE INDEX repair_model_budgets_work_item ON repair_model_budgets(work_item_uuid);

ALTER TABLE execution_repairs DROP CONSTRAINT execution_repairs_pkey;
ALTER TABLE execution_repairs ALTER COLUMN work_item_uuid SET NOT NULL;
ALTER TABLE execution_repairs
    ADD COLUMN attempt smallint NOT NULL DEFAULT 2 CHECK (attempt IN (2, 3)),
    ADD COLUMN repair_budget smallint NOT NULL DEFAULT 1 CHECK (repair_budget IN (1, 2)),
    ADD COLUMN parent_repair_child text;
ALTER TABLE execution_repairs
    ADD CONSTRAINT execution_repairs_one_attempt UNIQUE (work_item_uuid, attempt),
    ADD CONSTRAINT execution_repairs_chain_key UNIQUE (work_item_uuid, child_request_id, repair_budget),
    ADD CONSTRAINT execution_repairs_chain_shape CHECK (
        (attempt = 2 AND parent_repair_child IS NULL)
        OR (attempt = 3 AND repair_budget = 2 AND parent_repair_child IS NOT NULL
            AND parent_repair_child = parent_candidate_id
            AND child_request_id <> parent_candidate_id));
ALTER TABLE execution_repairs
    ADD CONSTRAINT execution_repairs_chain FOREIGN KEY (work_item_uuid, parent_repair_child, repair_budget)
        REFERENCES execution_repairs(work_item_uuid, child_request_id, repair_budget);
CREATE UNIQUE INDEX execution_repairs_one_review ON execution_repairs(work_item_uuid) WHERE parent_review_id IS NOT NULL;
CREATE UNIQUE INDEX execution_repairs_one_verification ON execution_repairs(work_item_uuid) WHERE parent_verification_id IS NOT NULL;

ALTER TABLE external_repair_executions DROP CONSTRAINT external_repair_executions_attempt_check;
ALTER TABLE external_repair_executions ADD CONSTRAINT external_repair_executions_attempt_check CHECK (attempt BETWEEN 2 AND 6);

CREATE POLICY flow_console_reader ON review_repair_handoffs FOR SELECT USING (current_user = 'aisdlc_flow_console');

-- Stop feedback recognizes a terminal review repair hand-off of a per-kind
-- first repair's candidate at once, as 0088 does for verification: such a
-- candidate can still get the review repair, so only the verifier's terminal
-- decision (or the candidate's expiry) makes its review refusal final. The
-- policy is SELECT-only and grants nothing by itself: role provisioning
-- grants only review_id and outcome, never the hand-off's payload.
CREATE POLICY stop_feedback_reader ON review_repair_handoffs FOR SELECT USING (current_user = 'aisdlc_release_manager');
