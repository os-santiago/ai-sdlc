package store

// deliveryPrivileges are the delivery controller's only table privileges
// (migrations 0052, 0064, 0065 and 0066, docs/operations/delivery-controller.md). It owns
// the delivery journal through column grants and the 0052 row policies
// (insert a run for a verified merged record, claim and progress open runs,
// record and complete effects under a live claim) and the 0064 policies
// (record an operator's clear of a quarantined run) and 0065 (record an
// operator's approval of a run held before its production patch) and 0066
// (arm an operator's failure drill and record its one use), and reads the verified
// merge history and the merged candidate's delta, nothing else: no outbox,
// inbox, nonce, identity or other stage's journal.
var deliveryPrivileges = []string{
	`GRANT SELECT ON schema_migrations TO aisdlc_delivery_controller`,
	`GRANT SELECT ON delivery_runs,delivery_effects TO aisdlc_delivery_controller`,
	`GRANT INSERT(id,merge_id,module,repository,issue_number,source_sha,merge_record_sha256,merged_at,state,reason,finished_at) ON delivery_runs TO aisdlc_delivery_controller`,
	`GRANT UPDATE(state,stage,reason,cause,claim_token,claim_until,updated_at,finished_at) ON delivery_runs TO aisdlc_delivery_controller`,
	`GRANT INSERT(run_id,kind,token,resource_name,previous_image,image) ON delivery_effects TO aisdlc_delivery_controller`,
	`GRANT UPDATE(resource_name,resource_uid,image,record,record_sha256,outcome,diagnostic,completed_at) ON delivery_effects TO aisdlc_delivery_controller`,
	// Quarantine clears (0064): insert-only, the database chooses the time.
	`GRANT SELECT ON delivery_quarantine_clears TO aisdlc_delivery_controller`,
	`GRANT INSERT(run_id,actor,note) ON delivery_quarantine_clears TO aisdlc_delivery_controller`,
	// Approvals (0065): insert-only, the database chooses the time.
	`GRANT SELECT ON delivery_approvals TO aisdlc_delivery_controller`,
	`GRANT INSERT(run_id,image,actor,note) ON delivery_approvals TO aisdlc_delivery_controller`,
	// Failure drills (0066): insert-only, the database chooses the times.
	`GRANT SELECT ON delivery_drills,delivery_drill_uses TO aisdlc_delivery_controller`,
	`GRANT INSERT(id,repository,module,kind,actor,note,expires_at) ON delivery_drills TO aisdlc_delivery_controller`,
	`GRANT INSERT(drill_id,run_id) ON delivery_drill_uses TO aisdlc_delivery_controller`,
	`GRANT SELECT ON merged_records TO aisdlc_delivery_controller`,
	// Exactly the columns readMergedRecord, UndeliveredMerges and the
	// lineage read use.
	`GRANT SELECT(id,publication_id,state,payload_digest,payload,receipt,gate,policy,proof,expires_at,created_at) ON merge_requests TO aisdlc_delivery_controller`,
	`GRANT SELECT(id,candidate_id,repository,payload) ON publication_requests TO aisdlc_delivery_controller`,
	`GRANT SELECT(request_id,delta_sha256,delta) ON execution_candidates TO aisdlc_delivery_controller`,
	`GRANT SELECT(publication_id,republication_id) ON external_review_rounds TO aisdlc_delivery_controller`,
	// external_review_rounds' worker policy reads these columns in a
	// subquery, which PostgreSQL checks for every reader; both tables force
	// row security and no policy names this role, so they show it no row.
	`GRANT SELECT(round_id,child_request_id) ON external_repair_executions TO aisdlc_delivery_controller`,
	`GRANT SELECT(id,state,expires_at) ON execution_requests TO aisdlc_delivery_controller`,
}
