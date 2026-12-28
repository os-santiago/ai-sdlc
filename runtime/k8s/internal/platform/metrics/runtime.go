package metrics

import "time"

// The runtime's metrics and their bounded label values. See
// docs/operations/metrics.md for the list and its cardinality.

// Components are the runtime processes that serve /metrics.
var Components = []string{"intake", "admission-controller", "orchestrator", "worker", "release-manager", "relay", "verifier", "provenance-verifier", "build-controller", "deployer"}

// QueueStages are the queues whose waiting work is sampled.
var QueueStages = []string{"execution", "verification", "review", "publication", "outbox"}

// Loops are the reconcilers that log a "stopped safely" line.
var Loops = []string{
	// worker
	"candidate", "repository-readiness",
	// verifier
	"review", "verification", "publication-handoff", "repair-handoff",
	// provenance verifier
	"provenance", "promotion-dispatch",
	// release manager
	"publication", "merged-source-dispatch", "merge", "external-review", "ci-failure-repair", "admission-feedback", "stop-feedback", "readiness-feedback", "terminal", "production-dispatch", "promotion", "planned-release-dispatch",
	// build controller
	"build",
	// deployer
	"deployment", "deployment-completion-dispatch",
}

// Unclassified is the stop stage of a loop that has no bounded diagnostic.
const Unclassified = "unclassified"

// ModelRoles are the broker paths that call the model gateway. The
// one-call reviewer confirmation of an already-satisfied decision
// (reviewflow.AlreadySatisfiedReviewer) counts under its own role so it
// never mixes into the review calls' "reviewer" series.
var ModelRoles = []string{"generator", "reviewer", "reviewer-confirmation"}

// Model call outcome classes, from the broker's view of one gateway call.
const (
	ModelSuccess         = "success"          // a valid assistant completion
	ModelTimeout         = "timeout"          // the call deadline ended first
	ModelCanceled        = "canceled"         // the caller canceled the call (for example on shutdown)
	ModelTransport       = "transport"        // connection or transport failure
	ModelStatus4xx       = "status-4xx"       // the gateway answered 4xx
	ModelStatus5xx       = "status-5xx"       // the gateway answered 5xx
	ModelStatusOther     = "status-other"     // any other non-200 status
	ModelInvalidResponse = "invalid-response" // 200 with a refused body
	ModelRejected        = "rejected"         // refused before any request
	// The gateway answered 413: the request does not fit the upstream's
	// request limit even with earlier tool results compacted (issue #1015).
	ModelRequestTooLarge = "request-too-large"
)

// ModelOutcomes lists every model call outcome class.
var ModelOutcomes = []string{ModelSuccess, ModelTimeout, ModelCanceled, ModelTransport, ModelStatus4xx, ModelStatus5xx, ModelStatusOther, ModelInvalidResponse, ModelRejected, ModelRequestTooLarge}

// DeliveryOutcomes are the results of one claimed publication or merge
// attempt of the release manager. Quarantine is a standing state, not an
// attempt, and is not counted.
var DeliveryOutcomes = []string{"published", "publication-stopped", "merged", "merge-stopped", "required-check-failed", "required-check-infra-retry", "non-required-check-infra-failure", "non-required-check-failed"}

// ReconciliationEffects and ReconciliationOutcomes are the closed label sets of
// one read-only reconciliation of an uncertain publication effect
// (publicationrecovery.Step).
var ReconciliationEffects = []string{"tree", "commit", "branch", "pull-request"}
var ReconciliationOutcomes = []string{"completed", "not-sent", "mismatch", "unavailable", "unplanned", "unproven", "base-moved"}

// MergeReconciliationOutcomes is the closed label set of one read-only
// reconciliation of an uncertain merge effect (mergerecovery.Step).
var MergeReconciliationOutcomes = []string{"completed", "not-sent", "mismatch", "unavailable", "unplanned", "resolved"}

// ModelCallBuckets span a fast local answer up to the 600 s ceiling.
var ModelCallBuckets = []float64{1, 2.5, 5, 10, 20, 30, 60, 90, 120, 180, 300, 450, 600}

var (
	queueDepth = Default.NewGauge("ai_sdlc_queue_depth",
		"Work items waiting per queue, sampled from the store (capped at 10000).",
		OneOf("component", Components...), OneOf("stage", QueueStages...))
	stops = Default.NewCounter("ai_sdlc_stops_total",
		"Reconciler cycles that stopped safely, by loop and bounded diagnostic stage.",
		OneOf("component", Components...), OneOf("loop", Loops...), Bounded("stage"))
	modelCalls = Default.NewCounter("ai_sdlc_model_calls_total",
		"Model gateway calls made by the broker, by role and outcome class.",
		OneOf("role", ModelRoles...), OneOf("outcome", ModelOutcomes...))
	modelCallSeconds = Default.NewHistogram("ai_sdlc_model_call_duration_seconds",
		"Duration of model gateway calls made by the broker, by role and outcome class.",
		ModelCallBuckets, OneOf("role", ModelRoles...), OneOf("outcome", ModelOutcomes...))
	deliveries = Default.NewCounter("ai_sdlc_deliveries_total",
		"Publication and merge attempts of the release manager, by outcome.",
		OneOf("outcome", DeliveryOutcomes...))
	reconciliations = Default.NewCounter("ai_sdlc_publication_reconciliations_total",
		"Read-only reconciliations of uncertain publication effects, by effect kind and outcome.",
		OneOf("effect", ReconciliationEffects...), OneOf("outcome", ReconciliationOutcomes...))
	mergeReconciliations = Default.NewCounter("ai_sdlc_merge_reconciliations_total",
		"Read-only reconciliations of uncertain merge effects, by outcome.",
		OneOf("outcome", MergeReconciliationOutcomes...))
	alreadySatisfiedReviews = Default.NewCounter("ai_sdlc_already_satisfied_reviews_total",
		"Independent reviewer confirmations of an already-satisfied verification decision, by outcome.",
		OneOf("outcome", AlreadySatisfiedReviewOutcomes...))
	mergeAttemptsExhausted = Default.NewCounter("ai_sdlc_merge_attempts_exhausted_total",
		"Publications whose last allowed merge attempt stopped before any send; none is attempted again.")
	mergeWaiting = Default.NewGauge("ai_sdlc_merge_waiting",
		"Published pull requests whose latest merge gate observation (within 30 minutes) waits on each blocker.",
		OneOf("reason", MergeWaitReasons...))
	mergeUnresolvedThreads = Default.NewGauge("ai_sdlc_merge_unresolved_review_threads",
		"Known unresolved review threads on the published pull requests counted by ai_sdlc_merge_waiting.")
	mergeParked = Default.NewGauge("ai_sdlc_merge_parked",
		"Published pull requests the merge loop has parked (observed closed, or merged outside the controller), by reason.",
		OneOf("reason", MergeParkReasons...))
	quarantined = Default.NewGauge("ai_sdlc_quarantined",
		"1 while an unresolved uncertain effect quarantines a journal of the release manager, 0 when none does.",
		OneOf("journal", QuarantineJournals...))
	intakeHeld = Default.NewGauge("ai_sdlc_intake_held",
		"Eligible issues the intake holds, by reason, after its latest complete scan (repository-busy: another issue's lane of the repository is not terminal; repository-not-ready: the base revision is not ready or its readiness is being checked; dependency-pending: a dependency disposition is deciding the issue; dependency-not-affected: the issue ended at intake as not affected).",
		OneOf("reason", IntakeHoldReasons...))
	intakeHoldReleaseFailures = Default.NewCounter("ai_sdlc_intake_hold_release_failures_total",
		"Complete intake scans that could not release the repository lane holds they no longer renewed; ai_sdlc_intake_held keeps its previous value.")
	mergeStranded = Default.NewCounter("ai_sdlc_merge_stranded_total",
		"Published pull requests the merge loop no longer selects because an upgrade changed what their generation, review or verification was recorded under, or because a retry published a newer generation of the same issue (reason retried), by reason, counted once each (docs/operations/merge-controller.md#stranded-publications).",
		OneOf("reason", MergeStrandedReasons...))
	ciFailureRepairSteps = Default.NewCounter("ai_sdlc_ci_failure_repair_steps_total",
		"CI-failure repair decisions of the release manager for a failed required check, by state (docs/operations/ci-failure-repair.md).",
		OneOf("state", CIFailureRepairStates...))
	intakeLaneCheckUnavailable = Default.NewCounter("ai_sdlc_intake_lane_check_unavailable_total",
		"Eligible issue revisions the intake recorded without the repository lane check because it could not run (one lane per repository was not enforced for them).")
	intakeReadinessFailOpen = Default.NewCounter("ai_sdlc_intake_readiness_fail_open_total",
		"Eligible issue revisions the intake recorded without a ready repository, by warning: readiness-error (every readiness attempt ended in an infrastructure error), readiness-unclaimed, readiness-overdue, gate-unavailable (the gate could not run).",
		OneOf("warning", IntakeReadinessWarnings...))
	intakeAuthorizationUnavailable = Default.NewCounter("ai_sdlc_intake_authorization_unavailable_total",
		"Eligible dependency advisory issues the intake skipped in a scan because their authorization could not be read completely, by reason: label-event (the authorizing label event), authorship (the GraphQL read), body-mismatch, updated-mismatch (docs/operations/metrics.md#intake-authorization).",
		OneOf("reason", IntakeAuthorizationUnavailableReasons...))
	intakeAuthorizationUnavailableIssues = Default.NewGauge("ai_sdlc_intake_authorization_unavailable_issues",
		"Issues whose authorization was unavailable in at least 5 intake scans in a row (in memory: a restart resets it); each keeps its hold and its open dependency disposition until a scan reads it.")
	candidateFormats = Default.NewCounter("ai_sdlc_candidate_format_total",
		"Format step outcomes at candidate capture, by outcome and reason (docs/operations/metrics.md#candidate-format): skipped/infrastructure and skipped/formatter-unavailable mean the manifest's formatter could not run, so candidates reach verification unformatted.",
		OneOf("outcome", CandidateFormatOutcomes...), OneOf("reason", CandidateFormatReasons...))
	intakeReadinessInherited = Default.NewCounter("ai_sdlc_intake_readiness_inherited_total",
		"Eligible issue revisions the intake recorded on an earlier base revision's recent ready result while their own base revision was checked for the first time (readiness-inherited, docs/operations/repository-readiness.md).")
)

// IntakeReadinessInherited counts n revisions recorded with
// readiness-inherited; n below 1 records nothing.
func IntakeReadinessInherited(n int) {
	if n > 0 {
		intakeReadinessInherited.Add(float64(n))
	}
}

// IntakeAuthorizationUnavailableReasons is the closed label set of
// unavailable authorization reads (intake.AuthorizationUnavailableReasons).
var IntakeAuthorizationUnavailableReasons = []string{"label-event", "authorship", "body-mismatch", "updated-mismatch"}

// IntakeAuthorizationUnavailable counts n issues skipped for reason;
// reasons outside the closed set and n below 1 record nothing.
func IntakeAuthorizationUnavailable(reason string, n int) {
	for _, r := range IntakeAuthorizationUnavailableReasons {
		if r == reason && n > 0 {
			intakeAuthorizationUnavailable.Add(float64(n), r)
		}
	}
}

// IntakeAuthorizationUnavailableIssues records how many issues are past the
// unavailable streak; negative counts record 0.
func IntakeAuthorizationUnavailableIssues(n int) {
	intakeAuthorizationUnavailableIssues.Set(float64(max(n, 0)))
}

// IntakeReadinessWarnings is the closed label set of readiness fail-open
// warnings (readiness.WarnError, WarnUnclaimed, WarnOverdue, and the gate
// itself unavailable).
var IntakeReadinessWarnings = []string{"readiness-error", "readiness-unclaimed", "readiness-overdue", "gate-unavailable"}

// IntakeReadinessFailOpen counts n revisions recorded with warning; warnings
// outside the closed set and n below 1 record nothing.
func IntakeReadinessFailOpen(warning string, n int) {
	for _, w := range IntakeReadinessWarnings {
		if w == warning && n > 0 {
			intakeReadinessFailOpen.Add(float64(n), w)
		}
	}
}

// CIFailureRepairStates is the closed label set of CI-failure repair
// decisions (cifailureflow.States).
var CIFailureRepairStates = []string{"disabled", "round-open", "budget-exhausted", "lineage-refused", "plan-ready", "derived"}

// CIFailureRepair counts one CI-failure repair decision by its state.
// Values outside the closed set are recorded as "other".
func CIFailureRepair(state string) { ciFailureRepairSteps.Inc(state) }

// IntakeHoldReasons is the closed label set of intake holds
// (store.LaneHoldReason, store.LaneHoldNotReady,
// store.LaneHoldDispositionPending, store.LaneHoldNotAffected).
var IntakeHoldReasons = []string{"repository-busy", "repository-not-ready", "dependency-pending", "dependency-not-affected"}

// IntakeHeld records how many eligible issues the intake holds for reason
// after a complete scan; reasons outside the closed set are dropped and
// negative counts record 0.
func IntakeHeld(reason string, held int) {
	for _, r := range IntakeHoldReasons {
		if r != reason {
			continue
		}
		if held < 0 {
			held = 0
		}
		intakeHeld.Set(float64(held), r)
	}
}

// IntakeHoldReleaseFailed counts a complete scan whose hold release failed.
func IntakeHoldReleaseFailed() { intakeHoldReleaseFailures.Inc() }

// IntakeLaneCheckUnavailable counts eligible revisions recorded without the
// repository lane check (the check failed open); n below 1 records nothing.
func IntakeLaneCheckUnavailable(n int) {
	if n > 0 {
		intakeLaneCheckUnavailable.Add(float64(n))
	}
}

// MergeWaitReasons is the closed label set of merge gate blockers
// (mergegate.Reasons).
var MergeWaitReasons = []string{"native-protection-insufficient", "checks-not-passed", "review-changes-requested", "review-threads-unresolved", "native-merge-not-ready"}

// MergeWaiting records how many published pull requests currently wait on
// each gate blocker (their latest wait, observed within the last 30
// minutes), 0 for blockers none waits on, and their known unresolved review
// threads. Reasons outside the closed set are dropped, not recorded; negative
// values count as 0.
func MergeWaiting(reasons map[string]int, unresolvedThreads int) {
	for _, r := range MergeWaitReasons {
		v := reasons[r]
		if v < 0 {
			v = 0
		}
		mergeWaiting.Set(float64(v), r)
	}
	if unresolvedThreads < 0 {
		unresolvedThreads = 0
	}
	mergeUnresolvedThreads.Set(float64(unresolvedThreads))
}

// MergeParkReasons is the closed label set of merge park reasons
// (mergeflow.ParkReasons).
var MergeParkReasons = []string{"closed", "merged-outside", "refusal-denied"}

// MergeParked records how many published pull requests are parked, per
// reason; reasons outside the closed set are dropped.
func MergeParked(parked map[string]int) {
	for _, r := range MergeParkReasons {
		v := parked[r]
		if v < 0 {
			v = 0
		}
		mergeParked.Set(float64(v), r)
	}
}

// ForgetMergeWaiting drops the merge wait series when the merge loop cannot
// run (its credential or runtime is unavailable), rather than leaving their
// last values.
func ForgetMergeWaiting() {
	for _, r := range MergeWaitReasons {
		mergeWaiting.Delete(r)
	}
	mergeUnresolvedThreads.Delete()
	for _, r := range MergeParkReasons {
		mergeParked.Delete(r)
	}
}

// QuarantineJournals are the release manager journals an uncertain effect can
// quarantine.
var QuarantineJournals = []string{"publication", "merge"}

// MaxQueueDepth caps the sampled count, so the query stays bounded.
const MaxQueueDepth = 10000

// SetQueueDepth records the waiting work of one queue.
func SetQueueDepth(component, stage string, depth int64) {
	if depth > MaxQueueDepth {
		depth = MaxQueueDepth
	}
	queueDepth.Set(float64(depth), component, stage)
}

// ForgetQueueDepth drops a queue whose depth could not be read.
func ForgetQueueDepth(component, stage string) { queueDepth.Delete(component, stage) }

// Stop counts one "stopped safely" line. stage must be a fixed constant or
// the output of a bounded diagnostic function (for example
// execution.DiagnosticStage), never error text.
func Stop(component, loop, stage string) { stops.Inc(component, loop, stage) }

// ModelCall counts one broker call to the model gateway and its duration.
func ModelCall(role, outcome string, elapsed time.Duration) {
	modelCalls.Inc(role, outcome)
	modelCallSeconds.Observe(elapsed.Seconds(), role, outcome)
}

// CandidateFormatOutcomes and CandidateFormatReasons are the closed label
// sets of the format step's evidence at capture (candidateformat outcomes
// and reasons; "none" for an outcome without a reason).
var CandidateFormatOutcomes = []string{"applied", "unchanged", "failed", "refused", "skipped"}
var CandidateFormatReasons = []string{"none", "formatter-exit", "formatter-timeout", "result-invalid", "not-idempotent", "removed-file", "truncated",
	"unknown-path", "untouched-path", "outside-paths", "harness", "publication-scope", "publication-limits", "reverts-candidate", "installation", "time",
	"dependencies-unavailable", "external-review", "infrastructure", "candidate-invalid", "formatter-unavailable"}

// CandidateFormat counts one format step outcome at capture. An empty
// reason is "none"; values outside the closed sets are recorded as
// "other".
func CandidateFormat(outcome, reason string) {
	if reason == "" {
		reason = "none"
	}
	candidateFormats.Inc(outcome, reason)
}

// AlreadySatisfiedReviewOutcomes is the closed label set of the independent
// reviewer's confirmation of an already-satisfied verification decision
// (verificationflow.ReviewConfirmed, ReviewDisagreed, ReviewUncertain).
var AlreadySatisfiedReviewOutcomes = []string{"confirmed", "disagreed", "uncertain"}

// AlreadySatisfiedReview counts one confirmation of an already-satisfied
// decision by its outcome. Values outside the closed set are recorded as
// "other"; never pass model text.
func AlreadySatisfiedReview(outcome string) { alreadySatisfiedReviews.Inc(outcome) }

// Delivery counts one terminal publication or merge outcome.
func Delivery(outcome string) { deliveries.Inc(outcome) }

// Reconciliation counts one reconciliation step of an uncertain publication
// effect. Values outside the closed sets are recorded as "other".
func Reconciliation(effect, outcome string) { reconciliations.Inc(effect, outcome) }

// MergeReconciliation counts one reconciliation step of an uncertain merge
// effect. Values outside the closed set are recorded as "other".
func MergeReconciliation(outcome string) { mergeReconciliations.Inc(outcome) }

// MergeStrandedReasons is the closed reason set of stranded publications
// (store.StrandingReasons).
var MergeStrandedReasons = []string{"authority", "intake", "execution-profile", "review-profile", "review-configuration", "recipe", "retried"}

// MergeStranded counts one publication newly stranded for reason. Values
// outside the closed set are recorded as "other".
func MergeStranded(reason string) { mergeStranded.Inc(reason) }

// MergeAttemptsExhausted counts one publication whose last allowed merge
// attempt stopped before any send. It needs an operator: the issue must be
// re-delivered.
func MergeAttemptsExhausted() { mergeAttemptsExhausted.Inc() }

// Quarantined records whether a journal is quarantined.
func Quarantined(journal string, blocked bool) {
	v := 0.0
	if blocked {
		v = 1
	}
	quarantined.Set(v, journal)
}

// ForgetQuarantined drops a journal whose quarantine could not be read, rather
// than leaving its last value.
func ForgetQuarantined(journal string) { quarantined.Delete(journal) }

// ReceiverOperations is the closed label set of signed component operations
// (the authority operation catalog; delivery tests keep the two equal).
var ReceiverOperations = []string{
	"admit-issue", "plan-admission", "execute-work", "record-attempt", "verify-artifact",
	"repair-candidate", "stop-rejected-work", "repair-external-review", "publish-candidate",
	"merge-publication", "build-merged", "verify-built", "promote-artifact", "record-release",
	"deploy-release", "record-deployment", "record-production",
}

// Receiver rejection reasons: why a component refused one signed delivery.
// The first two come from the runtime boundary before any inbox runs; the
// rest are the inbox's own error codes.
const (
	RejectOperationNotEnabled = "operation-not-enabled"  // a known operation the installed flags do not open here
	RejectMaintenance         = "runtime-in-maintenance" // any other path or method
	RejectUnknownOperation    = "unknown-operation"
	RejectPolicyUnavailable   = "policy-unavailable"
	RejectIdentityUnavailable = "identity-unavailable"
	RejectInvalidEnvelope     = "invalid-envelope"
	RejectAuthorityDenied     = "authority-denied"
	RejectEventConflict       = "event-conflict"
	RejectDeliveryUnavailable = "delivery-unavailable"
)

// ReceiverRejectionReasons lists every receiver rejection reason.
var ReceiverRejectionReasons = []string{RejectOperationNotEnabled, RejectMaintenance, RejectUnknownOperation, RejectPolicyUnavailable,
	RejectIdentityUnavailable, RejectInvalidEnvelope, RejectAuthorityDenied, RejectEventConflict, RejectDeliveryUnavailable}

var receiverRejections = Default.NewCounter("ai_sdlc_receiver_rejections_total",
	"Signed deliveries a component refused, by receiving component, operation and reason.",
	OneOf("component", Components...), OneOf("operation", ReceiverOperations...), OneOf("reason", ReceiverRejectionReasons...))

// ReceiverRejection counts one refused delivery. Values outside the closed
// sets are recorded as "other"; never pass request text.
func ReceiverRejection(component, operation, reason string) {
	receiverRejections.Inc(component, operation, reason)
}
