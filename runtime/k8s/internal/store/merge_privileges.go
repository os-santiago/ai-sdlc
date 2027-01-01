package store

// The migrator owns explicit activation and revokes every optional column on
// disable. Only release-manager can operate this journal; facts are immutable.
var mergePrivileges = []string{
	`GRANT SELECT ON merge_requests,merge_effects,merged_records TO aisdlc_release_manager`,
	`GRANT INSERT(id,publication_id,record_digest,gate_digest,authority_revision,payload_digest,payload,receipt,expires_at,gate,policy) ON merge_requests TO aisdlc_release_manager`,
	`GRANT UPDATE(state,claim_token,claim_until,reason,proof,merged_at) ON merge_requests TO aisdlc_release_manager`,
	`GRANT INSERT(request_id,token,request_digest) ON merge_effects TO aisdlc_release_manager`,
	`GRANT UPDATE(receipt,receipt_digest,not_sent_at,completed_at) ON merge_effects TO aisdlc_release_manager`,
	`GRANT INSERT(merge_id,payload_digest,payload,receipt,gate,policy,proof_digest,proof,effect_digest,effect,authority_expires_at) ON merged_records TO aisdlc_release_manager`,
	// Stranded publications (migration 0084, issue #1508): the release
	// manager records, reports and supersedes them; it may remove a row only
	// while it never reached intent (row security).
	`GRANT SELECT,DELETE ON merge_strandings TO aisdlc_release_manager`,
	`GRANT INSERT(publication_id,repository,issue_number,generation,pull_request,branch,reason) ON merge_strandings TO aisdlc_release_manager`,
	// Migration 0089 (issues #1587, #1360): the branch deletion of a
	// retried pull request the release manager closed.
	`GRANT UPDATE(reason,reported_reason,state,comment_id,observed_at,started_at,finished_at,retry_at,branch_state,branch_retry_at) ON merge_strandings TO aisdlc_release_manager`,
	// External review repair journals (only an enabled installation writes
	// them; see externalreview.Config).
	`GRANT SELECT ON external_review_rounds,external_review_replies TO aisdlc_release_manager`,
	`GRANT INSERT(id,publication_id,round,lineage,lineage_sha256,items,feedback_sha256,deadline_at) ON external_review_rounds TO aisdlc_release_manager`,
	`GRANT UPDATE(state,result_head,finished_at) ON external_review_rounds TO aisdlc_release_manager`,
	`GRANT INSERT(publication_id,thread_id,kind,code,round_id,body_sha256,resolve) ON external_review_replies TO aisdlc_release_manager`,
	`GRANT UPDATE(state,comment_id,resolve,resolve_state,resolve_started_at,finished_at) ON external_review_replies TO aisdlc_release_manager`,
}
