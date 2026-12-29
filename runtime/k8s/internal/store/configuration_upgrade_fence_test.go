package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// A configuration-only transition (no migration) admits completed history of
// every stage, including feedback, repair and browser records, and refuses
// only in-flight model-dependent work.
func TestConfigurationUpgradeFenceAdmitsCompletedHistoryAndRejectsInFlightWork(t *testing.T) {
	// The current catalog, and the current catalog without its relaxation
	// migrations and the additive tool journal and external review journal
	// (which the configuration upgrade's migrator job applies).
	for _, count := range []int{109, 108, 107, 106, 105, 104, 103, 102, 101, 100, 99, 98, 97, 96, 95, 94, 93, 92, 91, 90, 89, 88, 87, 86, 85, 84, 83, 82, 81, 80, 79, 78, 77, 76, 75, 74, 70, 69, 68, 67, 66, 65, 64, 63, 62, 61, 60, 59, 58, 57, 56, 55, 54, 53, 52, 51, 50, 49, 48, 47, 46, 45, 44, 43, 42, 41, 40, 39, 38, 37} {
		t.Run(fmt.Sprint(count), func(t *testing.T) { configurationFenceAt(t, count) })
	}
}

func TestConfigurationSourceAdmitsOnlyMissingRelaxations(t *testing.T) {
	catalog, err := MigrationCatalog()
	if err != nil {
		t.Fatal(err)
	}
	for n := 30; n <= len(catalog); n++ {
		if configurationSource(catalog[:n]) != (n >= len(catalog)-len(RelaxationMigrations)-len(ToolJournalMigrations)-len(ExternalReviewMigrations)-len(AdmissionFeedbackMigrations)-len(VerificationFailureMigrations)-len(VerificationRepairMigrations)-len(VerificationStopMigrations)-len(DeliveryJournalMigrations)-len(GenerationTraceMigrations)-len(DeliveryQuarantineMigrations)-len(DeliveryApprovalMigrations)-len(DeliveryDrillMigrations)-len(IntakeBackoffMigrations)-len(IntakeLaneMigrations)-len(StopFeedbackMigrations)-len(NoChangeDiagnosticMigrations)-len(RepositoryReadinessMigrations)-len(StopFeedbackDetailMigrations)-len(MergeStrandingMigrations)-len(ReviewFindingMigrations)-len(ModelStopDiagnosticMigrations)-len(RepositoryConnectionMigrations)-len(EngineMetricsMigrations)-len(StopFeedbackNoteMigrations)-len(RepositoryAllowlistMigrations)-len(AppendOnlyGuardMigrations)-len(ConnectPlanMigrations)-len(DependencyDispositionMigrations)-len(DispositionGuardMigrations)-len(DispositionUnauthorizedMigrations)-len(HomeMigrations)-len(SyntaxGateMigrations)) {
			t.Fatal("configuration source", n)
		}
	}
	// 0042 adds a table: it is admitted only by its own reviewed list, never
	// as a relaxation.
	if slices.Contains(RelaxationMigrations, "0042_generator_tool_calls.sql") || !slices.Equal(ToolJournalMigrations, []string{catalog[len(catalog)-69].Filename}) {
		t.Fatal("tool journal migration misclassified")
	}
	// 0043 and 0044 add tables too, and 0046 extends the same journal:
	// admitted only by their own reviewed list.
	if slices.Contains(RelaxationMigrations, "0043_external_review.sql") || slices.Contains(ToolJournalMigrations, "0043_external_review.sql") ||
		slices.Contains(RelaxationMigrations, "0044_external_review_repair.sql") || slices.Contains(ToolJournalMigrations, "0044_external_review_repair.sql") ||
		slices.Contains(RelaxationMigrations, "0046_external_review_declaration.sql") || slices.Contains(AdmissionFeedbackMigrations, "0046_external_review_declaration.sql") ||
		!slices.Equal(ExternalReviewMigrations, []string{catalog[len(catalog)-68].Filename, catalog[len(catalog)-67].Filename, catalog[len(catalog)-65].Filename}) {
		t.Fatal("external review migration misclassified")
	}
	// 0045 adds a table too: admitted only by its own reviewed list.
	if slices.Contains(RelaxationMigrations, "0045_admission_feedback.sql") || slices.Contains(ToolJournalMigrations, "0045_admission_feedback.sql") ||
		slices.Contains(ExternalReviewMigrations, "0045_admission_feedback.sql") ||
		!slices.Equal(AdmissionFeedbackMigrations, []string{catalog[len(catalog)-66].Filename}) {
		t.Fatal("admission feedback migration misclassified")
	}
	// 0047 only adds the flow console's SELECT policies: a relaxation.
	if !slices.Contains(RelaxationMigrations, "0047_flow_console_work_reader.sql") || catalog[len(catalog)-64].Filename != "0047_flow_console_work_reader.sql" {
		t.Fatal("flow console work reader migration misclassified")
	}
	// 0048 adds a table: admitted only by its own reviewed list.
	if slices.Contains(RelaxationMigrations, "0048_verification_failure.sql") || slices.Contains(ToolJournalMigrations, "0048_verification_failure.sql") ||
		slices.Contains(ExternalReviewMigrations, "0048_verification_failure.sql") || slices.Contains(AdmissionFeedbackMigrations, "0048_verification_failure.sql") ||
		!slices.Equal(VerificationFailureMigrations, []string{catalog[len(catalog)-63].Filename}) {
		t.Fatal("verification failure migration misclassified")
	}
	// 0049 adds tables and alters repair lineage: admitted only by its own
	// reviewed list.
	if slices.Contains(RelaxationMigrations, "0049_verification_repair.sql") || slices.Contains(ToolJournalMigrations, "0049_verification_repair.sql") ||
		slices.Contains(ExternalReviewMigrations, "0049_verification_repair.sql") || slices.Contains(AdmissionFeedbackMigrations, "0049_verification_repair.sql") ||
		slices.Contains(VerificationFailureMigrations, "0049_verification_repair.sql") ||
		!slices.Equal(VerificationRepairMigrations, []string{catalog[len(catalog)-62].Filename, catalog[len(catalog)-56].Filename}) {
		t.Fatal("verification repair migration misclassified")
	}
	// 0050 adds a table: admitted only by its own reviewed list.
	if slices.Contains(RelaxationMigrations, "0050_verification_stops.sql") || slices.Contains(ToolJournalMigrations, "0050_verification_stops.sql") ||
		slices.Contains(ExternalReviewMigrations, "0050_verification_stops.sql") || slices.Contains(AdmissionFeedbackMigrations, "0050_verification_stops.sql") ||
		slices.Contains(VerificationFailureMigrations, "0050_verification_stops.sql") || slices.Contains(VerificationRepairMigrations, "0050_verification_stops.sql") ||
		!slices.Equal(VerificationStopMigrations, []string{catalog[len(catalog)-61].Filename, catalog[len(catalog)-60].Filename}) {
		t.Fatal("verification stop migration misclassified")
	}
	// 0051 only narrows the stop record's writer policy: admitted by the
	// same reviewed list, never as a relaxation.
	if slices.Contains(RelaxationMigrations, "0051_verification_stop_writer.sql") || slices.Contains(ToolJournalMigrations, "0051_verification_stop_writer.sql") ||
		slices.Contains(ExternalReviewMigrations, "0051_verification_stop_writer.sql") || slices.Contains(AdmissionFeedbackMigrations, "0051_verification_stop_writer.sql") ||
		slices.Contains(VerificationFailureMigrations, "0051_verification_stop_writer.sql") || slices.Contains(VerificationRepairMigrations, "0051_verification_stop_writer.sql") ||
		catalog[len(catalog)-60].Filename != "0051_verification_stop_writer.sql" {
		t.Fatal("verification stop writer migration misclassified")
	}
	// 0052 adds the delivery journal: admitted only by its own reviewed list.
	for _, list := range [][]string{RelaxationMigrations, ToolJournalMigrations, ExternalReviewMigrations, AdmissionFeedbackMigrations,
		VerificationFailureMigrations, VerificationRepairMigrations, VerificationStopMigrations} {
		if slices.Contains(list, "0052_delivery_journal.sql") {
			t.Fatal("delivery journal migration misclassified")
		}
	}
	if !slices.Equal(DeliveryJournalMigrations, []string{catalog[len(catalog)-59].Filename}) || catalog[len(catalog)-59].Filename != "0052_delivery_journal.sql" {
		t.Fatal("delivery journal migration misclassified")
	}
	// 0053 only widens the model allocation, call and repair allowance checks
	// to the 48-call cap, and 0054 only admits one more merge request reason:
	// both are relaxations.
	for _, name := range []string{"0053_model_call_cap_48.sql", "0054_merge_required_check_failed.sql"} {
		for _, list := range [][]string{ToolJournalMigrations, ExternalReviewMigrations, AdmissionFeedbackMigrations,
			VerificationFailureMigrations, VerificationRepairMigrations, VerificationStopMigrations, DeliveryJournalMigrations} {
			if slices.Contains(list, name) {
				t.Fatal("relaxation migration misclassified", name)
			}
		}
		if !slices.Contains(RelaxationMigrations, name) {
			t.Fatal("relaxation migration misclassified", name)
		}
	}
	if catalog[len(catalog)-58].Filename != "0053_model_call_cap_48.sql" || catalog[len(catalog)-57].Filename != "0054_merge_required_check_failed.sql" {
		t.Fatal("catalog order changed")
	}
	// 0055 extends the verification repair ledger to missing-tests refusals:
	// admitted only by that reviewed list, never as a relaxation.
	for _, list := range [][]string{RelaxationMigrations, ToolJournalMigrations, ExternalReviewMigrations, AdmissionFeedbackMigrations,
		VerificationFailureMigrations, VerificationStopMigrations, DeliveryJournalMigrations} {
		if slices.Contains(list, "0055_verification_repair_missing_tests.sql") {
			t.Fatal("missing-tests repair migration misclassified")
		}
	}
	if catalog[len(catalog)-56].Filename != "0055_verification_repair_missing_tests.sql" {
		t.Fatal("catalog order changed")
	}
	// 0056 adds a nullable column to execution_candidates: admitted only by
	// its own reviewed list, never as a relaxation.
	for _, list := range [][]string{RelaxationMigrations, ToolJournalMigrations, ExternalReviewMigrations, AdmissionFeedbackMigrations,
		VerificationFailureMigrations, VerificationRepairMigrations, VerificationStopMigrations, DeliveryJournalMigrations} {
		if slices.Contains(list, "0056_generation_trace.sql") {
			t.Fatal("generation trace migration misclassified")
		}
	}
	if !slices.Equal(GenerationTraceMigrations, []string{catalog[len(catalog)-55].Filename}) || catalog[len(catalog)-55].Filename != "0056_generation_trace.sql" {
		t.Fatal("generation trace migration misclassified")
	}
	// 0057 only admits one more review stop reason: a relaxation.
	for _, list := range [][]string{ToolJournalMigrations, ExternalReviewMigrations, AdmissionFeedbackMigrations, VerificationFailureMigrations,
		VerificationRepairMigrations, VerificationStopMigrations, DeliveryJournalMigrations, GenerationTraceMigrations} {
		if slices.Contains(list, "0057_review_budget_exhausted.sql") {
			t.Fatal("review budget reason migration misclassified")
		}
	}
	if !slices.Contains(RelaxationMigrations, "0057_review_budget_exhausted.sql") || catalog[len(catalog)-54].Filename != "0057_review_budget_exhausted.sql" {
		t.Fatal("review budget reason migration misclassified")
	}
	// 0058 only admits the publication scope refusal reasons: a relaxation.
	for _, list := range [][]string{ToolJournalMigrations, ExternalReviewMigrations, AdmissionFeedbackMigrations, VerificationFailureMigrations,
		VerificationRepairMigrations, VerificationStopMigrations, DeliveryJournalMigrations, GenerationTraceMigrations} {
		if slices.Contains(list, "0058_publication_scope_refusals.sql") {
			t.Fatal("publication scope refusal migration misclassified")
		}
	}
	if !slices.Contains(RelaxationMigrations, "0058_publication_scope_refusals.sql") || catalog[len(catalog)-53].Filename != "0058_publication_scope_refusals.sql" {
		t.Fatal("publication scope refusal migration misclassified")
	}
	// 0059 only admits the named capture refusal stop reasons: a relaxation.
	for _, list := range [][]string{ToolJournalMigrations, ExternalReviewMigrations, AdmissionFeedbackMigrations, VerificationFailureMigrations,
		VerificationRepairMigrations, VerificationStopMigrations, DeliveryJournalMigrations, GenerationTraceMigrations} {
		if slices.Contains(list, "0059_capture_refusal_reasons.sql") {
			t.Fatal("capture refusal migration misclassified")
		}
	}
	if !slices.Contains(RelaxationMigrations, "0059_capture_refusal_reasons.sql") || catalog[len(catalog)-52].Filename != "0059_capture_refusal_reasons.sql" {
		t.Fatal("capture refusal migration misclassified")
	}
	// 0060 only widens the model allocation, call and repair allowance checks
	// to the 64-call cap and the generation trace check to 64 steps: a
	// relaxation, like 0053.
	for _, list := range [][]string{ToolJournalMigrations, ExternalReviewMigrations, AdmissionFeedbackMigrations, VerificationFailureMigrations,
		VerificationRepairMigrations, VerificationStopMigrations, DeliveryJournalMigrations, GenerationTraceMigrations} {
		if slices.Contains(list, "0060_model_call_cap_64.sql") {
			t.Fatal("model call cap 64 migration misclassified")
		}
	}
	if !slices.Contains(RelaxationMigrations, "0060_model_call_cap_64.sql") || catalog[len(catalog)-51].Filename != "0060_model_call_cap_64.sql" {
		t.Fatal("model call cap 64 migration misclassified")
	}
	// 0061 only replaces the publication effect primary key by a partial
	// unique index that admits every row set the key admitted: a relaxation,
	// like 0040.
	for _, list := range [][]string{ToolJournalMigrations, ExternalReviewMigrations, AdmissionFeedbackMigrations, VerificationFailureMigrations,
		VerificationRepairMigrations, VerificationStopMigrations, DeliveryJournalMigrations, GenerationTraceMigrations} {
		if slices.Contains(list, "0061_publication_lookup_retry.sql") {
			t.Fatal("publication lookup retry migration misclassified")
		}
	}
	if !slices.Contains(RelaxationMigrations, "0061_publication_lookup_retry.sql") || catalog[len(catalog)-50].Filename != "0061_publication_lookup_retry.sql" {
		t.Fatal("publication lookup retry migration misclassified")
	}
	// 0062 only admits the delivery dependency refresh kinds, diagnostics
	// and reasons: a relaxation, like 0054.
	for _, list := range [][]string{ToolJournalMigrations, ExternalReviewMigrations, AdmissionFeedbackMigrations, VerificationFailureMigrations,
		VerificationRepairMigrations, VerificationStopMigrations, DeliveryJournalMigrations, GenerationTraceMigrations} {
		if slices.Contains(list, "0062_delivery_dependency_refresh.sql") {
			t.Fatal("delivery dependency refresh migration misclassified")
		}
	}
	if !slices.Contains(RelaxationMigrations, "0062_delivery_dependency_refresh.sql") || catalog[len(catalog)-49].Filename != "0062_delivery_dependency_refresh.sql" {
		t.Fatal("delivery dependency refresh migration misclassified")
	}
	// 0063 only admits the delivery soak kind, diagnostics and causes: a
	// relaxation, like 0062.
	for _, list := range [][]string{ToolJournalMigrations, ExternalReviewMigrations, AdmissionFeedbackMigrations, VerificationFailureMigrations,
		VerificationRepairMigrations, VerificationStopMigrations, DeliveryJournalMigrations, GenerationTraceMigrations} {
		if slices.Contains(list, "0063_delivery_production_soak.sql") {
			t.Fatal("delivery production soak migration misclassified")
		}
	}
	if !slices.Contains(RelaxationMigrations, "0063_delivery_production_soak.sql") || catalog[len(catalog)-48].Filename != "0063_delivery_production_soak.sql" {
		t.Fatal("delivery production soak migration misclassified")
	}
	// 0064 adds the delivery quarantine clears: admitted only by its own
	// reviewed list, never as a relaxation.
	for _, list := range [][]string{RelaxationMigrations, ToolJournalMigrations, ExternalReviewMigrations, AdmissionFeedbackMigrations, VerificationFailureMigrations,
		VerificationRepairMigrations, VerificationStopMigrations, DeliveryJournalMigrations, GenerationTraceMigrations} {
		if slices.Contains(list, "0064_delivery_quarantine_clears.sql") {
			t.Fatal("delivery quarantine migration misclassified")
		}
	}
	if !slices.Equal(DeliveryQuarantineMigrations, []string{catalog[len(catalog)-47].Filename}) || catalog[len(catalog)-47].Filename != "0064_delivery_quarantine_clears.sql" {
		t.Fatal("delivery quarantine migration misclassified")
	}
	// 0065 adds the delivery approval gate: admitted only by its own
	// reviewed list, never as a relaxation.
	for _, list := range [][]string{RelaxationMigrations, ToolJournalMigrations, ExternalReviewMigrations, AdmissionFeedbackMigrations, VerificationFailureMigrations,
		VerificationRepairMigrations, VerificationStopMigrations, DeliveryJournalMigrations, GenerationTraceMigrations, DeliveryQuarantineMigrations} {
		if slices.Contains(list, "0065_delivery_approvals.sql") {
			t.Fatal("delivery approval migration misclassified")
		}
	}
	if !slices.Equal(DeliveryApprovalMigrations, []string{catalog[len(catalog)-46].Filename}) || catalog[len(catalog)-46].Filename != "0065_delivery_approvals.sql" {
		t.Fatal("delivery approval migration misclassified")
	}
	// 0066 adds the failure drills: admitted only by its own reviewed list,
	// never as a relaxation.
	for _, list := range [][]string{RelaxationMigrations, ToolJournalMigrations, ExternalReviewMigrations, AdmissionFeedbackMigrations, VerificationFailureMigrations,
		VerificationRepairMigrations, VerificationStopMigrations, DeliveryJournalMigrations, GenerationTraceMigrations, DeliveryQuarantineMigrations, DeliveryApprovalMigrations} {
		if slices.Contains(list, "0066_delivery_drills.sql") {
			t.Fatal("delivery drill migration misclassified")
		}
	}
	if !slices.Equal(DeliveryDrillMigrations, []string{catalog[len(catalog)-45].Filename}) || catalog[len(catalog)-45].Filename != "0066_delivery_drills.sql" {
		t.Fatal("delivery drill migration misclassified")
	}
	// 0067 admits the already-satisfied verification decision (issue #1100):
	// a relaxation, like 0058.
	if !slices.Contains(RelaxationMigrations, "0067_already_satisfied_decision.sql") || catalog[len(catalog)-44].Filename != "0067_already_satisfied_decision.sql" {
		t.Fatal("already-satisfied decision migration misclassified")
	}
	// 0068 adds the intake backoff resets (issue #1108): admitted only by
	// its own reviewed list, never as a relaxation.
	for _, list := range [][]string{RelaxationMigrations, ToolJournalMigrations, ExternalReviewMigrations, AdmissionFeedbackMigrations, VerificationFailureMigrations,
		VerificationRepairMigrations, VerificationStopMigrations, DeliveryJournalMigrations, GenerationTraceMigrations, DeliveryQuarantineMigrations, DeliveryApprovalMigrations, DeliveryDrillMigrations} {
		if slices.Contains(list, "0068_intake_backoff_resets.sql") {
			t.Fatal("intake backoff migration misclassified")
		}
	}
	if !slices.Equal(IntakeBackoffMigrations, []string{catalog[len(catalog)-43].Filename}) || catalog[len(catalog)-43].Filename != "0068_intake_backoff_resets.sql" {
		t.Fatal("intake backoff migration misclassified")
	}
	// 0069 admits the infrastructure decision on an uncertain verification
	// stop record (issue #1092): a relaxation, like 0067.
	if !slices.Contains(RelaxationMigrations, "0069_infrastructure_stop_decision.sql") || catalog[len(catalog)-42].Filename != "0069_infrastructure_stop_decision.sql" {
		t.Fatal("infrastructure stop decision migration misclassified")
	}
	// 0070 admits the generator tool call timeout state (issue #1194): a
	// relaxation, like 0054.
	if !slices.Contains(RelaxationMigrations, "0070_tool_call_timeout.sql") || catalog[len(catalog)-41].Filename != "0070_tool_call_timeout.sql" {
		t.Fatal("tool call timeout migration misclassified")
	}
	// 0071 admits the base-moved publication stop reason (issue #1265): a
	// relaxation, like 0058.
	if !slices.Contains(RelaxationMigrations, "0071_publication_base_moved.sql") || catalog[len(catalog)-40].Filename != "0071_publication_base_moved.sql" {
		t.Fatal("publication base moved migration misclassified")
	}
	// 0072 adds the intake lane holds (issue #1267): admitted only by its
	// own reviewed list, never as a relaxation.
	for _, list := range [][]string{RelaxationMigrations, ToolJournalMigrations, ExternalReviewMigrations, AdmissionFeedbackMigrations, VerificationFailureMigrations, VerificationRepairMigrations, VerificationStopMigrations, DeliveryJournalMigrations, GenerationTraceMigrations, DeliveryQuarantineMigrations, DeliveryApprovalMigrations, DeliveryDrillMigrations, IntakeBackoffMigrations} {
		if slices.Contains(list, "0072_intake_repository_lanes.sql") {
			t.Fatal("intake lane migration misclassified")
		}
	}
	if !slices.Equal(IntakeLaneMigrations, []string{catalog[len(catalog)-39].Filename}) || catalog[len(catalog)-39].Filename != "0072_intake_repository_lanes.sql" {
		t.Fatal("intake lane migration misclassified")
	}
	// 0073 admits the policy-frozen delivery run reason (issue #1055): a
	// relaxation, like 0062.
	if !slices.Contains(RelaxationMigrations, "0073_delivery_policy_frozen.sql") || catalog[len(catalog)-38].Filename != "0073_delivery_policy_frozen.sql" {
		t.Fatal("delivery policy-frozen migration misclassified")
	}
	// 0074 admits the infrastructure kill stop decisions on an uncertain
	// verification stop record (issue #1303): a relaxation, like 0069.
	if !slices.Contains(RelaxationMigrations, "0074_verification_kill_stop_decisions.sql") || catalog[len(catalog)-37].Filename != "0074_verification_kill_stop_decisions.sql" {
		t.Fatal("verification kill stop decision migration misclassified")
	}
	// 0075 adds the stop feedback journal (issue #1327): admitted only by
	// its own reviewed list, never as a relaxation.
	for _, list := range [][]string{RelaxationMigrations, ToolJournalMigrations, ExternalReviewMigrations, AdmissionFeedbackMigrations, VerificationFailureMigrations, VerificationRepairMigrations, VerificationStopMigrations, DeliveryJournalMigrations, GenerationTraceMigrations, DeliveryQuarantineMigrations, DeliveryApprovalMigrations, DeliveryDrillMigrations, IntakeBackoffMigrations, IntakeLaneMigrations} {
		if slices.Contains(list, "0075_stop_feedback.sql") {
			t.Fatal("stop feedback migration misclassified")
		}
	}
	if !slices.Equal(StopFeedbackMigrations, []string{catalog[len(catalog)-36].Filename}) || catalog[len(catalog)-36].Filename != "0075_stop_feedback.sql" {
		t.Fatal("stop feedback migration misclassified")
	}
	// 0076 adds the no-change diagnostic columns to execution_failures
	// (issue #1331): admitted only by its own reviewed list, never as a
	// relaxation.
	for _, list := range [][]string{RelaxationMigrations, ToolJournalMigrations, ExternalReviewMigrations, AdmissionFeedbackMigrations, VerificationFailureMigrations, VerificationRepairMigrations, VerificationStopMigrations, DeliveryJournalMigrations, GenerationTraceMigrations, StopFeedbackMigrations} {
		if slices.Contains(list, "0076_no_change_diagnostic.sql") {
			t.Fatal("no-change diagnostic migration misclassified")
		}
	}
	if !slices.Equal(NoChangeDiagnosticMigrations, []string{catalog[len(catalog)-35].Filename}) || catalog[len(catalog)-35].Filename != "0076_no_change_diagnostic.sql" {
		t.Fatal("no-change diagnostic migration misclassified")
	}
	// 0077 admits the criterion-conflict review reason and stop feedback
	// stop (issue #1022): a relaxation, as 0057 was.
	if !slices.Contains(RelaxationMigrations, "0077_review_criterion_conflict.sql") || catalog[len(catalog)-34].Filename != "0077_review_criterion_conflict.sql" {
		t.Fatal("criterion conflict relaxation misclassified")
	}
	// 0078 adds the repository readiness record and its feedback journal
	// and widens the lane holds (issue #1339): admitted only by its own
	// reviewed list, never as a relaxation.
	if slices.Contains(RelaxationMigrations, "0078_repository_readiness.sql") || slices.Contains(IntakeLaneMigrations, "0078_repository_readiness.sql") ||
		!slices.Equal(RepositoryReadinessMigrations, []string{catalog[len(catalog)-33].Filename}) || catalog[len(catalog)-33].Filename != "0078_repository_readiness.sql" {
		t.Fatal("repository readiness migration misclassified")
	}
	// 0079 adds the already-satisfied detail columns to the verification
	// stop record and admits the already-satisfied-unconfirmed stop (issue
	// #1371): admitted only by its own reviewed list, never as a relaxation.
	for _, list := range [][]string{RelaxationMigrations, VerificationStopMigrations, StopFeedbackMigrations, NoChangeDiagnosticMigrations, RepositoryReadinessMigrations} {
		if slices.Contains(list, "0079_verification_stop_review.sql") {
			t.Fatal("stop feedback detail migration misclassified")
		}
	}
	if !slices.Equal(StopFeedbackDetailMigrations, []string{catalog[len(catalog)-32].Filename, catalog[len(catalog)-29].Filename, catalog[len(catalog)-28].Filename}) ||
		catalog[len(catalog)-32].Filename != "0079_verification_stop_review.sql" || catalog[len(catalog)-29].Filename != "0082_stop_feedback_detail_followups.sql" ||
		catalog[len(catalog)-28].Filename != "0083_validate_stop_feedback_detail.sql" {
		t.Fatal("stop feedback detail migration misclassified")
	}
	// 0080 admits the required-check-infra-retry merge reason and narrows
	// the merge request uniqueness index (issue #1358): a relaxation, as
	// 0054 and 0040 were.
	if !slices.Contains(RelaxationMigrations, "0080_required_check_infra_retry.sql") || catalog[len(catalog)-31].Filename != "0080_required_check_infra_retry.sql" {
		t.Fatal("required check infrastructure relaxation misclassified")
	}
	// 0081 admits the module-mismatch verification decision and stop
	// feedback stop (issue #1353): a relaxation, as 0058 and 0077 were.
	if !slices.Contains(RelaxationMigrations, "0081_module_mismatch_decision.sql") || catalog[len(catalog)-30].Filename != "0081_module_mismatch_decision.sql" {
		t.Fatal("module mismatch relaxation misclassified")
	}
	// 0082 tightens the verification stop record's review decision check
	// (confirmed only with already-satisfied) and admits the
	// already-satisfied-unconfirmed-modified stop (issue #1374): admitted
	// only by the stop feedback detail list, never as a relaxation, as 0079.
	for _, list := range [][]string{RelaxationMigrations, VerificationStopMigrations, StopFeedbackMigrations, NoChangeDiagnosticMigrations, RepositoryReadinessMigrations} {
		if slices.Contains(list, "0082_stop_feedback_detail_followups.sql") {
			t.Fatal("stop feedback detail follow-up migration misclassified")
		}
	}
	// 0084 adds the stranded publication journal (issue #1508): admitted
	// only by its own reviewed list, never as a relaxation.
	for _, list := range [][]string{RelaxationMigrations, StopFeedbackMigrations, StopFeedbackDetailMigrations, RepositoryReadinessMigrations, IntakeLaneMigrations} {
		if slices.Contains(list, "0084_merge_strandings.sql") {
			t.Fatal("stranded publication migration misclassified")
		}
	}
	if !slices.Equal(MergeStrandingMigrations, []string{catalog[len(catalog)-27].Filename, catalog[len(catalog)-22].Filename}) || catalog[len(catalog)-27].Filename != "0084_merge_strandings.sql" {
		t.Fatal("stranded publication migration misclassified")
	}
	// 0085 adds only the observer's held-decision helper (issue #1384), inert
	// until role provisioning grants it: a relaxation, like 0039.
	for _, list := range [][]string{ToolJournalMigrations, StopFeedbackMigrations, StopFeedbackDetailMigrations, RepositoryReadinessMigrations, IntakeLaneMigrations, MergeStrandingMigrations} {
		if slices.Contains(list, "0085_flow_console_held_decision.sql") {
			t.Fatal("held decision migration misclassified")
		}
	}
	if !slices.Contains(RelaxationMigrations, "0085_flow_console_held_decision.sql") || catalog[len(catalog)-26].Filename != "0085_flow_console_held_decision.sql" {
		t.Fatal("held decision migration misclassified")
	}
	// 0086 adds the review findings record and admits the
	// review-changes-requested stop (issue #1504): admitted only by its own
	// reviewed list, never as a relaxation.
	for _, list := range [][]string{RelaxationMigrations, StopFeedbackMigrations, StopFeedbackDetailMigrations, MergeStrandingMigrations, VerificationStopMigrations} {
		if slices.Contains(list, "0086_review_findings.sql") {
			t.Fatal("review findings migration misclassified")
		}
	}
	if !slices.Equal(ReviewFindingMigrations, []string{catalog[len(catalog)-25].Filename}) || catalog[len(catalog)-25].Filename != "0086_review_findings.sql" {
		t.Fatal("review findings migration misclassified")
	}
	// 0087 admits the CI-failure check item IDs in the candidate's external
	// review declaration check (issue #964): a relaxation, as 0058 was.
	if !slices.Contains(RelaxationMigrations, "0087_ci_failure_check_items.sql") || catalog[len(catalog)-24].Filename != "0087_ci_failure_check_items.sql" {
		t.Fatal("CI-failure check item relaxation misclassified")
	}
	// 0088 only adds the release manager's SELECT-only stop feedback
	// policy (issue #1552): a relaxation, as 0047 was.
	if !slices.Contains(RelaxationMigrations, "0088_stop_feedback_terminal_verification.sql") || catalog[len(catalog)-23].Filename != "0088_stop_feedback_terminal_verification.sql" {
		t.Fatal("stop feedback terminal verification relaxation misclassified")
	}
	// 0089 extends the stranded publication journal (issues #1587, #1360):
	// it adds columns, so it is admitted only by that journal's reviewed
	// list, never as a relaxation.
	if slices.Contains(RelaxationMigrations, "0089_merge_stranding_retried.sql") || catalog[len(catalog)-22].Filename != "0089_merge_stranding_retried.sql" {
		t.Fatal("retried stranding migration misclassified")
	}
	// 0090 admits the non-required-check merge stop reasons (issues #1502
	// and #1589): a relaxation, as 0054 was.
	if !slices.Contains(RelaxationMigrations, "0090_merge_non_required_check_stop.sql") || catalog[len(catalog)-21].Filename != "0090_merge_non_required_check_stop.sql" {
		t.Fatal("non-required check stop relaxation misclassified")
	}
	// 0091 adds the model call stop column to execution_failures (issue
	// #1634): admitted only by its own reviewed list, never as a
	// relaxation, as 0076 was.
	for _, list := range [][]string{RelaxationMigrations, NoChangeDiagnosticMigrations, StopFeedbackMigrations, StopFeedbackDetailMigrations, ReviewFindingMigrations, MergeStrandingMigrations} {
		if slices.Contains(list, "0091_model_stop_diagnostic.sql") {
			t.Fatal("model stop diagnostic migration misclassified")
		}
	}
	if !slices.Equal(ModelStopDiagnosticMigrations, []string{catalog[len(catalog)-20].Filename}) || catalog[len(catalog)-20].Filename != "0091_model_stop_diagnostic.sql" {
		t.Fatal("model stop diagnostic migration misclassified")
	}
	// 0092 adds the repository connection record and admits the
	// repository-disconnected stop reason (issue #1641): admitted only by
	// its own reviewed list, never as a relaxation, as 0068 was.
	for _, list := range [][]string{RelaxationMigrations, IntakeBackoffMigrations, MergeStrandingMigrations, ModelStopDiagnosticMigrations} {
		if slices.Contains(list, "0092_repository_connections.sql") {
			t.Fatal("repository connection migration misclassified")
		}
	}
	if !slices.Equal(RepositoryConnectionMigrations, []string{catalog[len(catalog)-19].Filename}) || catalog[len(catalog)-19].Filename != "0092_repository_connections.sql" {
		t.Fatal("repository connection migration misclassified")
	}
	// 0093 admits the review model stop reasons and the review-stopped stop
	// feedback (issue #1650): a relaxation, as 0057 and 0077 were.
	if !slices.Contains(RelaxationMigrations, "0093_review_model_stop.sql") || catalog[len(catalog)-18].Filename != "0093_review_model_stop.sql" {
		t.Fatal("review model stop relaxation misclassified")
	}
	// 0094 adds the engine self-report record (issue #1670): admitted only
	// by its own reviewed list, never as a relaxation, as 0086 was.
	for _, list := range [][]string{RelaxationMigrations, ReviewFindingMigrations, ModelStopDiagnosticMigrations, RepositoryConnectionMigrations} {
		if slices.Contains(list, "0094_execution_engine_metrics.sql") {
			t.Fatal("engine metrics migration misclassified")
		}
	}
	if !slices.Equal(EngineMetricsMigrations, []string{catalog[len(catalog)-17].Filename}) || catalog[len(catalog)-17].Filename != "0094_execution_engine_metrics.sql" {
		t.Fatal("engine metrics migration misclassified")
	}
	// 0095 admits the engine self-report reason stopped-before-exit (issue
	// #1702): a relaxation, as 0093 was.
	if !slices.Contains(RelaxationMigrations, "0095_engine_metrics_stopped_before_exit.sql") || catalog[len(catalog)-16].Filename != "0095_engine_metrics_stopped_before_exit.sql" {
		t.Fatal("engine metrics stopped-before-exit relaxation misclassified")
	}
	// 0096 admits the model call stop gateway (issue #1747): a relaxation,
	// as 0095 was.
	if !slices.Contains(RelaxationMigrations, "0096_model_stop_gateway.sql") || catalog[len(catalog)-15].Filename != "0096_model_stop_gateway.sql" {
		t.Fatal("model stop gateway relaxation misclassified")
	}
	// 0097 adds the stop feedback superseding note columns (issue #1744):
	// an additive journal change, not a relaxation.
	if !slices.Equal(StopFeedbackNoteMigrations, []string{catalog[len(catalog)-14].Filename}) || catalog[len(catalog)-14].Filename != "0097_stop_feedback_supersede.sql" || slices.Contains(RelaxationMigrations, "0097_stop_feedback_supersede.sql") {
		t.Fatal("stop feedback note migration misclassified")
	}
	// 0098 adds the repository allowlist chain (issue #1757): admitted only
	// by its own reviewed list, never as a relaxation, as 0092 was.
	for _, list := range [][]string{RelaxationMigrations, RepositoryConnectionMigrations, EngineMetricsMigrations, StopFeedbackNoteMigrations} {
		if slices.Contains(list, "0098_repository_allowlist.sql") {
			t.Fatal("repository allowlist migration misclassified")
		}
	}
	if !slices.Equal(RepositoryAllowlistMigrations, []string{catalog[len(catalog)-13].Filename}) || catalog[len(catalog)-13].Filename != "0098_repository_allowlist.sql" {
		t.Fatal("repository allowlist migration misclassified")
	}
	// 0099 admits the unbound repository connection state (issue #1757): a
	// relaxation, as 0096 was.
	if !slices.Contains(RelaxationMigrations, "0099_repository_connection_unbound.sql") || catalog[len(catalog)-12].Filename != "0099_repository_connection_unbound.sql" {
		t.Fatal("repository connection unbound relaxation misclassified")
	}
	// 0100 guards the append-only repository records against TRUNCATE (issue
	// #1757): admitted only by its own reviewed list, never as a relaxation.
	for _, list := range [][]string{RelaxationMigrations, RepositoryConnectionMigrations, RepositoryAllowlistMigrations} {
		if slices.Contains(list, "0100_append_only_truncate.sql") {
			t.Fatal("append-only guard migration misclassified")
		}
	}
	if !slices.Equal(AppendOnlyGuardMigrations, []string{catalog[len(catalog)-11].Filename}) || catalog[len(catalog)-11].Filename != "0100_append_only_truncate.sql" {
		t.Fatal("append-only guard migration misclassified")
	}
	// 0101 adds the repository connect plans, the fencing token of
	// repository connect (issue #1757, S7a): admitted only by its own
	// reviewed list, never as a relaxation, as 0098 was.
	for _, list := range [][]string{RelaxationMigrations, RepositoryConnectionMigrations, RepositoryAllowlistMigrations, AppendOnlyGuardMigrations} {
		if slices.Contains(list, "0101_repository_connect_plans.sql") {
			t.Fatal("repository connect plan migration misclassified")
		}
	}
	if !slices.Equal(ConnectPlanMigrations, []string{catalog[len(catalog)-10].Filename}) || catalog[len(catalog)-10].Filename != "0101_repository_connect_plans.sql" {
		t.Fatal("repository connect plan migration misclassified")
	}
	// 0102 adds the dependency disposition record and its feedback journal
	// (issue #1732 stage 3): admitted only by its own reviewed list, never
	// as a relaxation, as 0078 was.
	for _, list := range [][]string{RelaxationMigrations, RepositoryReadinessMigrations, IntakeLaneMigrations, ConnectPlanMigrations} {
		if slices.Contains(list, "0102_dependency_dispositions.sql") {
			t.Fatal("dependency disposition migration misclassified")
		}
	}
	if !slices.Equal(DependencyDispositionMigrations, []string{catalog[len(catalog)-9].Filename}) || catalog[len(catalog)-9].Filename != "0102_dependency_dispositions.sql" {
		t.Fatal("dependency disposition migration misclassified")
	}
	// 0103 guards the dependency disposition record (issue #1806): a CHECK and
	// DELETE/TRUNCATE guards, admitted only by its own reviewed list, never as
	// a relaxation, as 0100 was.
	for _, list := range [][]string{RelaxationMigrations, AppendOnlyGuardMigrations, DependencyDispositionMigrations} {
		if slices.Contains(list, "0103_dependency_disposition_guards.sql") {
			t.Fatal("dependency disposition guard migration misclassified")
		}
	}
	if !slices.Equal(DispositionGuardMigrations, []string{catalog[len(catalog)-8].Filename}) || catalog[len(catalog)-8].Filename != "0103_dependency_disposition_guards.sql" {
		t.Fatal("dependency disposition guard migration misclassified")
	}
	// 0104 widens the disposition release reasons by unauthorized (issue
	// #1732 stage 3 part 2b), admitted only by its own reviewed list.
	for _, list := range [][]string{RelaxationMigrations, DependencyDispositionMigrations, DispositionGuardMigrations} {
		if slices.Contains(list, "0104_disposition_unauthorized.sql") {
			t.Fatal("disposition unauthorized migration misclassified")
		}
	}
	if !slices.Equal(DispositionUnauthorizedMigrations, []string{catalog[len(catalog)-7].Filename}) || catalog[len(catalog)-7].Filename != "0104_disposition_unauthorized.sql" {
		t.Fatal("disposition unauthorized migration misclassified")
	}
	// 0105 adds the home chain and the set-home plans (issue #1757, S8a):
	// admitted only by its own reviewed list, never as a relaxation.
	for _, list := range [][]string{RelaxationMigrations, RepositoryConnectionMigrations, RepositoryAllowlistMigrations, AppendOnlyGuardMigrations,
		ConnectPlanMigrations, DependencyDispositionMigrations, DispositionGuardMigrations, DispositionUnauthorizedMigrations} {
		if slices.Contains(list, "0105_repository_home.sql") {
			t.Fatal("repository home migration misclassified")
		}
	}
	if !slices.Equal(HomeMigrations, []string{catalog[len(catalog)-6].Filename}) || catalog[len(catalog)-6].Filename != "0105_repository_home.sql" {
		t.Fatal("repository home migration misclassified")
	}
	// 0106 adds the syntax gate's location columns and the
	// capture-format-failed stop reason (issue #1831): admitted only by its
	// own reviewed list, never as a relaxation.
	for _, list := range [][]string{RelaxationMigrations, ModelStopDiagnosticMigrations, NoChangeDiagnosticMigrations, HomeMigrations} {
		if slices.Contains(list, "0106_generation_syntax_gate.sql") {
			t.Fatal("syntax gate migration misclassified")
		}
	}
	if !slices.Equal(SyntaxGateMigrations, []string{catalog[len(catalog)-5].Filename}) || catalog[len(catalog)-5].Filename != "0106_generation_syntax_gate.sql" {
		t.Fatal("syntax gate migration misclassified")
	}
	// 0107 only admits one more model call stop (issue #1846): a relaxation.
	if !slices.Contains(RelaxationMigrations, "0107_model_stop_answer_truncated.sql") || catalog[len(catalog)-4].Filename != "0107_model_stop_answer_truncated.sql" {
		t.Fatal("model stop answer-truncated migration misclassified")
	}
	// 0108 only admits one more verification stop decision (issue #1852): a relaxation.
	if !slices.Contains(RelaxationMigrations, "0108_verification_window_decision.sql") || catalog[len(catalog)-3].Filename != "0108_verification_window_decision.sql" {
		t.Fatal("verification-window decision migration misclassified")
	}
	// 0109 only admits the review stop reasons response-policy-<rule> (issue #1856): a relaxation.
	if !slices.Contains(RelaxationMigrations, "0109_review_response_policy_stop.sql") || catalog[len(catalog)-2].Filename != "0109_review_response_policy_stop.sql" {
		t.Fatal("review response-policy stop migration misclassified")
	}
	// 0110 only admits the syntax location of exit codes 30 and 31 (issue #1865): a relaxation.
	if !slices.Contains(RelaxationMigrations, "0110_engine_budget_syntax_stop.sql") || catalog[len(catalog)-1].Filename != "0110_engine_budget_syntax_stop.sql" {
		t.Fatal("engine budget syntax stop migration misclassified")
	}
	changed := slices.Clone(catalog)
	changed[len(changed)-1].SHA256 = strings.Repeat("0", 64)
	if configurationSource(changed) {
		t.Fatal("a changed migration was admitted")
	}
}

func configurationFenceAt(t *testing.T, count int) {
	db, name, source := upgradeFenceFixture(t, count)
	ctx := context.Background()
	if _, err := db.Pool.Exec(browserBridgeHistory); err != nil {
		t.Fatal(err)
	}
	before := upgradeHistory(t, db)
	hold := func() error {
		return db.WithConfigurationUpgradeFence(ctx, name, source, func(ctx context.Context, f *UpgradeFence) error {
			writer, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			defer cancel()
			if _, err := db.Pool.ExecContext(writer, `UPDATE public.work_items SET status=status`); err == nil {
				t.Fatal("writer escaped")
			}
			return f.Check(ctx)
		})
	}
	if err := hold(); err != nil {
		t.Fatal("completed history refused", err)
	}
	if upgradeHistory(t, db) != before {
		t.Fatal("historical rows changed")
	}
	tables, err := repairScopedUpgradeFenceTables(source, false, false, true)
	if err != nil {
		t.Fatal(err)
	}
	// The tool journal is fenced only by a source that has it (42).
	if slices.Contains(tables, "tool_calls") != (count >= 42) {
		t.Fatal("tool journal fenced by a source without it", count)
	}
	if count >= 42 {
		// A finished or abandoned tool call is history; a started one is in flight.
		for state, admitted := range map[string]bool{"abandoned": true, "error": true, "started": false} {
			tx, err := db.Pool.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			finished := "clock_timestamp()"
			if state == "started" {
				finished = "NULL"
			}
			if _, err = tx.Exec(`INSERT INTO tool_calls(allocation_id,sequence,request_sha256,state,finished_at)
			SELECT id,1,repeat('a',64),$1,`+finished+` FROM model_allocations LIMIT 1`, state); err != nil {
				tx.Rollback()
				t.Fatal(state, err)
			}
			f := &UpgradeFence{tx: tx, source: source, tables: tables, configurationHistory: true}
			err = f.inspectHistory(ctx)
			tx.Rollback()
			if (err == nil) != admitted || (!admitted && !errors.Is(err, ErrUpgradeFenceHistory)) {
				t.Fatal("tool call", state, err)
			}
		}
	}
	// The external review journal is fenced only by a source that has it (43).
	if slices.Contains(tables, "external_review_rounds") != (count >= 43) || slices.Contains(tables, "external_review_replies") != (count >= 43) {
		t.Fatal("external review journal fenced by a source without it", count)
	}
	if count >= 43 {
		externalReviewFenceAt(t, db, source, tables)
	}
	// The external repair child ledger is fenced only by a source that has it (44).
	if slices.Contains(tables, "external_repair_executions") != (count >= 44) || slices.Contains(tables, "external_repair_model_budgets") != (count >= 44) {
		t.Fatal("external repair ledger fenced by a source without it", count)
	}
	if count >= 44 {
		externalRepairFenceAt(t, db, source, tables)
	}
	// The admission feedback journal is fenced only by a source that has it (45).
	if slices.Contains(tables, "admission_feedback") != (count >= 45) {
		t.Fatal("admission feedback journal fenced by a source without it", count)
	}
	if count >= 45 {
		admissionFeedbackFenceAt(t, db, source, tables)
	}
	// The verification failure record is inventoried only by a source that
	// has it (48), and a recorded summary is history, never in flight.
	if slices.Contains(tables, "verification_failures") != (count >= 48) {
		t.Fatal("verification failure record fenced by a source without it", count)
	}
	if count >= 48 {
		tx, err := db.Pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(`ALTER TABLE public.verification_failures RENAME TO configuration_original; CREATE TABLE public.verification_failures(fixture boolean); INSERT INTO public.verification_failures VALUES(true)`); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		f := &UpgradeFence{tx: tx, source: source, tables: tables, configurationHistory: true}
		err = f.inspectHistory(ctx)
		tx.Rollback()
		if err != nil {
			t.Fatal("recorded failure summary refused", err)
		}
	}
	// The verification repair ledger is fenced only by a source that has it (49).
	for _, table := range verificationRepairTables {
		if slices.Contains(tables, table) != (count >= 49) {
			t.Fatal("verification repair ledger fenced by a source without it", count, table)
		}
	}
	if count >= 49 {
		verificationRepairFenceAt(t, db, source, tables)
	}
	// The verification stop record is fenced only by a source that has it
	// (50); a recorded stop is history, never in-flight work.
	if slices.Contains(tables, "verification_stops") != (count >= 50) {
		t.Fatal("verification stop record fenced by a source without it", count)
	}
	// The delivery journal is fenced only by a source that has it (52).
	for _, table := range deliveryJournalTables {
		if slices.Contains(tables, table) != (count >= 52) {
			t.Fatal("delivery journal fenced by a source without it", count, table)
		}
	}
	// The quarantine clears are fenced only by a source that has them (64);
	// a clear is history, never in-flight work.
	if slices.Contains(tables, "delivery_quarantine_clears") != (count >= 64) {
		t.Fatal("delivery quarantine clears fenced by a source without them", count)
	}
	// The approvals are fenced only by a source that has them (65); an
	// approval is history, never in-flight work.
	if slices.Contains(tables, "delivery_approvals") != (count >= 65) {
		t.Fatal("delivery approvals fenced by a source without them", count)
	}
	// The drills are fenced only by a source that has them (66); an armed or
	// used drill is history, never in-flight work.
	for _, table := range []string{"delivery_drills", "delivery_drill_uses"} {
		if slices.Contains(tables, table) != (count >= 66) {
			t.Fatal("delivery drills fenced by a source without them", count, table)
		}
	}
	// The intake backoff resets are fenced only by a source that has them
	// (68); a reset is history, never in-flight work.
	if slices.Contains(tables, "intake_backoff_resets") != (count >= 68) {
		t.Fatal("intake backoff resets fenced by a source without them", count)
	}
	// The intake lane holds are fenced only by a source that has them (72);
	// a hold is not work.
	if slices.Contains(tables, "intake_lane_holds") != (count >= 72) {
		t.Fatal("intake lane holds fenced by a source without them", count)
	}
	// The stop feedback journal is fenced only by a source that has it (75).
	if slices.Contains(tables, "stop_feedback") != (count >= 75) {
		t.Fatal("stop feedback journal fenced by a source without it", count)
	}
	if count >= 75 {
		stopFeedbackFenceAt(t, db, source, tables)
	}
	// The repository readiness record and its feedback journal are fenced
	// only by a source that has them (78).
	if slices.Contains(tables, "repository_readiness") != (count >= 78) || slices.Contains(tables, "readiness_feedback") != (count >= 78) {
		t.Fatal("repository readiness fenced by a source without it", count)
	}
	// The stranded publication journal is fenced only by a source that has
	// it (84): a fresh supersession intent is in flight, a stranded row,
	// an old intent and a finished supersession are not.
	if slices.Contains(tables, "merge_strandings") != (count >= 84) {
		t.Fatal("stranded publication journal fenced by a source without it", count)
	}
	if count >= 84 {
		mergeStrandingFenceAt(t, db, source, tables)
	}
	// The review findings record is fenced only by a source that has it
	// (86); a recorded finding is history, never in-flight work.
	if slices.Contains(tables, "review_findings") != (count >= 86) {
		t.Fatal("review findings record fenced by a source without it", count)
	}
	// The repository connection record is fenced only by a source that has
	// it (92); a recorded connection change is history, never in-flight work.
	if slices.Contains(tables, "repository_connections") != (count >= 92) {
		t.Fatal("repository connection record fenced by a source without it", count)
	}
	// The repository allowlist chain is fenced only by a source that has it
	// (98); a recorded revision is history, never in-flight work.
	if slices.Contains(tables, "repository_allowlist_revisions") != (count >= 98) {
		t.Fatal("repository allowlist chain fenced by a source without it", count)
	}
	// The repository connect plans are fenced only by a source that has them
	// (101); a registered plan is history, never in-flight work.
	if slices.Contains(tables, "repository_connect_plans") != (count >= 101) {
		t.Fatal("repository connect plans fenced by a source without them", count)
	}
	// The dependency disposition record and its feedback journal are fenced
	// only by a source that has them (102).
	for _, table := range dependencyDispositionTables {
		if slices.Contains(tables, table) != (count >= 102) {
			t.Fatal("dependency disposition tables fenced by a source without them", count, table)
		}
	}
	// The home chain and set-home plans are fenced only by a source that has
	// them (105); a revision or plan is history, never in-flight work.
	if slices.Contains(tables, "repository_home_revisions") != (count >= 105) || slices.Contains(tables, "repository_home_plans") != (count >= 105) {
		t.Fatal("repository home records fenced by a source without them", count)
	}
	if count >= 52 {
		deliveryJournalFenceAt(t, db, source, tables)
	}
	history := append(append(slices.Clone(browserUpgradeTables), "review_feedback"), slices.DeleteFunc(slices.Clone(repairUpgradeTables), func(s string) bool { return s == "repair_model_budgets" })...)
	for _, table := range history {
		tx, err := db.Pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(`ALTER TABLE public.` + table + ` RENAME TO configuration_original; CREATE TABLE public.` + table + `(fixture boolean); INSERT INTO public.` + table + ` VALUES(true)`); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		f := &UpgradeFence{tx: tx, source: source, tables: tables, configurationHistory: true}
		if err = f.inspectHistory(ctx); err != nil {
			tx.Rollback()
			t.Fatal("completed history refused", table, err)
		}
		if err = tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
	for state, admitted := range map[string]bool{"stopped": true, "reserved": false, "active": false} {
		tx, err := db.Pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(`ALTER TABLE public.repair_model_budgets RENAME TO configuration_original; CREATE TABLE public.repair_model_budgets(state text); INSERT INTO public.repair_model_budgets VALUES('` + state + `')`); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		f := &UpgradeFence{tx: tx, source: source, tables: tables, configurationHistory: true}
		err = f.inspectHistory(ctx)
		tx.Rollback()
		if (err == nil) != admitted || (!admitted && !errors.Is(err, ErrUpgradeFenceHistory)) {
			t.Fatal("repair budget", state, err)
		}
	}
	// A terminal ambiguous model call (never replayed) is history; a started
	// call is in flight.
	for state, admitted := range map[string]bool{"ambiguous": true, "stopped": true, "started": false, "reserved": false} {
		tx, err := db.Pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(`INSERT INTO model_calls(allocation_id,sequence,request_sha256,input_bytes,response_limit,expires_at,state)
			SELECT id,1,repeat('a',64),1,1,clock_timestamp()-interval '1 hour',$1 FROM model_allocations LIMIT 1`, state); err != nil {
			tx.Rollback()
			t.Fatal(state, err)
		}
		f := &UpgradeFence{tx: tx, source: source, tables: tables, configurationHistory: true}
		err = f.inspectHistory(ctx)
		tx.Rollback()
		if (err == nil) != admitted || (!admitted && !errors.Is(err, ErrUpgradeFenceHistory)) {
			t.Fatal("model call", state, err)
		}
	}
	// A call left started by a review that stopped, was cleaned up and whose
	// window expired can never be handed off: it is history, not in flight.
	{
		tx, err := db.Pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(`UPDATE review_model_calls SET state='started', response_digest=NULL, output_bytes=NULL, observation=NULL, handed_off_at=NULL`); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		f := &UpgradeFence{tx: tx, source: source, tables: tables, configurationHistory: true}
		err = f.inspectHistory(ctx)
		tx.Rollback()
		if err != nil {
			t.Fatal("terminal review call refused", err)
		}
	}
	const startedCall = `UPDATE review_model_calls SET state='started', response_digest=NULL, output_bytes=NULL, observation=NULL, handed_off_at=NULL;`
	for _, live := range []string{
		`UPDATE review_runs SET cleanup_state='pending'`,
		startedCall + `UPDATE review_runs SET expires_at=clock_timestamp()+interval '1 hour'`,
		// Also refused by the review_runs clause; kept as defense in depth.
		startedCall + `UPDATE review_runs SET cleanup_state='pending'`,
	} {
		tx, err := db.Pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(live); err != nil {
			tx.Rollback()
			t.Fatal(live, err)
		}
		f := &UpgradeFence{tx: tx, source: source, tables: tables, configurationHistory: true}
		if err = f.inspectHistory(ctx); !errors.Is(err, ErrUpgradeFenceHistory) {
			tx.Rollback()
			t.Fatal("in-flight work admitted", live, err)
		}
		if err = tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = db.Pool.Exec(`UPDATE review_runs SET cleanup_state='pending'`); err != nil {
		t.Fatal(err)
	}
	called := false
	if err = db.WithConfigurationUpgradeFence(ctx, name, source, func(context.Context, *UpgradeFence) error { called = true; return nil }); !errors.Is(err, ErrUpgradeFenceHistory) || called {
		t.Fatal("uncleaned review admitted", err)
	}
	if err = db.WithConfigurationUpgradeFence(ctx, name, source[:36], func(context.Context, *UpgradeFence) error { return nil }); err == nil || errors.Is(err, ErrUpgradeFenceHistory) {
		t.Fatal("configuration fence crossed a migration", err)
	}
}

// externalReviewFenceAt checks that finished external review rows are
// history and open ones (a planned round, a reply or resolution intent) are
// in flight.
func externalReviewFenceAt(t *testing.T, db *DB, source []MigrationIdentity, tables []string) {
	t.Helper()
	ctx := context.Background()
	// The fixture has no signed published record; inside each rolled-back
	// transaction the foreign key trigger is skipped (superuser test admin)
	// so the fence predicate is checked against real rows.
	publication := "publication-" + strings.Repeat("e", 64)
	for name, insert := range map[string]string{
		"planned": `INSERT INTO external_review_rounds(id,publication_id,round,lineage,lineage_sha256,items,feedback_sha256,deadline_at) VALUES('external-repair-'||repeat('a',64),$1,1,'{}',repeat('b',64),'[]',repeat('c',64),clock_timestamp()+interval '1 hour')`,
		"expired": `INSERT INTO external_review_rounds(id,publication_id,round,lineage,lineage_sha256,items,feedback_sha256,deadline_at,state,finished_at) VALUES('external-repair-'||repeat('a',64),$1,1,'{}',repeat('b',64),'[]',repeat('c',64),clock_timestamp()+interval '1 hour','expired',clock_timestamp())`,
		"intent":  `INSERT INTO external_review_replies(publication_id,thread_id,kind,code,body_sha256,resolve) VALUES($1,'PRRT_x','not-applicable','outdated',repeat('d',64),false)`,
		"sent":    `INSERT INTO external_review_replies(publication_id,thread_id,kind,code,body_sha256,resolve,state,finished_at) VALUES($1,'PRRT_x','not-applicable','outdated',repeat('d',64),false,'sent',clock_timestamp())`,
		// A sent reply whose resolution is still in intent is in flight.
		"resolve-intent": `INSERT INTO external_review_replies(publication_id,thread_id,kind,code,body_sha256,resolve,state,finished_at,resolve_state,resolve_started_at) VALUES($1,'PRRT_x','not-applicable','outdated',repeat('d',64),true,'sent',clock_timestamp(),'intent',clock_timestamp())`,
		// Swept or finished outcomes are history.
		"uncertain":     `INSERT INTO external_review_replies(publication_id,thread_id,kind,code,body_sha256,resolve,state,finished_at) VALUES($1,'PRRT_x','not-applicable','outdated',repeat('d',64),false,'uncertain',clock_timestamp())`,
		"resolve-swept": `INSERT INTO external_review_replies(publication_id,thread_id,kind,code,body_sha256,resolve,state,finished_at,resolve_state,resolve_started_at) VALUES($1,'PRRT_x','not-applicable','outdated',repeat('d',64),true,'sent',clock_timestamp(),'uncertain',clock_timestamp())`,
		"resolved":      `INSERT INTO external_review_replies(publication_id,thread_id,kind,code,body_sha256,resolve,state,finished_at,resolve_state,resolve_started_at) VALUES($1,'PRRT_x','not-applicable','outdated',repeat('d',64),true,'sent',clock_timestamp(),'resolved',clock_timestamp())`,
	} {
		tx, err := db.Pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(`SET LOCAL session_replication_role = replica`); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if _, err = tx.Exec(insert, publication); err != nil {
			tx.Rollback()
			t.Fatal(name, err)
		}
		f := &UpgradeFence{tx: tx, source: source, tables: tables, configurationHistory: true}
		err = f.inspectHistory(ctx)
		tx.Rollback()
		admitted := name == "expired" || name == "sent" || name == "uncertain" || name == "resolve-swept" || name == "resolved"
		if (err == nil) != admitted || (!admitted && !errors.Is(err, ErrUpgradeFenceHistory)) {
			t.Fatal("external review row", name, err)
		}
	}
}

// externalRepairFenceAt checks that a reserved or active external repair
// allowance is in flight and a stopped one is history.
func externalRepairFenceAt(t *testing.T, db *DB, source []MigrationIdentity, tables []string) {
	t.Helper()
	ctx := context.Background()
	for state, admitted := range map[string]bool{"stopped": true, "reserved": false, "active": false} {
		tx, err := db.Pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(`SET LOCAL session_replication_role = replica`); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if _, err = tx.Exec(`INSERT INTO external_repair_model_budgets(allocation_id,work_item_uuid,max_calls,max_input_bytes,max_output_bytes,response_limit,expires_at,state)
 VALUES(gen_random_uuid(),gen_random_uuid(),1,1,1,1,clock_timestamp()+interval '1 hour',$1)`, state); err != nil {
			tx.Rollback()
			t.Fatal(state, err)
		}
		f := &UpgradeFence{tx: tx, source: source, tables: tables, configurationHistory: true}
		err = f.inspectHistory(ctx)
		tx.Rollback()
		if (err == nil) != admitted || (!admitted && !errors.Is(err, ErrUpgradeFenceHistory)) {
			t.Fatal("external repair allowance", state, err)
		}
	}
}

// admissionFeedbackFenceAt checks that a send in intent is in flight and that
// pending and finished feedback rows are history.
func admissionFeedbackFenceAt(t *testing.T, db *DB, source []MigrationIdentity, tables []string) {
	t.Helper()
	ctx := context.Background()
	// A stale intent (older than AdmissionFeedbackIntentAge) is past any live
	// send and does not block an upgrade, even with the feature disabled.
	for state, admitted := range map[string]bool{"pending": true, "sent": true, "uncertain": true, "superseded": true, "intent": false, "stale-intent": true} {
		tx, err := db.Pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		started, finished, comment := "NULL", "NULL", "NULL"
		if state != "pending" && state != "superseded" {
			started = "clock_timestamp()"
		}
		row := state
		if state == "stale-intent" {
			row, started = "intent", "clock_timestamp()-interval '11 minutes'"
		}
		if row != "pending" && row != "intent" {
			finished = "clock_timestamp()"
		}
		if state == "sent" {
			comment = "1"
		}
		if _, err = tx.Exec(`INSERT INTO admission_feedback(repository,issue_number,revision,generation,decision,codes,reasons,state,started_at,finished_at,comment_id)
 VALUES('o/r',1,repeat('a',64),1,'needs-clarification','acceptance-criteria-missing','["r"]',$1,`+started+`,`+finished+`,`+comment+`)`, row); err != nil {
			tx.Rollback()
			t.Fatal(state, err)
		}
		f := &UpgradeFence{tx: tx, source: source, tables: tables, configurationHistory: true}
		err = f.inspectHistory(ctx)
		tx.Rollback()
		if (err == nil) != admitted || (!admitted && !errors.Is(err, ErrUpgradeFenceHistory)) {
			t.Fatal("admission feedback row", state, err)
		}
	}
}

// stopFeedbackFenceAt checks that only a recent stop feedback intent is in
// flight: pending, finished and stale intent rows are history (#1327).
func stopFeedbackFenceAt(t *testing.T, db *DB, source []MigrationIdentity, tables []string) {
	t.Helper()
	ctx := context.Background()
	for state, admitted := range map[string]bool{"pending": true, "sent": true, "uncertain": true, "superseded": true, "intent": false, "stale-intent": true} {
		tx, err := db.Pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		started, finished, comment := "NULL", "NULL", "NULL"
		if state != "pending" && state != "superseded" {
			started = "clock_timestamp()"
		}
		row := state
		if state == "stale-intent" {
			row, started = "intent", "clock_timestamp()-interval '11 minutes'"
		}
		if row != "pending" && row != "intent" {
			finished = "clock_timestamp()"
		}
		if state == "sent" {
			comment = "1"
		}
		if _, err = tx.Exec(`INSERT INTO stop_feedback(repository,issue_number,work_item_uuid,attempt,intake_generation,stage,stop,stopped_at,state,started_at,finished_at,comment_id)
 VALUES('o/r',1,'8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b',1,1,'generation','generation-no-change',clock_timestamp(),$1,`+started+`,`+finished+`,`+comment+`)`, row); err != nil {
			tx.Rollback()
			t.Fatal(state, err)
		}
		f := &UpgradeFence{tx: tx, source: source, tables: tables, configurationHistory: true}
		err = f.inspectHistory(ctx)
		tx.Rollback()
		if (err == nil) != admitted || (!admitted && !errors.Is(err, ErrUpgradeFenceHistory)) {
			t.Fatal("stop feedback row", state, err)
		}
	}
	// A superseding note send (issue #1744) is fenced by the same rule on a
	// source that has the note columns (97).
	var notes bool
	if err := db.Pool.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_attribute WHERE attrelid='public.stop_feedback'::regclass AND attname='note_state' AND NOT attisdropped)`).Scan(&notes); err != nil {
		t.Fatal(err)
	}
	if notes != (len(source) >= 97) {
		t.Fatal("note columns on source", len(source), notes)
	}
	if !notes {
		return
	}
	for state, admitted := range map[string]bool{"pending": true, "sent": true, "uncertain": true, "superseded": true, "intent": false, "stale-intent": true} {
		tx, err := db.Pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		started, finished, comment := "NULL", "NULL", "NULL"
		if state != "pending" && state != "superseded" {
			started = "clock_timestamp()"
		}
		row := state
		if state == "stale-intent" {
			row, started = "intent", "clock_timestamp()-interval '11 minutes'"
		}
		if row != "pending" && row != "intent" {
			finished = "clock_timestamp()"
		}
		if state == "sent" {
			comment = "2"
		}
		if _, err = tx.Exec(`INSERT INTO stop_feedback(repository,issue_number,work_item_uuid,attempt,intake_generation,stage,stop,stopped_at,state,started_at,finished_at,comment_id,
  note_state,note_pull_request,note_created_at,note_started_at,note_finished_at,note_comment_id)
 VALUES('o/r',1,'8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b',1,1,'generation','generation-no-change',clock_timestamp(),'sent',clock_timestamp(),clock_timestamp(),1,
  $1,7,clock_timestamp(),`+started+`,`+finished+`,`+comment+`)`, row); err != nil {
			tx.Rollback()
			t.Fatal(state, err)
		}
		f := &UpgradeFence{tx: tx, source: source, tables: tables, configurationHistory: true}
		err = f.inspectHistory(ctx)
		tx.Rollback()
		if (err == nil) != admitted || (!admitted && !errors.Is(err, ErrUpgradeFenceHistory)) {
			t.Fatal("stop feedback note", state, err)
		}
	}
}

// mergeStrandingFenceAt checks that a fresh supersession intent is in
// flight, and that a stranded row, an intent older than
// SupersessionIntentAge and a finished supersession are history.
func mergeStrandingFenceAt(t *testing.T, db *DB, source []MigrationIdentity, tables []string) {
	t.Helper()
	ctx := context.Background()
	for state, admitted := range map[string]bool{"stranded": true, "superseded": true, "merged": true, "uncertain": true, "intent": false, "stale-intent": true} {
		tx, err := db.Pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		// The fixture has no publication; the foreign key trigger is skipped
		// inside the rolled-back transaction (superuser test admin).
		if _, err = tx.Exec(`SET LOCAL session_replication_role = replica`); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		started, finished := "clock_timestamp()", "NULL"
		row := state
		switch state {
		case "stranded":
			started = "NULL"
		case "stale-intent":
			row, started = "intent", "clock_timestamp()-interval '11 minutes'"
		case "intent":
		default:
			finished = "clock_timestamp()"
		}
		if _, err = tx.Exec(`INSERT INTO merge_strandings(publication_id,repository,issue_number,generation,pull_request,branch,reason,state,first_observed_at,observed_at,started_at,finished_at)
 VALUES('publication-`+strings.Repeat("a", 64)+`','o/r',3,1,7,'ai-sdlc/issue-3-`+strings.Repeat("b", 32)+`','review-configuration',$1,clock_timestamp()-interval '1 hour',clock_timestamp(),`+started+`,`+finished+`)`, row); err != nil {
			tx.Rollback()
			t.Fatal(state, err)
		}
		f := &UpgradeFence{tx: tx, source: source, tables: tables, configurationHistory: true}
		err = f.inspectHistory(ctx)
		tx.Rollback()
		if (err == nil) != admitted || (!admitted && !errors.Is(err, ErrUpgradeFenceHistory)) {
			t.Fatal("stranded publication row", state, err)
		}
	}
}

// deliveryJournalFenceAt checks that a claimed delivery run is in flight and
// that queued and finished runs (and their effects) are history.
func deliveryJournalFenceAt(t *testing.T, db *DB, source []MigrationIdentity, tables []string) {
	t.Helper()
	ctx := context.Background()
	for state, admitted := range map[string]bool{"queued": true, "succeeded": true, "stopped": true, "quarantined": true, "claimed": false} {
		tx, err := db.Pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		// The fixture has no signed merged record; the foreign key trigger is
		// skipped inside the rolled-back transaction (superuser test admin).
		if _, err = tx.Exec(`SET LOCAL session_replication_role = replica`); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		token, until, finished, reason := "NULL", "NULL", "NULL", "''"
		switch state {
		case "claimed":
			token, until = "gen_random_uuid()", "clock_timestamp()+interval '1 minute'"
		case "succeeded":
			token, until, finished = "gen_random_uuid()", "clock_timestamp()", "clock_timestamp()"
		case "stopped":
			finished, reason = "clock_timestamp()", "'superseded'"
		case "quarantined":
			token, until, finished, reason = "gen_random_uuid()", "clock_timestamp()", "clock_timestamp()", "'uncertain'"
		}
		stage := "build"
		if state == "succeeded" {
			stage = "production-verify"
		}
		if _, err = tx.Exec(`INSERT INTO delivery_runs(id,merge_id,module,repository,issue_number,source_sha,merge_record_sha256,merged_at,state,stage,reason,claim_token,claim_until,finished_at)
 VALUES('delivery-'||repeat('a',64),'merge-'||repeat('b',64),'rest-villains','o/r',1,repeat('c',40),repeat('d',64),clock_timestamp(),$1,$2,`+reason+`,`+token+`,`+until+`,`+finished+`)`, state, stage); err != nil {
			tx.Rollback()
			t.Fatal(state, err)
		}
		f := &UpgradeFence{tx: tx, source: source, tables: tables, configurationHistory: true}
		err = f.inspectHistory(ctx)
		tx.Rollback()
		if (err == nil) != admitted || (!admitted && !errors.Is(err, ErrUpgradeFenceHistory)) {
			t.Fatal("delivery run", state, err)
		}
	}
}
