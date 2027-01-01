package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

var ErrUpgradeFence = errors.New("runtime upgrade fence denied")

// ErrUpgradeFenceHistory is emitted only after a successful SQL observation
// proves the reviewed history predicate false. It never classifies I/O errors.
var ErrUpgradeFenceHistory = fmt.Errorf("%w: history predicate rejected", ErrUpgradeFence)

//go:embed reviewer_upgrade_history.sql
var reviewerUpgradeHistory string

//go:embed review_feedback_upgrade_history.sql
var reviewFeedbackUpgradeHistory string

//go:embed configuration_upgrade_in_flight.sql
var configurationUpgradeInFlight string

// UpgradeFence exists only during its original bounded transaction. It grants
// no delivery, migration or rollback authority. Call Check immediately before
// and after each original-identity-bound administrative Kubernetes operation.
type UpgradeFence struct {
	checkPermit     chan struct{}
	tx              *sql.Tx
	tables          []string
	relationIDs     string
	database        string
	source          []MigrationIdentity
	deadline        time.Time
	reviewerHistory bool
	feedbackHistory bool
	repairHistory   bool
	// configurationHistory admits all completed history of the exact current
	// catalog and rejects only in-flight work (no migration exists).
	configurationHistory bool
}

// This reviewed bridge covers schemas 0033 and 0034, before any candidate or
// downstream external delivery history. Additional schemas/states need their
// own compatibility and recovery proof; no history is deleted to qualify.
var browserUpgradeTables = []string{"deployment_browser_cleanups", "deployment_browser_evidence", "deployment_browser_intents", "deployment_browser_pods", "deployment_browser_sends"}
var repairUpgradeTables = []string{"execution_repairs", "repair_model_budgets", "review_repair_handoffs", "review_repair_stops"}

// RelaxationMigrations only relax constraints or add inert SELECT policies
// for the optional flow console observer: they add no table, column, role,
// grant or row, so a configuration upgrade may apply them on top of the
// catalog it fences (a source missing them is admitted, and the upgrade's
// own migrator job applies them). A policy naming the observer admits
// nothing until role provisioning creates that role and grants its columns.
// 0040 narrows the merge request uniqueness to requests that may have sent
// (a partial unique index replacing the full one) and admits the not-sent
// reason. 0041 widens the executor source and export size checks to the
// larger workspace bundle bound. Every other migration needs its own bridge
// (see ToolJournalMigrations for the one additive table it admits). 0047
// adds the observer's inert SELECT policies on the tool call and external
// review journals, exactly as 0039 did for the earlier ones. 0053 widens the
// model allocation, call sequence and repair allowance checks to the 48-call
// cap (#968). 0054 admits the required-check-failed merge reason (issue
// #964), as 0040 admitted not-sent. 0057 admits the review-budget-exhausted
// review stop reason (issue #978) the same way. 0058 admits the publication
// scope refusals (issue #982): two verification decisions and failure and
// repair feedback reasons, and four publication stop reasons. 0059 admits the
// named candidate capture refusals as execution stop reasons (issue #984).
// 0060 widens the same model allocation, call sequence and repair allowance
// checks to the 64-call cap, and the generation trace check to 64 steps
// (#1003). 0061 replaces the publication effect primary key by a partial
// unique index over the rows that are not known unsent (issue #1013), as
// 0040 did for merge requests: it admits every row set the key admitted, and
// replaces the receipt check (a receipt required an acknowledged effect) to
// admit a receipt on a known-unsent row (the lookup's absence record).
// 0062 admits the delivery dependency refresh effect kinds, diagnostics and
// run reasons (issue #1041), as 0054 admitted a merge reason. 0063 admits the
// delivery soak effect kind, its diagnostics and the rollback causes they
// answer (issue #1049), the same way. 0067 admits the already-satisfied
// verification decision (issue #1100), as 0058 admitted two decisions.
// 0069 admits the candidate-dependencies-unavailable decision on an
// uncertain verification stop record (issue #1092): one more check value,
// and the stop record's writer policy admits that value on an uncertain stop
// besides every row it admitted before. 0070 admits the timeout state of a
// generator tool call (issue #1194), one more check value, as 0054 admitted
// a merge reason. 0071 admits the base-moved publication stop reason (issue
// #1265), one more check value, as 0058 admitted four. 0073 admits the
// policy-frozen delivery run reason (issue #1055), as 0062 admitted delivery
// reasons. 0074 admits the verification-timeout and
// verification-out-of-memory decisions on an uncertain verification stop
// record (issue #1303), exactly as 0069 admitted
// candidate-dependencies-unavailable. 0077 admits the criterion-conflict
// review stop reason (issue #1022), as 0057 admitted
// review-budget-exhausted, and the review stage and criterion-conflict stop
// of the stop feedback journal, with a check pairing the two that every row
// the replaced checks admitted satisfies. A source missing 0077 may also miss
// 0075 and 0076: the migrator applies them, in order. 0080 admits the
// required-check-infra-retry merge reason (issue #1358), as 0054 admitted required-check-failed, and replaces the merge
// request uniqueness index of 0040 by one over fewer rows (a retry record is
// left out), as 0040 replaced the full key. A source missing 0080 may also
// miss 0078 and 0079: the migrator applies them, in order.
// 0081 admits the module-mismatch verification decision (issue #1353):
// one more value in the stop record's decision check, the failure record's
// and repair feedback row's reason checks and the stop feedback journal's
// stop check, as 0058 and 0077 admitted theirs.
// 0085 adds the flow console observer's held-decision helper (issue #1384):
// one SECURITY DEFINER function returning the admission decision of an
// intake hold's held revision, revoked from PUBLIC. Like 0039's policies it
// admits nothing until role provisioning grants the observer EXECUTE, and it
// adds no table, column, role, grant or row; no history changes meaning.
// 0087 admits the CI-failure check item IDs (CHECK_ and 24 hex digits, issue
// #964) in the candidate's external review declaration check of 0046, as
// 0058 admitted more values: every declaration the replaced check admitted
// still satisfies it, and the bound (at most 10 IDs) is unchanged. A source
// missing 0087 may also miss 0086 and 0085: the migrator applies them, in order.
// 0088 adds the release manager's SELECT-only stop feedback policy on the
// verification repair hand-offs (issue #1552). Like 0047's policies it
// admits nothing until role provisioning grants the columns, and it adds no
// table, column, role, grant or row; no history changes meaning.
// 0090 admits the non-required-check-infra-failure and
// non-required-check-failed merge reasons (issues #1502 and #1589), as 0054
// admitted required-check-failed: two more values in the reason check, which
// the uniqueness index of 0080 already counts as attempts.
// 0093 admits the model stop reasons of a review stopped by its model
// provider (model-provider, model-provider-rate-limited,
// model-provider-request-too-large, model-deadline; issue #1650), as 0057
// admitted review-budget-exhausted, and the review-stopped stop of the stop
// feedback journal with its review pairing, as 0077 and 0086 admitted theirs.
// A source missing 0093 may also miss 0092 and 0091: the migrator applies them, in
// order.
// 0095 admits the engine self-report reason stopped-before-exit (issue
// #1702): one more value in execution_engine_metrics' reason check, and its
// consistency check admits a row without a record for it, pinned to no runs,
// no counts and the unknown agreement; no existing row has the reason. A
// source missing 0095 may also miss 0094: the migrator applies them, in order.
// 0096 admits the model call stop gateway (issue #1747): one more value in
// execution_failures' model_stop check; no existing row has it. A source
// missing 0096 may also miss 0095 and 0094: the migrator applies them, in
// order.
// 0099 admits the unbound repository connection state (issue #1757): one
// more value in repository_connections' state check; no existing row has it
// and every row the replaced check admitted satisfies it. Only the
// maintenance identity writes the table (store.UnbindRepository), under the
// maintenance lock the fence also takes, so an unbound record is never in
// flight, and no component role reads it. A source missing 0099 may also
// miss 0098, 0097, 0096, 0095 and 0094: the migrator applies them, in order.
// 0107 admits the model call stop answer-truncated (issue #1846): one more
// value in execution_failures' model_stop check; no existing row has it and
// every row the replaced check admitted satisfies it. 0108 admits the
// verification stop decision verification-window (issue #1852), exactly as
// 0074 admitted the run kill decisions: one more value in the stop record's
// decision check and its writer policy's uncertain-stop list. 0109 admits the
// review stop reasons response-policy-<rule> (issue #1856), exactly as 0093
// admitted the model stop reasons: more values in the review reason check.
// 0110 admits the syntax location for the launcher budgets' syntax-refused
// exit codes 30 and 31 (issue #1865): more values in the syntax check.
// 0111 admits the candidate-analysis repair (issue #1872): one more value in
// the failure record's and the repair feedback row's reason checks, which
// may carry a summary like candidate-failed.
var RelaxationMigrations = []string{"0038_generic_publication_scope.sql", "0039_flow_console_reader.sql", "0040_merge_retry_before_send.sql", "0041_large_workspace_bounds.sql", "0047_flow_console_work_reader.sql", "0053_model_call_cap_48.sql", "0054_merge_required_check_failed.sql", "0057_review_budget_exhausted.sql", "0058_publication_scope_refusals.sql", "0059_capture_refusal_reasons.sql", "0060_model_call_cap_64.sql", "0061_publication_lookup_retry.sql", "0062_delivery_dependency_refresh.sql", "0063_delivery_production_soak.sql", "0067_already_satisfied_decision.sql", "0069_infrastructure_stop_decision.sql", "0070_tool_call_timeout.sql", "0071_publication_base_moved.sql", "0073_delivery_policy_frozen.sql", "0074_verification_kill_stop_decisions.sql", "0077_review_criterion_conflict.sql", "0080_required_check_infra_retry.sql", "0081_module_mismatch_decision.sql", "0085_flow_console_held_decision.sql", "0087_ci_failure_check_items.sql", "0088_stop_feedback_terminal_verification.sql", "0090_merge_non_required_check_stop.sql", "0093_review_model_stop.sql", "0095_engine_metrics_stopped_before_exit.sql", "0096_model_stop_gateway.sql", "0099_repository_connection_unbound.sql", "0107_model_stop_answer_truncated.sql", "0108_verification_window_decision.sql", "0109_review_response_policy_stop.sql", "0110_engine_budget_syntax_stop.sql", "0111_candidate_analysis_repair.sql"}

// ToolJournalMigrations is NOT a relaxation: 0042 adds the tool_calls table,
// its owner policy and (through role provisioning) worker grants. It is the
// one additive migration the configuration fence also admits as missing, by
// this reviewed argument rather than by the relaxation rule:
//   - the table is created empty and no migration fills it; only a generator
//     tool call of a claimed execution writes a row (BeginToolCall requires
//     the claim), so no historical record gains or loses meaning;
//   - the configuration fence already refuses every claimed or uncleaned
//     execution and every open model budget or call of the source, so no
//     generation that could have wanted a journal row is in flight across
//     the upgrade;
//   - a source without 0042 has no tool_calls table: the fence locks and
//     inventories only the source tables (tool_calls is excluded below for
//     sources older than 42), and the upgrade's own migrator Job creates it.
//
// A source of 42 is the current catalog and fences tool_calls too; a started
// tool call is then in-flight work. A later additive table needs its own
// review: this list is not a general admission rule for new tables.
var ToolJournalMigrations = []string{"0042_generator_tool_calls.sql"}

// ExternalReviewMigrations is NOT a relaxation either: 0043 adds the
// external_review_rounds and external_review_replies tables, their owner
// policies and (through role provisioning) release-manager grants. The
// configuration fence admits a source missing it by the same kind of reviewed
// argument as the tool journal:
//   - both tables are created empty and no migration fills them; only the
//     release manager writes them, and only when the installation enables
//     external review repair, so no historical record gains or loses
//     meaning;
//   - a source without 0043 has no such tables: the fence locks and
//     inventories only the source tables (they are excluded below for
//     sources older than 43), and the upgrade's own migrator Job creates
//     them;
//   - on a source that has them, an open round (planned) or a reply or
//     resolution whose outcome is not recorded yet (intent) is in-flight
//     work that the fence refuses.
//
// 0044 extends the same journal for the derivation and the push, by the same
// argument:
//   - external_repair_executions and external_repair_model_budgets are
//     created empty and only the orchestrator (derivation) and the worker
//     (the child's model allowance) of an enabled installation write them;
//     a source older than 44 has neither, and the fence excludes them;
//   - the columns 0044 adds to external_review_rounds default to "not handed
//     off, no result", which every existing round is: no earlier release
//     derives or pushes a round;
//   - the comment ID 0044 adds to external_review_replies defaults to none,
//     so an existing reply vouches for no comment (a thread with ai-sdlc's
//     earlier reply is then treated as a person's, the safe direction);
//   - the publication effect kind check is widened by "republish", a kind no
//     earlier release writes;
//   - on a source that has them, a child allowance still reserved or active
//     is in-flight work that the fence refuses (with the planned round that
//     holds it).
//
// 0046 records per-item addressing with the child's candidate, by the same
// argument:
//   - the two columns it adds to execution_candidates (the round's items and
//     the declared item IDs) are NULL for every existing candidate, which is
//     what such a candidate is: no earlier release records a declaration,
//     and only an enabled installation derives a child that writes one;
//   - it adds no table, role or grant (the worker's existing insert, and the
//     verifier's and release manager's existing reads, cover the columns);
//   - a captured child of a source without 0046 has no declaration, so its
//     review is refused and none of its items is ever resolved (the safe
//     direction); its planned round is in-flight work the fence refuses
//     anyway.
var ExternalReviewMigrations = []string{"0043_external_review.sql", "0044_external_review_repair.sql", "0046_external_review_declaration.sql"}

// AdmissionFeedbackMigrations is NOT a relaxation either: 0045 adds the
// admission_feedback journal, its owner policies and (through role
// provisioning, only when admission feedback is enabled) admission controller
// and release manager grants. The configuration fence admits a source missing
// it by the same reviewed argument as the external review journal:
//   - the table is created empty and no migration fills it; only an
//     installation that enables admission feedback writes it, so no
//     historical record gains or loses meaning;
//   - a source without 0045 has no such table: the fence locks and
//     inventories only the source tables (it is excluded below for sources
//     older than 45), and the upgrade's own migrator Job creates it;
//   - on a source that has it, a send whose outcome is not recorded yet
//     (intent, started within AdmissionFeedbackIntentAge) is in-flight work
//     that the fence refuses. An older intent is past any live send and is
//     history (uncertain once swept), so a feature disabled after a crash
//     never blocks upgrades. A pending row is not in flight either: nothing
//     was sent, and the restarted release manager sends it only while it is
//     still current.
var AdmissionFeedbackMigrations = []string{"0045_admission_feedback.sql"}

// VerificationFailureMigrations is NOT a relaxation either: 0048 adds the
// verification_failures record, its owner policies and the verifier's
// insert-only grant. The configuration fence admits a source missing it by
// the same reviewed argument as the admission feedback journal:
//   - the table is created empty and no migration fills it; only an
//     installation that enables verification failure summaries writes it,
//     in the transaction that records a refusal, so no historical record
//     gains or loses meaning;
//   - a row is immutable and describes a finished (failed) verification, so
//     no row is ever in-flight work;
//   - a source without 0048 has no such table: the fence locks and
//     inventories only the source tables (it is excluded below for sources
//     older than 48), and the upgrade's own migrator Job creates it.
var VerificationFailureMigrations = []string{"0048_verification_failure.sql"}

// VerificationRepairMigrations is NOT a relaxation either: 0049 adds the
// verification repair ledger (verification_refusals, decisions, stops and
// the child's filtered summary), its owner policies, the orchestrator's read
// policy on verification_failures and (through role provisioning, only when
// the installation enables verification repair) its grants. The
// configuration fence admits a source missing it by the same kind of
// reviewed argument as the external review repair journal:
//   - the four tables are created empty and no migration fills them; only an
//     installation that enables verification repair writes them, so no
//     historical record gains or loses meaning;
//   - execution_repairs.parent_review_id becomes nullable and gains
//     parent_verification_id with an exactly-one-parent check: every existing
//     row names its review and no verification, which is what it is (no
//     earlier release derives a verification repair), so no row changes
//     meaning and every existing reader of review lineage is unchanged;
//   - verification_failures gains a unique binding over columns it already
//     has (its primary key is part of it, so no row can violate it);
//   - a source without 0049 has no such tables: the fence locks and
//     inventories only the source tables (they are excluded below for
//     sources older than 49), and the upgrade's own migrator Job creates
//     them;
//   - on a source that has them, a live refusal without a decision, or a
//     live forwarded repair whose child is not derived yet and has no stop,
//     is in-flight work that the fence refuses (a reserved or active child
//     allowance is already refused through repair_model_budgets).
//
// 0055 extends the same ledger to missing-tests refusals (#975), by the same
// argument:
//   - the reason checks of verification_failures and the new
//     verification_repair_feedback.reason admit "no-test-change" and
//     "no-failing-test", reasons no earlier release records;
//   - the reason column defaults to "candidate-failed", which every existing
//     feedback row is (no earlier release derives another kind), so no row
//     changes meaning; an earlier orchestrator's insert without the column
//     still records a "candidate-failed" child;
//   - verification_failures gains a unique binding over columns it already
//     has (its primary key is part of it, so no row can violate it), which
//     the feedback's new foreign key references;
//   - it adds no table or role, and its only grant change (the
//     orchestrator's insert of the reason column) is provisioned only when
//     the installation enables verification repair;
//   - in-flight refusals and forwarded repairs are refused exactly as for
//     0049.
var VerificationRepairMigrations = []string{"0049_verification_repair.sql", "0055_verification_repair_missing_tests.sql"}

// VerificationStopMigrations is NOT a relaxation either: 0050 adds the
// verification_stops record (when the verifier stopped a claimed
// verification and, for a decision refusal, the enumerated decide reason),
// its owner policies, the observer's inert SELECT policy and (through role
// provisioning) the verifier's insert-only grant. The configuration fence
// admits a source missing it by the same reviewed argument as the
// verification failure record:
//   - the table is created empty and no migration fills it; the verifier
//     writes a row only in the transaction that stops a claimed request, so
//     no historical record gains or loses meaning (a stop without a row reads
//     as before, from the request's recorded times);
//   - a row is immutable and describes a finished (failed) verification, so
//     no row is ever in-flight work (a claimed request already is, and the
//     fence refuses it);
//   - a source without 0050 has no such table: the fence locks and
//     inventories only the source tables (it is excluded below for sources
//     older than 50), and the upgrade's own migrator Job creates it.
//
// 0051 extends the same record: it only narrows the verifier's INSERT
// policy to the transaction that wrote the request's failed state (the stop
// itself), which is how the verifier already records it. It adds no table,
// column, grant or row, so the same argument admits a source missing it.
var VerificationStopMigrations = []string{"0050_verification_stops.sql", "0051_verification_stop_writer.sql"}

// DeliveryJournalMigrations is NOT a relaxation either: 0052 adds the
// delivery journal (delivery_runs, delivery_effects), its owner policies, the
// delivery controller's read policies on the merge history and the observer's
// inert SELECT policies, and (through role provisioning, only when the
// installation enables delivery) the delivery controller's grants. The
// configuration fence admits a source missing it by the same reviewed
// argument as the verification stop record:
//   - both tables are created empty and no migration fills them; only an
//     installation that enables delivery writes them, so no historical
//     record gains or loses meaning;
//   - the read policies it adds on merged_records, merge_requests,
//     publication_requests, execution_candidates and external_review_rounds
//     name a role that holds no grant until role provisioning creates it;
//   - a source without 0052 has no such tables: the fence locks and
//     inventories only the source tables (they are excluded below for
//     sources older than 52), and the upgrade's own migrator Job creates
//     them;
//   - on a source that has them, a claimed run (a build, rollout, smoke check
//     or rollback in progress) is in-flight work that the fence refuses; a
//     queued run has sent nothing and waits, and a finished run is history.
var DeliveryJournalMigrations = []string{"0052_delivery_journal.sql"}

// GenerationTraceMigrations is NOT a relaxation either: 0056 adds the
// generation_trace column to execution_candidates (issue #974), the bounded,
// content-free step trace of a captured candidate's generation. The
// configuration fence admits a source missing it by the same reviewed
// argument as 0046, which added columns to the same table:
//   - the column is NULL for every existing candidate, which is what such a
//     candidate is: no earlier release records a trace, and a candidate
//     without one reads as before everywhere;
//   - it is evaluation data only: verification, review, publication and
//     merge never read it, so no decision changes meaning;
//   - it adds no table, role or grant (the worker's existing insert covers
//     it, and role provisioning grants the observer the column), so the
//     fence locks and inventories the same tables;
//   - a candidate captured across the upgrade is in-flight work the fence
//     already refuses (a claimed execution).
var GenerationTraceMigrations = []string{"0056_generation_trace.sql"}

// DeliveryQuarantineMigrations is NOT a relaxation either: 0064 adds the
// delivery_quarantine_clears record (an operator's clear of a quarantined
// delivery run, issue #1069), its owner policies, the observer's inert SELECT
// policy and (through role provisioning, only when the installation enables
// delivery) the delivery controller's insert-only grant. The configuration
// fence admits a source missing it by the same reviewed argument as the
// verification stop record:
//   - the table is created empty and no migration fills it; only the
//     delivery controller's clear-quarantine subcommand, run by an operator,
//     writes a row, so no historical record gains or loses meaning;
//   - a row is immutable and describes a finished (quarantined) run, so no
//     row is ever in-flight work (a claimed run already is, and the fence
//     refuses it);
//   - a source without 0064 has no such table: the fence locks and
//     inventories only the source tables (it is excluded below for sources
//     older than 64), and the upgrade's own migrator Job creates it.
//
// The delivery controller of the upgraded release starts honoring
// quarantines when it starts: a module whose newest quarantine has no later
// succeeded run is held until an operator clears it (see
// docs/operations/delivery-controller.md).
var DeliveryQuarantineMigrations = []string{"0064_delivery_quarantine_clears.sql"}

// DeliveryApprovalMigrations is NOT a relaxation either: 0065 adds the
// optional approval gate before the production patch (issue #1077): the run
// state awaiting-approval, the approval effect kind, the approval-expired
// reason and diagnostic, the delivery_approvals record (an operator's
// approval of a held run) with its owner policies, and it replaces the run
// lifecycle function and the run progress and effect intent and outcome
// policies, plus (through role provisioning, only when the installation
// enables delivery) the delivery controller's insert-only grant. The
// configuration fence admits a source missing it by the same reviewed
// argument as the quarantine clears:
//   - every existing row keeps its meaning: a source without 0065 has no run
//     awaiting approval and no approval effect, the relaxed checks admit
//     every existing value, and the replaced function and policies only add
//     rules for the new state and kind;
//   - the table is created empty and no migration fills it; only the
//     delivery controller's approve-delivery subcommand, run by an operator,
//     writes a row, and a row is immutable;
//   - a held run sent nothing to production and holds no claim, like a
//     queued run, so it is not in-flight work; a claimed run already is,
//     and the fence refuses it;
//   - a source without 0065 has no such table: the fence locks and
//     inventories only the source tables (it is excluded below for sources
//     older than 65), and the upgrade's own migrator Job creates it.
//
// The gate stays off until the installation sets delivery.approval.required
// (see docs/operations/delivery-controller.md#approval-gate).
var DeliveryApprovalMigrations = []string{"0065_delivery_approvals.sql"}

// DeliveryDrillMigrations is NOT a relaxation either: 0066 adds the
// operator's failure drill (issue #1094): the effect kind drill, the
// diagnostic and run cause drill-smoke-failed, the delivery_drills record
// (an armed one-shot drill) and the delivery_drill_uses record (its one use
// by a run) with their owner policies, and three triggers that serialize arming and bind the drill
// effect and cause to a use, plus (through role provisioning, only when the
// installation enables delivery) the delivery controller's insert-only
// grants. The configuration fence admits a source missing it by the same
// reviewed argument as the approvals:
//   - every existing row keeps its meaning: a source without 0066 has no
//     drill effect and no run with the drill cause, the relaxed checks admit
//     every existing value, and the new check and triggers only add rules for
//     the new kind and cause; no existing function or policy is replaced;
//   - both tables are created empty and no migration fills them; only the
//     delivery controller writes a row (arm-drill, run by an operator, and
//     the drill's use under a live claim), and a row is immutable;
//   - an armed drill is not work: it changes nothing until a claimed run,
//     which the fence already refuses as in-flight, uses it;
//   - a source without 0066 has no such tables: the fence locks and
//     inventories only the source tables (they are excluded below for
//     sources older than 66), and the upgrade's own migrator Job creates
//     them.
//
// No drill runs until an operator arms one (see
// docs/operations/delivery-controller.md#failure-drill).
var DeliveryDrillMigrations = []string{"0066_delivery_drills.sql"}

// IntakeBackoffMigrations is NOT a relaxation either: 0068 adds the
// intake_backoff_resets record (an operator's reset of the intake cursor's
// backoff, issue #1108), its owner policies and (through role provisioning)
// the intake's insert-only grant. The configuration fence admits a source
// missing it by the same reviewed argument as the quarantine clears:
//   - the table is created empty and no migration fills it; only the
//     intake's reset-backoff subcommand, run by an operator, writes a row,
//     so no historical record gains or loses meaning;
//   - a row is immutable and describes a completed reset, so no row is ever
//     in-flight work; the cursor it reset is fenced as before;
//   - a source without 0068 has no such table: the fence locks and
//     inventories only the source tables (it is excluded below for sources
//     older than 68), and the upgrade's own migrator Job creates it.
var IntakeBackoffMigrations = []string{"0068_intake_backoff_resets.sql"}

// IntakeLaneMigrations is NOT a relaxation either: 0072 adds the
// intake_lane_holds record (an issue the intake holds while another issue's
// lane of the repository is not terminal, issue #1267), its owner policies,
// the flow console observer's read policy, SELECT-only policies that admit
// the intake role to the later stages' rows, and (through role provisioning)
// the intake's column grants. The configuration fence admits a source
// missing it by the same reviewed argument as the backoff resets:
//   - the table is created empty and no migration fills it; only the intake
//     writes a row, so no historical record gains or loses meaning;
//   - a hold is not work: a held issue has no intake revision a stage can
//     generate for (since issue #1355 only an admission-only one, which
//     planning never dispatches), and the next scan after the upgrade
//     decides again whether to hold or record it;
//   - the stage policies only admit reads, and grant nothing until role
//     provisioning grants the intake its columns; every existing row keeps
//     its meaning and no existing policy is replaced;
//   - a source without 0072 has no such table: the fence locks and
//     inventories only the source tables (it is excluded below for sources
//     older than 72), and the upgrade's own migrator Job creates it.
var IntakeLaneMigrations = []string{"0072_intake_repository_lanes.sql"}

// StopFeedbackMigrations is NOT a relaxation either: 0075 adds the
// stop_feedback journal (issue #1327), its owner policies, a SELECT-only
// policy that admits the release manager to execution_failures rows, and
// (through role provisioning, only when admission feedback is enabled) the
// release manager's grants. The configuration fence admits a source missing
// it by the same reviewed argument as the admission feedback journal:
//   - the table is created empty and no migration fills it; only an
//     installation that enables admission feedback writes it, so no
//     historical record gains or loses meaning;
//   - the execution_failures policy only admits reads, and grants nothing
//     until role provisioning grants the release manager its two columns;
//     no existing policy is replaced;
//   - a source without 0075 has no such table: the fence locks and
//     inventories only the source tables (it is excluded below for sources
//     older than 75), and the upgrade's own migrator Job creates it;
//   - on a source that has it, a send whose outcome is not recorded yet
//     (intent, started within StopFeedbackIntentAge) is in-flight work that
//     the fence refuses. An older intent is history (uncertain once swept),
//     and a pending row is not in flight: nothing was sent, and the
//     restarted release manager sends it only while it is still current.
var StopFeedbackMigrations = []string{"0075_stop_feedback.sql"}

// NoChangeDiagnosticMigrations is NOT a relaxation either: 0076 adds the
// no_change_cause and no_change_counts columns to execution_failures (issue
// #1331), the operator-only diagnostic of an initial generation that ended
// without proposing a change, and the pipeline column to tool_calls (the
// run's catalog pipeline, which the diagnostic's baseline-tests-pass cause
// counts by). The configuration fence admits a source missing it by the
// same reviewed argument as the generation trace (0056), which added a
// column to a worker-written table:
//   - both diagnostic columns are NULL for every existing observation, which
//     is what such an observation is: no earlier release records a
//     diagnostic, and an observation without one reads as before everywhere;
//     every existing tool call keeps an empty pipeline, which records none
//     and which nothing but the diagnostic reads (it never counts);
//   - it is evaluation data only: no stop, retry, candidate, verification,
//     review, publication, merge or issue comment reads it, so no decision
//     changes meaning, and the release manager's column grant on the table
//     does not include it;
//   - it adds no table, role or policy (role provisioning extends the
//     worker's column insert and update grants and the observer's column
//     read grant), so
//     the fence locks and inventories the same tables;
//   - an observation or tool call recorded across the upgrade belongs to a
//     claimed execution, in-flight work the fence already refuses.
var NoChangeDiagnosticMigrations = []string{"0076_no_change_diagnostic.sql"}

// RepositoryReadinessMigrations is NOT a relaxation either: 0078 adds the
// repository_readiness record and the readiness_feedback journal (issues
// #1339 and #1332), their owner policies, a SELECT-only policy that admits
// the release manager to intake_lane_holds rows, and four nullable or
// defaulted columns (cause, base_revision, checking_since, cause_since) with
// their shape checks plus a wider reason to intake_lane_holds. The configuration
// fence admits a source missing it by the same reviewed arguments as the
// intake lane holds (0072) and the stop feedback journal (0075):
//   - both tables are created empty and no migration fills them; every
//     existing hold keeps its meaning (reason repository-busy, its blocking
//     issue, an empty cause, no base revision and no checking or cause
//     start, which the new shape checks admit), and no existing policy is
//     replaced;
//   - a readiness record is not work: no stage acts on it, a held issue has
//     no dispatchable intake revision, and the next scan after the upgrade decides again
//     whether to hold or record it; a readiness attempt that was running is
//     claimed again once its lease lapses;
//   - a source without 0078 has no such tables: the fence locks and
//     inventories only the source tables (they are excluded below for
//     sources older than 78), and the upgrade's own migrator Job creates
//     them;
//   - on a source that has it, a readiness feedback send whose outcome is
//     not recorded yet (intent, started within ReadinessFeedbackIntentAge)
//     is in-flight work that the fence refuses, as for stop feedback.
var RepositoryReadinessMigrations = []string{"0078_repository_readiness.sql"}

// StopFeedbackDetailMigrations is NOT a relaxation either: 0079 adds the
// review and evidence columns to verification_stops (issue #1371), the
// already-satisfied detail the verifier records with a no-failing-test or
// already-satisfied refusal, a SELECT-only policy that admits the release
// manager to stop records, and the already-satisfied-unconfirmed stop to
// the stop feedback journal's stop check. The configuration fence admits a
// source missing it by the same reviewed arguments as the no-change
// diagnostic (0076), which added columns to a stage-written table, and the
// criterion-conflict relaxation (0077), which admitted a stop the same way:
//   - both columns default to ” for every existing stop record, which is
//     what such a record is: no earlier release records the detail, and a
//     record without it reads as before everywhere (stop feedback renders
//     the generic verification-refused comment for it);
//   - the new checks hold for every existing row (an empty review and
//     evidence), and the widened stop check admits every row the replaced
//     check admitted;
//   - it adds no table or role, and no existing policy is replaced (role
//     provisioning extends the verifier's column insert grant and, with
//     admission feedback, grants the release manager four columns), so the
//     fence locks and inventories the same tables;
//   - a stop record written across the upgrade belongs to a claimed
//     verification, in-flight work the fence already refuses; a verifier
//     whose grant predates the columns records the stop without them.
//
// 0082 extends the same detail (issue #1374), by the same argument: it only
// replaces the record's review decision check by one that admits
// 'confirmed' only with 'already-satisfied' — a pairing the flow never
// writes, so the new check holds for every existing row, as 0077's pairing
// check did — and admits one more stop in the stop feedback journal's stop
// check (already-satisfied-unconfirmed-modified, the modified-files wording
// of the same unconfirmed refusal), which the replaced check admitted no row
// for. It adds no table, column, role, grant or row, so the same argument
// admits a source missing it.
var StopFeedbackDetailMigrations = []string{"0079_verification_stop_review.sql", "0082_stop_feedback_detail_followups.sql", "0083_validate_stop_feedback_detail.sql"}

// MergeStrandingMigrations is NOT a relaxation either: 0084 adds the
// merge_strandings journal (issue #1508), its owner policies, SELECT-only
// policies for the intake and the flow console observer, and (through role
// provisioning) the release manager's, intake's and observer's grants. The
// configuration fence admits a source missing it by the same reviewed
// argument as the stop feedback journal:
//   - the table is created empty and no migration fills it; only the
//     release manager's merge loop writes it, so no historical record gains
//     or loses meaning;
//   - the policies only admit reads (and the owner's writes), and grant
//     nothing until role provisioning grants the columns; no existing policy
//     is replaced;
//   - a source without 0084 has no such table: the fence locks and
//     inventories only the source tables (it is excluded below for sources
//     older than 84), and the upgrade's own migrator Job creates it;
//   - on a source that has it, a supersession whose outcome is not recorded
//     yet (intent, started within SupersessionIntentAge) is in-flight work
//     that the fence refuses. An older intent is history (uncertain once
//     swept), and a stranded row is not in flight: nothing was sent, and the
//     restarted release manager re-evaluates it under its own selection.
//
// 0089 (issues #1587 and #1360) extends the same journal by the same
// argument: it admits the retried reason in the reason checks (every row the
// replaced checks admitted still satisfies them) and adds two empty columns
// for the branch deletion of a retried pull request, with checks that every
// existing row satisfies (both NULL). Only the release manager writes them,
// after role provisioning grants it UPDATE; no history changes meaning. A
// pending branch deletion is not in flight: its ref update is conditional on
// the proven head, so a restarted release manager may send it again.
var MergeStrandingMigrations = []string{"0084_merge_strandings.sql", "0089_merge_stranding_retried.sql"}

// ReviewFindingMigrations is NOT a relaxation either: 0086 adds the
// review_findings record (issue #1504), its verifier writer and reader
// policies, a SELECT-only policy for the flow console observer, and
// (through role provisioning) the verifier's and observer's grants; and it
// admits the review-changes-requested stop in the stop feedback journal's
// stop check and review stage pairing. The configuration fence admits a
// source missing it by the same reviewed arguments as the stranded
// publication journal (0084) and the criterion-conflict relaxation (0077):
//   - the table is created empty and no migration fills it; only the
//     verifier writes it, in the transaction that records a rejection, so
//     no historical record gains or loses meaning (an older review simply
//     has no findings);
//   - the policies only admit reads (and the owner's writes), and grant
//     nothing until role provisioning grants the columns; no existing
//     policy is replaced;
//   - the widened stop checks admit every row the replaced checks admitted
//     (the pairing check replaced holds for every existing row, which
//     names the review stage only with criterion-conflict);
//   - a source without 0086 has no such table: the fence locks and
//     inventories only the source tables (it is excluded below for sources
//     older than 86), and the upgrade's own migrator Job creates it;
//   - a findings row is never in flight: it commits with its rejection,
//     and a review recorded across the upgrade belongs to a claimed review,
//     in-flight work the fence already refuses.
var ReviewFindingMigrations = []string{"0086_review_findings.sql"}

// ModelStopDiagnosticMigrations is NOT a relaxation either: 0091 adds the
// model_stop column to execution_failures (issue #1634), the model call stop
// a model-failure exit (27) followed, from a fixed set. The configuration
// fence admits a source missing it by the same reviewed argument as the
// no-change diagnostic (0076), which added columns to the same worker-written
// table:
//   - the column is NULL for every existing observation, which is what such
//     an observation is: no earlier release records the stop, and an
//     observation without one reads as before everywhere (the flow console
//     shows worker-exit-27, the stop comment the generic generation-stopped
//     wording);
//   - it grants and decides nothing: no stop, retry, capture, verification,
//     review, publication or merge reads it, so no decision changes meaning;
//     the stop comment and the flow console only name it;
//   - it adds no table, role or policy (role provisioning extends the
//     worker's column insert grant and the release manager's and observer's
//     column read grants), so the fence locks and inventories the same
//     tables;
//   - an observation recorded across the upgrade belongs to a claimed
//     execution, in-flight work the fence already refuses.
var ModelStopDiagnosticMigrations = []string{"0091_model_stop_diagnostic.sql"}

// RepositoryConnectionMigrations is NOT a relaxation either: 0092 adds the
// repository_connections audit record (issue #1641), append-only through a
// trigger, with row security forced and no component policy, and admits the
// repository-disconnected stop reason in execution_requests' stop check. The
// configuration fence admits a source missing it by the same reviewed
// arguments as the intake backoff resets (0068) and the capture refusal
// reasons (0059):
//   - the table is created empty and no migration fills it; only the
//     maintenance identity writes it (store.RecordRepositoryConnection and
//     store.DisconnectRepository), so no historical record gains or loses
//     meaning;
//   - no policy or grant admits a component role, so no component reads or
//     writes it, and no existing policy is replaced;
//   - the widened stop check admits every row the replaced check admitted;
//     only DisconnectRepository writes the new value;
//   - a source without 0092 has no such table: the fence locks and
//     inventories only the source tables (it is excluded below for sources
//     older than 92), and the upgrade's own migrator Job creates it;
//   - a connection record is never in flight: it commits with the change it
//     records, under the maintenance lock the fence also takes.
var RepositoryConnectionMigrations = []string{"0092_repository_connections.sql"}

// EngineMetricsMigrations is NOT a relaxation either: 0094 adds the
// execution_engine_metrics record (issue #1670), the engine's self-reported
// metrics per attempt, with its worker writer and reader policies and a
// SELECT-only policy for the flow console observer, and (through role
// provisioning) the worker's and observer's grants. The configuration fence
// admits a source missing it by the same reviewed arguments as the review
// findings record (0086):
//   - the table is created empty and no migration fills it; only the
//     worker writes it, once per attempt under the attempt's live claim, so
//     no historical record gains or loses meaning (an older attempt simply
//     has no self-report);
//   - it grants and decides nothing: no stop, retry, capture, verification,
//     review, publication, merge or budget decision reads it, and no
//     existing policy is replaced;
//   - a source without 0094 has no such table: the fence locks and
//     inventories only the source tables (it is excluded below for sources
//     older than 94), and the upgrade's own migrator Job creates it;
//   - a row is never in flight: it commits on its own before the capture,
//     and an attempt recorded across the upgrade belongs to a claimed
//     execution, in-flight work the fence already refuses.
var EngineMetricsMigrations = []string{"0094_execution_engine_metrics.sql"}

// StopFeedbackNoteMigrations add the superseding note columns to the
// stop_feedback journal (issue #1744) and (through role provisioning) the
// release manager's UPDATE grant on them. The configuration fence admits a
// source missing it by the same reviewed arguments as the stop feedback
// journal (0075):
//   - the columns are added NULL and no migration fills them: an existing
//     stop row simply has no note, and a stop comment posted before the
//     upgrade gets a note only when a pull request is published after its
//     stop and within StopFeedbackHistory;
//   - they grant and decide nothing: no stop, retry, capture, verification,
//     review, publication, merge or budget decision reads them, and no
//     existing policy is replaced; only the opt-in stop feedback sender
//     writes them;
//   - a note send in intent is in flight: the in-flight fence refuses it,
//     by the stop comment's rule, on a source that has the columns.
var StopFeedbackNoteMigrations = []string{"0097_stop_feedback_supersede.sql"}

// RepositoryAllowlistMigrations is NOT a relaxation either: 0098 adds the
// repository_allowlist_revisions hash chain (issue #1757), append-only
// through its immutability trigger and extended only at its head through
// its chain trigger, with row security forced and no component policy. The
// configuration fence admits a source missing it by the same reviewed
// arguments as the repository connection record (0092):
//   - the table is created empty and no migration fills it; only the
//     maintenance identity writes it (store.RecordRepositoryAllowlist), and
//     an empty chain is the built-in default, so no installation gains or
//     loses a repository through the upgrade;
//   - no policy or grant admits a component role, so no component reads or
//     writes it, no existing policy is replaced, and nothing consumes it yet;
//   - a source without 0098 has no such table: the fence locks and
//     inventories only the source tables (it is excluded below for sources
//     older than 98), and the upgrade's own migrator Job creates it;
//   - a revision is never in flight: it commits on its own, under the
//     maintenance lock the fence also takes.
var RepositoryAllowlistMigrations = []string{"0098_repository_allowlist.sql"}

// AppendOnlyGuardMigrations is NOT a relaxation either: 0100 adds a
// statement-level BEFORE TRUNCATE trigger on repository_connections (0092)
// and repository_allowlist_revisions (0098), refusing the one statement
// their row immutability triggers never see (issue #1757, the S1
// carry-over). The configuration fence admits a source missing it by this
// reviewed argument:
//   - it adds no table, column, role, grant, policy or row, and reuses each
//     table's immutability function: no history changes meaning;
//   - it only refuses TRUNCATE, which no component and no maintenance
//     operation issues on either table, so nothing that ran on the source
//     behaves differently on the target;
//   - a source missing 0100 but holding 0098 has both tables, unguarded
//     against TRUNCATE only; a source missing 0098 misses 0100 too, and the
//     migrator applies them in order (0098 creates the chain, 0100 guards
//     it).
var AppendOnlyGuardMigrations = []string{"0100_append_only_truncate.sql"}

// ConnectPlanMigrations is NOT a relaxation either: 0101 adds the
// repository_connect_plans table, the fencing token of `repository connect`
// (issue #1757, stage S7a). The configuration fence admits a source missing
// it by this reviewed argument:
//   - it adds one table, empty, written only by the maintenance identity
//     through store.RegisterConnectPlan, AbortConnectPlan and
//     ConnectRepository; row security is forced with no component policy, so
//     no component role reads or writes it and role provisioning grants none;
//   - it changes no existing table, row or constraint, and no component
//     reads it, so nothing that ran on the source behaves differently on the
//     target; store.RecordRepositoryConnection's refusal while the
//     installation is unbound is code, not schema, and applies to every
//     source alike;
//   - a source missing 0101 misses no plan: none can exist before the table,
//     and an unbound source (0099) can only be connected again once 0101 is
//     applied; the migrator applies 0098 to 0101 in order.
var ConnectPlanMigrations = []string{"0101_repository_connect_plans.sql"}

// DependencyDispositionMigrations is NOT a relaxation either: 0102 adds the
// dependency_dispositions record and the disposition_feedback journal
// (issue #1732 stage 3), their owner policies, and two wider checks on
// intake_lane_holds (the reasons dependency-pending and
// dependency-not-affected and their shape). The configuration fence admits a
// source missing it by the same reviewed arguments as the readiness record
// (0078):
//   - both tables are created empty and no migration fills them; every
//     existing hold keeps its meaning (the new checks admit every row the old
//     ones did), and no existing policy is replaced;
//   - a disposition row is not work: no stage acts on a held issue, which
//     has no dispatchable intake revision and no work item, and the next
//     scan after the upgrade decides again whether to hold or record it; a
//     disposition that was running when its lease lapsed is released to
//     generation (disposition-expired), never claimed again;
//   - a source without 0102 has no such tables: the fence locks and
//     inventories only the source tables (they are excluded below for
//     sources older than 102), and the upgrade's own migrator Job creates
//     them;
//   - no component sends a disposition comment before stage 2c, so a source
//     that has 0102 has no feedback send in flight.
var DependencyDispositionMigrations = []string{"0102_dependency_dispositions.sql"}

// DispositionGuardMigrations is NOT a relaxation either: 0103 adds a CHECK
// that a disposition summary or run name stands only with a verdict, and
// DELETE and TRUNCATE guards on dependency_dispositions and
// disposition_feedback (issue #1806). The configuration fence admits a
// source missing it by this reviewed argument:
//   - it adds no table, column, role, grant, policy or row; the CHECK admits
//     every row a component writes (the worker writes summary and
//     pipeline_run only with the verdict, and no worker runs before stage
//     2c), and the guards refuse only DELETE and TRUNCATE, which no
//     component and no maintenance operation issues on either table;
//   - a source missing 0103 but holding 0102 has both tables, unguarded only;
//     a source missing 0102 misses 0103 too, and the migrator applies them in
//     order;
//   - the CHECK is added validated (no NOT VALID), so the upgrade scans the
//     rows 0102 left: that cannot fail, since only the worker writes summary
//     or pipeline_run and no worker runs a disposition before stage 2c, so
//     no row holds a summary or a run name without a verdict.
var DispositionGuardMigrations = []string{"0103_dependency_disposition_guards.sql"}

// DispositionUnauthorizedMigrations is NOT a relaxation either: 0104 widens
// the release reason checks of dependency_dispositions by 'unauthorized'
// (issue #1732 stage 3 part 2b). The configuration fence admits a source
// missing it by this reviewed argument:
//   - it adds no table, column, role, grant, policy or row, and the wider
//     checks admit every row the old ones did (re-adding them validates the
//     existing rows, which already satisfy the narrower checks);
//   - an intake of the source never writes 'unauthorized', and the new
//     intake writes it only once the upgrade's migrator Job applied 0104,
//     which runs before any new component;
//   - a source missing 0104 but holding 0103 has every disposition table; a
//     source missing 0103 misses 0104 too, and the migrator applies them in
//     order.
var DispositionUnauthorizedMigrations = []string{"0104_disposition_unauthorized.sql"}

// HomeMigrations is NOT a relaxation either: 0105 adds the home chain and
// the set-home plans (issue #1757, stage S8a). The configuration fence
// admits a source missing it by this reviewed argument:
//   - it adds two tables, empty, written only by the maintenance identity
//     through store.RecordHomeGenesis, RegisterHomePlan, AbortHomePlan and
//     SetRepositoryHome; row security is forced with no component policy, so
//     no component role reads or writes them and role provisioning grants
//     none;
//   - it adds one INSERT trigger to repository_connect_plans that refuses a
//     connect plan while a set-home plan is active: on a source missing
//     0105 no set-home plan can exist, so it refuses nothing that ran there;
//     it changes no existing row or constraint, and no component reads the
//     new tables;
//   - a source missing 0105 has no home chain, which the installer reads as
//     "no chain" only from a migrator that knows 0105 (design v1.1 C3); the
//     migrator applies the missing migrations in order.
var HomeMigrations = []string{"0105_repository_home.sql"}

// SyntaxGateMigrations is NOT a relaxation either: 0106 adds the syntax_path
// and syntax_line columns to execution_failures (issue #1831), the
// operator-only location of the first unparseable changed file of a
// syntax-invalid exit (29), and admits the capture-format-failed stop reason
// in execution_requests' stop check. The configuration fence admits a source
// missing it by the same reviewed arguments as the model call stop (0091),
// which added a column to the same worker-written table, and the capture
// refusal reasons (0059):
//   - both columns are NULL for every existing observation, which is what
//     such an observation is: no earlier release records a location, and an
//     observation without one reads as before everywhere (the flow console
//     shows the stage alone);
//   - they grant and decide nothing: no stop, retry, capture, verification,
//     review, publication or merge reads them;
//   - the widened stop check admits every row the replaced check admitted;
//     only the worker's capture refusal writes the new value, under a claim;
//   - it adds no table, role or policy (role provisioning extends the
//     worker's column insert grant and the observer's column read grant), so
//     the fence locks and inventories the same tables;
//   - an observation or stop recorded across the upgrade belongs to a
//     claimed execution, in-flight work the fence already refuses.
var SyntaxGateMigrations = []string{"0106_generation_syntax_gate.sql"}

// RepairBudgetMigrations is NOT a relaxation either: 0112 adds the per-kind
// repair budget (issue #1876). execution_repairs gains attempt, repair_budget
// and parent_repair_child, its work item key becomes one row per attempt and
// per kind with a chain foreign key, repair_model_budgets is keyed by its
// allocation, the external review repair attempt check admits 6, and the
// flow console observer gains an inert SELECT policy on
// review_repair_handoffs. The configuration fence admits a source missing it
// by the same kind of reviewed argument as the verification repair ledger
// (0049), which also widened execution_repairs:
//   - every existing lineage row reads as attempt 2, budget 1 and no chain,
//     which is what it is (no earlier release derives a second repair), so
//     no row changes meaning; a budget-1 row can never be chained (the chain
//     foreign key requires budget 2 on both rows, and the shape check
//     refuses an attempt-3 row chained onto itself, which the chain key
//     would otherwise satisfy), and a work item holds one row per attempt,
//     so a work item that holds a budget-1 row keeps exactly one repair, as
//     the replaced key required;
//   - the replaced keys admit every row set the old ones admitted: a source
//     holds at most one lineage row and one allowance per work item, and the
//     allowance's allocation was already unique and not null;
//   - an earlier orchestrator's insert without the new columns records a
//     first repair under the shared budget, which is what it derives;
//   - the widened external attempt check admits every row the replaced check
//     admitted;
//   - it adds no table or role, and its only grant changes (the
//     orchestrator's column insert on the new columns and the observer's
//     column read of the review repair hand-offs) come from role
//     provisioning; the observer's policy admits nothing until then;
//   - a reserved or active child allowance, a live forwarded repair whose
//     child is not derived yet and a live refusal without a decision are
//     in-flight work the fence already refuses, so the fence locks and
//     inventories the same tables.
var RepairBudgetMigrations = []string{"0112_per_kind_repair_budget.sql"}

var dependencyDispositionTables = []string{"dependency_dispositions", "disposition_feedback"}

var repositoryReadinessTables = []string{"readiness_feedback", "repository_readiness"}

var deliveryDrillTables = []string{"delivery_drill_uses", "delivery_drills"}

var deliveryJournalTables = []string{"delivery_effects", "delivery_runs"}

var verificationRepairTables = []string{"verification_refusals", "verification_repair_feedback", "verification_repair_handoffs", "verification_repair_stops"}

var externalReviewTables = []string{"external_review_replies", "external_review_rounds"}

var externalRepairTables = []string{"external_repair_executions", "external_repair_model_budgets"}

// configurationSource reports whether source is the current catalog, or the
// current catalog without a suffix made only of relaxation migrations and the
// reviewed tool journal and external review additions.
func configurationSource(source []MigrationIdentity) bool {
	catalog, err := MigrationCatalog()
	if err != nil || ValidateMigrationSource(source) != nil || len(source) < len(catalog)-len(RelaxationMigrations)-len(ToolJournalMigrations)-len(ExternalReviewMigrations)-len(AdmissionFeedbackMigrations)-len(VerificationFailureMigrations)-len(VerificationRepairMigrations)-len(VerificationStopMigrations)-len(DeliveryJournalMigrations)-len(GenerationTraceMigrations)-len(DeliveryQuarantineMigrations)-len(DeliveryApprovalMigrations)-len(DeliveryDrillMigrations)-len(IntakeBackoffMigrations)-len(IntakeLaneMigrations)-len(StopFeedbackMigrations)-len(NoChangeDiagnosticMigrations)-len(RepositoryReadinessMigrations)-len(StopFeedbackDetailMigrations)-len(MergeStrandingMigrations)-len(ReviewFindingMigrations)-len(ModelStopDiagnosticMigrations)-len(RepositoryConnectionMigrations)-len(EngineMetricsMigrations)-len(StopFeedbackNoteMigrations)-len(RepositoryAllowlistMigrations)-len(AppendOnlyGuardMigrations)-len(ConnectPlanMigrations)-len(DependencyDispositionMigrations)-len(DispositionGuardMigrations)-len(DispositionUnauthorizedMigrations)-len(HomeMigrations)-len(SyntaxGateMigrations)-len(RepairBudgetMigrations) {
		return false
	}
	for _, migration := range catalog[len(source):] {
		if !slices.Contains(RelaxationMigrations, migration.Filename) && !slices.Contains(ToolJournalMigrations, migration.Filename) && !slices.Contains(ExternalReviewMigrations, migration.Filename) && !slices.Contains(AdmissionFeedbackMigrations, migration.Filename) && !slices.Contains(VerificationFailureMigrations, migration.Filename) && !slices.Contains(VerificationRepairMigrations, migration.Filename) && !slices.Contains(VerificationStopMigrations, migration.Filename) && !slices.Contains(DeliveryJournalMigrations, migration.Filename) && !slices.Contains(GenerationTraceMigrations, migration.Filename) && !slices.Contains(DeliveryQuarantineMigrations, migration.Filename) && !slices.Contains(DeliveryApprovalMigrations, migration.Filename) && !slices.Contains(DeliveryDrillMigrations, migration.Filename) && !slices.Contains(IntakeBackoffMigrations, migration.Filename) && !slices.Contains(IntakeLaneMigrations, migration.Filename) && !slices.Contains(StopFeedbackMigrations, migration.Filename) && !slices.Contains(NoChangeDiagnosticMigrations, migration.Filename) && !slices.Contains(RepositoryReadinessMigrations, migration.Filename) && !slices.Contains(StopFeedbackDetailMigrations, migration.Filename) && !slices.Contains(MergeStrandingMigrations, migration.Filename) && !slices.Contains(ReviewFindingMigrations, migration.Filename) && !slices.Contains(ModelStopDiagnosticMigrations, migration.Filename) && !slices.Contains(RepositoryConnectionMigrations, migration.Filename) && !slices.Contains(EngineMetricsMigrations, migration.Filename) && !slices.Contains(StopFeedbackNoteMigrations, migration.Filename) && !slices.Contains(RepositoryAllowlistMigrations, migration.Filename) && !slices.Contains(AppendOnlyGuardMigrations, migration.Filename) && !slices.Contains(ConnectPlanMigrations, migration.Filename) && !slices.Contains(DependencyDispositionMigrations, migration.Filename) && !slices.Contains(DispositionGuardMigrations, migration.Filename) && !slices.Contains(DispositionUnauthorizedMigrations, migration.Filename) && !slices.Contains(HomeMigrations, migration.Filename) && !slices.Contains(SyntaxGateMigrations, migration.Filename) && !slices.Contains(RepairBudgetMigrations, migration.Filename) {
			return false
		}
	}
	return true
}

func upgradeFenceTables(source []MigrationIdentity) ([]string, error) {
	return selectedUpgradeFenceTables(source, false)
}

func selectedUpgradeFenceTables(source []MigrationIdentity, browser bool) ([]string, error) {
	return scopedUpgradeFenceTables(source, browser, false)
}

func scopedUpgradeFenceTables(source []MigrationIdentity, browser, feedback bool) ([]string, error) {
	return repairScopedUpgradeFenceTables(source, browser, feedback, false)
}

func repairScopedUpgradeFenceTables(source []MigrationIdentity, browser, feedback, repair bool) ([]string, error) {
	catalog, err := MigrationCatalog()
	if err != nil || len(catalog) != 112 || catalog[111].Filename != "0112_per_kind_repair_budget.sql" || catalog[110].Filename != "0111_candidate_analysis_repair.sql" || catalog[109].Filename != "0110_engine_budget_syntax_stop.sql" || catalog[108].Filename != "0109_review_response_policy_stop.sql" || catalog[107].Filename != "0108_verification_window_decision.sql" || catalog[106].Filename != "0107_model_stop_answer_truncated.sql" || catalog[105].Filename != "0106_generation_syntax_gate.sql" || catalog[104].Filename != "0105_repository_home.sql" || catalog[103].Filename != "0104_disposition_unauthorized.sql" || catalog[102].Filename != "0103_dependency_disposition_guards.sql" || catalog[101].Filename != "0102_dependency_dispositions.sql" || catalog[100].Filename != "0101_repository_connect_plans.sql" || catalog[99].Filename != "0100_append_only_truncate.sql" || catalog[98].Filename != "0099_repository_connection_unbound.sql" || catalog[97].Filename != "0098_repository_allowlist.sql" || catalog[96].Filename != "0097_stop_feedback_supersede.sql" || catalog[95].Filename != "0096_model_stop_gateway.sql" || catalog[94].Filename != "0095_engine_metrics_stopped_before_exit.sql" || catalog[93].Filename != "0094_execution_engine_metrics.sql" || catalog[92].Filename != "0093_review_model_stop.sql" || catalog[91].Filename != "0092_repository_connections.sql" || catalog[90].Filename != "0091_model_stop_diagnostic.sql" || catalog[89].Filename != "0090_merge_non_required_check_stop.sql" || catalog[88].Filename != "0089_merge_stranding_retried.sql" || catalog[87].Filename != "0088_stop_feedback_terminal_verification.sql" || catalog[86].Filename != "0087_ci_failure_check_items.sql" || catalog[85].Filename != "0086_review_findings.sql" || catalog[84].Filename != "0085_flow_console_held_decision.sql" || catalog[83].Filename != "0084_merge_strandings.sql" || catalog[82].Filename != "0083_validate_stop_feedback_detail.sql" || catalog[81].Filename != "0082_stop_feedback_detail_followups.sql" || catalog[80].Filename != "0081_module_mismatch_decision.sql" || catalog[79].Filename != "0080_required_check_infra_retry.sql" || catalog[78].Filename != "0079_verification_stop_review.sql" || catalog[77].Filename != "0078_repository_readiness.sql" || catalog[76].Filename != "0077_review_criterion_conflict.sql" || catalog[75].Filename != "0076_no_change_diagnostic.sql" || catalog[74].Filename != "0075_stop_feedback.sql" || catalog[73].Filename != "0074_verification_kill_stop_decisions.sql" || catalog[72].Filename != "0073_delivery_policy_frozen.sql" || catalog[71].Filename != "0072_intake_repository_lanes.sql" || catalog[70].Filename != "0071_publication_base_moved.sql" || catalog[69].Filename != "0070_tool_call_timeout.sql" || catalog[68].Filename != "0069_infrastructure_stop_decision.sql" || catalog[67].Filename != "0068_intake_backoff_resets.sql" || catalog[66].Filename != "0067_already_satisfied_decision.sql" || catalog[65].Filename != "0066_delivery_drills.sql" || catalog[64].Filename != "0065_delivery_approvals.sql" || catalog[63].Filename != "0064_delivery_quarantine_clears.sql" || catalog[62].Filename != "0063_delivery_production_soak.sql" || catalog[61].Filename != "0062_delivery_dependency_refresh.sql" || catalog[60].Filename != "0061_publication_lookup_retry.sql" || catalog[59].Filename != "0060_model_call_cap_64.sql" || catalog[58].Filename != "0059_capture_refusal_reasons.sql" || catalog[57].Filename != "0058_publication_scope_refusals.sql" || catalog[56].Filename != "0057_review_budget_exhausted.sql" || catalog[55].Filename != "0056_generation_trace.sql" || catalog[54].Filename != "0055_verification_repair_missing_tests.sql" || catalog[53].Filename != "0054_merge_required_check_failed.sql" || catalog[52].Filename != "0053_model_call_cap_48.sql" || catalog[51].Filename != "0052_delivery_journal.sql" || catalog[50].Filename != "0051_verification_stop_writer.sql" || catalog[49].Filename != "0050_verification_stops.sql" || catalog[48].Filename != "0049_verification_repair.sql" || catalog[47].Filename != "0048_verification_failure.sql" || catalog[46].Filename != "0047_flow_console_work_reader.sql" || catalog[45].Filename != "0046_external_review_declaration.sql" || catalog[44].Filename != "0045_admission_feedback.sql" || catalog[43].Filename != "0044_external_review_repair.sql" || catalog[42].Filename != "0043_external_review.sql" || catalog[41].Filename != "0042_generator_tool_calls.sql" || catalog[40].Filename != "0041_large_workspace_bounds.sql" || catalog[39].Filename != "0040_merge_retry_before_send.sql" || catalog[38].Filename != "0039_flow_console_reader.sql" || catalog[37].Filename != "0038_generic_publication_scope.sql" || catalog[36].Filename != "0037_review_repair.sql" || catalog[35].Filename != "0036_review_feedback.sql" || catalog[34].Filename != "0035_deployment_browser.sql" || catalog[32].Filename != "0033_production_completion.sql" || catalog[33].Filename != "0034_execution_failures.sql" || ValidateMigrationSource(source) != nil || (browser && feedback) || (repair && (browser || feedback)) {
		return nil, ErrUpgradeFence
	}
	// The repair-scoped selection serves the 36-to-37 repair bridge and the
	// configuration protocol (sources 37 to 112; see configurationSource).
	if (repair && (len(source) < 36 || len(source) > 112)) || (!repair && ((feedback && len(source) != 35 && len(source) != 36) || (!feedback && ((!browser && len(source) != 33 && len(source) != 34) || (browser && len(source) != 34 && len(source) != 35))))) {
		return nil, ErrUpgradeFence
	}
	// Historical bridges never admit the new feedback schema or its rows.
	tables := slices.DeleteFunc(slices.Clone(bootstrapTables), func(s string) bool { return len(source) < 37 && slices.Contains(repairUpgradeTables, s) })
	// Sources older than 0042 have no tool journal: it is never fenced or admitted.
	if len(source) < 42 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return s == "tool_calls" })
	}
	// Sources older than 0043 have no external review journal.
	if len(source) < 43 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return slices.Contains(externalReviewTables, s) })
	}
	// Sources older than 0044 have no external repair child ledger.
	if len(source) < 44 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return slices.Contains(externalRepairTables, s) })
	}
	// Sources older than 0045 have no admission feedback journal.
	if len(source) < 45 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return s == "admission_feedback" })
	}
	// Sources older than 0048 have no verification failure record.
	if len(source) < 48 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return s == "verification_failures" })
	}
	// Sources older than 0049 have no verification repair ledger.
	if len(source) < 49 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return slices.Contains(verificationRepairTables, s) })
	}
	// Sources older than 0050 have no verification stop record.
	if len(source) < 50 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return s == "verification_stops" })
	}
	// Sources older than 0052 have no delivery journal.
	if len(source) < 52 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return slices.Contains(deliveryJournalTables, s) })
	}
	// Sources older than 0064 have no delivery quarantine clears.
	if len(source) < 64 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return s == "delivery_quarantine_clears" })
	}
	// Sources older than 0065 have no delivery approvals.
	if len(source) < 65 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return s == "delivery_approvals" })
	}
	// Sources older than 0066 have no delivery drills.
	if len(source) < 66 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return slices.Contains(deliveryDrillTables, s) })
	}
	// Sources older than 0068 have no intake backoff resets.
	if len(source) < 68 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return s == "intake_backoff_resets" })
	}
	// Sources older than 0072 have no intake lane holds.
	if len(source) < 72 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return s == "intake_lane_holds" })
	}
	// Sources older than 0075 have no stop feedback journal.
	if len(source) < 75 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return s == "stop_feedback" })
	}
	// Sources older than 0078 have no readiness record or feedback journal.
	if len(source) < 78 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return slices.Contains(repositoryReadinessTables, s) })
	}
	// Sources older than 0084 have no stranded publication journal.
	if len(source) < 84 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return s == "merge_strandings" })
	}
	// Sources older than 0086 have no review findings record.
	if len(source) < 86 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return s == "review_findings" })
	}
	// Sources older than 0092 have no repository connection record.
	if len(source) < 92 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return s == "repository_connections" })
	}
	// Sources older than 0094 have no engine self-report record.
	if len(source) < 94 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return s == "execution_engine_metrics" })
	}
	// Sources older than 0098 have no repository allowlist chain.
	if len(source) < 98 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return s == "repository_allowlist_revisions" })
	}
	// Sources older than 0101 have no repository connect plans.
	if len(source) < 101 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return s == "repository_connect_plans" })
	}
	// Sources older than 0102 have no dependency disposition record or
	// feedback journal.
	if len(source) < 102 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return slices.Contains(dependencyDispositionTables, s) })
	}
	// Sources older than 0105 have no home chain or set-home plans.
	if len(source) < 105 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return s == "repository_home_revisions" || s == "repository_home_plans" })
	}
	if len(source) < 36 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return s == "review_feedback" })
	}
	if len(source) < 35 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return slices.Contains(browserUpgradeTables, s) })
	}
	if len(source) == 33 {
		tables = slices.DeleteFunc(tables, func(s string) bool { return s == "execution_failures" })
	}
	return tables, nil
}

func upgradeFenceInventory(ctx context.Context, tx *sql.Tx, expected []string) (string, error) {
	var foreign bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
  WHERE n.nspname<>'public' AND n.nspname<>'information_schema' AND n.nspname !~ '^pg_' AND c.relkind IN('r','p','v','m','f'))`).Scan(&foreign); err != nil || foreign {
		return "", ErrUpgradeFence
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.relname,c.relkind::text,c.relpersistence::text,c.oid::bigint FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
  WHERE n.nspname='public' AND c.relkind IN('r','p','v','m','f') ORDER BY c.relname COLLATE "C" LIMIT 513`)
	if err != nil {
		return "", ErrUpgradeFence
	}
	defer rows.Close()
	var names, ids []string
	for rows.Next() {
		var name, kind, persistence string
		var oid int64
		if rows.Scan(&name, &kind, &persistence, &oid) != nil || kind != "r" || persistence != "p" || oid <= 0 {
			return "", ErrUpgradeFence
		}
		names = append(names, name)
		ids = append(ids, fmt.Sprint(oid))
	}
	if rows.Err() != nil || !slices.Equal(names, expected) {
		return "", ErrUpgradeFence
	}
	return "{" + strings.Join(ids, ",") + "}", nil
}

func (f *UpgradeFence) Check(ctx context.Context) error {
	if f == nil || f.tx == nil || f.checkPermit == nil || time.Now().After(f.deadline) {
		return ErrUpgradeFence
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	// A transaction shares one driver connection. Protect the whole observation,
	// including Rows iteration/Close, from concurrent heartbeat/protocol queries.
	select {
	case f.checkPermit <- struct{}{}:
		defer func() { <-f.checkPermit }()
	case <-ctx.Done():
		return ErrUpgradeFence
	}
	if ctx.Err() != nil || time.Now().After(f.deadline) {
		return ErrUpgradeFence
	}
	var valid bool
	// The same lock used by Migrate also excludes another maintenance fence.
	if err := f.tx.QueryRowContext(ctx, `SELECT current_database()=$1 AND NOT pg_is_in_recovery()
  AND EXISTS(SELECT 1 FROM pg_roles WHERE rolname=current_user AND (rolsuper OR rolbypassrls))
  AND EXISTS(SELECT 1 FROM pg_locks WHERE pid=pg_backend_pid() AND locktype='advisory' AND classid=0 AND objid=73421019 AND objsubid=1 AND mode='ExclusiveLock' AND granted)
  AND (SELECT count(*) FROM pg_locks WHERE pid=pg_backend_pid() AND locktype='relation' AND mode='ShareLock' AND granted AND relation=ANY($2::oid[]))=$3`, f.database, f.relationIDs, len(f.tables)).Scan(&valid); err != nil || !valid {
		return ErrUpgradeFence
	}
	ids, err := upgradeFenceInventory(ctx, f.tx, f.tables)
	if err != nil || ids != f.relationIDs {
		return ErrUpgradeFence
	}
	return nil
}

func (f *UpgradeFence) inspectHistory(ctx context.Context) error {
	rows, err := f.tx.QueryContext(ctx, `SELECT CASE WHEN octet_length(filename)<=128 THEN filename ELSE NULL END FROM public.schema_migrations ORDER BY filename COLLATE "C" LIMIT 513`)
	if err != nil {
		return ErrUpgradeFence
	}
	var names []string
	for rows.Next() {
		var name string
		if rows.Scan(&name) != nil {
			rows.Close()
			return ErrUpgradeFence
		}
		names = append(names, name)
	}
	readErr := rows.Err()
	rows.Close()
	if readErr != nil || len(names) != len(f.source) {
		return ErrUpgradeFence
	}
	for i, name := range names {
		if name != f.source[i].Filename {
			return ErrUpgradeFence
		}
	}
	if f.configurationHistory {
		var blocked bool
		if !configurationSource(f.source) || f.tx.QueryRowContext(ctx, configurationUpgradeInFlight).Scan(&blocked) != nil {
			return ErrUpgradeFence
		}
		if blocked {
			return ErrUpgradeFenceHistory
		}
		// A started tool call is in flight. Only a source that has the
		// journal (42) fences it; older sources cannot hold a row.
		if slices.Contains(f.tables, "tool_calls") {
			if f.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM public.tool_calls WHERE state='started')`).Scan(&blocked) != nil {
				return ErrUpgradeFence
			}
			if blocked {
				return ErrUpgradeFenceHistory
			}
		}
		// An open external review round, or a reply or resolution whose
		// outcome is not recorded, is in flight. Only a source that has the
		// journal (43) fences it.
		if slices.Contains(f.tables, "external_review_rounds") {
			if f.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM public.external_review_rounds WHERE state='planned')
 OR EXISTS(SELECT 1 FROM public.external_review_replies WHERE state='intent' OR resolve_state='intent')`).Scan(&blocked) != nil {
				return ErrUpgradeFence
			}
			if blocked {
				return ErrUpgradeFenceHistory
			}
		}
		// A reserved or active external repair allowance is in flight. Only a
		// source that has the child ledger (44) fences it.
		if slices.Contains(f.tables, "external_repair_model_budgets") {
			if f.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM public.external_repair_model_budgets WHERE state<>'stopped')`).Scan(&blocked) != nil {
				return ErrUpgradeFence
			}
			if blocked {
				return ErrUpgradeFenceHistory
			}
		}
		// A live verification repair decision not taken yet, or a live
		// forwarded repair whose child is not derived and has no stop, is in
		// flight. Only a source that has the ledger (49) fences it. After
		// the refused verification expired, nothing model-dependent can
		// follow (only a bounded closure), so it no longer blocks.
		if slices.Contains(f.tables, "verification_refusals") {
			var forwarded bool
			if f.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM public.verification_refusals f JOIN public.verification_requests v ON v.id=f.verification_id
 WHERE v.expires_at>clock_timestamp() AND NOT EXISTS(SELECT 1 FROM public.verification_repair_handoffs h WHERE h.verification_id=f.verification_id)),
 EXISTS(SELECT 1 FROM public.verification_repair_handoffs h JOIN public.verification_requests v ON v.id=h.verification_id
 WHERE h.outcome='forwarded' AND v.expires_at>clock_timestamp() AND NOT EXISTS(SELECT 1 FROM public.verification_repair_stops s WHERE s.verification_id=h.verification_id))`).Scan(&blocked, &forwarded) != nil {
				return ErrUpgradeFence
			}
			// Only a live forwarded repair reads the lineage, to tell a
			// derived child from a pending derivation.
			if !blocked && forwarded {
				if f.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM public.verification_repair_handoffs h JOIN public.verification_requests v ON v.id=h.verification_id
 WHERE h.outcome='forwarded' AND v.expires_at>clock_timestamp() AND NOT EXISTS(SELECT 1 FROM public.verification_repair_stops s WHERE s.verification_id=h.verification_id)
 AND NOT EXISTS(SELECT 1 FROM public.execution_repairs r WHERE r.parent_verification_id=h.verification_id))`).Scan(&blocked) != nil {
					return ErrUpgradeFence
				}
			}
			if blocked {
				return ErrUpgradeFenceHistory
			}
		}
		// A claimed delivery run is in flight (its effects may still be
		// sent or observed). Only a source that has the journal (52) fences
		// it.
		if slices.Contains(f.tables, "delivery_runs") {
			if f.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM public.delivery_runs WHERE state='claimed')`).Scan(&blocked) != nil {
				return ErrUpgradeFence
			}
			if blocked {
				return ErrUpgradeFenceHistory
			}
		}
		// An admission feedback send whose outcome is not recorded is in
		// flight. Only a source that has the journal (45) fences it.
		if slices.Contains(f.tables, "admission_feedback") {
			// An intent older than AdmissionFeedbackIntentAge is past
			// any live send: the sweep records it uncertain, and it must not
			// block an upgrade of an installation that has since disabled the
			// feature (and with it the release manager's sweep grants).
			if f.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM public.admission_feedback WHERE state='intent' AND started_at>clock_timestamp()-interval '`+strconv.Itoa(int(AdmissionFeedbackIntentAge/time.Second))+` seconds')`).Scan(&blocked) != nil {
				return ErrUpgradeFence
			}
			if blocked {
				return ErrUpgradeFenceHistory
			}
		}
		// A stop feedback send whose outcome is not recorded is in flight,
		// by the same rule. Only a source that has the journal (75) fences
		// it.
		if slices.Contains(f.tables, "stop_feedback") {
			if f.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM public.stop_feedback WHERE state='intent' AND started_at>clock_timestamp()-interval '`+strconv.Itoa(int(StopFeedbackIntentAge/time.Second))+` seconds')`).Scan(&blocked) != nil {
				return ErrUpgradeFence
			}
			if blocked {
				return ErrUpgradeFenceHistory
			}
			// A superseding note send (issue #1744) is in flight by the
			// same rule; only a source whose journal has the note columns
			// (97) fences it.
			var notes bool
			if f.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_catalog.pg_attribute WHERE attrelid='public.stop_feedback'::regclass AND attname='note_state' AND attnum>0 AND NOT attisdropped)`).Scan(&notes) != nil {
				return ErrUpgradeFence
			}
			if notes {
				if f.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM public.stop_feedback WHERE note_state='intent' AND note_started_at>clock_timestamp()-interval '`+strconv.Itoa(int(StopFeedbackIntentAge/time.Second))+` seconds')`).Scan(&blocked) != nil {
					return ErrUpgradeFence
				}
				if blocked {
					return ErrUpgradeFenceHistory
				}
			}
		}
		// A readiness feedback send whose outcome is not recorded is in
		// flight by the same rule; only a source that has the journal (78)
		// fences it.
		if slices.Contains(f.tables, "readiness_feedback") {
			if f.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM public.readiness_feedback WHERE state='intent' AND started_at>clock_timestamp()-interval '`+strconv.Itoa(int(ReadinessFeedbackIntentAge/time.Second))+` seconds')`).Scan(&blocked) != nil {
				return ErrUpgradeFence
			}
			if blocked {
				return ErrUpgradeFenceHistory
			}
		}
		// A supersession whose outcome is not recorded is in flight by the
		// same rule; only a source that has the journal (84) fences it.
		if slices.Contains(f.tables, "merge_strandings") {
			if f.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM public.merge_strandings WHERE state='intent' AND started_at>clock_timestamp()-interval '`+strconv.Itoa(int(SupersessionIntentAge/time.Second))+` seconds')`).Scan(&blocked) != nil {
				return ErrUpgradeFence
			}
			if blocked {
				return ErrUpgradeFenceHistory
			}
		}
		return nil
	}
	allowed := map[string]bool{}
	if f.reviewerHistory {
		var safe bool
		query := reviewerUpgradeHistory
		if f.feedbackHistory || f.repairHistory {
			query = reviewFeedbackUpgradeHistory
		}
		if (len(f.source) != 34 && len(f.source) != 35 && len(f.source) != 36 && !(f.repairHistory && len(f.source) == 37)) || f.tx.QueryRowContext(ctx, query).Scan(&safe) != nil {
			return ErrUpgradeFence
		}
		if !safe {
			return ErrUpgradeFenceHistory
		}
		for _, name := range []string{"execution_candidates", "verification_handoffs", "verification_requests", "verification_effects", "review_runs", "review_effects", "review_model_calls"} {
			allowed[name] = true
		}
	}
	for _, name := range []string{"admission_heads", "admissions", "authorized_inbox", "authorized_nonces", "authorized_outbox",
		"execution_effects", "execution_failures", "execution_lifecycles", "execution_models", "execution_requests",
		"intake_cursors", "intake_heads", "intake_observations", "intake_revisions", "managed_component_roles",
		"model_allocations", "model_budgets", "model_calls", "outbox", "planning_heads", "plans", "schema_migrations", "work_items"} {
		allowed[name] = true
	}
	for _, name := range f.tables {
		if allowed[name] {
			continue
		}
		var exists bool
		if err = f.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM public.`+name+`)`).Scan(&exists); err != nil {
			return ErrUpgradeFence
		}
		if exists {
			return ErrUpgradeFenceHistory
		}
	}
	var blocked bool
	if err = f.tx.QueryRowContext(ctx, `SELECT
  EXISTS(SELECT 1 FROM public.execution_requests WHERE state='claimed')
  OR EXISTS(SELECT 1 FROM public.execution_lifecycles l JOIN public.execution_requests r ON r.id=l.request_id WHERE r.state<>'stopped' OR l.cleanup_state<>'complete')
  OR EXISTS(SELECT 1 FROM public.execution_effects WHERE result IS NULL)
  OR EXISTS(SELECT 1 FROM public.model_budgets WHERE state<>'stopped')
  OR EXISTS(SELECT 1 FROM public.model_calls WHERE state NOT IN('completed','stopped'))`).Scan(&blocked); err != nil {
		return ErrUpgradeFence
	}
	if blocked {
		return ErrUpgradeFenceHistory
	}
	return nil
}

// WithPreCandidateUpgradeFence blocks workflow writes without editing rows.
// SHARE is an administrative READ WRITE transaction, not read-only observation.
// All locks precede the fresh READ COMMITTED history check. If activity or
// unsupported history exists, release immediately so original cleanup can run.
// The callback must verify original Kubernetes identities and absence of live
// execution resources, then pause/confirm original producers before returning.
// Never migrate, await workflow completion, or treat this as a drain receipt.
func (db *DB) WithPreCandidateUpgradeFence(ctx context.Context, database string, source []MigrationIdentity, pause func(context.Context, *UpgradeFence) error) error {
	return db.withUpgradeFence(ctx, database, source, false, false, pause)
}

// WithContainedReviewUpgradeFence is a distinct administrative capability.
// It admits only fully expired, cleaned and failed review history, never
// publication or later work. The original pre-candidate contract is unchanged.
func (db *DB) WithContainedReviewUpgradeFence(ctx context.Context, database string, source []MigrationIdentity, pause func(context.Context, *UpgradeFence) error) error {
	if len(source) != 34 {
		return ErrUpgradeFence
	}
	return db.withUpgradeFence(ctx, database, source, true, false, pause)
}

// WithBrowserDeploymentUpgradeFence is the closed 0034 -> 0035 bridge.
// It requires contained review history and every browser table empty; it never
// grants migration/delivery permission or changes the legacy protocols.
func (db *DB) WithBrowserDeploymentUpgradeFence(ctx context.Context, database string, source []MigrationIdentity, pause func(context.Context, *UpgradeFence) error) error {
	return db.withUpgradeFence(ctx, database, source, true, true, pause)
}

func (db *DB) withUpgradeFence(ctx context.Context, database string, source []MigrationIdentity, reviewerHistory, browser bool, pause func(context.Context, *UpgradeFence) error) error {
	return db.withScopedUpgradeFence(ctx, database, source, reviewerHistory, browser, false, pause)
}

// WithReviewFeedbackUpgradeFence is the separate 0035 -> 0036 administrative
// bridge. Original failed reviews must be expired and cleaned, and every
// browser/feedback/downstream table must be empty. It never repairs work.
func (db *DB) WithReviewFeedbackUpgradeFence(ctx context.Context, database string, source []MigrationIdentity, pause func(context.Context, *UpgradeFence) error) error {
	return db.withScopedUpgradeFence(ctx, database, source, true, false, true, pause)
}

// WithReviewRepairUpgradeFence excludes writers for the exact 36-to-37 bridge.
// Feedback and all child ledgers must be empty: no historical work gains repair.
func (db *DB) WithReviewRepairUpgradeFence(ctx context.Context, database string, source []MigrationIdentity, pause func(context.Context, *UpgradeFence) error) error {
	// The shared table selection also serves the configuration protocol, so
	// it admits the 36- to 72-entry catalogs; this bridge admits only 36 and 37.
	if len(source) != 36 && len(source) != 37 {
		return ErrUpgradeFence
	}
	return db.withRepairScopedUpgradeFence(ctx, database, source, true, false, false, true, pause)
}

func (db *DB) withScopedUpgradeFence(ctx context.Context, database string, source []MigrationIdentity, reviewerHistory, browser, feedback bool, pause func(context.Context, *UpgradeFence) error) error {
	return db.withRepairScopedUpgradeFence(ctx, database, source, reviewerHistory, browser, feedback, false, pause)
}

// WithConfigurationUpgradeFence is the no-migration capability for changing
// installation configuration (for example the model gateway adapter) on the
// exact current catalog. Writers are excluded as in every fence, all completed
// history is admitted, and any in-flight model-dependent work is rejected.
// It never grants migration, delivery or repair authority.
func (db *DB) WithConfigurationUpgradeFence(ctx context.Context, database string, source []MigrationIdentity, pause func(context.Context, *UpgradeFence) error) error {
	if !configurationSource(source) {
		return ErrUpgradeFence
	}
	return db.withConfiguredUpgradeFence(ctx, database, source, false, false, false, true, true, pause)
}

func (db *DB) withRepairScopedUpgradeFence(ctx context.Context, database string, source []MigrationIdentity, reviewerHistory, browser, feedback, repair bool, pause func(context.Context, *UpgradeFence) error) error {
	return db.withConfiguredUpgradeFence(ctx, database, source, reviewerHistory, browser, feedback, repair, false, pause)
}

func (db *DB) withConfiguredUpgradeFence(ctx context.Context, database string, source []MigrationIdentity, reviewerHistory, browser, feedback, repair, configuration bool, pause func(context.Context, *UpgradeFence) error) error {
	tables, err := repairScopedUpgradeFenceTables(source, browser, feedback, repair)
	if err != nil || db == nil || db.Pool == nil || database == "" || len(database) > 63 || pause == nil {
		return ErrUpgradeFence
	}
	active, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	tx, err := db.Pool.BeginTx(active, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return ErrUpgradeFence
	}
	defer tx.Rollback()
	for _, statement := range []string{`SET LOCAL statement_timeout='3000ms'`, `SET LOCAL lock_timeout='1000ms'`, `SET LOCAL search_path=pg_catalog`, `SET LOCAL row_security=off`, `SET LOCAL idle_in_transaction_session_timeout='5000ms'`} {
		if _, err = tx.ExecContext(active, statement); err != nil {
			return ErrUpgradeFence
		}
	}
	// READ COMMITTED allows this identity check before any administrative lock,
	// followed by a fresh history snapshot after acquiring all table locks.
	var original bool
	if err = tx.QueryRowContext(active, `SELECT current_database()=$1 AND NOT pg_is_in_recovery()
      AND EXISTS(SELECT 1 FROM pg_roles WHERE rolname=current_user AND (rolsuper OR rolbypassrls))`, database).Scan(&original); err != nil || !original {
		return ErrUpgradeFence
	}
	acquire, stopAcquire := context.WithTimeout(active, 10*time.Second)
	defer stopAcquire()
	var held bool
	if err = tx.QueryRowContext(acquire, `SELECT pg_try_advisory_xact_lock(73421019)`).Scan(&held); err != nil || !held {
		return ErrUpgradeFence
	}
	// Identifiers are exclusively the closed, compiled source table inventory.
	for _, table := range tables {
		if _, err = tx.ExecContext(acquire, `LOCK TABLE public.`+table+` IN SHARE MODE`); err != nil {
			return ErrUpgradeFence
		}
	}
	ids, err := upgradeFenceInventory(acquire, tx, tables)
	if err != nil {
		return ErrUpgradeFence
	}
	deadline, _ := active.Deadline()
	fence := &UpgradeFence{checkPermit: make(chan struct{}, 1), tx: tx, tables: tables, relationIDs: ids, database: database, source: slices.Clone(source), deadline: deadline, reviewerHistory: reviewerHistory, feedbackHistory: feedback, repairHistory: repair, configurationHistory: configuration}
	if fence.Check(acquire) != nil {
		return ErrUpgradeFence
	}
	if err = fence.inspectHistory(acquire); err != nil {
		return err
	}
	// Continuous observation cancels the original callback if the backend dies.
	// Check must still bracket every Kubernetes effect; a heartbeat is not a lease.
	done := make(chan struct{})
	stopHeartbeat := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-active.Done():
				return
			case <-stopHeartbeat:
				return
			case <-ticker.C:
				if fence.Check(active) != nil {
					cancel()
					return
				}
			}
		}
	}()
	stopped := false
	joinHeartbeat := func() {
		if !stopped {
			close(stopHeartbeat)
			<-done
			stopped = true
		}
	}
	defer func() { cancel(); joinHeartbeat() }()
	err = pause(active, fence)
	// No heartbeat may race the final inspection or acknowledged rollback.
	joinHeartbeat()
	if err != nil {
		return err
	}
	if active.Err() != nil || fence.Check(active) != nil {
		return ErrUpgradeFence
	}
	// No row writes were performed. Rollback releases only administrative locks.
	if err = tx.Rollback(); err != nil {
		return ErrUpgradeFence
	}
	return nil
}

// ExpiresAt is the original deadline, never renewed by protocol checks.
func (f *UpgradeFence) ExpiresAt() time.Time { return f.deadline }
