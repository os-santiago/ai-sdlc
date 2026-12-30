package store

// Installed only through the explicit publication capability.
var publicationPrivileges = []string{
	`GRANT SELECT ON execution_repairs,repair_model_budgets TO aisdlc_release_manager`,
	// Read only and empty unless external review repair is enabled: the
	// merge chain and the round reader policy name the child lineage.
	`GRANT SELECT ON external_repair_executions,external_repair_model_budgets TO aisdlc_release_manager`,
	`GRANT SELECT ON published_records TO aisdlc_release_manager`,
	`GRANT INSERT(publication_id,payload_digest,payload,receipt,proof_digest,proof,effects_digest,effects,authority_expires_at) ON published_records TO aisdlc_release_manager`,
	`GRANT SELECT ON execution_candidates,execution_requests,execution_lifecycles,execution_models,model_allocations,model_budgets TO aisdlc_release_manager`,
	`GRANT SELECT(id,repository,correlation_id) ON plans TO aisdlc_release_manager`,
	`GRANT SELECT(uuid,plan_id,status,issue_numbers,acceptance_criteria,depends_on) ON work_items TO aisdlc_release_manager`,
	`GRANT SELECT(repository,issue_number,generation,content_key) ON intake_heads TO aisdlc_release_manager`,
	`GRANT SELECT(repository,issue_number,generation,event_id,revision,config_digest,payload) ON intake_revisions TO aisdlc_release_manager`,
	`GRANT SELECT(repository,config_digest,watermark) ON intake_cursors TO aisdlc_release_manager`,
	`GRANT SELECT(repository,issue_number,generation,config_digest,authority_revision,content_key,observed_at) ON intake_observations TO aisdlc_release_manager`,
	`GRANT SELECT(repository,issue_number,generation,event_id,payload) ON admission_heads,planning_heads TO aisdlc_release_manager`,
	`GRANT SELECT(repository,issue_number,issue_revision,decision,risk,policy_version,correlation_id,reasons,required_gates) ON admissions TO aisdlc_release_manager`,
	`GRANT SELECT ON publication_handoffs,review_runs,verification_requests,publication_requests,publication_effects TO aisdlc_release_manager`,
	`GRANT INSERT(id,review_id,verification_id,candidate_id,repository,payload_digest,payload,receipt,expires_at) ON publication_requests TO aisdlc_release_manager`,
	`GRANT UPDATE(state,claim_token,claim_until,plan_digest,commit_time,reason,proof) ON publication_requests TO aisdlc_release_manager`,
	`GRANT INSERT(request_id,kind,token,request_digest) ON publication_effects TO aisdlc_release_manager`,
	`GRANT UPDATE(receipt,receipt_digest,completed_at,not_sent_at) ON publication_effects TO aisdlc_release_manager`,
}

// externalRepairReleaseManagerPrivileges are granted only to an installation
// that enables external review repair: the release manager records a
// round's hand-off and push.
var externalRepairReleaseManagerPrivileges = []string{
	`GRANT UPDATE(handoff_id,republication_id,result_tree) ON external_review_rounds TO aisdlc_release_manager`,
}

// Admission feedback (only an installation that enables it): the admission
// controller records a pending comment in its signed decision transaction;
// the release manager, which already holds the publication credential and the
// intake and admission reads above, moves it through intent to its outcome.
// Neither can change a row's issue, revision, decision or codes.
var admissionFeedbackRecorderPrivileges = []string{
	`GRANT SELECT ON admission_feedback TO aisdlc_admission_controller`,
	`GRANT INSERT(repository,issue_number,revision,generation,decision,codes,reasons) ON admission_feedback TO aisdlc_admission_controller`,
}

var admissionFeedbackSenderPrivileges = []string{
	`GRANT SELECT ON admission_feedback TO aisdlc_release_manager`,
	`GRANT UPDATE(state,comment_id,started_at,finished_at) ON admission_feedback TO aisdlc_release_manager`,
}

// Stop feedback (issue #1327; only an installation that enables admission
// feedback): the release manager finds a terminal generation or verification
// stop with the stage reads publication already grants, plus the observed
// exit code of a stopped generation (migration 0075's SELECT-only policy),
// a refused verification's decision and already-satisfied detail (0079),
// its repair hand-off outcome (0088) and
// when each work item was planned, records one pending comment and moves it through intent to its outcome.
// It cannot change a row's issue, work item, attempt or stop once recorded.
var stopFeedbackSenderPrivileges = []string{
	`GRANT SELECT ON stop_feedback TO aisdlc_release_manager`,
	`GRANT INSERT(repository,issue_number,work_item_uuid,attempt,intake_generation,stage,stop,stopped_at) ON stop_feedback TO aisdlc_release_manager`,
	`GRANT UPDATE(state,comment_id,started_at,finished_at) ON stop_feedback TO aisdlc_release_manager`,
	// The note that supersedes a posted stop comment once a later attempt
	// of the issue opened a pull request (migration 0097, issue #1744):
	// its own state, pull request, comment ID and times, never the stop.
	`GRANT UPDATE(note_state,note_pull_request,note_comment_id,note_created_at,note_started_at,note_finished_at) ON stop_feedback TO aisdlc_release_manager`,
	// The model call stop of a model-failure exit (migration 0091) names the
	// model provider as a generation stop's cause (issue #1634).
	`GRANT SELECT(request_id,exit_code,model_stop) ON execution_failures TO aisdlc_release_manager`,
	// A lane planned after the stop (a relabel) makes the stop stale.
	`GRANT SELECT(created_at) ON work_items TO aisdlc_release_manager`,
	// A refused verification's decide reason and already-satisfied detail
	// select the comment's template (migration 0079's SELECT-only policy,
	// issue #1371); never the stop time or any other column.
	`GRANT SELECT(verification_id,decision,review,evidence) ON verification_stops TO aisdlc_release_manager`,
	// A terminal repair hand-off outcome makes a refusal terminal at once,
	// and the comment names it from the closed set (migration 0088's
	// SELECT-only policy, issue #1552); never the hand-off's payload. The
	// failure summary (verification_failures) stays internal: no grant.
	`GRANT SELECT(verification_id,outcome) ON verification_repair_handoffs TO aisdlc_release_manager`,
	// A terminal review repair hand-off of a per-kind first repair's
	// candidate makes its request for changes terminal at once (migration
	// 0112's SELECT-only policy, issue #1876); never the hand-off's payload.
	`GRANT SELECT(review_id,outcome) ON review_repair_handoffs TO aisdlc_release_manager`,
}

// Readiness feedback (issue #1339; only an installation that enables
// admission feedback): the release manager reads the readiness holds (the
// hold's identity, reason, cause and times, through migration 0078's
// SELECT-only policy), records one pending comment per hold and moves it
// through intent to its outcome. It cannot change a row's issue, hold or
// cause once recorded, nor write a hold.
var readinessFeedbackSenderPrivileges = []string{
	`GRANT SELECT ON readiness_feedback TO aisdlc_release_manager`,
	`GRANT INSERT(repository,issue_number,held_since,cause) ON readiness_feedback TO aisdlc_release_manager`,
	`GRANT UPDATE(state,comment_id,started_at,finished_at) ON readiness_feedback TO aisdlc_release_manager`,
	`GRANT SELECT(repository,issue_number,reason,cause,cause_since,held_since,observed_at,released_at) ON intake_lane_holds TO aisdlc_release_manager`,
}
