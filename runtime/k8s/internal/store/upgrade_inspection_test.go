package store

import (
	"context"
	"errors"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func previousReleaseFixture(t *testing.T) (*DB, string, []MigrationIdentity) {
	t.Helper()
	catalog, err := MigrationCatalog()
	if err != nil {
		t.Fatal(err)
	}
	return upgradeFenceFixture(t, len(catalog)-1)
}

// Historical upgrades pin the number of installed migrations, independent of future additions.
func upgradeFenceFixture(t *testing.T, count int) (*DB, string, []MigrationIdentity) {
	t.Helper()
	base := testDB(t)
	ctx := context.Background()
	name := "upgrade_" + strings.ReplaceAll(NewID(), "-", "")
	if _, err := base.Pool.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = base.Pool.ExecContext(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)") })
	u, err := url.Parse(os.Getenv("AI_SDLC_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	q := u.Query()
	q.Del("dbname")
	q.Del("database")
	q.Del("search_path")
	u.RawQuery = q.Encode()
	db, err := Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var actual string
	if err = db.Pool.QueryRowContext(ctx, `SELECT current_database()`).Scan(&actual); err != nil || actual != name {
		t.Fatal("upgrade fixture did not select its isolated database")
	}
	catalog, err := MigrationCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if count < 0 || count > len(catalog) {
		t.Fatalf("invalid migration prefix %d for catalog of size %d", count, len(catalog))
	}
	source := slices.Clone(catalog[:count])
	if _, err = db.Pool.ExecContext(ctx, `CREATE TABLE public.schema_migrations(filename text PRIMARY KEY,applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		t.Fatal(err)
	}
	for _, item := range source {
		raw, err := migrationsFS.ReadFile("migrations/" + item.Filename)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := db.Pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.ExecContext(ctx, string(raw)); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO public.schema_migrations(filename) VALUES($1)`, item.Filename); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	plan := NewID()
	if _, err = db.Pool.ExecContext(ctx, `INSERT INTO public.plans(id,repository,correlation_id) VALUES($1,'example/app','upgrade-fixture')`, plan); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"ready", "completed"} {
		if _, err = db.Pool.ExecContext(ctx, `INSERT INTO public.work_items(plan_id,id,uuid,issue_numbers,acceptance_criteria,depends_on,status)
   VALUES($1,$2,$3,'[17]','["retain original work"]','[]',$2)`, plan, status, NewID()); err != nil {
			t.Fatal(err)
		}
		if _, err = db.Pool.ExecContext(ctx, `INSERT INTO public.outbox(id,aggregate_type,aggregate_id,event_type,payload,correlation_id,published_at)
   VALUES($1,'fixture',$2,'retained','{"nested":{"expected":"unchanged"}}','upgrade-fixture',CASE WHEN $2='completed' THEN now() ELSE NULL END)`, NewID(), status); err != nil {
			t.Fatal(err)
		}
	}
	return db, name, source
}

func upgradeHistory(t *testing.T, db *DB) string {
	t.Helper()
	var result string
	err := db.Pool.QueryRowContext(context.Background(), `SELECT jsonb_build_object(
  'plans',(SELECT jsonb_agg(to_jsonb(p) ORDER BY id) FROM public.plans p),
  'work',(SELECT jsonb_agg(to_jsonb(w) ORDER BY uuid) FROM public.work_items w),
  'outbox',(SELECT jsonb_agg(to_jsonb(o) ORDER BY id) FROM public.outbox o))::text`).Scan(&result)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func assertUpgradeReport(t *testing.T, r UpgradeMigrationObservation, state string) {
	t.Helper()
	if r.State != state || r.ObservedAt.IsZero() || r.HistoricalSQLHashesVerified || r.SchemaIntegrityVerified || r.ProducerExclusionVerified || r.UpgradeAuthorized || r.RollbackAuthorized || r.WorkflowEvidence {
		t.Fatalf("unexpected observation or authority: %+v", r)
	}
}

func TestUpgradeObservationPreservesPendingAndCompletedHistory(t *testing.T) {
	db, name, source := previousReleaseFixture(t)
	ctx := context.Background()
	before := upgradeHistory(t, db)
	report, err := db.InspectUpgradeMigrations(ctx, name, source)
	if err != nil {
		t.Fatal(err)
	}
	assertUpgradeReport(t, report, "source-recorded")
	if len(report.RemainingMigrations) != 1 || upgradeHistory(t, db) != before {
		t.Fatal("observation changed history or missed pending migration")
	}
	// Real N-1 -> N schema application in a disposable database, never the pilot.
	if err = db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	report, err = db.InspectUpgradeMigrations(ctx, name, source)
	if err != nil {
		t.Fatal(err)
	}
	assertUpgradeReport(t, report, "target-recorded")
	if len(report.RemainingMigrations) != 0 || upgradeHistory(t, db) != before {
		t.Fatal("schema upgrade changed durable work")
	}
	if err = db.Migrate(ctx); err != nil || upgradeHistory(t, db) != before {
		t.Fatal("idempotent migration changed history", err)
	}
}

func TestUpgradeObservationDetectsPartialMigrationWithoutClaimingRollback(t *testing.T) {
	db, name, source := upgradeFenceFixture(t, 110)
	ctx := context.Background()
	before := upgradeHistory(t, db)
	catalog, _ := MigrationCatalog()
	last := catalog[len(catalog)-1].Filename
	if last != "0112_per_kind_repair_budget.sql" {
		t.Fatal("Update the explicit final-file rollback assertions for the new migration")
	}
	// First pending file commits; fail recording the second file so its DDL and
	// tracker insert roll back together. The first file must remain recorded.
	statement := `CREATE FUNCTION public.reject_upgrade_record() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN
  IF NEW.filename='` + last + `' THEN RAISE EXCEPTION 'injected'; END IF; RETURN NEW; END$$;
  CREATE TRIGGER upgrade_failure BEFORE INSERT ON public.schema_migrations FOR EACH ROW EXECUTE FUNCTION public.reject_upgrade_record()`
	if _, err := db.Pool.ExecContext(ctx, statement); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx); err == nil {
		t.Fatal("injected migration failure not reached")
	}
	report, err := db.InspectUpgradeMigrations(ctx, name, source)
	if err != nil {
		t.Fatal(err)
	}
	assertUpgradeReport(t, report, "partial-migration-recorded")
	if len(report.RecordedMigrations) != len(source)+1 || len(report.RemainingMigrations) != 1 || report.RemainingMigrations[0].Filename != last || upgradeHistory(t, db) != before {
		t.Fatal("partial migration lost committed prefix or work")
	}
	var finalFileAbsent bool
	if err = db.Pool.QueryRowContext(ctx, `SELECT to_regclass('public.execution_failures') IS NOT NULL
 AND to_regclass('public.deployment_browser_intents') IS NOT NULL
 AND to_regclass('public.deployment_browser_sends') IS NOT NULL
 AND to_regclass('public.deployment_browser_pods') IS NOT NULL
 AND to_regclass('public.deployment_browser_evidence') IS NOT NULL
 AND to_regclass('public.deployment_browser_cleanups') IS NOT NULL
 AND to_regclass('public.review_feedback') IS NOT NULL
 AND to_regclass('public.review_repair_handoffs') IS NOT NULL
 AND to_regprocedure('public.lock_repair_parent_budget(uuid)') IS NOT NULL
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='publication_requests_repository_check') NOT LIKE '%os-santiago/homedir%'
 AND EXISTS(SELECT 1 FROM pg_policy WHERE polname='flow_console_reader')
 AND NOT EXISTS(SELECT 1 FROM pg_constraint WHERE conname='merge_requests_publication_id_key')
 AND to_regclass('public.merge_requests_publication_attempt') IS NOT NULL
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='merge_requests_reason_check') LIKE '%not-sent%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='execution_lifecycles_source_bytes_check') LIKE '%201326592%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='execution_candidates_export_bytes_check') LIKE '%201326592%'
 AND to_regclass('public.tool_calls') IS NOT NULL
 AND to_regclass('public.external_review_rounds') IS NOT NULL
 AND to_regclass('public.external_review_replies') IS NOT NULL
 AND to_regclass('public.external_repair_executions') IS NOT NULL
 AND to_regclass('public.external_repair_model_budgets') IS NOT NULL
 AND EXISTS(SELECT 1 FROM information_schema.columns WHERE table_name='external_review_rounds' AND column_name='result_tree')
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='publication_effects_kind_check') LIKE '%republish%'
 AND to_regclass('public.admission_feedback') IS NOT NULL
 AND EXISTS(SELECT 1 FROM information_schema.columns WHERE table_name='execution_candidates' AND column_name='external_review_addressed')
 AND EXISTS(SELECT 1 FROM pg_policy WHERE polname='flow_console_reader' AND polrelid='public.tool_calls'::regclass)
 AND to_regclass('public.verification_failures') IS NOT NULL
 AND to_regclass('public.verification_refusals') IS NOT NULL
 AND EXISTS(SELECT 1 FROM information_schema.columns WHERE table_name='execution_repairs' AND column_name='parent_review_id' AND is_nullable='YES')
 AND to_regclass('public.verification_stops') IS NOT NULL
 AND EXISTS(SELECT 1 FROM pg_policy WHERE polname='verification_stop_writer' AND pg_get_expr(polwithcheck, polrelid) LIKE '%pg_current_xact_id%')
 AND to_regclass('public.delivery_runs') IS NOT NULL
 AND to_regclass('public.delivery_effects') IS NOT NULL
 AND EXISTS(SELECT 1 FROM pg_policy WHERE polname='delivery_reader')
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='model_allocations_max_calls_check') LIKE '%<= 64)%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='model_calls_sequence_check') LIKE '%<= 64)%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='merge_requests_reason_check') LIKE '%required-check-failed%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='verification_failures_reason_check') LIKE '%no-test-change%'
 AND EXISTS(SELECT 1 FROM information_schema.columns WHERE table_name='verification_repair_feedback' AND column_name='reason')
 AND EXISTS(SELECT 1 FROM information_schema.columns WHERE table_name='execution_candidates' AND column_name='generation_trace')
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='review_runs_reason_check') LIKE '%review-budget-exhausted%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='publication_requests_reason_check') LIKE '%out-of-publication-scope%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='verification_stops_decision_check') LIKE '%delta-too-large%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='execution_requests_stop_reason_check') LIKE '%capture-repair-unchanged-tree%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='execution_candidates_generation_trace_check') LIKE '%{0,64}%'
 AND NOT EXISTS(SELECT 1 FROM pg_constraint WHERE conname='publication_effects_pkey')
 AND EXISTS(SELECT 1 FROM pg_constraint WHERE conname='publication_effects_receipt_state')
 AND to_regclass('public.publication_effects_attempt') IS NOT NULL
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='delivery_effects_kind_check') LIKE '%dependency-refresh%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='delivery_effects_diagnostic_check') LIKE '%dependency-refresh%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='delivery_runs_reason_check') LIKE '%dependency-refresh%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='delivery_effects_kind_check') LIKE '%soak%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='delivery_effects_diagnostic_check') LIKE '%soak%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='delivery_runs_cause_check') LIKE '%soak%'
 AND to_regclass('public.delivery_quarantine_clears') IS NOT NULL
 AND to_regclass('public.delivery_approvals') IS NOT NULL
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='delivery_runs_state_check') LIKE '%awaiting-approval%'
 AND to_regclass('public.delivery_drills') IS NOT NULL
 AND to_regclass('public.delivery_drill_uses') IS NOT NULL
 AND EXISTS(SELECT 1 FROM pg_constraint WHERE conname='delivery_effects_drill_check')
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='verification_stops_decision_check') LIKE '%already-satisfied%'
 AND to_regclass('public.intake_backoff_resets') IS NOT NULL
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='verification_stops_decision_check') LIKE '%candidate-dependencies-unavailable%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='tool_calls_state_check') LIKE '%timeout%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='publication_requests_reason_check') LIKE '%base-moved%'
 AND to_regclass('public.intake_lane_holds') IS NOT NULL
 AND EXISTS(SELECT 1 FROM pg_policy WHERE polname='intake_lane_hold_writer')
 AND to_regprocedure('public.intake_plan_admission_exhausted(text)') IS NOT NULL
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='delivery_runs_reason_check') LIKE '%policy-frozen%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='verification_stops_decision_check') LIKE '%verification-timeout%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='verification_stops_decision_check') LIKE '%verification-out-of-memory%'
 AND to_regclass('public.stop_feedback') IS NOT NULL
 AND EXISTS(SELECT 1 FROM pg_policy WHERE polname='stop_feedback_reader')
 AND EXISTS(SELECT 1 FROM pg_constraint WHERE conname='execution_failures_no_change_check')
 AND EXISTS(SELECT 1 FROM information_schema.columns WHERE table_name='tool_calls' AND column_name='pipeline')
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='review_runs_reason_check') LIKE '%criterion-conflict%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='stop_feedback_stop_check') LIKE '%criterion-conflict%'
 AND EXISTS(SELECT 1 FROM pg_constraint WHERE conname='stop_feedback_review_stop_check')
 AND to_regclass('public.repository_readiness') IS NOT NULL
 AND to_regclass('public.readiness_feedback') IS NOT NULL
 AND (SELECT count(*) FROM information_schema.columns WHERE table_name='intake_lane_holds' AND column_name IN ('cause','base_revision'))=2
 AND EXISTS(SELECT 1 FROM pg_constraint WHERE conname='intake_lane_holds_reason_shape')
 AND (SELECT count(*) FROM information_schema.columns WHERE table_name='verification_stops' AND column_name IN ('review','evidence'))=2
 AND EXISTS(SELECT 1 FROM pg_constraint WHERE conname='verification_stops_review_decision_check')
 AND EXISTS(SELECT 1 FROM pg_policy WHERE polname='stop_feedback_reader' AND polrelid='public.verification_stops'::regclass)
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='stop_feedback_stop_check') LIKE '%already-satisfied-unconfirmed%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='merge_requests_reason_check') LIKE '%required-check-infra-retry%'
 AND pg_get_indexdef('public.merge_requests_publication_attempt'::regclass) LIKE '%required-check-infra-retry%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='verification_stops_decision_check') LIKE '%module-mismatch%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='verification_failures_reason_check') LIKE '%module-mismatch%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='verification_repair_feedback_reason_check') LIKE '%module-mismatch%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='stop_feedback_stop_check') LIKE '%module-mismatch%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='stop_feedback_stop_check') LIKE '%already-satisfied-unconfirmed-modified%'
 AND (SELECT count(*) FROM pg_constraint WHERE conname IN ('verification_stops_review_decision_check','stop_feedback_stop_check') AND convalidated)=2
 AND to_regclass('public.merge_strandings') IS NOT NULL
 AND to_regprocedure('public.flow_console_held_decision(text,integer)') IS NOT NULL
 AND to_regclass('public.review_findings') IS NOT NULL
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='stop_feedback_stop_check') LIKE '%review-changes-requested%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='stop_feedback_review_stop_check') LIKE '%review-changes-requested%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='execution_candidates_external_review_addressed_check') LIKE '%PRRT\_%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='execution_candidates_external_review_addressed_check') LIKE '%a-f0-9]{24}%'
 AND EXISTS(SELECT 1 FROM pg_policy WHERE polname='stop_feedback_reader' AND polrelid='public.verification_repair_handoffs'::regclass)
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='merge_strandings_reason_check') LIKE '%retried%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='merge_strandings_reported_reason_check') LIKE '%retried%'
 AND (SELECT count(*) FROM information_schema.columns WHERE table_name='merge_strandings' AND column_name IN ('branch_state','branch_retry_at'))=2
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='merge_requests_reason_check') LIKE '%required-check-infra-retry%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='merge_requests_reason_check') LIKE '%non-required-check%'
 AND EXISTS(SELECT 1 FROM information_schema.columns WHERE table_name='execution_failures' AND column_name='model_stop')
 AND to_regclass('public.repository_connections') IS NOT NULL
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='execution_requests_stop_reason_check') LIKE '%repository-disconnected%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='review_runs_reason_check') LIKE '%model-provider%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='stop_feedback_stop_check') LIKE '%review-stopped%'
 AND to_regclass('public.execution_engine_metrics') IS NOT NULL
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='execution_engine_metrics_reason_check') LIKE '%stopped-before-exit%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='execution_failures_model_stop_check') LIKE '%gateway%'
 AND EXISTS(SELECT 1 FROM pg_attribute WHERE attrelid='public.stop_feedback'::regclass AND attname='note_state' AND NOT attisdropped)
 AND to_regclass('public.repository_allowlist_revisions') IS NOT NULL
 AND to_regprocedure('public.repository_allowlist_revision_chain()') IS NOT NULL
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='repository_connections_state_check') LIKE '%unbound%'
 AND EXISTS(SELECT 1 FROM pg_trigger WHERE tgname='repository_connection_no_truncate')
 AND EXISTS(SELECT 1 FROM pg_trigger WHERE tgname='repository_allowlist_revision_no_truncate')
 AND to_regclass('public.repository_connect_plans') IS NOT NULL
 AND to_regprocedure('public.repository_connect_plan_transition()') IS NOT NULL
 AND to_regclass('public.dependency_dispositions') IS NOT NULL
 AND to_regclass('public.disposition_feedback') IS NOT NULL
 AND to_regprocedure('public.dependency_disposition_transition()') IS NOT NULL
 AND to_regprocedure('public.disposition_feedback_intent()') IS NOT NULL
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='intake_lane_holds_reason_check') LIKE '%dependency-pending%'
 AND to_regprocedure('public.dependency_disposition_history()') IS NOT NULL
 AND (SELECT count(*) FROM pg_trigger WHERE tgname IN ('dependency_disposition_no_delete','dependency_disposition_no_truncate','disposition_feedback_no_delete','disposition_feedback_no_truncate')) = 4
 AND EXISTS(SELECT 1 FROM pg_constraint WHERE conname='dependency_dispositions_summary_needs_verdict')
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='dependency_dispositions_release_reason_check') LIKE '%unauthorized%'
 AND NOT EXISTS(SELECT 1 FROM pg_constraint WHERE conname='dependency_dispositions_check10')
 AND EXISTS(SELECT 1 FROM pg_constraint WHERE conname='dependency_dispositions_to_generation_reason')
 AND to_regclass('public.repository_home_revisions') IS NOT NULL
 AND to_regclass('public.repository_home_plans') IS NOT NULL
 AND to_regprocedure('public.repository_home_revision_chain()') IS NOT NULL
 AND to_regprocedure('public.repository_connect_plan_home_exclusion()') IS NOT NULL
 AND EXISTS(SELECT 1 FROM pg_trigger WHERE tgname='repository_connect_plan_home_exclusion')
 AND (SELECT count(*) FROM information_schema.columns WHERE table_name='execution_failures' AND column_name IN ('syntax_path','syntax_line')) = 2
 AND EXISTS(SELECT 1 FROM pg_constraint WHERE conname='execution_failures_syntax_check')
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='execution_requests_stop_reason_check') LIKE '%capture-format-failed%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='execution_failures_model_stop_check') LIKE '%gateway%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='execution_failures_model_stop_check') LIKE '%answer-truncated%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='verification_stops_decision_check') LIKE '%verification-window%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='review_runs_reason_check') LIKE '%response-policy-observation-encoding%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='execution_failures_syntax_check') LIKE '%30%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='verification_failures_reason_check') LIKE '%module-mismatch%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='verification_failures_reason_check') LIKE '%candidate-analysis%'
 AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='verification_repair_feedback_missing_tests_empty') LIKE '%candidate-analysis%'
 AND EXISTS(SELECT 1 FROM pg_constraint WHERE conname='execution_repairs_pkey')
 AND NOT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_name='execution_repairs' AND column_name='repair_budget')
 AND NOT EXISTS(SELECT 1 FROM pg_policy WHERE polname IN ('flow_console_reader','stop_feedback_reader') AND polrelid='public.review_repair_handoffs'::regclass)`).Scan(&finalFileAbsent); err != nil || !finalFileAbsent {
		t.Fatal("failed file DDL did not roll back", err)
	}
	// Exercise the committed 0082 checks, which 0083 validated.
	// Copy CHECK constraints without the unrelated request foreign key.
	tx, err := db.Pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `CREATE TEMP TABLE stop_pairs
 (LIKE public.verification_stops INCLUDING DEFAULTS INCLUDING CONSTRAINTS);
 INSERT INTO stop_pairs(verification_id, decision, review) VALUES
 ('a','already-satisfied','confirmed'), ('b','no-failing-test','disagreed')`); err != nil {
		t.Fatal("valid review pairs rejected", err)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO stop_pairs(verification_id, decision, review)
 VALUES ('c','no-failing-test','confirmed')`)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "verification_stops_review_decision_check" {
		t.Fatal("expected review decision check to reject confirmed no-failing-test", err)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Pool.ExecContext(ctx, `DROP TRIGGER upgrade_failure ON public.schema_migrations; DROP FUNCTION public.reject_upgrade_record()`); err != nil {
		t.Fatal(err)
	}
	if err = db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	report, err = db.InspectUpgradeMigrations(ctx, name, source)
	if err != nil {
		t.Fatal(err)
	}
	assertUpgradeReport(t, report, "target-recorded")
	var validated int
	if err = db.Pool.QueryRowContext(ctx, `SELECT count(*) FROM pg_constraint WHERE conname IN ('verification_stops_review_decision_check','stop_feedback_stop_check') AND convalidated`).Scan(&validated); err != nil || validated != 2 {
		t.Fatal("stop checks not validated after recovery", err)
	}
	if upgradeHistory(t, db) != before {
		t.Fatal("fixture recovery changed retained work")
	}
}

func TestUpgradeObservationRejectsTrackingDriftAndBoundedWait(t *testing.T) {
	db, name, source := previousReleaseFixture(t)
	ctx := context.Background()
	before := upgradeHistory(t, db)
	if _, err := db.InspectUpgradeMigrations(ctx, name+"_wrong", source); err == nil {
		t.Fatal("wrong database accepted")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := db.InspectUpgradeMigrations(canceled, name, source); err == nil {
		t.Fatal("canceled observation accepted")
	}
	tx, err := db.Pool.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`LOCK TABLE public.schema_migrations IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err = db.InspectUpgradeMigrations(ctx, name, source); err == nil {
		t.Fatal("blocked observation succeeded")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("observation wait unbounded")
	}
	_ = tx.Rollback()
	for _, statement := range []string{`DELETE FROM public.schema_migrations WHERE filename='0001_init.sql'`,
		`UPDATE public.schema_migrations SET filename='9999_foreign.sql' WHERE filename='0001_init.sql'`,
		`ALTER TABLE public.schema_migrations RENAME TO retained_tracker; CREATE VIEW public.schema_migrations AS SELECT * FROM public.retained_tracker`} {
		// Only this disposable fixture is mutated. Restore its tracker after each
		// denied observation; work rows remain byte-for-byte identical throughout.
		var restore string
		if strings.HasPrefix(statement, "ALTER") {
			restore = `DROP VIEW public.schema_migrations; ALTER TABLE public.retained_tracker RENAME TO schema_migrations`
		} else if strings.HasPrefix(statement, "UPDATE") {
			restore = `UPDATE public.schema_migrations SET filename='0001_init.sql' WHERE filename='9999_foreign.sql'`
		} else {
			restore = `INSERT INTO public.schema_migrations(filename) VALUES('0001_init.sql')`
		}
		if _, err = db.Pool.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
		if _, err = db.InspectUpgradeMigrations(ctx, name, source); err == nil {
			t.Fatal("tracking drift accepted")
		}
		if _, err = db.Pool.ExecContext(ctx, restore); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = db.InspectUpgradeMigrations(ctx, name, source); err != nil || upgradeHistory(t, db) != before {
		t.Fatal("fixture did not recover or work changed", err)
	}
}

func TestUpgradeMigrationSourceRequiresExactCompiledPrefix(t *testing.T) {
	catalog, err := MigrationCatalog()
	if err != nil || len(catalog) < 3 {
		t.Fatal(err)
	}
	if ValidateMigrationSource(catalog) != nil || ValidateMigrationSource(catalog[:len(catalog)-1]) != nil {
		t.Fatal("valid compiled prefix rejected")
	}
	changed := slices.Clone(catalog)
	changed[0].SHA256 = strings.Repeat("0", 64)
	reordered := slices.Clone(catalog)
	reordered[0], reordered[1] = reordered[1], reordered[0]
	for _, source := range [][]MigrationIdentity{nil, {}, changed, reordered, catalog[1:], append(slices.Clone(catalog), catalog[0])} {
		if ValidateMigrationSource(source) == nil {
			t.Fatal("noncanonical source accepted")
		}
	}
}

func TestUpgradeObservationRejectsFilteredRole(t *testing.T) {
	db, name, source := previousReleaseFixture(t)
	ctx := context.Background()
	role := "upgrade_reader_" + strings.ReplaceAll(NewID(), "-", "")
	db.Pool.SetMaxOpenConns(1)
	if _, err := db.Pool.ExecContext(ctx, "CREATE ROLE "+role+" NOSUPERUSER NOBYPASSRLS"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Pool.ExecContext(ctx, "RESET ROLE")
		_, _ = db.Pool.ExecContext(ctx, "DROP OWNED BY "+role)
		_, _ = db.Pool.ExecContext(ctx, "DROP ROLE "+role)
	})
	if _, err := db.Pool.ExecContext(ctx, "GRANT SELECT ON public.schema_migrations TO "+role); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.ExecContext(ctx, "SET ROLE "+role); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InspectUpgradeMigrations(ctx, name, source); err == nil {
		t.Fatal("non-bypass role accepted")
	}
	if _, err := db.Pool.ExecContext(ctx, "RESET ROLE"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InspectUpgradeMigrations(ctx, name, source); err != nil {
		t.Fatal("owner positive control failed", err)
	}
}

func TestUpgradeObservationRejectsTrackerReplacementDuringWait(t *testing.T) {
	db, name, source := previousReleaseFixture(t)
	ctx := context.Background()
	before := upgradeHistory(t, db)
	holder, err := db.Pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	if _, err = holder.ExecContext(ctx, `LOCK TABLE public.schema_migrations IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { _, err := db.InspectUpgradeMigrations(ctx, name, source); result <- err }()
	deadline := time.Now().Add(750 * time.Millisecond)
	for {
		var waiting bool
		if err = db.Pool.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=$1 AND wait_event_type='Lock' AND query LIKE 'LOCK TABLE public.schema_migrations%')`, name).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("inspector did not reach original relation lock")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err = holder.ExecContext(ctx, `ALTER TABLE public.schema_migrations RENAME TO retained_tracker; CREATE VIEW public.schema_migrations AS SELECT * FROM public.retained_tracker`); err != nil {
		t.Fatal(err)
	}
	if err = holder.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-result:
		if err == nil {
			t.Fatal("replacement view was validated against an old snapshot")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("replacement observation did not finish")
	}
	if _, err = db.Pool.ExecContext(ctx, `DROP VIEW public.schema_migrations; ALTER TABLE public.retained_tracker RENAME TO schema_migrations`); err != nil {
		t.Fatal(err)
	}
	if _, err = db.InspectUpgradeMigrations(ctx, name, source); err != nil || upgradeHistory(t, db) != before {
		t.Fatal("restored tracker or retained work invalid", err)
	}
}
