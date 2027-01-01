package store

var repairOrchestratorPrivileges = []string{
	`GRANT SELECT ON review_repair_stops TO aisdlc_orchestrator`,
	`GRANT SELECT ON model_calls TO aisdlc_orchestrator`,
	`GRANT SELECT ON publication_handoffs TO aisdlc_orchestrator`,
	`GRANT SELECT(repository,issue_number,generation,content_key) ON intake_heads TO aisdlc_orchestrator`,
	`GRANT SELECT(repository,issue_number,generation,event_id,revision,config_digest,payload) ON intake_revisions TO aisdlc_orchestrator`,
	`GRANT SELECT(repository,config_digest,watermark) ON intake_cursors TO aisdlc_orchestrator`,
	`GRANT SELECT(repository,issue_number,generation,config_digest,authority_revision,content_key,observed_at) ON intake_observations TO aisdlc_orchestrator`,
	`GRANT SELECT(repository,issue_number,generation,event_id,payload) ON admission_heads TO aisdlc_orchestrator`,
	`GRANT SELECT(repository,issue_number,issue_revision,decision,risk,policy_version,correlation_id,reasons,required_gates) ON admissions TO aisdlc_orchestrator`,
	`GRANT EXECUTE ON FUNCTION public.lock_repair_parent_budget(uuid) TO aisdlc_orchestrator`,
	`GRANT SELECT ON review_repair_handoffs,execution_requests,execution_lifecycles,execution_models,execution_candidates,model_allocations,model_budgets,verification_requests,review_runs,review_effects,review_model_calls,review_feedback TO aisdlc_orchestrator`,
	`GRANT SELECT ON execution_repairs,repair_model_budgets TO aisdlc_orchestrator`,
	// Captured-candidate reads distinguish an external review repair child
	// (read only, and empty unless the feature is enabled; inserting lineage
	// needs externalRepairOrchestratorPrivileges).
	`GRANT SELECT ON external_repair_executions,external_repair_model_budgets TO aisdlc_orchestrator`,
	// attempt, repair_budget and parent_repair_child (0112, issue #1876)
	// record the per-kind budget's chain; the database checks their shape.
	`GRANT INSERT(work_item_uuid,parent_review_id,parent_candidate_id,parent_allocation_id,child_request_id,child_allocation_id,handoff_digest,child_payload,expires_at,attempt,repair_budget,parent_repair_child) ON execution_repairs TO aisdlc_orchestrator`,
	`GRANT INSERT(work_item_uuid,allocation_id,max_calls,max_input_bytes,max_output_bytes,response_limit,expires_at) ON repair_model_budgets TO aisdlc_orchestrator`,
}

var repairVerifierPrivileges = []string{
	`GRANT SELECT ON review_repair_stops TO aisdlc_verifier`,
	`GRANT INSERT(review_id,work_item_uuid,payload,payload_digest) ON review_repair_stops TO aisdlc_verifier`,
	`GRANT SELECT ON model_calls TO aisdlc_verifier`,
	`GRANT SELECT ON review_repair_handoffs TO aisdlc_verifier`,
	`GRANT INSERT(review_id,work_item_uuid,outcome,payload,payload_digest) ON review_repair_handoffs TO aisdlc_verifier`,
}

// externalRepairOrchestratorPrivileges let the orchestrator derive a recorded
// external review round into one child generation: it reads the round and
// inserts the child lineage and allowance once. It is granted only to an
// installation that enables external review repair (which requires
// independent review, publication and merge); it cannot write a round or a
// reply.
var externalRepairOrchestratorPrivileges = []string{
	`GRANT SELECT ON external_review_rounds,external_repair_executions,external_repair_model_budgets TO aisdlc_orchestrator`,
	`GRANT INSERT(child_request_id,round_id,work_item_uuid,start_candidate_id,child_allocation_id,attempt,handoff_digest,child_payload,expires_at) ON external_repair_executions TO aisdlc_orchestrator`,
	`GRANT INSERT(allocation_id,work_item_uuid,max_calls,max_input_bytes,max_output_bytes,response_limit,expires_at) ON external_repair_model_budgets TO aisdlc_orchestrator`,
}

// Verification repair privileges (docs/operations/verification-repair.md) are
// granted only to an installation that enables verification repair, which
// requires verification, independent review and review repair. The verifier
// stays insert-only on verification_failures (VerificationFailureGrant): it
// records and reads its own refusal fact, decisions and stops, never a
// failure record. Only the orchestrator reads a failure record, and only for
// a refusal the verifier forwarded (policy in 0049); it inserts the one child
// lineage, allowance and filtered summary. The worker reads only the
// filtered summary of its own live child.
var verificationRepairVerifierPrivileges = []string{
	`GRANT SELECT ON verification_refusals,verification_repair_handoffs,verification_repair_stops TO aisdlc_verifier`,
	`GRANT INSERT(verification_id,payload_digest,failure_digest) ON verification_refusals TO aisdlc_verifier`,
	`GRANT INSERT(verification_id,work_item_uuid,outcome,payload,payload_digest) ON verification_repair_handoffs TO aisdlc_verifier`,
	`GRANT INSERT(verification_id,work_item_uuid,payload,payload_digest) ON verification_repair_stops TO aisdlc_verifier`,
}

// VerificationFailureRepairRead is the orchestrator's read of failure
// records; the 0049 policy narrows it to forwarded refusals.
const VerificationFailureRepairRead = `GRANT SELECT(verification_id,payload_digest,reason,summary,summary_digest) ON verification_failures TO aisdlc_orchestrator`

var verificationRepairOrchestratorPrivileges = []string{
	`GRANT SELECT ON verification_refusals,verification_repair_handoffs,verification_repair_stops,verification_repair_feedback TO aisdlc_orchestrator`,
	VerificationFailureRepairRead,
	`GRANT INSERT(work_item_uuid,parent_verification_id,parent_candidate_id,parent_allocation_id,child_request_id,child_allocation_id,handoff_digest,child_payload,expires_at,attempt,repair_budget,parent_repair_child) ON execution_repairs TO aisdlc_orchestrator`,
	`GRANT INSERT(child_request_id,verification_id,failure_digest,reason,summary,summary_digest) ON verification_repair_feedback TO aisdlc_orchestrator`,
}

var verificationRepairWorkerPrivileges = []string{
	`GRANT SELECT ON verification_repair_feedback TO aisdlc_worker`,
}
