package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

func upgradeProtocolFixture(t *testing.T, schema ...int) (*store.DB, string, string, []store.MigrationIdentity) {
	t.Helper()
	ctx := context.Background()
	connection := os.Getenv("AI_SDLC_TEST_DATABASE_URL")
	if connection == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	base, err := store.Open(ctx, connection)
	if err != nil {
		t.Fatal("fixture unavailable")
	}
	t.Cleanup(func() { _ = base.Close() })
	name := "upgrade_protocol_" + strings.ReplaceAll(store.NewID(), "-", "")
	if _, err = base.Pool.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = base.Pool.ExecContext(ctx, "DROP DATABASE "+name+" WITH (FORCE)") })
	u, err := url.Parse(connection)
	if err != nil {
		t.Fatal("fixture connection invalid")
	}
	u.Path = "/" + name
	q := u.Query()
	q.Del("dbname")
	q.Del("database")
	q.Del("search_path")
	u.RawQuery = q.Encode()
	db, err := store.Open(ctx, u.String())
	if err != nil {
		t.Fatal("isolated fixture unavailable")
	}
	t.Cleanup(func() { _ = db.Close() })
	var actual string
	if err = db.Pool.QueryRowContext(ctx, `SELECT current_database()`).Scan(&actual); err != nil || actual != name {
		t.Fatal("fixture database identity changed")
	}
	if err = db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	source, err := store.MigrationCatalog()
	if err != nil {
		t.Fatal(err)
	}
	count := 34
	if len(schema) > 0 {
		count = schema[0]
	}
	if count < 34 || count > 112 {
		t.Fatal("unsupported fixture schema")
	}
	// Owned disposable fixtures may select the historical schema prefix.
	// Remove the later schema here, never from an operational database.
	if len(source) != 112 || source[111].Filename != "0112_per_kind_repair_budget.sql" || source[110].Filename != "0111_candidate_analysis_repair.sql" || source[109].Filename != "0110_engine_budget_syntax_stop.sql" || source[108].Filename != "0109_review_response_policy_stop.sql" || source[107].Filename != "0108_verification_window_decision.sql" || source[106].Filename != "0107_model_stop_answer_truncated.sql" || source[105].Filename != "0106_generation_syntax_gate.sql" || source[104].Filename != "0105_repository_home.sql" || source[103].Filename != "0104_disposition_unauthorized.sql" || source[102].Filename != "0103_dependency_disposition_guards.sql" || source[101].Filename != "0102_dependency_dispositions.sql" || source[100].Filename != "0101_repository_connect_plans.sql" || source[99].Filename != "0100_append_only_truncate.sql" || source[98].Filename != "0099_repository_connection_unbound.sql" || source[97].Filename != "0098_repository_allowlist.sql" || source[96].Filename != "0097_stop_feedback_supersede.sql" || source[95].Filename != "0096_model_stop_gateway.sql" || source[94].Filename != "0095_engine_metrics_stopped_before_exit.sql" || source[93].Filename != "0094_execution_engine_metrics.sql" || source[92].Filename != "0093_review_model_stop.sql" || source[91].Filename != "0092_repository_connections.sql" || source[90].Filename != "0091_model_stop_diagnostic.sql" || source[89].Filename != "0090_merge_non_required_check_stop.sql" || source[88].Filename != "0089_merge_stranding_retried.sql" || source[87].Filename != "0088_stop_feedback_terminal_verification.sql" || source[86].Filename != "0087_ci_failure_check_items.sql" || source[85].Filename != "0086_review_findings.sql" || source[84].Filename != "0085_flow_console_held_decision.sql" || source[83].Filename != "0084_merge_strandings.sql" || source[82].Filename != "0083_validate_stop_feedback_detail.sql" || source[81].Filename != "0082_stop_feedback_detail_followups.sql" || source[80].Filename != "0081_module_mismatch_decision.sql" || source[79].Filename != "0080_required_check_infra_retry.sql" || source[78].Filename != "0079_verification_stop_review.sql" || source[77].Filename != "0078_repository_readiness.sql" || source[76].Filename != "0077_review_criterion_conflict.sql" || source[75].Filename != "0076_no_change_diagnostic.sql" || source[74].Filename != "0075_stop_feedback.sql" || source[73].Filename != "0074_verification_kill_stop_decisions.sql" || source[72].Filename != "0073_delivery_policy_frozen.sql" || source[71].Filename != "0072_intake_repository_lanes.sql" || source[70].Filename != "0071_publication_base_moved.sql" || source[69].Filename != "0070_tool_call_timeout.sql" || source[68].Filename != "0069_infrastructure_stop_decision.sql" || source[67].Filename != "0068_intake_backoff_resets.sql" || source[66].Filename != "0067_already_satisfied_decision.sql" || source[65].Filename != "0066_delivery_drills.sql" || source[64].Filename != "0065_delivery_approvals.sql" || source[63].Filename != "0064_delivery_quarantine_clears.sql" || source[62].Filename != "0063_delivery_production_soak.sql" || source[61].Filename != "0062_delivery_dependency_refresh.sql" || source[60].Filename != "0061_publication_lookup_retry.sql" || source[59].Filename != "0060_model_call_cap_64.sql" || source[58].Filename != "0059_capture_refusal_reasons.sql" || source[57].Filename != "0058_publication_scope_refusals.sql" || source[56].Filename != "0057_review_budget_exhausted.sql" || source[55].Filename != "0056_generation_trace.sql" || source[54].Filename != "0055_verification_repair_missing_tests.sql" || source[53].Filename != "0054_merge_required_check_failed.sql" || source[52].Filename != "0053_model_call_cap_48.sql" || source[51].Filename != "0052_delivery_journal.sql" || source[50].Filename != "0051_verification_stop_writer.sql" || source[49].Filename != "0050_verification_stops.sql" || source[48].Filename != "0049_verification_repair.sql" || source[47].Filename != "0048_verification_failure.sql" || source[46].Filename != "0047_flow_console_work_reader.sql" || source[45].Filename != "0046_external_review_declaration.sql" || source[44].Filename != "0045_admission_feedback.sql" || source[43].Filename != "0044_external_review_repair.sql" || source[42].Filename != "0043_external_review.sql" || source[41].Filename != "0042_generator_tool_calls.sql" || source[40].Filename != "0041_large_workspace_bounds.sql" || source[35].Filename != "0036_review_feedback.sql" || source[36].Filename != "0037_review_repair.sql" || source[37].Filename != "0038_generic_publication_scope.sql" || source[38].Filename != "0039_flow_console_reader.sql" || source[39].Filename != "0040_merge_retry_before_send.sql" {
		t.Fatal("fixture catalog changed")
	}
	if count < 112 {
		// Reverse 0112: the per-kind repair budget (0037's lineage and
		// allowance keys, 0044's external attempt check, and the observer's
		// review repair hand-off policy).
		if _, err = db.Pool.ExecContext(ctx, `DROP POLICY flow_console_reader ON public.review_repair_handoffs;
DROP POLICY stop_feedback_reader ON public.review_repair_handoffs;
ALTER TABLE public.external_repair_executions DROP CONSTRAINT external_repair_executions_attempt_check;
ALTER TABLE public.external_repair_executions ADD CONSTRAINT external_repair_executions_attempt_check CHECK (attempt BETWEEN 2 AND 5);
DROP INDEX public.execution_repairs_one_review;
DROP INDEX public.execution_repairs_one_verification;
ALTER TABLE public.execution_repairs DROP CONSTRAINT execution_repairs_chain;
ALTER TABLE public.execution_repairs DROP CONSTRAINT execution_repairs_chain_shape, DROP CONSTRAINT execution_repairs_chain_key, DROP CONSTRAINT execution_repairs_one_attempt;
ALTER TABLE public.execution_repairs DROP COLUMN attempt, DROP COLUMN repair_budget, DROP COLUMN parent_repair_child;
ALTER TABLE public.execution_repairs ADD CONSTRAINT execution_repairs_pkey PRIMARY KEY (work_item_uuid);
DROP INDEX public.repair_model_budgets_work_item;
ALTER TABLE public.repair_model_budgets DROP CONSTRAINT repair_model_budgets_pkey;
ALTER TABLE public.repair_model_budgets ADD CONSTRAINT repair_model_budgets_pkey PRIMARY KEY (work_item_uuid);
ALTER TABLE public.repair_model_budgets ADD CONSTRAINT repair_model_budgets_work_item_uuid_fkey FOREIGN KEY (work_item_uuid) REFERENCES public.execution_repairs(work_item_uuid);
DELETE FROM public.schema_migrations WHERE filename='0112_per_kind_repair_budget.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:111]
	}
	if count < 111 {
		// Reverse 0111: the candidate-analysis repair reason (0081's reason
		// checks and 0055's empty-summary check).
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.verification_failures DROP CONSTRAINT verification_failures_reason_check;
ALTER TABLE public.verification_failures ADD CONSTRAINT verification_failures_reason_check CHECK (reason IN ('candidate-failed', 'no-test-change', 'no-failing-test', 'out-of-publication-scope', 'delta-too-large', 'module-mismatch'));
ALTER TABLE public.verification_repair_feedback DROP CONSTRAINT verification_repair_feedback_reason_check;
ALTER TABLE public.verification_repair_feedback ADD CONSTRAINT verification_repair_feedback_reason_check CHECK (reason IN ('candidate-failed', 'no-test-change', 'no-failing-test', 'out-of-publication-scope', 'delta-too-large', 'module-mismatch'));
ALTER TABLE public.verification_repair_feedback DROP CONSTRAINT verification_repair_feedback_missing_tests_empty;
ALTER TABLE public.verification_repair_feedback ADD CONSTRAINT verification_repair_feedback_missing_tests_empty CHECK (reason = 'candidate-failed' OR summary = convert_to('{"failingTests":[],"compilerErrors":[],"missingDependencies":false,"truncated":false}', 'UTF8'));
DELETE FROM public.schema_migrations WHERE filename='0111_candidate_analysis_repair.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:110]
	}
	if count < 110 {
		// Reverse 0110: the syntax location of the budgets' exit codes 30
		// and 31 (0106's syntax check).
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.execution_failures DROP CONSTRAINT execution_failures_syntax_check;
ALTER TABLE public.execution_failures ADD CONSTRAINT execution_failures_syntax_check CHECK ((syntax_path IS NULL) = (syntax_line IS NULL) AND (syntax_path IS NULL OR exit_code = 29));
DELETE FROM public.schema_migrations WHERE filename='0110_engine_budget_syntax_stop.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:109]
	}
	if count < 109 {
		// Reverse 0109: the review stop reasons response-policy-<rule>
		// (0093's review reason check).
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.review_runs DROP CONSTRAINT review_runs_reason_check;
ALTER TABLE public.review_runs ADD CONSTRAINT review_runs_reason_check CHECK(reason IN ('','expired','revoked','uncertain','rejected','request-changes','review-budget-exhausted','criterion-conflict','model-provider','model-provider-request-too-large','model-provider-rate-limited','model-deadline'));
DELETE FROM public.schema_migrations WHERE filename='0109_review_response_policy_stop.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:108]
	}
	if count < 108 {
		// Reverse 0108: the verification stop decision verification-window
		// (0074's decision check and writer policy, with 0081's module-mismatch).
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.verification_stops DROP CONSTRAINT verification_stops_decision_check;
ALTER TABLE public.verification_stops ADD CONSTRAINT verification_stops_decision_check CHECK (decision IN ('', 'incomplete-evidence', 'invalid-delta', 'harness-changed', 'test-deleted', 'no-test-change', 'uncertain', 'candidate-failed', 'no-cross-report', 'regression', 'no-failing-test', 'baseline-failing', 'candidate-secret', 'candidate-analysis', 'out-of-publication-scope', 'delta-too-large', 'already-satisfied', 'candidate-dependencies-unavailable', 'verification-timeout', 'verification-out-of-memory', 'module-mismatch'));
ALTER POLICY verification_stop_writer ON public.verification_stops WITH CHECK (current_user = 'aisdlc_verifier' AND EXISTS (SELECT 1 FROM public.verification_requests r WHERE r.id = verification_id AND r.state = 'failed' AND r.reason IN ('comparison-failed', 'uncertain', 'revoked') AND r.claim_token IS NOT NULL AND r.xmin = pg_current_xact_id()::xid AND (verification_stops.decision = '' OR (r.reason = 'comparison-failed' AND verification_stops.decision NOT IN ('candidate-dependencies-unavailable', 'verification-timeout', 'verification-out-of-memory')) OR (r.reason = 'uncertain' AND verification_stops.decision IN ('candidate-dependencies-unavailable', 'verification-timeout', 'verification-out-of-memory')))));
DELETE FROM public.schema_migrations WHERE filename='0108_verification_window_decision.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:107]
	}
	if count < 107 {
		// Reverse 0107: the model call stop answer-truncated.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.execution_failures DROP CONSTRAINT execution_failures_model_stop_check;
ALTER TABLE public.execution_failures ADD CONSTRAINT execution_failures_model_stop_check CHECK (model_stop IN ('provider', 'provider-request-too-large', 'provider-rate-limited', 'deadline', 'gateway'));
DELETE FROM public.schema_migrations WHERE filename='0107_model_stop_answer_truncated.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:106]
	}
	if count < 106 {
		// Reverse 0106: the syntax location columns and the
		// capture-format-failed stop reason (0092's stop check).
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.execution_failures DROP CONSTRAINT execution_failures_syntax_check;
ALTER TABLE public.execution_failures DROP COLUMN syntax_line;
ALTER TABLE public.execution_failures DROP COLUMN syntax_path;
ALTER TABLE public.execution_requests DROP CONSTRAINT execution_requests_stop_reason_check;
ALTER TABLE public.execution_requests ADD CONSTRAINT execution_requests_stop_reason_check
    CHECK (stop_reason IN ('', 'aborted', 'expired', 'authority-revoked', 'uncertain', 'candidate-captured',
        'capture-lifecycle', 'capture-export-size', 'capture-bundle', 'capture-prepared-input', 'capture-claim-lapsed',
        'capture-timeout', 'capture-canceled', 'capture-proof-phase', 'capture-no-change', 'capture-repair-unchanged-tree',
        'capture-external-review-declaration', 'capture-external-review-scope', 'capture-delta-build', 'capture-store',
        'capture-internal', 'repository-disconnected'));
DELETE FROM public.schema_migrations WHERE filename='0106_generation_syntax_gate.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:105]
	}
	if count < 105 {
		// Reverse 0105: the home chain, the set-home plans and the connect
		// plans' exclusion trigger.
		if _, err = db.Pool.ExecContext(ctx, `DROP TRIGGER repository_connect_plan_home_exclusion ON public.repository_connect_plans;
DROP FUNCTION public.repository_connect_plan_home_exclusion();
DROP TABLE public.repository_home_plans;
DROP FUNCTION public.repository_home_plan_transition();
DROP TABLE public.repository_home_revisions;
DROP FUNCTION public.repository_home_revision_chain();
DROP FUNCTION public.repository_home_revision_immutable();
DELETE FROM public.schema_migrations WHERE filename='0105_repository_home.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:104]
	}
	if count < 104 {
		// Reverse 0104: the unauthorized disposition release reason.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.dependency_dispositions DROP CONSTRAINT dependency_dispositions_to_generation_reason;
ALTER TABLE public.dependency_dispositions ADD CONSTRAINT dependency_dispositions_check10
    CHECK (state <> 'to-generation' OR release_reason IN ('affected', 'undetermined', 'disposition-expired', 'disabled', 'policy-changed'));
ALTER TABLE public.dependency_dispositions DROP CONSTRAINT dependency_dispositions_release_reason_check;
ALTER TABLE public.dependency_dispositions ADD CONSTRAINT dependency_dispositions_release_reason_check
    CHECK (release_reason IN ('', 'affected', 'undetermined', 'disposition-expired', 'disabled', 'policy-changed', 'revision-changed', 'admission-refused', 'not-renewed'));
DELETE FROM public.schema_migrations WHERE filename='0104_disposition_unauthorized.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:103]
	}
	if count < 103 {
		// Reverse 0103: the dependency disposition guards.
		if _, err = db.Pool.ExecContext(ctx, `DROP TRIGGER disposition_feedback_no_truncate ON public.disposition_feedback;
DROP TRIGGER disposition_feedback_no_delete ON public.disposition_feedback;
DROP TRIGGER dependency_disposition_no_truncate ON public.dependency_dispositions;
DROP TRIGGER dependency_disposition_no_delete ON public.dependency_dispositions;
DROP FUNCTION public.dependency_disposition_history();
ALTER TABLE public.dependency_dispositions DROP CONSTRAINT dependency_dispositions_summary_needs_verdict;
DELETE FROM public.schema_migrations WHERE filename='0103_dependency_disposition_guards.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:102]
	}
	if count < 102 {
		// Reverse 0102: the dependency disposition record, its feedback
		// journal and the wider intake hold checks.
		if _, err = db.Pool.ExecContext(ctx, `DROP TABLE public.disposition_feedback;
DROP TABLE public.dependency_dispositions;
DROP FUNCTION public.disposition_feedback_intent();
DROP FUNCTION public.dependency_disposition_transition();
ALTER TABLE public.intake_lane_holds DROP CONSTRAINT intake_lane_holds_reason_shape;
ALTER TABLE public.intake_lane_holds DROP CONSTRAINT intake_lane_holds_reason_check;
ALTER TABLE public.intake_lane_holds ADD CONSTRAINT intake_lane_holds_reason_check CHECK (reason IN ('repository-busy', 'repository-not-ready'));
ALTER TABLE public.intake_lane_holds ADD CONSTRAINT intake_lane_holds_reason_shape CHECK (
    (reason = 'repository-busy' AND blocking_issue IS NOT NULL AND cause = '' AND base_revision IS NULL)
    OR (reason = 'repository-not-ready' AND blocking_issue IS NULL AND cause <> '' AND base_revision IS NOT NULL));
DELETE FROM public.schema_migrations WHERE filename='0102_dependency_dispositions.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:101]
	}
	if count < 101 {
		// Reverse 0101: the repository connect plans (the fencing token).
		if _, err = db.Pool.ExecContext(ctx, `DROP TABLE public.repository_connect_plans;
DROP FUNCTION public.repository_connect_plan_transition();
DELETE FROM public.schema_migrations WHERE filename='0101_repository_connect_plans.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:100]
	}
	if count < 100 {
		// Reverse 0100: the TRUNCATE guards of the append-only repository records.
		if _, err = db.Pool.ExecContext(ctx, `DROP TRIGGER repository_connection_no_truncate ON public.repository_connections;
DROP TRIGGER repository_allowlist_revision_no_truncate ON public.repository_allowlist_revisions;
DELETE FROM public.schema_migrations WHERE filename='0100_append_only_truncate.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:99]
	}
	if count < 99 {
		// Reverse 0099: the unbound repository connection state.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.repository_connections DROP CONSTRAINT repository_connections_state_check;
ALTER TABLE public.repository_connections ADD CONSTRAINT repository_connections_state_check CHECK (state IN ('connected', 'disconnected'));
DELETE FROM public.schema_migrations WHERE filename='0099_repository_connection_unbound.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:98]
	}
	if count < 98 {
		// Reverse 0098: the repository allowlist chain (created empty) and
		// its immutability and chain triggers.
		if _, err = db.Pool.ExecContext(ctx, `DROP TABLE public.repository_allowlist_revisions;
DROP FUNCTION public.repository_allowlist_revision_immutable();
DROP FUNCTION public.repository_allowlist_revision_chain();
DELETE FROM public.schema_migrations WHERE filename='0098_repository_allowlist.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:97]
	}
	if count < 97 {
		// Reverse 0097: the stop feedback superseding note columns (their
		// checks, indexes and column grants go with them).
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.stop_feedback DROP COLUMN note_state, DROP COLUMN note_pull_request, DROP COLUMN note_comment_id,
  DROP COLUMN note_created_at, DROP COLUMN note_started_at, DROP COLUMN note_finished_at;
DELETE FROM public.schema_migrations WHERE filename='0097_stop_feedback_supersede.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:96]
	}
	if count < 96 {
		// Reverse 0096: the model call stop gateway.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.execution_failures DROP CONSTRAINT execution_failures_model_stop_check;
ALTER TABLE public.execution_failures ADD CONSTRAINT execution_failures_model_stop_check CHECK (model_stop IN ('provider', 'provider-request-too-large', 'provider-rate-limited', 'deadline'));
DELETE FROM public.schema_migrations WHERE filename='0096_model_stop_gateway.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:95]
	}
	if count < 95 {
		// Reverse 0095: the engine self-report reason stopped-before-exit
		// and the consistency check as 0094 left it.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.execution_engine_metrics DROP CONSTRAINT execution_engine_metrics_reason_check;
ALTER TABLE public.execution_engine_metrics ADD CONSTRAINT execution_engine_metrics_reason_check CHECK (reason IN ('', 'no-record', 'no-line', 'read-error', 'not-started', 'held-open', 'oversize', 'partial', 'multiple', 'invalid', 'exit-mismatch', 'timing-mismatch', 'runs-dropped'));
ALTER TABLE public.execution_engine_metrics DROP CONSTRAINT execution_engine_metrics_consistency_check;
ALTER TABLE public.execution_engine_metrics ADD CONSTRAINT execution_engine_metrics_consistency_check CHECK ((status = 'valid') = (reason = '') AND (status NOT IN ('valid', 'partial') OR valid_runs > 0) AND (status <> 'unavailable' OR valid_runs = 0) AND (record IS NULL) = (reason = 'no-record') AND (budget_agreement = 'unknown' OR valid_runs > 0));
DELETE FROM public.schema_migrations WHERE filename='0095_engine_metrics_stopped_before_exit.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:94]
	}
	if count < 94 {
		// Reverse 0094: the engine self-report record (created empty) and its
		// policies.
		if _, err = db.Pool.ExecContext(ctx, `DROP TABLE public.execution_engine_metrics;
DELETE FROM public.schema_migrations WHERE filename='0094_execution_engine_metrics.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:93]
	}
	if count < 93 {
		// Reverse 0093: the review model stop reasons and the review-stopped
		// stop feedback.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.review_runs DROP CONSTRAINT review_runs_reason_check;
ALTER TABLE public.review_runs ADD CONSTRAINT review_runs_reason_check CHECK(reason IN ('','expired','revoked','uncertain','rejected','request-changes','review-budget-exhausted','criterion-conflict'));
ALTER TABLE public.stop_feedback DROP CONSTRAINT stop_feedback_stop_check;
ALTER TABLE public.stop_feedback ADD CONSTRAINT stop_feedback_stop_check CHECK (stop IN ('generation-no-change', 'repair-no-change', 'generation-stopped', 'verification-refused', 'verification-stopped', 'criterion-conflict', 'already-satisfied-unconfirmed', 'already-satisfied-unconfirmed-modified', 'module-mismatch', 'review-changes-requested'));
ALTER TABLE public.stop_feedback DROP CONSTRAINT stop_feedback_review_stop_check;
ALTER TABLE public.stop_feedback ADD CONSTRAINT stop_feedback_review_stop_check CHECK ((stage = 'review') = (stop IN ('criterion-conflict', 'review-changes-requested')));
DELETE FROM public.schema_migrations WHERE filename='0093_review_model_stop.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:92]
	}
	if count < 92 {
		// Reverse 0092: the repository connection record (created empty),
		// its immutability trigger and the stop reason check as 0059 left it.
		if _, err = db.Pool.ExecContext(ctx, `DROP TABLE public.repository_connections;
DROP FUNCTION public.repository_connection_immutable();
ALTER TABLE public.execution_requests DROP CONSTRAINT execution_requests_stop_reason_check;
ALTER TABLE public.execution_requests ADD CONSTRAINT execution_requests_stop_reason_check
    CHECK (stop_reason IN ('', 'aborted', 'expired', 'authority-revoked', 'uncertain', 'candidate-captured',
        'capture-lifecycle', 'capture-export-size', 'capture-bundle', 'capture-prepared-input', 'capture-claim-lapsed',
        'capture-timeout', 'capture-canceled', 'capture-proof-phase', 'capture-no-change', 'capture-repair-unchanged-tree',
        'capture-external-review-declaration', 'capture-external-review-scope', 'capture-delta-build', 'capture-store',
        'capture-internal'));
DELETE FROM public.schema_migrations WHERE filename='0092_repository_connections.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:91]
	}
	if count < 91 {
		// Reverse 0091: the model call stop column of execution_failures.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.execution_failures DROP CONSTRAINT execution_failures_model_stop_exit_check, DROP COLUMN model_stop;
DELETE FROM public.schema_migrations WHERE filename='0091_model_stop_diagnostic.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:90]
	}
	if count < 90 {
		// Reverse 0090: the non-required-check merge stop reasons.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.merge_requests DROP CONSTRAINT merge_requests_reason_check;
ALTER TABLE public.merge_requests ADD CONSTRAINT merge_requests_reason_check CHECK(reason IN ('','expired','revoked','uncertain','rejected','not-sent','required-check-failed','required-check-infra-retry'));
DELETE FROM public.schema_migrations WHERE filename='0090_merge_non_required_check_stop.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:89]
	}
	if count < 89 {
		// Reverse 0089: the branch deletion columns, and the stranding
		// journal's reason checks as 0084 created them (without retried).
		if _, err = db.Pool.ExecContext(ctx, `DROP INDEX public.merge_strandings_branch_pending;
ALTER TABLE public.merge_strandings DROP COLUMN branch_retry_at, DROP COLUMN branch_state;
ALTER TABLE public.merge_strandings DROP CONSTRAINT merge_strandings_reason_check;
ALTER TABLE public.merge_strandings ADD CONSTRAINT merge_strandings_reason_check
    CHECK (reason IN ('authority', 'intake', 'execution-profile', 'review-profile', 'review-configuration', 'recipe'));
ALTER TABLE public.merge_strandings DROP CONSTRAINT merge_strandings_reported_reason_check;
ALTER TABLE public.merge_strandings ADD CONSTRAINT merge_strandings_reported_reason_check
    CHECK (reported_reason IN ('authority', 'intake', 'execution-profile', 'review-profile', 'review-configuration', 'recipe'));
DELETE FROM public.schema_migrations WHERE filename='0089_merge_stranding_retried.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:88]
	}
	if count < 88 {
		// Reverse 0088: the release manager's stop feedback policy on the
		// verification repair hand-offs.
		if _, err = db.Pool.ExecContext(ctx, `DROP POLICY stop_feedback_reader ON public.verification_repair_handoffs;
DELETE FROM public.schema_migrations WHERE filename='0088_stop_feedback_terminal_verification.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:87]
	}
	if count < 87 {
		// Reverse 0087: the CI-failure check item IDs in the candidate's
		// external review declaration check (back to 0046's PRRT_ only).
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.execution_candidates DROP CONSTRAINT execution_candidates_external_review_addressed_check;
ALTER TABLE public.execution_candidates ADD CONSTRAINT execution_candidates_external_review_addressed_check
    CHECK (external_review_addressed ~ '^\[("PRRT_[A-Za-z0-9_-]{1,96}"(,"PRRT_[A-Za-z0-9_-]{1,96}"){0,9})?\]$');
DELETE FROM public.schema_migrations WHERE filename='0087_ci_failure_check_items.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:86]
	}
	if count < 86 {
		// Reverse 0086: the review findings record (created empty) and the
		// stop feedback checks as they were after 0083.
		if _, err = db.Pool.ExecContext(ctx, `DROP TABLE public.review_findings;
ALTER TABLE stop_feedback DROP CONSTRAINT stop_feedback_stop_check;
ALTER TABLE stop_feedback ADD CONSTRAINT stop_feedback_stop_check
    CHECK (stop IN ('generation-no-change', 'repair-no-change', 'generation-stopped', 'verification-refused', 'verification-stopped', 'criterion-conflict',
        'already-satisfied-unconfirmed', 'already-satisfied-unconfirmed-modified', 'module-mismatch'));
ALTER TABLE stop_feedback DROP CONSTRAINT stop_feedback_review_stop_check;
ALTER TABLE stop_feedback ADD CONSTRAINT stop_feedback_review_stop_check
    CHECK ((stage = 'review') = (stop = 'criterion-conflict'));
DELETE FROM public.schema_migrations WHERE filename='0086_review_findings.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:85]
	}
	if count < 85 {
		// Reverse 0085: the flow console's held-decision helper.
		if _, err = db.Pool.ExecContext(ctx, `DROP FUNCTION public.flow_console_held_decision(text, integer);
DELETE FROM public.schema_migrations WHERE filename='0085_flow_console_held_decision.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:84]
	}
	if count < 84 {
		// Reverse 0084: the stranded publication journal (created empty).
		if _, err = db.Pool.ExecContext(ctx, `DROP TABLE public.merge_strandings;
DELETE FROM public.schema_migrations WHERE filename='0084_merge_strandings.sql';`); err != nil {
			t.Fatal(err)
		}
		source = source[:83]
	}
	if count < 83 {
		if count == 82 {
			// Restore both enforced but unvalidated checks as they were after 0082.
			if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE verification_stops DROP CONSTRAINT verification_stops_review_decision_check;
ALTER TABLE verification_stops ADD CONSTRAINT verification_stops_review_decision_check
    CHECK ((review = '' OR decision = 'already-satisfied' OR (decision = 'no-failing-test' AND review <> 'confirmed'))
        AND (evidence = '' OR review <> '')) NOT VALID;

ALTER TABLE stop_feedback DROP CONSTRAINT stop_feedback_stop_check;
ALTER TABLE stop_feedback ADD CONSTRAINT stop_feedback_stop_check
    CHECK (stop IN ('generation-no-change', 'repair-no-change', 'generation-stopped', 'verification-refused', 'verification-stopped', 'criterion-conflict',
        'already-satisfied-unconfirmed', 'already-satisfied-unconfirmed-modified', 'module-mismatch')) NOT VALID;
`); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = db.Pool.ExecContext(ctx, `DELETE FROM public.schema_migrations WHERE filename='0083_validate_stop_feedback_detail.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:82]
	}
	if count < 82 {
		// Reverse 0082: the tightened confirmed-review pairing and the
		// already-satisfied-unconfirmed-modified stop.
		if _, err = db.Pool.ExecContext(ctx, `DELETE FROM public.stop_feedback WHERE stop='already-satisfied-unconfirmed-modified';
ALTER TABLE public.verification_stops DROP CONSTRAINT verification_stops_review_decision_check;
ALTER TABLE public.verification_stops ADD CONSTRAINT verification_stops_review_decision_check CHECK ((review = '' OR decision IN ('no-failing-test', 'already-satisfied')) AND (evidence = '' OR review <> ''));
ALTER TABLE public.stop_feedback DROP CONSTRAINT stop_feedback_stop_check;
ALTER TABLE public.stop_feedback ADD CONSTRAINT stop_feedback_stop_check CHECK (stop IN ('generation-no-change', 'repair-no-change', 'generation-stopped', 'verification-refused', 'verification-stopped', 'criterion-conflict', 'already-satisfied-unconfirmed', 'module-mismatch'));
DELETE FROM public.schema_migrations WHERE filename='0082_stop_feedback_detail_followups.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:81]
	}
	if count < 81 {
		// Reverse 0081: the module-mismatch decision, failure and repair
		// feedback reasons and stop feedback stop.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.verification_stops DROP CONSTRAINT verification_stops_decision_check;
 ALTER TABLE public.verification_stops ADD CONSTRAINT verification_stops_decision_check CHECK (decision IN ('', 'incomplete-evidence', 'invalid-delta', 'harness-changed', 'test-deleted', 'no-test-change', 'uncertain', 'candidate-failed', 'no-cross-report', 'regression', 'no-failing-test', 'baseline-failing', 'candidate-secret', 'candidate-analysis', 'out-of-publication-scope', 'delta-too-large', 'already-satisfied', 'candidate-dependencies-unavailable', 'verification-timeout', 'verification-out-of-memory'));
 ALTER TABLE public.verification_failures DROP CONSTRAINT verification_failures_reason_check;
 ALTER TABLE public.verification_failures ADD CONSTRAINT verification_failures_reason_check CHECK (reason IN ('candidate-failed', 'no-test-change', 'no-failing-test', 'out-of-publication-scope', 'delta-too-large'));
 ALTER TABLE public.verification_repair_feedback DROP CONSTRAINT verification_repair_feedback_reason_check;
 ALTER TABLE public.verification_repair_feedback ADD CONSTRAINT verification_repair_feedback_reason_check CHECK (reason IN ('candidate-failed', 'no-test-change', 'no-failing-test', 'out-of-publication-scope', 'delta-too-large'));
 ALTER TABLE public.stop_feedback DROP CONSTRAINT stop_feedback_stop_check;
 ALTER TABLE public.stop_feedback ADD CONSTRAINT stop_feedback_stop_check CHECK (stop IN ('generation-no-change', 'repair-no-change', 'generation-stopped', 'verification-refused', 'verification-stopped', 'criterion-conflict', 'already-satisfied-unconfirmed'));
 DELETE FROM public.schema_migrations WHERE filename='0081_module_mismatch_decision.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:80]
	}
	if count < 80 {
		// Reverse 0080: the required-check-infra-retry merge reason
		// and the narrowed merge request
		// uniqueness index.
		if _, err = db.Pool.ExecContext(ctx, `DROP INDEX public.merge_requests_publication_attempt;
 CREATE UNIQUE INDEX merge_requests_publication_attempt ON public.merge_requests(publication_id) WHERE reason<>'not-sent';
 ALTER TABLE public.merge_requests DROP CONSTRAINT merge_requests_reason_check;
 ALTER TABLE public.merge_requests ADD CONSTRAINT merge_requests_reason_check CHECK(reason IN ('','expired','revoked','uncertain','rejected','not-sent','required-check-failed'));
 DELETE FROM public.schema_migrations WHERE filename='0080_required_check_infra_retry.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:79]
	}
	if count < 79 {
		// Reverse 0079: the verification stop record's already-satisfied
		// detail, its release manager read policy and the
		// already-satisfied-unconfirmed stop.
		if _, err = db.Pool.ExecContext(ctx, `DELETE FROM public.stop_feedback WHERE stop='already-satisfied-unconfirmed';
 ALTER TABLE public.stop_feedback DROP CONSTRAINT stop_feedback_stop_check;
 ALTER TABLE public.stop_feedback ADD CONSTRAINT stop_feedback_stop_check CHECK (stop IN ('generation-no-change', 'repair-no-change', 'generation-stopped', 'verification-refused', 'verification-stopped', 'criterion-conflict'));
 DROP POLICY stop_feedback_reader ON public.verification_stops;
 ALTER TABLE public.verification_stops DROP CONSTRAINT verification_stops_review_decision_check, DROP COLUMN review, DROP COLUMN evidence;
 DELETE FROM public.schema_migrations WHERE filename='0079_verification_stop_review.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:78]
	}
	if count < 78 {
		// Reverse 0078: the repository readiness record, its feedback
		// journal and the readiness lane hold columns.
		if _, err = db.Pool.ExecContext(ctx, `DROP TABLE public.readiness_feedback;
 DROP TABLE public.repository_readiness;
 DROP POLICY readiness_feedback_reader ON public.intake_lane_holds;
 DELETE FROM public.intake_lane_holds WHERE reason<>'repository-busy';
 ALTER TABLE public.intake_lane_holds DROP CONSTRAINT intake_lane_holds_reason_shape, DROP CONSTRAINT intake_lane_holds_checking_since, DROP CONSTRAINT intake_lane_holds_cause_since, DROP COLUMN checking_since, DROP COLUMN cause_since, DROP COLUMN cause, DROP COLUMN base_revision;
 ALTER TABLE public.intake_lane_holds DROP CONSTRAINT intake_lane_holds_reason_check;
 ALTER TABLE public.intake_lane_holds ADD CONSTRAINT intake_lane_holds_reason_check CHECK (reason IN ('repository-busy'));
 ALTER TABLE public.intake_lane_holds ALTER COLUMN blocking_issue SET NOT NULL;
 DELETE FROM public.schema_migrations WHERE filename='0078_repository_readiness.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:77]
	}
	if count < 77 {
		// Reverse 0077: the criterion-conflict review reason and stop
		// feedback stop.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.review_runs DROP CONSTRAINT review_runs_reason_check;
 ALTER TABLE public.review_runs ADD CONSTRAINT review_runs_reason_check CHECK(reason IN ('','expired','revoked','uncertain','rejected','request-changes','review-budget-exhausted'));
 ALTER TABLE public.stop_feedback DROP CONSTRAINT stop_feedback_review_stop_check;
 ALTER TABLE public.stop_feedback DROP CONSTRAINT stop_feedback_stage_check;
 ALTER TABLE public.stop_feedback ADD CONSTRAINT stop_feedback_stage_check CHECK (stage IN ('generation', 'verification'));
 ALTER TABLE public.stop_feedback DROP CONSTRAINT stop_feedback_stop_check;
 ALTER TABLE public.stop_feedback ADD CONSTRAINT stop_feedback_stop_check CHECK (stop IN ('generation-no-change', 'repair-no-change', 'generation-stopped', 'verification-refused', 'verification-stopped'));
 DELETE FROM public.schema_migrations WHERE filename='0077_review_criterion_conflict.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:76]
	}
	if count < 76 {
		// Reverse 0076: the no-change diagnostic columns of
		// execution_failures and the tool call pipeline column.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.execution_failures DROP CONSTRAINT execution_failures_no_change_check,
 DROP COLUMN no_change_cause, DROP COLUMN no_change_counts;
 ALTER TABLE public.tool_calls DROP COLUMN pipeline;
 DELETE FROM public.schema_migrations WHERE filename='0076_no_change_diagnostic.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:75]
	}
	if count < 75 {
		// Reverse 0075: the stop feedback journal and its execution_failures
		// read policy.
		if _, err = db.Pool.ExecContext(ctx, `DROP TABLE public.stop_feedback;
 DROP POLICY stop_feedback_reader ON public.execution_failures;
 DELETE FROM public.schema_migrations WHERE filename='0075_stop_feedback.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:74]
	}
	if count < 74 {
		// Reverse 0074: the decision check and writer policy of 0069,
		// without the infrastructure kill decisions.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.verification_stops DROP CONSTRAINT verification_stops_decision_check;
 ALTER TABLE public.verification_stops ADD CONSTRAINT verification_stops_decision_check CHECK (decision IN ('', 'incomplete-evidence', 'invalid-delta', 'harness-changed', 'test-deleted', 'no-test-change', 'uncertain', 'candidate-failed', 'no-cross-report', 'regression', 'no-failing-test', 'baseline-failing', 'candidate-secret', 'candidate-analysis', 'out-of-publication-scope', 'delta-too-large', 'already-satisfied', 'candidate-dependencies-unavailable'));
 ALTER POLICY verification_stop_writer ON public.verification_stops WITH CHECK (current_user = 'aisdlc_verifier' AND EXISTS (SELECT 1 FROM public.verification_requests r WHERE r.id = verification_id AND r.state = 'failed' AND r.reason IN ('comparison-failed', 'uncertain', 'revoked') AND r.claim_token IS NOT NULL AND r.xmin = pg_current_xact_id()::xid AND (verification_stops.decision = '' OR (r.reason = 'comparison-failed' AND verification_stops.decision <> 'candidate-dependencies-unavailable') OR (r.reason = 'uncertain' AND verification_stops.decision = 'candidate-dependencies-unavailable'))));
 DELETE FROM public.schema_migrations WHERE filename='0074_verification_kill_stop_decisions.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:73]
	}
	if count < 73 {
		// Reverse 0073: the delivery run reason check without policy-frozen.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.delivery_runs DROP CONSTRAINT delivery_runs_reason_check;
ALTER TABLE public.delivery_runs ADD CONSTRAINT delivery_runs_reason_check CHECK (reason IN ('', 'superseded', 'environment-mismatch', 'registry-mismatch', 'no-changed-paths',
 'module-plan-too-long', 'module-unknown', 'module-unselected', 'source-unverified', 'deployment-unavailable', 'expired',
 'uncertain', 'build-failed', 'build-timeout', 'image-push-failed', 'registry-unavailable', 'digest-mismatch', 'revision-mismatch',
 'patch-precondition', 'patch-failed', 'rolled-back', 'rollback-uncertain', 'recovery-failed', 'dependency-refresh-failed',
 'dependency-refresh-timeout', 'approval-expired'));
DELETE FROM public.schema_migrations WHERE filename='0073_delivery_policy_frozen.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:72]
	}
	if count < 72 {
		// Reverse 0072: the intake lane holds and the intake's stage read
		// policies.
		if _, err = db.Pool.ExecContext(ctx, `DROP TABLE public.intake_lane_holds;
 DROP POLICY intake_lane_reader ON public.execution_requests;
 DROP POLICY intake_lane_reader ON public.execution_candidates;
 DROP POLICY intake_lane_reader ON public.verification_requests;
 DROP POLICY intake_lane_reader ON public.review_runs;
 DROP POLICY intake_lane_reader ON public.publication_requests;
 DROP POLICY intake_lane_reader ON public.publication_effects;
 DROP POLICY intake_lane_reader ON public.published_records;
 DROP POLICY intake_lane_reader ON public.merge_requests;
 DROP POLICY intake_lane_reader ON public.merge_effects;
 DROP POLICY intake_lane_reader ON public.delivery_runs;
 DROP POLICY intake_lane_reader ON public.external_review_rounds;
 DROP POLICY intake_lane_reader ON public.review_repair_handoffs;
 DROP POLICY intake_lane_reader ON public.verification_repair_handoffs;
 DROP POLICY intake_lane_reader ON public.execution_repairs;
 DROP FUNCTION public.intake_plan_admission_exhausted(text);
 DELETE FROM public.schema_migrations WHERE filename='0072_intake_repository_lanes.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:71]
	}
	if count < 71 {
		// Reverse 0071: the publication reason check without base-moved.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.publication_requests DROP CONSTRAINT publication_requests_reason_check;
 ALTER TABLE public.publication_requests ADD CONSTRAINT publication_requests_reason_check CHECK (reason IN ('', 'expired', 'revoked', 'uncertain', 'rejected', 'out-of-publication-scope', 'delta-too-large', 'tree-plan-refused', 'source-unavailable'));
 DELETE FROM public.schema_migrations WHERE filename='0071_publication_base_moved.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:70]
	}
	if count < 70 {
		// Reverse 0070: the tool call state check without timeout.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.tool_calls DROP CONSTRAINT tool_calls_state_check;
 ALTER TABLE public.tool_calls ADD CONSTRAINT tool_calls_state_check CHECK (state IN ('started','passed','failed','error','abandoned'));
 DELETE FROM public.schema_migrations WHERE filename='0070_tool_call_timeout.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:69]
	}
	if count < 69 {
		// Reverse 0069: the decision check without the infrastructure
		// decision and the 0051 writer policy.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.verification_stops DROP CONSTRAINT verification_stops_decision_check;
 ALTER TABLE public.verification_stops ADD CONSTRAINT verification_stops_decision_check CHECK (decision IN ('', 'incomplete-evidence', 'invalid-delta', 'harness-changed', 'test-deleted', 'no-test-change', 'uncertain', 'candidate-failed', 'no-cross-report', 'regression', 'no-failing-test', 'baseline-failing', 'candidate-secret', 'candidate-analysis', 'out-of-publication-scope', 'delta-too-large', 'already-satisfied'));
 ALTER POLICY verification_stop_writer ON public.verification_stops WITH CHECK (current_user = 'aisdlc_verifier' AND EXISTS (SELECT 1 FROM public.verification_requests r WHERE r.id = verification_id AND r.state = 'failed' AND r.reason IN ('comparison-failed', 'uncertain', 'revoked') AND r.claim_token IS NOT NULL AND r.xmin = pg_current_xact_id()::xid AND (verification_stops.decision = '' OR r.reason = 'comparison-failed')));
 DELETE FROM public.schema_migrations WHERE filename='0069_infrastructure_stop_decision.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:68]
	}
	if count < 68 {
		// Reverse 0068: the intake backoff reset record.
		if _, err = db.Pool.ExecContext(ctx, `DROP TABLE public.intake_backoff_resets;
 DELETE FROM public.schema_migrations WHERE filename='0068_intake_backoff_resets.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:67]
	}
	if count < 67 {
		// Reverse 0067: the decision check without already-satisfied.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.verification_stops DROP CONSTRAINT verification_stops_decision_check;
 ALTER TABLE public.verification_stops ADD CONSTRAINT verification_stops_decision_check CHECK (decision IN ('', 'incomplete-evidence', 'invalid-delta', 'harness-changed', 'test-deleted', 'no-test-change', 'uncertain', 'candidate-failed', 'no-cross-report', 'regression', 'no-failing-test', 'baseline-failing', 'candidate-secret', 'candidate-analysis', 'out-of-publication-scope', 'delta-too-large'));
 DELETE FROM public.schema_migrations WHERE filename='0067_already_satisfied_decision.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:66]
	}
	if count < 66 {
		// Reverse 0066: the failure drill tables, triggers and drill check,
		// and the 0065 kind, diagnostic and cause checks.
		if _, err = db.Pool.ExecContext(ctx, `DROP TRIGGER delivery_run_drill ON public.delivery_runs;
 DROP FUNCTION public.delivery_run_drill();
 DROP TRIGGER delivery_effect_drill ON public.delivery_effects;
 DROP FUNCTION public.delivery_effect_drill();
 DROP POLICY delivery_drill_writer ON public.delivery_drills;
 DROP TRIGGER delivery_drill_one_armed ON public.delivery_drills;
 DROP FUNCTION public.delivery_drill_one_armed();
 DROP TABLE public.delivery_drill_uses;
 DROP TABLE public.delivery_drills;
 ALTER TABLE public.delivery_effects DROP CONSTRAINT delivery_effects_drill_check;
 ALTER TABLE public.delivery_effects DROP CONSTRAINT delivery_effects_kind_check;
 ALTER TABLE public.delivery_effects ADD CONSTRAINT delivery_effects_kind_check CHECK (kind IN ('pipeline-run', 'release', 'patch', 'rollout', 'smoke', 'rollback', 'recovery',
  'dependency-refresh', 'dependency-refresh-browser', 'soak', 'approval'));
 ALTER TABLE public.delivery_effects DROP CONSTRAINT delivery_effects_diagnostic_check;
 ALTER TABLE public.delivery_effects ADD CONSTRAINT delivery_effects_diagnostic_check CHECK (diagnostic IN ('', 'build-failed', 'build-timeout', 'image-push-failed', 'registry-unavailable', 'digest-mismatch',
  'revision-mismatch', 'patch-precondition', 'patch-failed', 'rollout-timeout', 'rollout-failed', 'smoke-failed', 'dependency-refresh-failed', 'dependency-refresh-timeout',
  'soak-smoke-failed', 'soak-restart', 'soak-unready', 'approval-expired'));
 ALTER TABLE public.delivery_runs DROP CONSTRAINT delivery_runs_cause_check;
 ALTER TABLE public.delivery_runs ADD CONSTRAINT delivery_runs_cause_check CHECK (cause IN ('', 'rollout-timeout', 'rollout-failed', 'smoke-failed', 'soak-smoke-failed', 'soak-restart', 'soak-unready'));
 DELETE FROM public.schema_migrations WHERE filename='0066_delivery_drills.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:65]
	}
	if count < 65 {
		// Reverse 0065: the 0052 run lifecycle, policies and open-run check,
		// and the 0064 kind, diagnostic and reason checks, without the
		// approval gate.
		if _, err = db.Pool.ExecContext(ctx, `DROP TRIGGER delivery_effect_image_immutable ON public.delivery_effects;
 DROP FUNCTION public.delivery_effect_image_immutable();
 DROP POLICY delivery_run_progress ON public.delivery_runs;
 DROP POLICY delivery_effect_intent ON public.delivery_effects;
 DROP POLICY delivery_effect_outcome ON public.delivery_effects;
 DROP TABLE public.delivery_approvals;
 CREATE POLICY delivery_run_progress ON delivery_runs FOR UPDATE
    USING (current_user = 'aisdlc_delivery_controller' AND state IN ('queued', 'claimed'))
    WITH CHECK (current_user = 'aisdlc_delivery_controller');
 CREATE POLICY delivery_effect_intent ON delivery_effects FOR INSERT
    WITH CHECK (current_user = 'aisdlc_delivery_controller' AND outcome = '' AND completed_at IS NULL
        AND EXISTS (SELECT 1 FROM delivery_runs r WHERE r.id = run_id AND r.state = 'claimed' AND r.claim_until > clock_timestamp()));
 CREATE POLICY delivery_effect_outcome ON delivery_effects FOR UPDATE
    USING (current_user = 'aisdlc_delivery_controller' AND completed_at IS NULL)
    WITH CHECK (current_user = 'aisdlc_delivery_controller'
        AND EXISTS (SELECT 1 FROM delivery_runs r WHERE r.id = run_id AND r.state = 'claimed' AND r.claim_until > clock_timestamp()));
 CREATE OR REPLACE FUNCTION public.delivery_run_transition() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    IF NEW.id <> OLD.id OR NEW.merge_id <> OLD.merge_id OR NEW.module <> OLD.module OR NEW.repository <> OLD.repository
        OR NEW.issue_number <> OLD.issue_number OR NEW.source_sha <> OLD.source_sha OR NEW.merge_record_sha256 <> OLD.merge_record_sha256
        OR NEW.merged_at <> OLD.merged_at OR NEW.created_at <> OLD.created_at THEN
        RAISE EXCEPTION 'delivery run identity is immutable';
    END IF;
    IF OLD.state NOT IN ('queued', 'claimed') THEN
        RAISE EXCEPTION 'a finished delivery run is immutable';
    END IF;
    IF OLD.state = 'queued' AND NEW.state NOT IN ('queued', 'claimed', 'stopped') THEN
        RAISE EXCEPTION 'a queued delivery run is claimed or stopped';
    END IF;
    IF OLD.state = 'claimed' THEN
        IF NEW.state = 'queued' THEN
            RAISE EXCEPTION 'a claimed delivery run never returns to the queue';
        END IF;
        IF NEW.claim_token IS DISTINCT FROM OLD.claim_token THEN
            RAISE EXCEPTION 'a delivery claim keeps its token';
        END IF;
        IF OLD.claim_until <= clock_timestamp() AND NEW.state NOT IN ('stopped', 'quarantined') THEN
            RAISE EXCEPTION 'a lapsed delivery claim only ends';
        END IF;
    END IF;
    IF NEW.state = 'succeeded' AND NOT EXISTS (SELECT 1 FROM public.delivery_effects e WHERE e.run_id = NEW.id AND e.kind = 'smoke' AND e.outcome = 'succeeded') THEN
        RAISE EXCEPTION 'a delivery run succeeds only after its smoke checks';
    END IF;
    RETURN NEW;
END $$;
 ALTER TABLE public.delivery_effects DROP CONSTRAINT delivery_effects_approval_check;
 ALTER TABLE public.delivery_runs DROP CONSTRAINT delivery_runs_hold_check;
 ALTER TABLE public.delivery_runs DROP CONSTRAINT delivery_runs_open_check;
 ALTER TABLE public.delivery_runs ADD CONSTRAINT delivery_runs_check3 CHECK ((state IN ('queued', 'claimed')) = (finished_at IS NULL));
 ALTER TABLE public.delivery_runs DROP CONSTRAINT delivery_runs_state_check;
 ALTER TABLE public.delivery_runs ADD CONSTRAINT delivery_runs_state_check CHECK (state IN ('queued', 'claimed', 'succeeded', 'failed', 'stopped', 'quarantined'));
 ALTER TABLE public.delivery_runs DROP CONSTRAINT delivery_runs_reason_check;
 ALTER TABLE public.delivery_runs ADD CONSTRAINT delivery_runs_reason_check CHECK (reason IN ('', 'superseded', 'environment-mismatch', 'registry-mismatch', 'no-changed-paths',
  'module-plan-too-long', 'module-unknown', 'module-unselected', 'source-unverified', 'deployment-unavailable', 'expired',
  'uncertain', 'build-failed', 'build-timeout', 'image-push-failed', 'registry-unavailable', 'digest-mismatch', 'revision-mismatch',
  'patch-precondition', 'patch-failed', 'rolled-back', 'rollback-uncertain', 'recovery-failed', 'dependency-refresh-failed', 'dependency-refresh-timeout'));
 ALTER TABLE public.delivery_effects DROP CONSTRAINT delivery_effects_kind_check;
 ALTER TABLE public.delivery_effects ADD CONSTRAINT delivery_effects_kind_check CHECK (kind IN ('pipeline-run', 'release', 'patch', 'rollout', 'smoke', 'rollback', 'recovery',
  'dependency-refresh', 'dependency-refresh-browser', 'soak'));
 ALTER TABLE public.delivery_effects DROP CONSTRAINT delivery_effects_diagnostic_check;
 ALTER TABLE public.delivery_effects ADD CONSTRAINT delivery_effects_diagnostic_check CHECK (diagnostic IN ('', 'build-failed', 'build-timeout', 'image-push-failed', 'registry-unavailable', 'digest-mismatch',
  'revision-mismatch', 'patch-precondition', 'patch-failed', 'rollout-timeout', 'rollout-failed', 'smoke-failed', 'dependency-refresh-failed', 'dependency-refresh-timeout',
  'soak-smoke-failed', 'soak-restart', 'soak-unready'));
 DELETE FROM public.schema_migrations WHERE filename='0065_delivery_approvals.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:64]
	}
	if count < 64 {
		if _, err = db.Pool.ExecContext(ctx, `DROP TABLE public.delivery_quarantine_clears; DELETE FROM public.schema_migrations WHERE filename='0064_delivery_quarantine_clears.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:63]
	}
	if count < 63 {
		// Reverse 0063: the delivery kind, diagnostic and cause checks
		// without the production soak.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.delivery_effects DROP CONSTRAINT delivery_effects_kind_check;
 ALTER TABLE public.delivery_effects ADD CONSTRAINT delivery_effects_kind_check CHECK (kind IN ('pipeline-run', 'release', 'patch', 'rollout', 'smoke', 'rollback', 'recovery',
  'dependency-refresh', 'dependency-refresh-browser'));
 ALTER TABLE public.delivery_effects DROP CONSTRAINT delivery_effects_diagnostic_check;
 ALTER TABLE public.delivery_effects ADD CONSTRAINT delivery_effects_diagnostic_check CHECK (diagnostic IN ('', 'build-failed', 'build-timeout', 'image-push-failed', 'registry-unavailable', 'digest-mismatch',
  'revision-mismatch', 'patch-precondition', 'patch-failed', 'rollout-timeout', 'rollout-failed', 'smoke-failed', 'dependency-refresh-failed', 'dependency-refresh-timeout'));
 ALTER TABLE public.delivery_runs DROP CONSTRAINT delivery_runs_cause_check;
 ALTER TABLE public.delivery_runs ADD CONSTRAINT delivery_runs_cause_check CHECK (cause IN ('', 'rollout-timeout', 'rollout-failed', 'smoke-failed'));
 DELETE FROM public.schema_migrations WHERE filename='0063_delivery_production_soak.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:62]
	}
	if count < 62 {
		// Reverse 0062: the delivery kind, diagnostic and reason checks
		// without the dependency refresh.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.delivery_effects DROP CONSTRAINT delivery_effects_kind_check;
 ALTER TABLE public.delivery_effects ADD CONSTRAINT delivery_effects_kind_check CHECK (kind IN ('pipeline-run', 'release', 'patch', 'rollout', 'smoke', 'rollback', 'recovery'));
 ALTER TABLE public.delivery_effects DROP CONSTRAINT delivery_effects_diagnostic_check;
 ALTER TABLE public.delivery_effects ADD CONSTRAINT delivery_effects_diagnostic_check CHECK (diagnostic IN ('', 'build-failed', 'build-timeout', 'image-push-failed', 'registry-unavailable', 'digest-mismatch',
  'revision-mismatch', 'patch-precondition', 'patch-failed', 'rollout-timeout', 'rollout-failed', 'smoke-failed'));
 ALTER TABLE public.delivery_runs DROP CONSTRAINT delivery_runs_reason_check;
 ALTER TABLE public.delivery_runs ADD CONSTRAINT delivery_runs_reason_check CHECK (reason IN ('', 'superseded', 'environment-mismatch', 'registry-mismatch', 'no-changed-paths',
  'module-plan-too-long', 'module-unknown', 'module-unselected', 'source-unverified', 'deployment-unavailable', 'expired', 'uncertain', 'build-failed', 'build-timeout', 'image-push-failed', 'registry-unavailable', 'digest-mismatch',
  'revision-mismatch', 'patch-precondition', 'patch-failed', 'rolled-back', 'rollback-uncertain', 'recovery-failed'));
 DELETE FROM public.schema_migrations WHERE filename='0062_delivery_dependency_refresh.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:61]
	}
	if count < 61 {
		// Reverse 0061: the publication effect primary key and the receipt
		// check it replaced.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.publication_effects DROP CONSTRAINT publication_effects_receipt_state;
 ALTER TABLE public.publication_effects ADD CONSTRAINT publication_effects_check1 CHECK((receipt IS NULL)=(completed_at IS NULL));
 DROP INDEX public.publication_effects_attempt;
 ALTER TABLE public.publication_effects ADD CONSTRAINT publication_effects_pkey PRIMARY KEY (request_id, kind);
 DELETE FROM public.schema_migrations WHERE filename='0061_publication_lookup_retry.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:60]
	}
	if count < 60 {
		// Reverse 0060: the 48-call model allocation, call and repair
		// allowance checks and the 48-step generation trace check.
		var reverse strings.Builder
		for _, table := range []string{"model_allocations", "repair_model_budgets", "external_repair_model_budgets"} {
			fmt.Fprintf(&reverse, `ALTER TABLE public.%[1]s DROP CONSTRAINT %[1]s_max_calls_check; ALTER TABLE public.%[1]s ADD CONSTRAINT %[1]s_max_calls_check CHECK (max_calls BETWEEN 1 AND 48);
 ALTER TABLE public.%[1]s DROP CONSTRAINT %[1]s_max_input_bytes_check; ALTER TABLE public.%[1]s ADD CONSTRAINT %[1]s_max_input_bytes_check CHECK (max_input_bytes BETWEEN 1 AND 6291456);
 ALTER TABLE public.%[1]s DROP CONSTRAINT %[1]s_max_output_bytes_check; ALTER TABLE public.%[1]s ADD CONSTRAINT %[1]s_max_output_bytes_check CHECK (max_output_bytes BETWEEN 1 AND 12582912);
`, table)
		}
		if _, err = db.Pool.ExecContext(ctx, reverse.String()+`ALTER TABLE public.model_calls DROP CONSTRAINT model_calls_sequence_check;
 ALTER TABLE public.model_calls ADD CONSTRAINT model_calls_sequence_check CHECK (sequence BETWEEN 1 AND 48);
 ALTER TABLE public.execution_candidates DROP CONSTRAINT execution_candidates_generation_trace_check;
 ALTER TABLE public.execution_candidates ADD CONSTRAINT execution_candidates_generation_trace_check CHECK (generation_trace ~ '^(0|[1-9][0-9]{0,3}):(-|0|[1-9][0-9]?):([rlsqebho][kf][0-4][0-4]){0,48}$');
 DELETE FROM public.schema_migrations WHERE filename='0060_model_call_cap_64.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:59]
	}
	if count < 59 {
		// Reverse 0059: the execution stop reason check without the named
		// capture refusals.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.execution_requests DROP CONSTRAINT execution_requests_stop_reason_check;
 ALTER TABLE public.execution_requests ADD CONSTRAINT execution_requests_stop_reason_check CHECK(stop_reason IN ('','aborted','expired','authority-revoked','uncertain','candidate-captured'));
 DELETE FROM public.schema_migrations WHERE filename='0059_capture_refusal_reasons.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:58]
	}
	if count < 58 {
		// Reverse 0058: the decision and reason checks without the
		// publication scope refusals.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.verification_stops DROP CONSTRAINT verification_stops_decision_check;
 ALTER TABLE public.verification_stops ADD CONSTRAINT verification_stops_decision_check CHECK (decision IN ('', 'incomplete-evidence', 'invalid-delta', 'harness-changed', 'test-deleted', 'no-test-change', 'uncertain', 'candidate-failed', 'no-cross-report', 'regression', 'no-failing-test', 'baseline-failing', 'candidate-secret', 'candidate-analysis'));
 ALTER TABLE public.verification_failures DROP CONSTRAINT verification_failures_reason_check;
 ALTER TABLE public.verification_failures ADD CONSTRAINT verification_failures_reason_check CHECK (reason IN ('candidate-failed', 'no-test-change', 'no-failing-test'));
 ALTER TABLE public.verification_repair_feedback DROP CONSTRAINT verification_repair_feedback_reason_check;
 ALTER TABLE public.verification_repair_feedback ADD CONSTRAINT verification_repair_feedback_reason_check CHECK (reason IN ('candidate-failed', 'no-test-change', 'no-failing-test'));
 ALTER TABLE public.publication_requests DROP CONSTRAINT publication_requests_reason_check;
 ALTER TABLE public.publication_requests ADD CONSTRAINT publication_requests_reason_check CHECK(reason IN ('','expired','revoked','uncertain','rejected'));
 DELETE FROM public.schema_migrations WHERE filename='0058_publication_scope_refusals.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:57]
	}
	if count < 57 {
		// Reverse 0057: the review reason check without review-budget-exhausted.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.review_runs DROP CONSTRAINT review_runs_reason_check;
 ALTER TABLE public.review_runs ADD CONSTRAINT review_runs_reason_check CHECK(reason IN ('','expired','revoked','uncertain','rejected','request-changes'));
 DELETE FROM public.schema_migrations WHERE filename='0057_review_budget_exhausted.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:56]
	}
	if count < 56 {
		// Reverse 0056: the generation trace column.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.execution_candidates DROP COLUMN generation_trace;
 DELETE FROM public.schema_migrations WHERE filename='0056_generation_trace.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:55]
	}
	if count < 55 {
		// Reverse 0055: the failure record admits only candidate-failed and
		// the repair feedback has no reason.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.verification_repair_feedback DROP COLUMN reason;
 ALTER TABLE public.verification_failures DROP CONSTRAINT verification_failures_reason_binding;
 ALTER TABLE public.verification_failures DROP CONSTRAINT verification_failures_reason_check;
 ALTER TABLE public.verification_failures ADD CONSTRAINT verification_failures_reason_check CHECK (reason IN ('candidate-failed'));
 DELETE FROM public.schema_migrations WHERE filename='0055_verification_repair_missing_tests.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:54]
	}
	if count < 54 {
		// Reverse 0054: the reason check without required-check-failed.
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.merge_requests DROP CONSTRAINT merge_requests_reason_check;
 ALTER TABLE public.merge_requests ADD CONSTRAINT merge_requests_reason_check CHECK(reason IN ('','expired','revoked','uncertain','rejected','not-sent'));
 DELETE FROM public.schema_migrations WHERE filename='0054_merge_required_check_failed.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:53]
	}
	if count < 53 {
		// Reverse 0053: the 32-call model allocation, call and repair
		// allowance checks.
		var reverse strings.Builder
		for _, table := range []string{"model_allocations", "repair_model_budgets", "external_repair_model_budgets"} {
			fmt.Fprintf(&reverse, `ALTER TABLE public.%[1]s DROP CONSTRAINT %[1]s_max_calls_check; ALTER TABLE public.%[1]s ADD CONSTRAINT %[1]s_max_calls_check CHECK (max_calls BETWEEN 1 AND 32);
 ALTER TABLE public.%[1]s DROP CONSTRAINT %[1]s_max_input_bytes_check; ALTER TABLE public.%[1]s ADD CONSTRAINT %[1]s_max_input_bytes_check CHECK (max_input_bytes BETWEEN 1 AND 4194304);
 ALTER TABLE public.%[1]s DROP CONSTRAINT %[1]s_max_output_bytes_check; ALTER TABLE public.%[1]s ADD CONSTRAINT %[1]s_max_output_bytes_check CHECK (max_output_bytes BETWEEN 1 AND 8388608);
`, table)
		}
		if _, err = db.Pool.ExecContext(ctx, reverse.String()+`ALTER TABLE public.model_calls DROP CONSTRAINT model_calls_sequence_check;
 ALTER TABLE public.model_calls ADD CONSTRAINT model_calls_sequence_check CHECK (sequence BETWEEN 1 AND 32);
 DELETE FROM public.schema_migrations WHERE filename='0053_model_call_cap_48.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:52]
	}
	if count < 52 {
		// Reverse 0052: the delivery journal and its read policies.
		if _, err = db.Pool.ExecContext(ctx, `DROP POLICY delivery_reader ON public.merged_records; DROP POLICY delivery_reader ON public.merge_requests;
 DROP POLICY delivery_reader ON public.publication_requests; DROP POLICY delivery_reader ON public.execution_candidates;
 DROP POLICY delivery_reader ON public.external_review_rounds; DROP TABLE public.delivery_effects; DROP TABLE public.delivery_runs;
 DELETE FROM public.schema_migrations WHERE filename='0052_delivery_journal.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:51]
	}
	if count < 51 {
		// Reverse 0051: the 0050 writer policy.
		if _, err = db.Pool.ExecContext(ctx, `ALTER POLICY verification_stop_writer ON public.verification_stops
 WITH CHECK (current_user = 'aisdlc_verifier' AND EXISTS (SELECT 1 FROM public.verification_requests r WHERE r.id = verification_id
 AND r.state = 'failed' AND r.reason IN ('comparison-failed', 'uncertain', 'revoked') AND (verification_stops.decision = '' OR r.reason = 'comparison-failed')));
 DELETE FROM public.schema_migrations WHERE filename='0051_verification_stop_writer.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:50]
	}
	if count < 50 {
		if _, err = db.Pool.ExecContext(ctx, `DROP TABLE public.verification_stops; DELETE FROM public.schema_migrations WHERE filename='0050_verification_stops.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:49]
	}
	if count < 49 {
		// Reverse 0049: no execution_repairs row names a verification in a
		// fixture, so the review parent can be required again.
		if _, err = db.Pool.ExecContext(ctx, `DROP POLICY flow_console_reader ON public.execution_repairs; DROP POLICY verification_failure_repair_reader ON public.verification_failures;
 DROP TABLE public.verification_repair_feedback; ALTER TABLE public.execution_repairs DROP CONSTRAINT execution_repairs_one_parent, DROP COLUMN parent_verification_id;
 ALTER TABLE public.execution_repairs ALTER COLUMN parent_review_id SET NOT NULL;
 DROP TABLE public.verification_repair_stops; DROP TABLE public.verification_repair_handoffs; DROP TABLE public.verification_refusals;
 ALTER TABLE public.verification_failures DROP CONSTRAINT verification_failures_binding;
 DELETE FROM public.schema_migrations WHERE filename='0049_verification_repair.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:48]
	}
	if count < 48 {
		if _, err = db.Pool.ExecContext(ctx, `DROP TABLE public.verification_failures; DELETE FROM public.schema_migrations WHERE filename='0048_verification_failure.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:47]
	}
	if count < 47 {
		if _, err = db.Pool.ExecContext(ctx, `DROP POLICY flow_console_reader ON public.tool_calls; DROP POLICY flow_console_reader ON public.external_review_rounds;
 DROP POLICY flow_console_reader ON public.external_review_replies; DROP POLICY flow_console_reader ON public.external_repair_executions;
 DELETE FROM public.schema_migrations WHERE filename='0047_flow_console_work_reader.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:46]
	}
	if count < 46 {
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.execution_candidates DROP CONSTRAINT execution_candidates_external_review_declaration, DROP COLUMN external_review_addressed, DROP COLUMN external_review_items;
 DELETE FROM public.schema_migrations WHERE filename='0046_external_review_declaration.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:45]
	}
	if count < 45 {
		if _, err = db.Pool.ExecContext(ctx, `DROP TABLE public.admission_feedback; DELETE FROM public.schema_migrations WHERE filename='0045_admission_feedback.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:44]
	}
	if count < 44 {
		if _, err = db.Pool.ExecContext(ctx, `DROP POLICY external_review_round_reader ON public.external_review_rounds;
 DROP TABLE public.external_repair_model_budgets; DROP TABLE public.external_repair_executions;
 ALTER TABLE public.external_review_replies DROP CONSTRAINT external_review_replies_comment_sent, DROP COLUMN comment_id;
 ALTER TABLE public.external_review_rounds DROP CONSTRAINT external_review_rounds_pushed_lineage, DROP CONSTRAINT external_review_rounds_pushed_result, DROP COLUMN result_tree, DROP COLUMN republication_id, DROP COLUMN handoff_id;
 ALTER TABLE public.publication_effects DROP CONSTRAINT publication_effects_kind_check;
 ALTER TABLE public.publication_effects ADD CONSTRAINT publication_effects_kind_check CHECK (kind IN ('tree','commit','branch','pull-request'));
 DELETE FROM public.schema_migrations WHERE filename='0044_external_review_repair.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:43]
	}
	if count < 43 {
		if _, err = db.Pool.ExecContext(ctx, `DROP TABLE public.external_review_replies; DROP TABLE public.external_review_rounds; DELETE FROM public.schema_migrations WHERE filename='0043_external_review.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:42]
	}
	if count < 42 {
		if _, err = db.Pool.ExecContext(ctx, `DROP TABLE public.tool_calls; DELETE FROM public.schema_migrations WHERE filename='0042_generator_tool_calls.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:41]
	}
	if count < 41 {
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.execution_lifecycles DROP CONSTRAINT execution_lifecycles_source_bytes_check;
 ALTER TABLE public.execution_lifecycles ADD CONSTRAINT execution_lifecycles_source_bytes_check CHECK(source_bytes BETWEEN 1 AND 33554432);
 ALTER TABLE public.execution_candidates DROP CONSTRAINT execution_candidates_export_bytes_check;
 ALTER TABLE public.execution_candidates ADD CONSTRAINT execution_candidates_export_bytes_check CHECK(export_bytes BETWEEN 1 AND 33554432);
 DELETE FROM public.schema_migrations WHERE filename='0041_large_workspace_bounds.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:40]
	}
	if count < 40 {
		if _, err = db.Pool.ExecContext(ctx, `DROP INDEX public.merge_requests_publication_attempt;
 ALTER TABLE public.merge_requests ADD CONSTRAINT merge_requests_publication_id_key UNIQUE(publication_id);
 ALTER TABLE public.merge_requests DROP CONSTRAINT merge_requests_reason_check;
 ALTER TABLE public.merge_requests ADD CONSTRAINT merge_requests_reason_check CHECK(reason IN ('','expired','revoked','uncertain','rejected'));
 DELETE FROM public.schema_migrations WHERE filename='0040_merge_retry_before_send.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:39]
	}
	if count < 39 {
		policies := ""
		for _, table := range []string{"intake_observations", "execution_requests", "execution_lifecycles", "execution_effects", "execution_failures", "execution_candidates", "execution_models", "verification_requests", "verification_effects", "review_runs", "review_effects", "review_model_calls", "publication_requests", "publication_effects", "published_records", "merge_requests", "merge_effects"} {
			policies += "DROP POLICY flow_console_reader ON public." + table + ";\n"
		}
		if _, err = db.Pool.ExecContext(ctx, policies+`DELETE FROM public.schema_migrations WHERE filename='0039_flow_console_reader.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:38]
	}
	if count < 38 {
		if _, err = db.Pool.ExecContext(ctx, `ALTER TABLE public.publication_requests DROP CONSTRAINT publication_requests_repository_check;
 ALTER TABLE public.publication_requests ADD CONSTRAINT publication_requests_repository_check CHECK(repository IN ('os-santiago/homedir', 'os-santiago/saferus'));
 DELETE FROM public.schema_migrations WHERE filename='0038_generic_publication_scope.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:37]
	}
	if count < 37 {
		if _, err = db.Pool.ExecContext(ctx, `DROP POLICY repair_worker_feedback_reader ON public.review_feedback;
 ALTER TABLE public.execution_requests DROP CONSTRAINT execution_requests_stop_reason_check;
 ALTER TABLE public.execution_requests ADD CONSTRAINT execution_requests_stop_reason_check CHECK(stop_reason IN ('','aborted','expired','authority-revoked','uncertain'));
 DROP TABLE public.review_repair_stops,public.repair_model_budgets,public.execution_repairs,public.review_repair_handoffs;
 DROP POLICY repair_capacity_reader ON public.model_calls;
 DROP FUNCTION public.lock_repair_parent_budget(uuid);
 DELETE FROM public.schema_migrations WHERE filename='0037_review_repair.sql'`); err != nil {
			t.Fatal(err)
		}
		for _, table := range []string{"execution_requests", "execution_lifecycles", "execution_models", "execution_candidates", "model_allocations", "model_budgets", "verification_requests", "review_runs", "review_effects", "review_model_calls", "review_feedback", "intake_heads", "intake_revisions", "intake_cursors", "intake_observations", "admission_heads", "admissions", "publication_handoffs"} {
			if _, err = db.Pool.ExecContext(ctx, "DROP POLICY repair_orchestrator_reader ON public."+table); err != nil {
				t.Fatal(err)
			}
		}
		source = source[:36]
	}
	if count < 36 {
		if _, err = db.Pool.ExecContext(ctx, `DROP TABLE public.review_feedback; DELETE FROM public.schema_migrations WHERE filename='0036_review_feedback.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:35]
	}
	if count == 34 {
		if _, err = db.Pool.ExecContext(ctx, `DROP TABLE public.deployment_browser_cleanups,public.deployment_browser_evidence,public.deployment_browser_pods,public.deployment_browser_sends,public.deployment_browser_intents;
 DELETE FROM public.schema_migrations WHERE filename='0035_deployment_browser.sql'`); err != nil {
			t.Fatal(err)
		}
		source = source[:34]
	}
	return db, name, u.String(), source
}

func TestUpgradeFenceProtocolChecksAndReleaseDoNotAdvanceWork(t *testing.T) {
	for _, scenario := range []string{"release", "wrong-nonce", "closed-input", "backend-loss"} {
		t.Run(scenario, func(t *testing.T) {
			db, name, connection, catalog := upgradeProtocolFixture(t)
			input, send := io.Pipe()
			receive, output := io.Pipe()
			defer send.Close()
			defer receive.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- holdUpgradeFenceContext(ctx, input, output) }()
			encoder := json.NewEncoder(send)
			decoder := json.NewDecoder(receive)
			if err := encoder.Encode(map[string]any{"databaseURL": connection, "database": name, "sourceCatalog": catalog}); err != nil {
				t.Fatal("initial frame failed")
			}
			var first map[string]any
			if err := decoder.Decode(&first); err != nil || first["state"] != "held" || first["workflowRowsWritten"] != false || first["upgradeAuthorized"] != false {
				t.Fatal("fence protocol did not acquire only exclusion", err)
			}
			nonce, ok := first["nonce"].(string)
			if !ok || len(nonce) != 36 {
				t.Fatal("original nonce unavailable")
			}
			if err := encoder.Encode(map[string]string{"operation": "check", "nonce": nonce}); err != nil {
				t.Fatal(err)
			}
			var checked map[string]any
			if err := decoder.Decode(&checked); err != nil || checked["expiresAt"] != first["expiresAt"] || checked["nonce"] != nonce || checked["state"] != "held" {
				t.Fatal("check changed original fence", err)
			}
			switch scenario {
			case "release":
				// Repeated protocol checks overlap the 250ms heartbeat while
				// retaining the same nonce and original deadline.
				for n := 0; n < 200; n++ {
					if err := encoder.Encode(map[string]string{"operation": "check", "nonce": nonce}); err != nil {
						t.Fatal("repeated check send failed", err)
					}
					var next map[string]any
					if err := decoder.Decode(&next); err != nil || next["state"] != "held" || next["expiresAt"] != first["expiresAt"] || next["nonce"] != nonce {
						t.Fatal("repeated check lost the original fence", err)
					}
					time.Sleep(3 * time.Millisecond)
				}
				if err := encoder.Encode(map[string]string{"operation": "release", "nonce": nonce}); err != nil {
					t.Fatal(err)
				}
				var released map[string]any
				if err := decoder.Decode(&released); err != nil || released["state"] != "released" || released["upgradeAuthorized"] != false {
					t.Fatal("release acknowledgement missing", err)
				}
			case "wrong-nonce":
				_ = encoder.Encode(map[string]string{"operation": "release", "nonce": store.NewID()})
			case "closed-input":
				_ = send.Close()
			case "backend-loss":
				var killed bool
				if err := db.Pool.QueryRowContext(ctx, `SELECT pg_terminate_backend(pid) FROM pg_locks WHERE locktype='advisory' AND database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND classid=0 AND objid=73421019 AND granted AND pid<>pg_backend_pid()`).Scan(&killed); err != nil || !killed {
					t.Fatal("original fixture backend was not terminated", err)
				}
			}
			select {
			case err := <-done:
				if (scenario == "release") != (err == nil) {
					t.Fatal("unexpected protocol completion", err)
				}
			case <-ctx.Done():
				t.Fatal("protocol did not finish")
			}
			// A normal writer becomes possible only after this original session ends.
			if _, err := db.Pool.ExecContext(ctx, `INSERT INTO public.outbox(id,aggregate_type,aggregate_id,event_type,payload,correlation_id) VALUES($1,'fixture','after','fixture','{}','fixture')`, store.NewID()); err != nil {
				t.Fatal("protocol leaked write exclusion", err)
			}
			var count int
			if err := db.Pool.QueryRowContext(ctx, `SELECT count(*) FROM public.work_items`).Scan(&count); err != nil || count != 0 {
				t.Fatal("administrative protocol advanced delivery", err)
			}
		})
	}
}

func TestUpgradeFenceProtocolHistoryRejectionIsNotTransportOrIdentityFailure(t *testing.T) {
	db, name, connection, catalog := upgradeProtocolFixture(t)
	if _, err := db.Pool.Exec(`INSERT INTO public.release_gates(repository,pull_request,state,correlation_id) VALUES('example/app',1,'blocked','fixture')`); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"history", "wrong-database", "cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			original := name
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if scenario == "wrong-database" {
				original += "_foreign"
			}
			if scenario == "cancelled" {
				cancel()
			}
			raw, _ := json.Marshal(map[string]any{"databaseURL": connection, "database": original, "sourceCatalog": catalog})
			output := &closedFenceBuffer{}
			err := holdUpgradeFenceContext(ctx, io.NopCloser(bytes.NewReader(append(raw, '\n'))), output)
			if err == nil {
				t.Fatal("negative fence returned success")
			}
			if scenario != "history" {
				if output.Len() != 0 {
					t.Fatal("non-history failure emitted history classification")
				}
				return
			}
			var response map[string]any
			if json.Unmarshal(output.Bytes(), &response) != nil || len(response) != 5 || response["version"] != "ai-sdlc.upgrade-fence/v1" || response["state"] != "rejected" || response["reason"] != "history" || response["upgradeAuthorized"] != false || response["workflowRowsWritten"] != false {
				t.Fatal("explicit compiled history rejection missing")
			}
		})
	}
}

func TestUpgradeFenceProtocolDeadlineClosesBlockedOutput(t *testing.T) {
	db, name, connection, catalog := upgradeProtocolFixture(t)
	input, send := io.Pipe()
	receive, output := io.Pipe()
	defer send.Close()
	defer receive.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- holdUpgradeFenceContext(ctx, input, output) }()
	if err := json.NewEncoder(send).Encode(map[string]any{"databaseURL": connection, "database": name, "sourceCatalog": catalog}); err != nil {
		t.Fatal("initial frame failed")
	}
	// Confirm the actual maintenance session acquired its lock before relying
	// on the timeout as a blocked-output test.
	observedDeadline := time.Now().Add(time.Second)
	for {
		var held bool
		if err := db.Pool.QueryRowContext(context.Background(), `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND classid=0 AND objid=73421019 AND granted)`).Scan(&held); err != nil {
			t.Fatal(err)
		}
		if held {
			break
		}
		if time.Now().After(observedDeadline) {
			t.Fatal("protocol never acquired original maintenance lock")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Do not consume held output. Deadline must close streams and release locks.
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("blocked stream was accepted")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked stream retained the maintenance session")
	}
	probe, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	if _, err := db.Pool.ExecContext(probe, `INSERT INTO public.outbox(id,aggregate_type,aggregate_id,event_type,payload,correlation_id) VALUES($1,'fixture','after','fixture','{}','fixture')`, store.NewID()); err != nil {
		t.Fatal("timed out protocol leaked locks", err)
	}
}

type closedFenceBuffer struct{ bytes.Buffer }

func (b *closedFenceBuffer) Close() error { return nil }

func TestUpgradeFenceProtocolRejectsPrivateMalformedFrames(t *testing.T) {
	catalog, err := store.MigrationCatalog()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"database": "ai_sdlc", "databaseURL": "postgres://private-sentinel:secret-sentinel@[invalid", "sourceCatalog": catalog})
	for _, frame := range []string{`{}`, `null`, string(raw), strings.Replace(string(raw), `"database":`, `"Database":`, 1), `{"unknown":"private-sentinel",` + string(raw)[1:], `{"database":"duplicate-private-sentinel",` + string(raw)[1:], strings.Repeat(" ", 131073)} {
		output := &closedFenceBuffer{}
		err := holdUpgradeFence(io.NopCloser(strings.NewReader(frame+"\n")), output)
		if err == nil || err.Error() != "runtime upgrade fence denied" || output.Len() != 0 {
			t.Fatal("malformed frame leaked credentials or emitted custody")
		}
	}
}

func TestUpgradeFenceBrowserProtocolDistinctAndTyped(t *testing.T) {
	for _, count := range []int{34, 35} {
		db, name, connection, catalog := upgradeProtocolFixture(t, count)
		seed, err := os.ReadFile("../../../internal/store/testdata/browser_upgrade_history.sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Pool.Exec(string(seed)); err != nil {
			t.Fatal(err)
		}
		for _, bad := range []bool{false, true, false} {
			if bad {
				if _, err = db.Pool.Exec(`INSERT INTO release_gates(repository,pull_request,state,correlation_id) VALUES('fixture/app',1,'blocked','fixture')`); err != nil {
					t.Fatal(err)
				}
			}
			input, send := io.Pipe()
			receive, output := io.Pipe()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			done := make(chan error, 1)
			go func() { done <- holdSelectedUpgradeFence(ctx, input, output, browserFence) }()
			encoder := json.NewEncoder(send)
			decoder := json.NewDecoder(receive)
			if err = encoder.Encode(map[string]any{"databaseURL": connection, "database": name, "sourceCatalog": catalog}); err != nil {
				t.Fatal(err)
			}
			var first map[string]any
			if err = decoder.Decode(&first); err != nil {
				t.Fatal(err)
			}
			if first["version"] != "ai-sdlc.browser-upgrade-fence/v1" || first["workflowRowsWritten"] != false || first["upgradeAuthorized"] != false {
				t.Fatal("protocol authority mismatch")
			}
			if bad {
				if first["state"] != "rejected" || first["reason"] != "history" || len(first) != 5 {
					t.Fatal("history rejection missing")
				}
				if err = <-done; err == nil {
					t.Fatal("denied history returned success")
				}
			} else {
				if first["state"] != "held" {
					t.Fatal("browser bridge not held")
				}
				for _, operation := range []string{"check", "release"} {
					if err = encoder.Encode(map[string]any{"operation": operation, "nonce": first["nonce"]}); err != nil {
						t.Fatal(err)
					}
					var next map[string]any
					if err = decoder.Decode(&next); err != nil {
						t.Fatal(err)
					}
					state := "held"
					if operation == "release" {
						state = "released"
					}
					if next["state"] != state || next["nonce"] != first["nonce"] || next["expiresAt"] != first["expiresAt"] {
						t.Fatal("original fence changed")
					}
				}
				if err = <-done; err != nil {
					t.Fatal(err)
				}
			}
			cancel()
			send.Close()
			receive.Close()
			if bad {
				if _, err = db.Pool.Exec(`DELETE FROM release_gates`); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

func TestUpgradeFenceFeedbackProtocolDistinctAndTyped(t *testing.T) {
	for _, count := range []int{35, 36} {
		db, name, connection, catalog := upgradeProtocolFixture(t, count)
		seed, err := os.ReadFile("../../../internal/store/testdata/browser_upgrade_history.sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Pool.Exec(string(seed)); err != nil {
			t.Fatal(err)
		}
		for _, bad := range []bool{false, true, false} {
			if bad {
				if _, err = db.Pool.Exec(`INSERT INTO release_gates(repository,pull_request,state,correlation_id) VALUES('fixture/app',1,'blocked','fixture')`); err != nil {
					t.Fatal(err)
				}
			}
			input, send := io.Pipe()
			receive, output := io.Pipe()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			done := make(chan error, 1)
			go func() { done <- holdSelectedUpgradeFence(ctx, input, output, feedbackFence) }()
			encoder := json.NewEncoder(send)
			decoder := json.NewDecoder(receive)
			if err = encoder.Encode(map[string]any{"databaseURL": connection, "database": name, "sourceCatalog": catalog}); err != nil {
				t.Fatal(err)
			}
			var first map[string]any
			if err = decoder.Decode(&first); err != nil {
				t.Fatal(err)
			}
			if first["version"] != "ai-sdlc.review-feedback-upgrade-fence/v1" || first["workflowRowsWritten"] != false || first["upgradeAuthorized"] != false {
				t.Fatal("protocol authority mismatch")
			}
			if bad {
				if first["state"] != "rejected" || first["reason"] != "history" || len(first) != 5 {
					t.Fatal("history rejection missing")
				}
				if err = <-done; err == nil {
					t.Fatal("denied history returned success")
				}
			} else {
				if first["state"] != "held" {
					t.Fatal("feedback bridge not held")
				}
				for _, operation := range []string{"check", "release"} {
					if err = encoder.Encode(map[string]any{"operation": operation, "nonce": first["nonce"]}); err != nil {
						t.Fatal(err)
					}
					var next map[string]any
					if err = decoder.Decode(&next); err != nil {
						t.Fatal(err)
					}
					state := "held"
					if operation == "release" {
						state = "released"
					}
					if next["state"] != state || next["nonce"] != first["nonce"] || next["expiresAt"] != first["expiresAt"] {
						t.Fatal("original fence changed")
					}
				}
				if err = <-done; err != nil {
					t.Fatal(err)
				}
			}
			cancel()
			send.Close()
			receive.Close()
			if bad {
				if _, err = db.Pool.Exec(`DELETE FROM release_gates`); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

func TestUpgradeFenceRepairProtocolDistinctAndTyped(t *testing.T) {
	for _, count := range []int{36, 37} {
		db, name, connection, catalog := upgradeProtocolFixture(t, count)
		seed, err := os.ReadFile("../../../internal/store/testdata/browser_upgrade_history.sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Pool.Exec(string(seed)); err != nil {
			t.Fatal(err)
		}
		for _, scenario := range []string{"held", "history", "feedback-protocol"} {
			if scenario == "history" {
				if _, err = db.Pool.Exec(`INSERT INTO release_gates(repository,pull_request,state,correlation_id) VALUES('fixture/app',1,'blocked','fixture')`); err != nil {
					t.Fatal(err)
				}
			}
			selection, version := repairFence, "ai-sdlc.review-repair-upgrade-fence/v1"
			if scenario == "feedback-protocol" {
				selection, version = feedbackFence, "ai-sdlc.review-feedback-upgrade-fence/v1"
			}
			input, send := io.Pipe()
			receive, output := io.Pipe()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			done := make(chan error, 1)
			go func() { done <- holdSelectedUpgradeFence(ctx, input, output, selection) }()
			encoder := json.NewEncoder(send)
			decoder := json.NewDecoder(receive)
			if err = encoder.Encode(map[string]any{"databaseURL": connection, "database": name, "sourceCatalog": catalog}); err != nil {
				t.Fatal(err)
			}
			var first map[string]any
			if scenario == "feedback-protocol" && count == 37 {
				// The earlier feedback bridge never admits the repair schema:
				// an unsupported catalog is refused before any held response.
				if err = decoder.Decode(&first); err == nil {
					t.Fatal("feedback protocol answered schema37", first)
				}
				if err = <-done; err == nil {
					t.Fatal("feedback protocol returned success on schema37")
				}
				cancel()
				send.Close()
				receive.Close()
				continue
			}
			if err = decoder.Decode(&first); err != nil {
				t.Fatal(scenario, count, err)
			}
			if first["version"] != version || first["workflowRowsWritten"] != false || first["upgradeAuthorized"] != false {
				t.Fatal("protocol authority mismatch", scenario)
			}
			switch {
			case scenario == "history":
				if first["state"] != "rejected" || first["reason"] != "history" || len(first) != 5 {
					t.Fatal("history rejection missing")
				}
				if err = <-done; err == nil {
					t.Fatal("denied history returned success")
				}
			default:
				if first["state"] != "held" {
					t.Fatal("bridge not held", scenario, count)
				}
				for _, operation := range []string{"check", "release"} {
					if err = encoder.Encode(map[string]any{"operation": operation, "nonce": first["nonce"]}); err != nil {
						t.Fatal(err)
					}
					var next map[string]any
					if err = decoder.Decode(&next); err != nil {
						t.Fatal(err)
					}
					state := "held"
					if operation == "release" {
						state = "released"
					}
					if next["state"] != state || next["nonce"] != first["nonce"] || next["expiresAt"] != first["expiresAt"] {
						t.Fatal("original fence changed")
					}
				}
				if err = <-done; err != nil {
					t.Fatal(err)
				}
			}
			cancel()
			send.Close()
			receive.Close()
			if scenario == "history" {
				if _, err = db.Pool.Exec(`DELETE FROM release_gates`); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

// The configuration protocol admits the current catalog (112), a source
// missing only the per-kind repair budget bridge (111), a source
// missing the candidate-analysis repair relaxation too (110), a source
// missing the engine budget syntax stop relaxation too (109), a source
// missing the review response-policy stop relaxation too (108), a source
// missing the verification-window decision relaxation too (107), a source
// missing the model stop answer-truncated relaxation too (106), a source
// missing the syntax gate too (105), a source missing the home chain too
// (104), a source missing the unauthorized
// release reason too (103), a source missing
// the dependency disposition guards too (102), a source missing
// the dependency dispositions too (101), a source missing the
// repository connect plans too (100), a source missing the
// append-only TRUNCATE guards too (99), a source missing the
// repository connection unbound relaxation too (98), a source
// missing the repository allowlist chain too (97), a source missing the
// stop feedback superseding note columns too (96), a source
// missing the model stop gateway relaxation too (95), a source missing the
// engine self-report stopped-before-exit relaxation too (94),
// a source missing the engine self-report record too (93), a source missing the
// review model stop relaxation too (92), a source missing the
// repository connection record too (91), a source missing the
// model stop diagnostic column too (90), a source missing the
// non-required-check stop relaxation too (89), a source
// missing the retried stranding journal extension too (88), a source missing the
// stop feedback terminal verification relaxation too (87), a
// source missing the CI-failure check item relaxation too (86), a source
// missing the review findings record too (85), a source missing the
// held-decision relaxation too (84), a source missing the
// stranded publication journal too (83), a source
// missing only the module-mismatch relaxation too (80), a source missing
// the required-check-infra-retry relaxation too (79), a source missing
// the verification stop record's already-satisfied detail too (78),
// a source missing the repository readiness tables too (77), a source missing the
// criterion-conflict relaxation too (76), a source missing the
// no-change diagnostic columns too (75), a source missing the
// stop feedback journal too (74), a source missing the
// verification kill stop decision relaxation too (73), a source
// missing the delivery policy-frozen relaxation too (72), a source missing
// the intake lane holds too (71), a source missing the
// publication base-moved relaxation too (70), a source missing
// the tool call timeout relaxation too (69), a source missing the
// infrastructure stop decision relaxation too (68), a source
// missing the intake backoff resets too (67), a source missing the
// already-satisfied decision relaxation too (66), a source
// missing the delivery drills too (65), a source missing the delivery
// approvals too (64), a source missing the delivery
// quarantine clears too (63), a source missing the
// delivery production soak relaxation too (62), a source
// missing the delivery dependency refresh relaxation too (61), a source
// missing the publication lookup retry relaxation too (60), a source
// missing only the 64-call cap relaxation (59), the catalog of the
// missing-tests repair extension (55), a source missing only that extension
// (54), a source missing only the 48-call cap relaxation (52), a source missing only the flow
// console's policy relaxation (46), and a source missing the additive tool
// journal (0042), and refuses a started tool call.
func TestConfigurationUpgradeFenceProtocolAdmitsToolJournalSource(t *testing.T) {
	for _, count := range []int{41, 42, 46, 47, 52, 53, 54, 55, 59, 60, 61, 62, 63, 64, 65, 66, 67, 68, 69, 70, 71, 72, 73, 74, 75, 76, 77, 78, 79, 80, 81, 82, 83, 84, 85, 86, 87, 88, 89, 90, 91, 92, 93, 94, 95, 96, 97, 98, 99, 100, 101, 102, 103, 104, 105, 106, 107, 108, 109, 110, 111, 112} {
		// One subtest per source, so each fixture database and its pools close
		// before the next opens: fifty open fixtures exhaust a default
		// max_connections of 100 and the fence is then denied.
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			db, name, connection, catalog := upgradeProtocolFixture(t, count)
			seed, err := os.ReadFile("../../../internal/store/testdata/browser_upgrade_history.sql")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = db.Pool.Exec(string(seed)); err != nil {
				t.Fatal(err)
			}
			scenarios := []string{"held"}
			if count == 42 {
				scenarios = append(scenarios, "started-tool-call")
			}
			for _, scenario := range scenarios {
				if scenario == "started-tool-call" {
					if _, err = db.Pool.Exec(`INSERT INTO tool_calls(allocation_id,sequence,request_sha256) SELECT id,1,repeat('a',64) FROM model_allocations LIMIT 1`); err != nil {
						t.Fatal(err)
					}
				}
				input, send := io.Pipe()
				receive, output := io.Pipe()
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				done := make(chan error, 1)
				go func() { done <- holdSelectedUpgradeFence(ctx, input, output, configurationFence) }()
				encoder := json.NewEncoder(send)
				decoder := json.NewDecoder(receive)
				if err = encoder.Encode(map[string]any{"databaseURL": connection, "database": name, "sourceCatalog": catalog}); err != nil {
					t.Fatal(err)
				}
				var first map[string]any
				if err = decoder.Decode(&first); err != nil {
					t.Fatal(scenario, count, err)
				}
				if first["version"] != "ai-sdlc.configuration-upgrade-fence/v1" || first["workflowRowsWritten"] != false || first["upgradeAuthorized"] != false {
					t.Fatal("protocol authority mismatch", scenario)
				}
				if scenario == "started-tool-call" {
					if first["state"] != "rejected" || first["reason"] != "history" {
						t.Fatal("started tool call admitted", first)
					}
					if err = <-done; err == nil {
						t.Fatal("in-flight tool call returned success")
					}
				} else {
					if first["state"] != "held" {
						t.Fatal("configuration fence not held", count, first)
					}
					if err = encoder.Encode(map[string]any{"operation": "release", "nonce": first["nonce"]}); err != nil {
						t.Fatal(err)
					}
					var next map[string]any
					if err = decoder.Decode(&next); err != nil || next["state"] != "released" {
						t.Fatal("configuration fence not released", next, err)
					}
					if err = <-done; err != nil {
						t.Fatal(err)
					}
				}
				cancel()
				send.Close()
				receive.Close()
			}
		})
	}
}
