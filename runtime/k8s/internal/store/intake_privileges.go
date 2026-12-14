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
}, intakeLanePrivileges...)

// intakeLanePrivileges serve one lane per repository (migration 0072,
// docs/operations/repository-lanes.md): the intake records and releases its
// own holds (no delete), and reads only the state, lineage and time columns
// of the later stages that RepositoryLaneBlocker needs to tell whether
// another issue's lane may still merge or deliver (a stage's lease end, but
// never its claim token). The only digest it reads is a generation's
// authority revision (the public digest of the signed policy it ran under,
// which the merge loop also matches); no payload, receipt, proof, content
// digest or token column of a stage is granted, and nothing but the hold
// record may be written. The intake already reads authorized_outbox (every
// producer does); migration 0072 also admits it to the admission
// controller's plan-admission rows, so an exhausted hand-off to planning
// ends a lane.
var intakeLanePrivileges = []string{
	`GRANT SELECT(repository,issue_number,blocking_issue,reason,held_since,observed_at,released_at) ON intake_lane_holds TO aisdlc_intake`,
	`GRANT INSERT(repository,issue_number,blocking_issue) ON intake_lane_holds TO aisdlc_intake`,
	`GRANT UPDATE(blocking_issue,held_since,observed_at,released_at) ON intake_lane_holds TO aisdlc_intake`,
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
}
