package store

// Immutable command/candidate columns cannot be updated. Observation rows are
// read-only: the worker cannot manufacture eligibility or refresh its own lease.
var executionPrivileges = []string{
	`GRANT SELECT ON execution_repairs,repair_model_budgets,review_repair_handoffs,review_feedback TO aisdlc_worker`,
	`GRANT UPDATE(reserved_calls,reserved_input_bytes,reserved_output_bytes,state,stop_reason) ON repair_model_budgets TO aisdlc_worker`,
	// The ledger queries exclude external review repair children, so they
	// name these tables, and every model reservation locks the allowance row
	// of its allocation (FOR UPDATE, which needs the UPDATE privilege). They
	// stay empty unless the feature is enabled: only the orchestrator's
	// externalRepairOrchestratorPrivileges can insert into them.
	`GRANT SELECT ON external_repair_executions,external_repair_model_budgets TO aisdlc_worker`,
	`GRANT UPDATE(reserved_calls,reserved_input_bytes,reserved_output_bytes,state,stop_reason) ON external_repair_model_budgets TO aisdlc_worker`,
	`GRANT SELECT ON execution_failures TO aisdlc_worker`,
	`GRANT INSERT(request_id,pod_uid,container_id,exit_code,no_change_cause,no_change_counts,model_stop,syntax_path,syntax_line) ON execution_failures TO aisdlc_worker`,
	// Engine self-reported metrics (0094, issue #1670): insert-only, one row
	// per attempt; read back by the worker only for its own idempotence.
	`GRANT SELECT ON execution_engine_metrics TO aisdlc_worker`,
	`GRANT INSERT(request_id,pod_uid,worker_exit_code,status,reason,runs,valid_runs,engine_version,engine_revision,exit_kind,budget_kind,launcher_budget,budget_agreement,no_change_cause,error_class,iterations,model_calls,failed_model_calls,tool_calls,tool_ok,tool_errors,tool_refused,mcp_calls,refused_writes,prompt_tokens,completion_tokens,cached_tokens,model_wait_ms,run_ms,total_ms,max_request_bytes,files_written,tools,rewrites,record) ON execution_engine_metrics TO aisdlc_worker`,
	`GRANT SELECT ON execution_requests TO aisdlc_worker`,
	`GRANT INSERT(id,work_item_uuid,attempt,repository,authority_revision,payload_digest,payload,receipt,expires_at) ON execution_requests TO aisdlc_worker`,
	`GRANT UPDATE(state,claim_token,claim_until,stop_reason,updated_at) ON execution_requests TO aisdlc_worker`,
	`GRANT SELECT,INSERT ON execution_lifecycles,execution_effects,execution_models,execution_candidates,model_budgets,model_allocations,model_calls TO aisdlc_worker`,
	`GRANT UPDATE(phase,config_uid,pod_uid,updated_at,cleanup_state,cleanup_attempts,cleanup_after) ON execution_lifecycles TO aisdlc_worker`,
	`GRANT UPDATE(result,completed_at) ON execution_effects TO aisdlc_worker`,
	`GRANT UPDATE(status,updated_at) ON work_items TO aisdlc_worker`,
	`GRANT UPDATE(reserved_calls,reserved_input_bytes,reserved_output_bytes,state,stop_reason) ON model_budgets TO aisdlc_worker`,
	`GRANT UPDATE(reserved_calls,reserved_input_bytes,reserved_output_bytes) ON model_allocations TO aisdlc_worker`,
	`GRANT UPDATE(state,output_bytes,response_sha256,response_status,response_handed_off_at) ON model_calls TO aisdlc_worker`,
	// The generator tool journal: begin inserts the request digest only;
	// finish (and recovery) record the outcome. Keys and digests are immutable.
	`GRANT SELECT ON tool_calls TO aisdlc_worker`,
	`GRANT INSERT(allocation_id,sequence,request_sha256) ON tool_calls TO aisdlc_worker`,
	`GRANT UPDATE(state,pipeline_run,config_map,revision,tree,summary_sha256,finished_at,pipeline) ON tool_calls TO aisdlc_worker`,
	`GRANT SELECT(id,repository,correlation_id) ON plans TO aisdlc_worker`,
	`GRANT SELECT(uuid,plan_id,status,issue_numbers,acceptance_criteria,depends_on) ON work_items TO aisdlc_worker`,
	`GRANT SELECT(repository,issue_number,generation,content_key) ON intake_heads TO aisdlc_worker`,
	`GRANT SELECT(repository,issue_number,generation,event_id,revision,config_digest,payload) ON intake_revisions TO aisdlc_worker`,
	`GRANT SELECT(repository,config_digest,watermark) ON intake_cursors TO aisdlc_worker`,
	`GRANT SELECT(repository,issue_number,generation,config_digest,authority_revision,content_key,observed_at) ON intake_observations TO aisdlc_worker`,
	`GRANT SELECT(repository,issue_number,generation,event_id,payload) ON admission_heads,planning_heads TO aisdlc_worker`,
	`GRANT SELECT(repository,issue_number,issue_revision,decision,risk,policy_version,correlation_id,reasons,required_gates) ON admissions TO aisdlc_worker`,
}

// readinessWorkerPrivileges let the worker run repository readiness
// (migration 0078): it reads the records, claims one under a lease, renews
// the lease and records the attempt's result. It cannot insert or delete a
// record, nor write the request or the operator's re-check columns.
var readinessWorkerPrivileges = []string{
	`GRANT SELECT(repository,base_revision,state,cause,effective_result,attempts,lease_token,lease_until,next_attempt_at,requested_at,first_requested_at,started_at,finished_at) ON repository_readiness TO aisdlc_worker`,
	`GRANT UPDATE(state,cause,effective_result,attempts,lease_token,lease_until,next_attempt_at,flaky_tests,failing_tests,pipeline_runs,started_at,finished_at) ON repository_readiness TO aisdlc_worker`,
}

// dispositionWorkerPrivileges let the worker run dependency dispositions
// (migration 0102, issue #1732 stage 3): it reads the rows, claims a
// pending one under a lease and a nonce, renews the lease and records the
// verdict. It cannot insert or delete a row, nor write a release, the
// request columns or the intake's observation.
var dispositionWorkerPrivileges = []string{
	`GRANT SELECT(repository,issue_number,content_revision,request,base_revision,authority_revision,state,lease_token,lease_until,nonce,requested_at,expires_at) ON dependency_dispositions TO aisdlc_worker`,
	`GRANT UPDATE(state,lease_token,lease_until,nonce,started_at,verdict,reason,summary,pipeline_run,decided_at) ON dependency_dispositions TO aisdlc_worker`,
}

// externalRepairWorkerPrivileges are granted only to an installation that
// enables external review repair: the worker reads the round its live child
// names (sanitized items; row-level security limits it to that round).
var externalRepairWorkerPrivileges = []string{
	`GRANT SELECT ON external_review_rounds TO aisdlc_worker`,
}
