package store

// intakePrivileges are the intake role's privileges beyond its own cursor and
// revision tables (componentTables): the operator's backoff reset record
// (migration 0068, docs/operations/intake-backoff.md). The intake's
// reset-backoff subcommand reads it and inserts exactly the operator's
// columns; the database chooses the time, and no role may update or delete a
// reset. They also include the repository lane privileges
// (intakeLanePrivileges).
var intakePrivileges = append([]string{
	`GRANT SELECT ON intake_backoff_resets TO aisdlc_intake`,
	`GRANT INSERT(id,repository,config_digest,actor,note,failures_before,next_poll_before) ON intake_backoff_resets TO aisdlc_intake`,
}, append(append(intakeLanePrivileges, intakeReadinessPrivileges...), intakeDispositionPrivileges...)...)

// intakeDispositionPrivileges serve the dependency disposition gate
// (migration 0102, issue #1732 stage 3): the intake reads disposition rows
// (never the summary, the lease token, the nonce or the PipelineRun),
// requests one (pending), renews, releases or supersedes one and settles a
// not_affected verdict, and records the comment intent. It cannot write a
// verdict, a reason, a summary, a nonce or a claim: only the worker's update
// policy and grants admit those (dispositionWorkerPrivileges).
var intakeDispositionPrivileges = []string{
	`GRANT SELECT(repository,issue_number,content_revision,request,body_sha256,base_revision,authority_revision,state,verdict,reason,release_reason,lease_until,requested_at,expires_at,observed_at,finished_at) ON dependency_dispositions TO aisdlc_intake`,
	`GRANT INSERT(repository,issue_number,content_revision,request,body_sha256,base_revision,authority_revision,expires_at) ON dependency_dispositions TO aisdlc_intake`,
	`GRANT UPDATE(state,release_reason,lease_token,lease_until,base_revision,observed_at,finished_at) ON dependency_dispositions TO aisdlc_intake`,
	`GRANT INSERT(repository,issue_number,body_sha256,base_revision,template,content_revision,request) ON disposition_feedback TO aisdlc_intake`,
}

// intakeReadinessPrivileges serve the repository readiness gate (migration
// 0078, docs/operations/repository-readiness.md): the intake reads readiness
// records, requests one (pending, no attempt) and returns one to pending for
// an operator re-check or marks an older unclaimed request superseded. It
// cannot write a result, a lease, the run list or the flaky tests: only the
// worker's update policy and grants admit those (readinessWorkerPrivileges).
var intakeReadinessPrivileges = []string{
	`GRANT SELECT(repository,base_revision,state,cause,attempts,auto_rechecks,effective_result,first_requested_at,lease_until,flaky_tests,failing_tests,requested_at,started_at,finished_at,next_attempt_at) ON repository_readiness TO aisdlc_intake`,
	`GRANT INSERT(repository,base_revision) ON repository_readiness TO aisdlc_intake`,
	`GRANT UPDATE(state,cause,attempts,auto_rechecks,next_attempt_at,requested_at,started_at,finished_at,recheck_actor,recheck_note,rechecked_at) ON repository_readiness TO aisdlc_intake`,
}

// intakeLanePrivileges serve one lane per repository (migration 0072,
// docs/operations/repository-lanes.md): the intake records and releases its
// own holds (no delete), and reads only the state, lineage and time columns
// of the later stages that RepositoryLaneBlocker needs to tell whether
// another issue's lane may still merge or deliver (a stage's lease end, but
// never its claim token). The only digest it reads is a generation's
// authority revision (the public digest of the signed policy it ran under,
// which the merge loop also matches); no payload, receipt, proof, content
// digest or token column of a stage is granted, and nothing but the hold
// record may be written. Whether the admission controller's plan-admission
// hand-off of an event is exhausted is read through a SECURITY DEFINER
// helper that returns that one bit (migration 0072); the intake reads no
// other producer's outbox row.
var intakeLanePrivileges = []string{
	`GRANT SELECT(repository,issue_number,blocking_issue,reason,cause,base_revision,checking_since,cause_since,held_since,observed_at,released_at) ON intake_lane_holds TO aisdlc_intake`,
	`GRANT INSERT(repository,issue_number,blocking_issue,reason,cause,base_revision,checking_since,cause_since) ON intake_lane_holds TO aisdlc_intake`,
	`GRANT UPDATE(blocking_issue,reason,cause,base_revision,checking_since,cause_since,held_since,observed_at,released_at) ON intake_lane_holds TO aisdlc_intake`,
	`GRANT SELECT(id,repository) ON plans TO aisdlc_intake`,
	`GRANT SELECT(plan_id,uuid,issue_numbers,status,updated_at) ON work_items TO aisdlc_intake`,
	`GRANT SELECT(repository,issue_number,generation) ON planning_heads TO aisdlc_intake`,
	`GRANT SELECT(repository,issue_number,issue_revision,decision) ON admissions TO aisdlc_intake`,
	`GRANT SELECT(id,work_item_uuid,authority_revision,state,expires_at,updated_at) ON execution_requests TO aisdlc_intake`,
	`GRANT SELECT(id,candidate_id,state,expires_at,claim_until,created_at) ON verification_requests TO aisdlc_intake`,
	`GRANT SELECT(id,verification_id,candidate_id,state,cleanup_state,expires_at,claim_until,created_at) ON review_runs TO aisdlc_intake`,
	`GRANT SELECT(id,review_id,candidate_id,state,expires_at,claim_until,created_at) ON publication_requests TO aisdlc_intake`,
	`GRANT SELECT(request_id,completed_at,not_sent_at) ON publication_effects TO aisdlc_intake`,
	`GRANT SELECT(publication_id,published_at) ON published_records TO aisdlc_intake`,
	`GRANT SELECT(id,publication_id,state,reason,expires_at,claim_until,merged_at,created_at) ON merge_requests TO aisdlc_intake`,
	`GRANT SELECT(request_id,completed_at,not_sent_at) ON merge_effects TO aisdlc_intake`,
	`GRANT SELECT(repository,issue_number,state,updated_at,finished_at) ON delivery_runs TO aisdlc_intake`,
	`GRANT SELECT(request_id) ON execution_candidates TO aisdlc_intake`,
	`GRANT SELECT(publication_id,state,deadline_at) ON external_review_rounds TO aisdlc_intake`,
	// The worker's existing round policy reads these two lineage columns;
	// PostgreSQL needs them granted to plan it for any reader. Row security
	// on external_repair_executions still shows the intake no row.
	`GRANT SELECT(round_id,child_request_id) ON external_repair_executions TO aisdlc_intake`,
	`GRANT SELECT(review_id,work_item_uuid,outcome,created_at) ON review_repair_handoffs TO aisdlc_intake`,
	`GRANT SELECT(verification_id,work_item_uuid,outcome,created_at) ON verification_repair_handoffs TO aisdlc_intake`,
	`GRANT SELECT(work_item_uuid,parent_review_id,parent_verification_id,child_request_id,expires_at,created_at) ON execution_repairs TO aisdlc_intake`,
	`GRANT EXECUTE ON FUNCTION public.intake_plan_admission_exhausted(text) TO aisdlc_intake`,
	// Stranded publications (migration 0084, issue #1508): which
	// publication the release manager found stranded or superseded, and
	// when it finished; never its pull request, branch or reason.
	`GRANT SELECT(publication_id,repository,issue_number,generation,state) ON merge_strandings TO aisdlc_intake`,
}
