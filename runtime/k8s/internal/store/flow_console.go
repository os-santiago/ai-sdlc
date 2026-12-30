package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/enginetelemetry"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewresult"
)

// FlowConsoleComponent is the optional read-only observer of the journal
// (docs/operations/flow-console.md). It is not a workflow component: it holds
// no outbox, inbox or nonce privileges, writes nothing, and reads only the
// timeline columns below. Its role exists only while the installation's
// credential document names it.
const FlowConsoleComponent = "flow-console"

// FlowConsoleRole is the dedicated login role of the flow console.
const FlowConsoleRole = "aisdlc_flow_console"

// flowConsoleColumns is the closed timeline surface: identifiers, states,
// bounded reasons, counts and timestamps. Payloads, receipts, proofs, digests,
// claim tokens, pod/resource identities, deltas, model observations and issue
// content are deliberately absent. execution_candidates.generation_trace
// (0056) is the content-free step trace: enumerated tool classes, outcomes
// and size buckets only. execution_failures.no_change_cause and
// no_change_counts (0076) are the no-change diagnostic: a fixed cause and
// bounded counts only. execution_failures.model_stop (0091) is the model call
// stop of a model-failure exit, from a fixed set. execution_failures.syntax_path
// and syntax_line (0106) locate the first unparseable changed file of a
// syntax-invalid exit: a clean repository path and a line. Migrations 0039, 0047, 0049, 0050 and 0052 add the matching
// SELECT policies on tables with row security; this list is the column grant.
var flowConsoleColumns = map[string][]string{
	"plans":      {"id", "repository"},
	"work_items": {"plan_id", "uuid", "issue_numbers", "status", "created_at", "updated_at"},
	// Every observed revision (intake_observations keeps only the latest
	// one per issue). payload, revision, event_id and config_digest are
	// never granted: the payload is the issue content.
	"intake_revisions":      {"repository", "issue_number", "generation", "observed_at"},
	"admissions":            {"repository", "issue_number", "decision", "risk", "created_at", "updated_at"},
	"execution_requests":    {"id", "work_item_uuid", "attempt", "repository", "state", "stop_reason", "expires_at", "claim_until", "created_at", "updated_at"},
	"execution_lifecycles":  {"request_id", "phase", "cleanup_state", "cleanup_attempts", "created_at", "updated_at"},
	"execution_effects":     {"request_id", "kind", "created_at", "completed_at"},
	"execution_failures":    {"request_id", "exit_code", "observed_at", "no_change_cause", "no_change_counts", "model_stop", "syntax_path", "syntax_line"},
	"execution_candidates":  {"request_id", "changes", "model_calls", "created_at", "generation_trace"},
	"execution_models":      {"request_id", "allocation_id", "created_at"},
	"model_calls":           {"allocation_id", "sequence", "state", "response_status", "input_bytes", "output_bytes", "response_handed_off_at"},
	"verification_requests": {"id", "candidate_id", "state", "reason", "cleanup_state", "expires_at", "claim_until", "created_at"},
	"verification_effects":  {"request_id", "kind", "created_at", "completed_at", "not_sent_at"},
	"review_runs":           {"id", "candidate_id", "work_item_uuid", "state", "reason", "cleanup_state", "expires_at", "claim_until", "created_at"},
	"review_effects":        {"run_id", "kind", "created_at", "completed_at", "not_sent_at"},
	"review_model_calls":    {"run_id", "sequence", "state", "input_bytes", "output_bytes", "created_at", "handed_off_at"},
	"publication_requests":  {"id", "candidate_id", "state", "reason", "expires_at", "claim_until", "commit_time", "created_at"},
	"publication_effects":   {"request_id", "kind", "created_at", "completed_at", "not_sent_at"},
	"published_records":     {"publication_id", "published_at"},
	"merge_requests":        {"id", "publication_id", "state", "reason", "expires_at", "claim_until", "merged_at", "created_at"},
	"merge_effects":         {"request_id", "created_at", "completed_at", "not_sent_at"},
	// Generator tool calls (0042): state and times only. The request and
	// summary digests, the PipelineRun and ConfigMap names, the revision and
	// the tree are never granted.
	"tool_calls": {"allocation_id", "sequence", "state", "created_at", "finished_at"},
	// External review repair (0043, 0044): round numbers, states, lineage
	// identifiers and times. The sanitized review items, lineage, feedback
	// and reply body digests, the result head and tree, comment IDs and the
	// IDs and the child payload are never granted.
	"external_review_rounds": {"id", "publication_id", "round", "state", "deadline_at", "created_at", "finished_at", "republication_id"},
	// The thread ID (an opaque forge node ID) only keys the reply's event id;
	// it is never emitted.
	"external_review_replies":    {"publication_id", "thread_id", "kind", "code", "round_id", "state", "resolve", "resolve_state", "created_at", "finished_at", "resolve_started_at"},
	"external_repair_executions": {"child_request_id", "round_id", "attempt", "created_at"},
	// Repair lineage and verification repair decisions (0049): which parent
	// kind a child generation has, and each decision's outcome. The child
	// payload, handoff and failure digests and the summary are never granted.
	"execution_repairs":            {"child_request_id", "parent_verification_id", "created_at"},
	"verification_repair_handoffs": {"verification_id", "work_item_uuid", "outcome", "created_at"},
	// Review repair decisions (0112, issue #1876): each request for changes'
	// repair outcome, so a refusal whose repair budget was spent is named.
	// The payload and its digest are never granted.
	"review_repair_handoffs": {"review_id", "work_item_uuid", "outcome", "created_at"},
	// Verification stops (0050): when the verifier stopped a verification
	// and, for a decision refusal, the enumerated decide reason.
	"verification_stops": {"verification_id", "decision", "stopped_at"},
	// Delivery journal (0052): each run's module, merged revision, state,
	// stage, closed reason and times, and each effect's kind, outcome,
	// closed diagnostic, released image digest and times. The claim token,
	// the PipelineRun and Deployment names and uids, the previous image and
	// the release record are never granted.
	"delivery_runs":    {"id", "merge_id", "module", "repository", "issue_number", "source_sha", "merged_at", "state", "stage", "reason", "cause", "created_at", "updated_at", "finished_at"},
	"delivery_effects": {"run_id", "kind", "image", "outcome", "diagnostic", "created_at", "completed_at"},
	// Delivery quarantine clears (0064): which quarantined run was cleared
	// and when. The operator's name and note are never granted.
	"delivery_quarantine_clears": {"run_id", "cleared_at"},
	// Intake lane holds (0072): which issue the intake holds, why (the
	// bounded reason), since when, when it last renewed the hold and when
	// it released it. The blocking issue is never granted.
	"intake_lane_holds": {"repository", "issue_number", "reason", "cause", "held_since", "observed_at", "released_at"},
	// Stranded publications (0084): which publication the merge loop no
	// longer selects, the closed reason, its supersession state and times.
	// The pull request, branch and comment ID are never granted.
	"merge_strandings": {"publication_id", "repository", "issue_number", "reason", "state", "first_observed_at", "observed_at", "finished_at"},
	// Review findings (0086): the enumerated findings of a request for
	// changes, each an acceptance criterion index, a category and a
	// severity from closed sets. The reviewer's text (review_feedback) is
	// never granted.
	"review_findings": {"review_id", "ordinal", "criterion", "category", "severity"},
	// Engine self-reported metrics (0094, issue #1670): each attempt's
	// status, closed enums, counts, durations, the engine version and
	// commit and the per-tool outcomes by registered tool name. All of it
	// is an unauthenticated self-report (self_reported). The pod identity
	// and the full record are never granted.
	"execution_engine_metrics": {"request_id", "worker_exit_code", "status", "reason", "runs", "valid_runs", "engine_version", "engine_revision",
		"exit_kind", "budget_kind", "launcher_budget", "budget_agreement", "no_change_cause", "error_class", "iterations", "model_calls",
		"failed_model_calls", "tool_calls", "tool_ok", "tool_errors", "tool_refused", "mcp_calls", "refused_writes", "prompt_tokens",
		"completion_tokens", "cached_tokens", "model_wait_ms", "run_ms", "total_ms", "max_request_bytes", "files_written", "tools",
		"rewrites", "self_reported", "observed_at"},
}

// flowConsoleOptionalTables are read only when the console holds their
// column grants: an installation whose roles were provisioned before these
// grants existed still shows every other stage (FlowJournal.Partial says
// the rest is missing) instead of failing the whole read.
var flowConsoleOptionalTables = []string{"tool_calls", "external_review_rounds", "external_review_replies", "external_repair_executions", "execution_repairs", "verification_repair_handoffs", "review_repair_handoffs", "verification_stops", "delivery_runs", "delivery_effects", "delivery_quarantine_clears", "intake_lane_holds", "merge_strandings", "review_findings", "execution_engine_metrics"}

// FlowConsoleGrants returns the column grants in a stable order.
func FlowConsoleGrants() []string {
	tables := make([]string, 0, len(flowConsoleColumns))
	for table := range flowConsoleColumns {
		tables = append(tables, table)
	}
	sort.Strings(tables)
	grants := make([]string, 0, len(tables))
	for _, table := range tables {
		grants = append(grants, `GRANT SELECT (`+strings.Join(flowConsoleColumns[table], ",")+`) ON `+table+` TO `+FlowConsoleRole)
	}
	// The held revision's admission decision (0085): one decision, never
	// the revision, payload or digest it is matched by.
	return append(grants, `GRANT EXECUTE ON FUNCTION `+flowConsoleHeldDecision+` TO `+FlowConsoleRole)
}

// AssertFlowConsole refuses any identity other than the dedicated, unelevated
// flow console role: the bootstrap owner or a component credential must never
// serve the console, even in local mode.
func AssertFlowConsole(ctx context.Context, q Querier) error {
	return assertRole(ctx, q, FlowConsoleRole)
}

// reconcileFlowConsoleRole runs inside role provisioning. With a credential it
// creates or adopts only the managed observer role and grants exactly the
// timeline columns. Without one it leaves an absent role absent and disables a
// managed one (NOLOGIN, every privilege revoked), so turning the console off
// in the credential document withdraws its database access.
func reconcileFlowConsoleRole(ctx context.Context, tx *sql.Tx, quotedSchema string, columnRevocations []string, password string, enabled bool) error {
	return reconcileOptionalRole(ctx, tx, optionalRole{component: FlowConsoleComponent, role: FlowConsoleRole, failure: "flow console privilege reconciliation failed"},
		quotedSchema, columnRevocations, password, enabled, FlowConsoleGrants())
}

// FlowLink binds a stage row to its work item and attempt.
type FlowLink struct {
	WorkItem   string
	Attempt    int
	Repository string
}

type FlowIntake struct {
	Repository string
	Issue      int
	Generation int64
	ObservedAt time.Time
}

// FlowIntakeHold is an issue the intake holds without recording it for
// dispatch, because another issue's lane of the repository is not terminal
// (0072); since issue #1355 it is recorded admission-only meanwhile.
type FlowIntakeHold struct {
	Repository string
	Issue      int
	Reason     string
	// Cause is a readiness hold's cause (migration 0078): checking, or a
	// definitive readiness cause; empty for a lane hold.
	Cause      string
	HeldSince  time.Time
	ObservedAt time.Time
	// ReleasedAt is set once the hold ended (the issue was recorded, or a
	// complete scan no longer held it).
	ReleasedAt *time.Time
	// HeldDecision is admission's decision of the held revision itself
	// (migration 0085, issue #1384): the admission whose issue revision
	// names the issue's newest admission-only intake revision. It is empty
	// while that revision is undecided, and when the console cannot read it
	// (roles provisioned before its grant; FlowJournal.Partial says so).
	HeldDecision string
}

type FlowAdmission struct {
	Repository           string
	Issue                int
	Decision, Risk       string
	CreatedAt, UpdatedAt time.Time
}

type FlowWorkItem struct {
	UUID, Repository     string
	Issues               []int
	Status               string
	CreatedAt, UpdatedAt time.Time
}

type FlowExecution struct {
	ID string
	FlowLink
	State, StopReason               string
	CreatedAt, UpdatedAt, ExpiresAt time.Time
	ClaimUntil                      *time.Time
	Phase, Cleanup                  string
	CleanupAttempts                 int
	LifecycleAt, LifecycleUpdated   *time.Time
	ExitCode                        *int
	FailedAt                        *time.Time
	Changes, ModelCalls             *int
	CandidateAt                     *time.Time
	// Trace is the candidate's stored generation step trace
	// (steptrace.Record.Encode), empty when it has none.
	Trace string
	// NoChangeCause and NoChangeCounts are the stored no-change diagnostic
	// of an initial generation's exit 10 (nochange cause and attribute
	// form, issue #1331), empty when it has none.
	NoChangeCause, NoChangeCounts string
	// ModelStop is the stored model call stop of a model-failure exit (27):
	// one of ModelStops (migration 0091, issue #1634), empty when it has
	// none.
	ModelStop string
	// SyntaxPath and SyntaxLine locate the first unparseable changed file of
	// a syntax-invalid exit (29, migration 0106, issue #1831); SyntaxPath is
	// empty when the row has none.
	SyntaxPath string
	SyntaxLine int
	// Engine is the attempt's engine self-report (execution_engine_metrics,
	// migration 0094, issue #1670) when the console may read it, nil when
	// the attempt has none. It is an unauthenticated self-report.
	Engine *FlowEngine
}

// FlowEngine is one attempt's engine self-report as the flow console reads
// it: closed enums, counts and durations, the engine version and commit and
// per-tool outcomes by registered tool name. Never the pod or the record.
type FlowEngine struct {
	WorkerExitCode                                        int
	Status, Reason                                        string
	Runs, ValidRuns                                       int
	EngineVersion, EngineRevision                         string
	ExitKind, BudgetKind, LauncherBudget, BudgetAgreement string
	NoChangeCause, ErrorClass                             string
	Iterations, ModelCalls, FailedModelCalls              int64
	ToolCalls, ToolOK, ToolErrors, ToolRefused, MCPCalls  int64
	RefusedWrites, PromptTokens, CompletionTokens, Cached int64
	ModelWaitMs, RunMs, TotalMs, MaxRequestBytes, Files   int64
	Tools                                                 map[string]enginetelemetry.ToolCounts
	ObservedAt                                            time.Time
}

// FlowEffect is one durable external effect of a stage (a Kubernetes object,
// a forge write). Its digest, token and receipt are never read.
// FlowRepair is the parent kind of one repair child generation:
// "verification" (a refused verification) or "review" (a request for
// changes).
type FlowRepair struct {
	Child string
	Kind  string
}

// FlowRepairDecision is one verification repair decision: forwarded (a child
// is being derived) or a terminal outcome, on the lane and attempt of the
// refused candidate.
type FlowRepairDecision struct {
	FlowLink
	VerificationID string
	Outcome        string
	CreatedAt      time.Time
	// RepairedKind is the repair kind the refused candidate was itself
	// derived by ("verification" or "review"), or "" for an original
	// (execution_repairs of the candidate, read with the decision, so a
	// lineage row older than the read window still counts; issue #1876).
	RepairedKind string
}

// FlowReviewRepairDecision is one review repair decision (0112, issue
// #1876): forwarded or a terminal outcome of a request for changes, on the
// lane and attempt of the refused candidate.
type FlowReviewRepairDecision struct {
	FlowLink
	ReviewID  string
	Outcome   string
	CreatedAt time.Time
	// RepairedKind is as in FlowRepairDecision.
	RepairedKind string
}

type FlowEffect struct {
	Parent, Kind           string
	CreatedAt              time.Time
	CompletedAt, NotSentAt *time.Time
}

// FlowModelCall is one generator (model_calls) or reviewer
// (review_model_calls) call. Generator calls record no start time: Start is
// the previous handoff, or the allocation for the first call.
type FlowModelCall struct {
	Parent              string
	Sequence            int
	State               string
	Status              *int
	InputBytes          int
	OutputBytes         *int
	CreatedAt, Finished *time.Time
	WindowStart         time.Time
}

// FlowToolCall is one generator tool run (tool_calls) of an execution: its
// state and times. Parent is the execution request.
type FlowToolCall struct {
	Parent     string
	Sequence   int
	State      string
	CreatedAt  time.Time
	FinishedAt *time.Time
}

// FlowReviewRound is one external review repair round of a published
// candidate, with its child generation when one was derived. The link is the
// published candidate's work item and attempt.
type FlowReviewRound struct {
	ID string
	FlowLink
	Publication    string
	Round          int
	State          string
	DeadlineAt     time.Time
	CreatedAt      time.Time
	FinishedAt     *time.Time
	Republication  string
	ChildAttempt   int
	ChildCreatedAt *time.Time
}

// FlowReviewReply is one reply ai-sdlc posted (or intended to post) to a
// review thread of a published candidate, and its resolution. Round is 0 for
// a reply outside any round (a not-applicable thread). Thread is the opaque
// thread ID, used only to key the event id. The thread's content and the
// reply text are never read.
type FlowReviewReply struct {
	FlowLink
	Publication      string
	Thread           string
	Round            int
	Kind, Code       string
	State            string
	Resolve          bool
	ResolveState     string
	CreatedAt        time.Time
	FinishedAt       *time.Time
	ResolveStartedAt *time.Time
}

// FlowDelivery is one delivery run of one module of a merged change (0052),
// on the merged candidate's lane: the issue, and the work item and attempt
// when the merge chain is readable.
type FlowDelivery struct {
	ID, MergeID string
	FlowLink
	Issue                       int
	Module, Revision            string
	MergedAt                    time.Time
	State, Stage, Reason, Cause string
	CreatedAt, UpdatedAt        time.Time
	FinishedAt                  *time.Time
	// HeldSince is set on a queued run whose module has a quarantine that
	// still blocks it (0064): the finish time of the newest such quarantine.
	// It is read only when the console holds the quarantine clear grants.
	HeldSince *time.Time
}

// FlowDeliveryClear is an operator's clear of a quarantined delivery run
// (0064): which run and when, never who or why.
type FlowDeliveryClear struct {
	Run       string
	ClearedAt time.Time
}

// FlowDeliveryEffect is one effect of a delivery run: its kind, outcome,
// closed diagnostic and, once released, the image reference pinned by
// digest. Its token, resource names and record are never read.
type FlowDeliveryEffect struct {
	Run, Kind, Image, Outcome, Diagnostic string
	CreatedAt                             time.Time
	CompletedAt                           *time.Time
}

type FlowVerdict struct {
	ID string
	FlowLink
	State, Reason, Cleanup string
	CreatedAt, ExpiresAt   time.Time
	ClaimUntil             *time.Time
	// Publication: commit time and published record; merge: merged time.
	CommitTime, FinishedAt *time.Time
	// Candidate is the execution request the stage works on: it chains
	// verification, review, publication and merge of one attempt.
	Candidate string
	// Verification only, from verification_stops (0050) when readable: the
	// database time the verifier stopped the request, and the decide reason
	// of a decision refusal ("" otherwise). StoppedAt is nil for a stop
	// recorded before 0050, an expiry, a rejection or a passed request.
	StoppedAt *time.Time
	Decision  string
	// Review only, from review_findings (0086) when readable: the
	// enumerated findings of a request for changes, in the reviewer's
	// order (issue #1504). Nil for any other verdict and for a review
	// recorded before 0086 or whose reviewer wrote no finding line.
	Findings []reviewresult.Finding
}

// FlowStranding is a publication the merge loop no longer selects because
// an upgrade changed what its review, generation or verification were
// recorded under (0084, issue #1508), and its supersession state.
type FlowStranding struct {
	PublicationID   string
	WorkItem        string
	Attempt         int
	Repository      string
	Issue           int
	Reason          string
	State           string
	FirstObservedAt time.Time
	ObservedAt      time.Time
	FinishedAt      *time.Time
}

// FlowJournal is one consistent read of the timeline surface.
type FlowJournal struct {
	ObservedAt time.Time
	Truncated  bool
	Intake     []FlowIntake
	// IntakeHolds are the active intake holds (0072), read only when the
	// console holds their grant.
	IntakeHolds         []FlowIntakeHold
	Admissions          []FlowAdmission
	WorkItems           []FlowWorkItem
	Executions          []FlowExecution
	ExecutionEffects    []FlowEffect
	ModelCalls          []FlowModelCall
	Verifications       []FlowVerdict
	VerificationEffects []FlowEffect
	Reviews             []FlowVerdict
	ReviewEffects       []FlowEffect
	ReviewModelCalls    []FlowModelCall
	Publications        []FlowVerdict
	PublicationEffects  []FlowEffect
	Merges              []FlowVerdict
	MergeEffects        []FlowEffect
	ToolCalls           []FlowToolCall
	ReviewRounds        []FlowReviewRound
	ReviewReplies       []FlowReviewReply
	// Repairs names the parent kind of each repair child generation;
	// RepairDecisions are verification repair decisions on the refused
	// attempt's lane.
	Repairs         []FlowRepair
	RepairDecisions []FlowRepairDecision
	// ReviewRepairDecisions are review repair decisions on the refused
	// attempt's lane (0112), read only when the console holds their grants.
	ReviewRepairDecisions []FlowReviewRepairDecision
	// Deliveries and DeliveryEffects are the outer loop (0052), read only
	// when the console holds their grants.
	Deliveries      []FlowDelivery
	DeliveryEffects []FlowDeliveryEffect
	// DeliveryClears are the quarantine clears of the listed runs (0064),
	// read only when the console holds their grant.
	DeliveryClears []FlowDeliveryClear
	// Strandings are the stranded publications (0084), read only when the
	// console holds their grant.
	Strandings []FlowStranding
	// Partial says an optional journal (flowConsoleOptionalTables) was not
	// readable with the console's current grants and was skipped.
	Partial bool
}

var ErrFlowJournal = errors.New("flow journal unavailable")

// ReadFlowJournal reads the timeline surface of work that started at or after
// since, in one read-only REPEATABLE READ snapshot, at most limit rows per
// table (newest first). It must run as FlowConsoleRole. Errors are a single
// sentinel: driver errors, SQL and row contents are never returned.
func ReadFlowJournal(ctx context.Context, db *DB, since time.Time, limit int) (FlowJournal, error) {
	var j FlowJournal
	if db == nil || db.Pool == nil || limit < 1 || limit > 20000 {
		return j, ErrFlowJournal
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tx, err := db.Pool.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return j, ErrFlowJournal
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SET LOCAL statement_timeout='5000ms'`); err != nil {
		return j, ErrFlowJournal
	}
	if AssertFlowConsole(ctx, tx) != nil {
		return j, ErrFlowJournal
	}
	if err = tx.QueryRowContext(ctx, `SELECT transaction_timestamp()`).Scan(&j.ObservedAt); err != nil {
		return j, ErrFlowJournal
	}
	r := flowReader{ctx: ctx, tx: tx, since: since, limit: limit}
	r.intake(&j)
	r.admissions(&j)
	readable := r.optionalTables()
	r.workItems(&j, readable["external_review_rounds"], readable["external_review_replies"])
	r.executions(&j)
	r.effects(`SELECT e.request_id,e.kind,e.created_at,e.completed_at,NULL::timestamptz FROM execution_effects e JOIN execution_requests r ON r.id=e.request_id
 WHERE r.created_at>=$1 ORDER BY e.created_at DESC LIMIT $2`, &j.ExecutionEffects)
	r.modelCalls(&j)
	r.verdicts(`SELECT v.id,r.work_item_uuid,r.attempt,r.repository,v.state,v.reason,v.cleanup_state,v.created_at,v.expires_at,v.claim_until,NULL::timestamptz,NULL::timestamptz,v.candidate_id
 FROM verification_requests v JOIN execution_requests r ON r.id=v.candidate_id WHERE v.created_at>=$1 ORDER BY v.created_at DESC LIMIT $2`, &j.Verifications)
	r.effects(`SELECT e.request_id,e.kind,e.created_at,e.completed_at,e.not_sent_at FROM verification_effects e JOIN verification_requests v ON v.id=e.request_id
 WHERE v.created_at>=$1 ORDER BY e.created_at DESC LIMIT $2`, &j.VerificationEffects)
	r.verdicts(`SELECT v.id,v.work_item_uuid::text,r.attempt,r.repository,v.state,v.reason,v.cleanup_state,v.created_at,v.expires_at,v.claim_until,NULL::timestamptz,NULL::timestamptz,v.candidate_id
 FROM review_runs v JOIN execution_requests r ON r.id=v.candidate_id WHERE v.created_at>=$1 ORDER BY v.created_at DESC LIMIT $2`, &j.Reviews)
	r.effects(`SELECT e.run_id,e.kind,e.created_at,e.completed_at,e.not_sent_at FROM review_effects e JOIN review_runs v ON v.id=e.run_id
 WHERE v.created_at>=$1 ORDER BY e.created_at DESC LIMIT $2`, &j.ReviewEffects)
	r.reviewModelCalls(&j)
	r.verdicts(`SELECT p.id,r.work_item_uuid,r.attempt,r.repository,p.state,p.reason,'complete',p.created_at,p.expires_at,p.claim_until,p.commit_time,d.published_at,p.candidate_id
 FROM publication_requests p JOIN execution_requests r ON r.id=p.candidate_id LEFT JOIN published_records d ON d.publication_id=p.id
 WHERE p.created_at>=$1 ORDER BY p.created_at DESC LIMIT $2`, &j.Publications)
	r.effects(`SELECT e.request_id,e.kind,e.created_at,e.completed_at,e.not_sent_at FROM publication_effects e JOIN publication_requests p ON p.id=e.request_id
 WHERE p.created_at>=$1 ORDER BY e.created_at DESC LIMIT $2`, &j.PublicationEffects)
	r.verdicts(`SELECT m.id,r.work_item_uuid,r.attempt,r.repository,m.state,m.reason,'complete',m.created_at,m.expires_at,m.claim_until,NULL::timestamptz,m.merged_at,p.candidate_id
 FROM merge_requests m JOIN publication_requests p ON p.id=m.publication_id JOIN execution_requests r ON r.id=p.candidate_id
 WHERE m.created_at>=$1 ORDER BY m.created_at DESC LIMIT $2`, &j.Merges)
	r.effects(`SELECT e.request_id,'merge',e.created_at,e.completed_at,e.not_sent_at FROM merge_effects e JOIN merge_requests m ON m.id=e.request_id
 WHERE m.created_at>=$1 ORDER BY e.created_at DESC LIMIT $2`, &j.MergeEffects)
	if readable["tool_calls"] {
		r.toolCalls(&j)
	}
	if readable["external_review_rounds"] && readable["external_repair_executions"] {
		r.reviewRounds(&j)
		if readable["external_review_replies"] {
			r.reviewReplies(&j)
		}
	}
	if readable["execution_repairs"] {
		r.repairs(&j)
	}
	repaired := repairedKindNone
	if readable["execution_repairs"] {
		repaired = repairedKindOf
	}
	if readable["verification_repair_handoffs"] {
		r.repairDecisions(&j, repaired)
	}
	if readable["review_repair_handoffs"] {
		r.reviewRepairDecisions(&j, repaired)
	}
	if readable["verification_stops"] {
		r.verificationStops(&j)
	}
	if readable["delivery_runs"] && readable["delivery_effects"] {
		r.deliveries(&j, readable["delivery_quarantine_clears"])
	}
	heldDecision := false
	if readable["intake_lane_holds"] {
		heldDecision = r.heldDecisionReadable()
		r.intakeHolds(&j, heldDecision)
	}
	if readable["merge_strandings"] {
		r.strandings(&j)
	}
	if readable["review_findings"] {
		r.reviewFindings(&j)
	}
	if readable["execution_engine_metrics"] {
		r.engineMetrics(&j)
	}
	j.Partial = len(readable) < len(flowConsoleOptionalTables) || (readable["intake_lane_holds"] && !heldDecision)
	if r.err != nil {
		return FlowJournal{}, ErrFlowJournal
	}
	j.Truncated = r.truncated
	if tx.Commit() != nil {
		return FlowJournal{}, ErrFlowJournal
	}
	return j, nil
}

type flowReader struct {
	ctx       context.Context
	tx        *sql.Tx
	since     time.Time
	limit     int
	err       error
	truncated bool
}

func (r *flowReader) query(query string, scan func(*sql.Rows) error) {
	if r.err != nil {
		return
	}
	rows, err := r.tx.QueryContext(r.ctx, query, r.since, r.limit)
	if err != nil {
		r.err = err
		return
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		if err := scan(rows); err != nil {
			r.err = err
			return
		}
		n++
	}
	if err := rows.Err(); err != nil {
		r.err = err
		return
	}
	if n >= r.limit {
		r.truncated = true
	}
}

func timePtr(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time.UTC()
	return &v
}

func intPtr(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	n := int(v.Int64)
	return &n
}

func (r *flowReader) intake(j *FlowJournal) {
	r.query(`SELECT repository,issue_number,generation,observed_at FROM intake_revisions WHERE observed_at>=$1 ORDER BY observed_at DESC LIMIT $2`, func(rows *sql.Rows) error {
		var v FlowIntake
		if err := rows.Scan(&v.Repository, &v.Issue, &v.Generation, &v.ObservedAt); err != nil {
			return err
		}
		j.Intake = append(j.Intake, v)
		return nil
	})
}

// strandings reads the stranded publications observed or finished inside
// the window, with the work item and attempt of their generation.
func (r *flowReader) strandings(j *FlowJournal) {
	r.query(`SELECT s.publication_id,e.work_item_uuid,e.attempt,s.repository,s.issue_number,s.reason,s.state,s.first_observed_at,s.observed_at,s.finished_at
 FROM merge_strandings s JOIN publication_requests p ON p.id=s.publication_id JOIN execution_requests e ON e.id=p.candidate_id
 WHERE s.observed_at>=$1 OR s.finished_at>=$1 ORDER BY s.first_observed_at DESC LIMIT $2`, func(rows *sql.Rows) error {
		var v FlowStranding
		var finished sql.NullTime
		if err := rows.Scan(&v.PublicationID, &v.WorkItem, &v.Attempt, &v.Repository, &v.Issue, &v.Reason, &v.State, &v.FirstObservedAt, &v.ObservedAt, &finished); err != nil {
			return err
		}
		if finished.Valid {
			v.FinishedAt = &finished.Time
		}
		j.Strandings = append(j.Strandings, v)
		return nil
	})
}

// intakeHolds reads the holds still active that a scan renewed inside the
// window, and the holds released inside it. The window is on observed_at
// (renewed by every scan that still holds the issue), not on held_since: a
// held issue has no other row, so a hold that began long ago but still waits
// stays visible. A released hold is read so the console closes its wait.
//
// With decision, each hold also carries admission's decision of its held
// revision, matched in the database by the exact revision and generation
// (flowConsoleHeldDecision): never by timing, since admission may decide an
// earlier revision after a newer one was recorded.
func (r *flowReader) intakeHolds(j *FlowJournal, decision bool) {
	held := `NULL::text`
	if decision {
		held = `public.flow_console_held_decision(repository,issue_number)`
	}
	r.query(`SELECT repository,issue_number,reason,cause,held_since,observed_at,released_at,`+held+` FROM intake_lane_holds
 WHERE (released_at IS NULL AND observed_at>=$1) OR released_at>=$1 ORDER BY held_since DESC LIMIT $2`, func(rows *sql.Rows) error {
		var v FlowIntakeHold
		var released sql.NullTime
		var decided sql.NullString
		if err := rows.Scan(&v.Repository, &v.Issue, &v.Reason, &v.Cause, &v.HeldSince, &v.ObservedAt, &released, &decided); err != nil {
			return err
		}
		if released.Valid {
			v.ReleasedAt = &released.Time
		}
		v.HeldDecision = decided.String
		j.IntakeHolds = append(j.IntakeHolds, v)
		return nil
	})
}

// flowConsoleHeldDecision is migration 0085's helper: the decision of one
// issue's held (newest admission-only) revision, and nothing else.
const flowConsoleHeldDecision = "public.flow_console_held_decision(text,integer)"

// heldDecisionReadable reports whether the console may call the held
// revision's decision helper: a schema before 0085 or roles provisioned
// before its grant read the holds without it.
func (r *flowReader) heldDecisionReadable() bool {
	if r.err != nil {
		return false
	}
	var ok bool
	if err := r.tx.QueryRowContext(r.ctx, `SELECT COALESCE(has_function_privilege(to_regprocedure($1),'EXECUTE'),false)`, flowConsoleHeldDecision).Scan(&ok); err != nil {
		r.err = err
		return false
	}
	return ok
}

func (r *flowReader) admissions(j *FlowJournal) {
	r.query(`SELECT repository,issue_number,decision,risk,created_at,updated_at FROM admissions WHERE updated_at>=$1 ORDER BY updated_at DESC LIMIT $2`, func(rows *sql.Rows) error {
		var v FlowAdmission
		if err := rows.Scan(&v.Repository, &v.Issue, &v.Decision, &v.Risk, &v.CreatedAt, &v.UpdatedAt); err != nil {
			return err
		}
		j.Admissions = append(j.Admissions, v)
		return nil
	})
}

func (r *flowReader) workItems(j *FlowJournal, rounds, replies bool) {
	// Include older work items still referenced by an attempt in the window,
	// and, when those journals are readable, by an external review round or
	// reply in the window (a round can come long after its attempt), so they
	// stay on their issue's lane.
	extra := ""
	if rounds {
		extra += ` OR w.uuid IN (SELECT q.work_item_uuid FROM external_review_rounds x JOIN publication_requests p ON p.id=x.publication_id JOIN execution_requests q ON q.id=p.candidate_id WHERE x.created_at>=$1)`
	}
	if replies {
		extra += ` OR w.uuid IN (SELECT q.work_item_uuid FROM external_review_replies y JOIN publication_requests p ON p.id=y.publication_id JOIN execution_requests q ON q.id=p.candidate_id WHERE y.created_at>=$1)`
	}
	r.query(`SELECT w.uuid::text,p.repository,w.issue_numbers,w.status,w.created_at,w.updated_at FROM work_items w JOIN plans p ON p.id=w.plan_id
 WHERE w.updated_at>=$1 OR w.uuid IN (SELECT work_item_uuid FROM execution_requests WHERE created_at>=$1)`+extra+` ORDER BY w.created_at DESC LIMIT $2`, func(rows *sql.Rows) error {
		var v FlowWorkItem
		var issues []byte
		if err := rows.Scan(&v.UUID, &v.Repository, &issues, &v.Status, &v.CreatedAt, &v.UpdatedAt); err != nil {
			return err
		}
		if json.Unmarshal(issues, &v.Issues) != nil {
			v.Issues = nil
		}
		j.WorkItems = append(j.WorkItems, v)
		return nil
	})
}

// traceReadable reports whether the console may read the candidates' step
// trace (0056 and its column grant). Roles provisioned before the grant still
// read every other execution column; their candidates show no trace.
func (r *flowReader) traceReadable() bool {
	if r.err != nil {
		return false
	}
	var ok bool
	// information_schema.columns lists only columns the current role holds a
	// privilege on, and none of a schema without 0056.
	if err := r.tx.QueryRowContext(r.ctx, `SELECT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema='public' AND table_name='execution_candidates' AND column_name='generation_trace')`).Scan(&ok); err != nil {
		r.err = err
		return false
	}
	return ok
}

// noChangeReadable reports whether the console may read the no-change
// diagnostic (0076 and its column grants). Roles provisioned before the grant
// still read every other execution column; their stops show no diagnostic.
func (r *flowReader) noChangeReadable() bool {
	if r.err != nil {
		return false
	}
	var ok bool
	if err := r.tx.QueryRowContext(r.ctx, `SELECT count(*)=2 FROM information_schema.columns WHERE table_schema='public' AND table_name='execution_failures' AND column_name IN ('no_change_cause','no_change_counts')`).Scan(&ok); err != nil {
		r.err = err
		return false
	}
	return ok
}

// modelStopReadable reports whether the console may read the model call stop
// of a model-failure exit (0091 and its column grant). Roles provisioned
// before the grant still read every other execution column; their stops
// show the bare worker exit, as before.
func (r *flowReader) modelStopReadable() bool {
	if r.err != nil {
		return false
	}
	var ok bool
	if err := r.tx.QueryRowContext(r.ctx, `SELECT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema='public' AND table_name='execution_failures' AND column_name='model_stop')`).Scan(&ok); err != nil {
		r.err = err
		return false
	}
	return ok
}

// syntaxReadable reports whether the console may read the syntax gate's
// location of a syntax-invalid exit (0106 and its column grant). Roles
// provisioned before the grant still read every other execution column;
// their stops show the stage without a location.
func (r *flowReader) syntaxReadable() bool {
	if r.err != nil {
		return false
	}
	var ok bool
	if err := r.tx.QueryRowContext(r.ctx, `SELECT count(*)=2 FROM information_schema.columns WHERE table_schema='public' AND table_name='execution_failures' AND column_name IN ('syntax_path','syntax_line')`).Scan(&ok); err != nil {
		r.err = err
		return false
	}
	return ok
}

func (r *flowReader) executions(j *FlowJournal) {
	trace := "''"
	if r.traceReadable() {
		trace = "COALESCE(c.generation_trace,'')"
	}
	noChange := "'',''"
	if r.noChangeReadable() {
		noChange = "COALESCE(f.no_change_cause,''),COALESCE(f.no_change_counts,'')"
	}
	modelStop := "''"
	if r.modelStopReadable() {
		modelStop = "COALESCE(f.model_stop,'')"
	}
	syntax := "'',0"
	if r.syntaxReadable() {
		syntax = "COALESCE(f.syntax_path,''),COALESCE(f.syntax_line,0)"
	}
	r.query(`SELECT r.id,r.work_item_uuid::text,r.attempt,r.repository,r.state,r.stop_reason,r.created_at,r.updated_at,r.expires_at,r.claim_until,
 COALESCE(l.phase,''),COALESCE(l.cleanup_state,''),COALESCE(l.cleanup_attempts,0),l.created_at,l.updated_at,f.exit_code,f.observed_at,c.changes,c.model_calls,c.created_at,`+trace+`,`+noChange+`,`+modelStop+`,`+syntax+`
 FROM execution_requests r LEFT JOIN execution_lifecycles l ON l.request_id=r.id LEFT JOIN execution_failures f ON f.request_id=r.id
 LEFT JOIN execution_candidates c ON c.request_id=r.id WHERE r.created_at>=$1 ORDER BY r.created_at DESC LIMIT $2`, func(rows *sql.Rows) error {
		var v FlowExecution
		var claim, lifeAt, lifeUpdated, failedAt, candidateAt sql.NullTime
		var exitCode, changes, calls sql.NullInt64
		if err := rows.Scan(&v.ID, &v.WorkItem, &v.Attempt, &v.Repository, &v.State, &v.StopReason, &v.CreatedAt, &v.UpdatedAt, &v.ExpiresAt, &claim,
			&v.Phase, &v.Cleanup, &v.CleanupAttempts, &lifeAt, &lifeUpdated, &exitCode, &failedAt, &changes, &calls, &candidateAt, &v.Trace, &v.NoChangeCause, &v.NoChangeCounts, &v.ModelStop, &v.SyntaxPath, &v.SyntaxLine); err != nil {
			return err
		}
		v.ClaimUntil, v.LifecycleAt, v.LifecycleUpdated, v.FailedAt, v.CandidateAt = timePtr(claim), timePtr(lifeAt), timePtr(lifeUpdated), timePtr(failedAt), timePtr(candidateAt)
		v.ExitCode, v.Changes, v.ModelCalls = intPtr(exitCode), intPtr(changes), intPtr(calls)
		j.Executions = append(j.Executions, v)
		return nil
	})
}

func (r *flowReader) effects(query string, target *[]FlowEffect) {
	r.query(query, func(rows *sql.Rows) error {
		var v FlowEffect
		var completed, notSent sql.NullTime
		if err := rows.Scan(&v.Parent, &v.Kind, &v.CreatedAt, &completed, &notSent); err != nil {
			return err
		}
		v.CompletedAt, v.NotSentAt = timePtr(completed), timePtr(notSent)
		*target = append(*target, v)
		return nil
	})
}

func (r *flowReader) modelCalls(j *FlowJournal) {
	r.query(`SELECT m.request_id,c.sequence,c.state,c.response_status,c.input_bytes,c.output_bytes,c.response_handed_off_at,m.created_at
 FROM execution_models m JOIN model_calls c ON c.allocation_id=m.allocation_id WHERE m.created_at>=$1 ORDER BY m.created_at DESC,c.sequence LIMIT $2`, func(rows *sql.Rows) error {
		var v FlowModelCall
		var status, output sql.NullInt64
		var handed sql.NullTime
		if err := rows.Scan(&v.Parent, &v.Sequence, &v.State, &status, &v.InputBytes, &output, &handed, &v.WindowStart); err != nil {
			return err
		}
		v.Status, v.OutputBytes, v.Finished = intPtr(status), intPtr(output), timePtr(handed)
		j.ModelCalls = append(j.ModelCalls, v)
		return nil
	})
}

func (r *flowReader) reviewModelCalls(j *FlowJournal) {
	r.query(`SELECT c.run_id,c.sequence,c.state,c.input_bytes,c.output_bytes,c.created_at,c.handed_off_at,v.created_at
 FROM review_model_calls c JOIN review_runs v ON v.id=c.run_id WHERE v.created_at>=$1 ORDER BY c.created_at DESC LIMIT $2`, func(rows *sql.Rows) error {
		var v FlowModelCall
		var output sql.NullInt64
		var created, handed sql.NullTime
		if err := rows.Scan(&v.Parent, &v.Sequence, &v.State, &v.InputBytes, &output, &created, &handed, &v.WindowStart); err != nil {
			return err
		}
		v.OutputBytes, v.CreatedAt, v.Finished = intPtr(output), timePtr(created), timePtr(handed)
		j.ReviewModelCalls = append(j.ReviewModelCalls, v)
		return nil
	})
}

func (r *flowReader) verdicts(query string, target *[]FlowVerdict) {
	r.query(query, func(rows *sql.Rows) error {
		var v FlowVerdict
		var claim, commit, finished sql.NullTime
		if err := rows.Scan(&v.ID, &v.WorkItem, &v.Attempt, &v.Repository, &v.State, &v.Reason, &v.Cleanup, &v.CreatedAt, &v.ExpiresAt, &claim, &commit, &finished, &v.Candidate); err != nil {
			return err
		}
		v.ClaimUntil, v.CommitTime, v.FinishedAt = timePtr(claim), timePtr(commit), timePtr(finished)
		*target = append(*target, v)
		return nil
	})
}

// optionalTables reports which optional journals the console may read: the
// table exists with every granted column (a schema older than the column's
// migration skips the table instead of failing the read), the role holds
// SELECT on each, and the observer's row-security policy exists.
func (r *flowReader) optionalTables() map[string]bool {
	out := map[string]bool{}
	for _, table := range flowConsoleOptionalTables {
		if r.err != nil {
			return out
		}
		var ok bool
		// The grant alone is not enough: without the 0047 policy, forced row
		// security would hide every row and the journal would look empty.
		err := r.tx.QueryRowContext(r.ctx, `SELECT COALESCE(bool_and(CASE WHEN EXISTS(SELECT 1 FROM pg_attribute WHERE attrelid=to_regclass($1) AND attname=c AND attnum>0 AND NOT attisdropped)
  THEN has_column_privilege(to_regclass($1),c,'SELECT') ELSE false END),false)
 AND EXISTS(SELECT 1 FROM pg_policy WHERE polrelid=to_regclass($1) AND polname='flow_console_reader') FROM unnest(string_to_array($2,',')) c`,
			"public."+table, strings.Join(flowConsoleColumns[table], ",")).Scan(&ok)
		if err != nil {
			r.err = err
			return out
		}
		if ok {
			out[table] = true
		}
	}
	return out
}

func (r *flowReader) toolCalls(j *FlowJournal) {
	r.query(`SELECT m.request_id,t.sequence,t.state,t.created_at,t.finished_at FROM execution_models m JOIN tool_calls t ON t.allocation_id=m.allocation_id
 WHERE m.created_at>=$1 ORDER BY t.created_at DESC,t.sequence LIMIT $2`, func(rows *sql.Rows) error {
		var v FlowToolCall
		var finished sql.NullTime
		if err := rows.Scan(&v.Parent, &v.Sequence, &v.State, &v.CreatedAt, &finished); err != nil {
			return err
		}
		v.FinishedAt = timePtr(finished)
		j.ToolCalls = append(j.ToolCalls, v)
		return nil
	})
}

func (r *flowReader) reviewRounds(j *FlowJournal) {
	r.query(`SELECT x.id,r.work_item_uuid::text,r.attempt,r.repository,x.publication_id,x.round,x.state,x.deadline_at,x.created_at,x.finished_at,
 COALESCE(x.republication_id,''),COALESCE(c.attempt,0),c.created_at
 FROM external_review_rounds x JOIN publication_requests p ON p.id=x.publication_id JOIN execution_requests r ON r.id=p.candidate_id
 LEFT JOIN external_repair_executions c ON c.round_id=x.id WHERE x.created_at>=$1 ORDER BY x.created_at DESC LIMIT $2`, func(rows *sql.Rows) error {
		var v FlowReviewRound
		var finished, child sql.NullTime
		if err := rows.Scan(&v.ID, &v.WorkItem, &v.Attempt, &v.Repository, &v.Publication, &v.Round, &v.State, &v.DeadlineAt, &v.CreatedAt, &finished,
			&v.Republication, &v.ChildAttempt, &child); err != nil {
			return err
		}
		v.FinishedAt, v.ChildCreatedAt = timePtr(finished), timePtr(child)
		j.ReviewRounds = append(j.ReviewRounds, v)
		return nil
	})
}

func (r *flowReader) reviewReplies(j *FlowJournal) {
	r.query(`SELECT r.work_item_uuid::text,r.attempt,r.repository,y.publication_id,y.thread_id,COALESCE(x.round,0),y.kind,y.code,y.state,y.resolve,y.resolve_state,
 y.created_at,y.finished_at,y.resolve_started_at
 FROM external_review_replies y JOIN publication_requests p ON p.id=y.publication_id JOIN execution_requests r ON r.id=p.candidate_id
 LEFT JOIN external_review_rounds x ON x.id=y.round_id WHERE y.created_at>=$1 ORDER BY y.created_at DESC LIMIT $2`, func(rows *sql.Rows) error {
		var v FlowReviewReply
		var finished, resolved sql.NullTime
		if err := rows.Scan(&v.WorkItem, &v.Attempt, &v.Repository, &v.Publication, &v.Thread, &v.Round, &v.Kind, &v.Code, &v.State, &v.Resolve, &v.ResolveState,
			&v.CreatedAt, &finished, &resolved); err != nil {
			return err
		}
		v.FinishedAt, v.ResolveStartedAt = timePtr(finished), timePtr(resolved)
		j.ReviewReplies = append(j.ReviewReplies, v)
		return nil
	})
}

func (r *flowReader) repairs(j *FlowJournal) {
	r.query(`SELECT x.child_request_id,CASE WHEN x.parent_verification_id IS NULL THEN 'review' ELSE 'verification' END
 FROM execution_repairs x WHERE x.created_at>=$1 ORDER BY x.created_at DESC LIMIT $2`, func(rows *sql.Rows) error {
		var v FlowRepair
		if err := rows.Scan(&v.Child, &v.Kind); err != nil {
			return err
		}
		j.Repairs = append(j.Repairs, v)
		return nil
	})
}

// repairedKindOf is the repair kind of the refused candidate (alias r) from
// its own lineage row, whatever its age; repairedKindNone stands in when the
// console cannot read execution_repairs.
const (
	repairedKindOf = `COALESCE((SELECT CASE WHEN x.parent_verification_id IS NULL THEN 'review' ELSE 'verification' END
 FROM execution_repairs x WHERE x.child_request_id=r.id),'')`
	repairedKindNone = `''`
)

func (r *flowReader) repairDecisions(j *FlowJournal, repaired string) {
	r.query(`SELECT r.work_item_uuid::text,r.attempt,r.repository,h.verification_id,h.outcome,h.created_at,`+repaired+`
 FROM verification_repair_handoffs h JOIN verification_requests v ON v.id=h.verification_id JOIN execution_requests r ON r.id=v.candidate_id
 WHERE h.created_at>=$1 ORDER BY h.created_at DESC LIMIT $2`, func(rows *sql.Rows) error {
		var v FlowRepairDecision
		if err := rows.Scan(&v.WorkItem, &v.Attempt, &v.Repository, &v.VerificationID, &v.Outcome, &v.CreatedAt, &v.RepairedKind); err != nil {
			return err
		}
		j.RepairDecisions = append(j.RepairDecisions, v)
		return nil
	})
}

func (r *flowReader) reviewRepairDecisions(j *FlowJournal, repaired string) {
	r.query(`SELECT r.work_item_uuid::text,r.attempt,r.repository,h.review_id,h.outcome,h.created_at,`+repaired+`
 FROM review_repair_handoffs h JOIN review_runs v ON v.id=h.review_id JOIN execution_requests r ON r.id=v.candidate_id
 WHERE h.created_at>=$1 ORDER BY h.created_at DESC LIMIT $2`, func(rows *sql.Rows) error {
		var v FlowReviewRepairDecision
		if err := rows.Scan(&v.WorkItem, &v.Attempt, &v.Repository, &v.ReviewID, &v.Outcome, &v.CreatedAt, &v.RepairedKind); err != nil {
			return err
		}
		j.ReviewRepairDecisions = append(j.ReviewRepairDecisions, v)
		return nil
	})
}

// knownVerificationDecision returns decision when the stop's reason may
// record it (a refusal's decision on "comparison-failed", or an
// infrastructure decision on "uncertain" since 0069), else "". The schema
// already admits only those (0050, 0069); this keeps any other value out of
// the console's attributes even if the column's constraint were ever
// relaxed, while the stop time is kept.
func knownVerificationDecision(reason, decision string) string {
	if decision != "" && verificationStopDecision(reason, decision) {
		return decision
	}
	return ""
}

// verificationStops attaches each verification's stop record to its row.
func (r *flowReader) verificationStops(j *FlowJournal) {
	index := make(map[string]int, len(j.Verifications))
	for i, v := range j.Verifications {
		index[v.ID] = i
	}
	r.query(`SELECT s.verification_id,s.decision,s.stopped_at FROM verification_stops s JOIN verification_requests v ON v.id=s.verification_id
 WHERE v.created_at>=$1 ORDER BY v.created_at DESC LIMIT $2`, func(rows *sql.Rows) error {
		var id, decision string
		var stopped time.Time
		if err := rows.Scan(&id, &decision, &stopped); err != nil {
			return err
		}
		if i, ok := index[id]; ok {
			stopped = stopped.UTC()
			j.Verifications[i].StoppedAt, j.Verifications[i].Decision = &stopped, knownVerificationDecision(j.Verifications[i].Reason, decision)
		}
		return nil
	})
}

// engineMetrics attaches each listed execution's engine self-report
// (execution_engine_metrics, 0094). One row per execution at most, so the
// read is bounded by the listed executions. A row whose tools do not decode
// as per-tool counts of admitted names (never written by the worker) is
// skipped.
func (r *flowReader) engineMetrics(j *FlowJournal) {
	if r.err != nil || len(j.Executions) == 0 {
		return
	}
	index := make(map[string]int, len(j.Executions))
	ids := make([]string, 0, len(j.Executions))
	for i, v := range j.Executions {
		index[v.ID] = i
		ids = append(ids, v.ID)
	}
	rows, err := r.tx.QueryContext(r.ctx, `SELECT request_id,worker_exit_code,status,reason,runs,valid_runs,engine_version,engine_revision,exit_kind,budget_kind,
 launcher_budget,budget_agreement,no_change_cause,error_class,iterations,model_calls,failed_model_calls,tool_calls,tool_ok,tool_errors,tool_refused,
 mcp_calls,refused_writes,prompt_tokens,completion_tokens,cached_tokens,model_wait_ms,run_ms,total_ms,max_request_bytes,files_written,tools::text,observed_at
 FROM execution_engine_metrics WHERE request_id=ANY($1::text[]) AND self_reported LIMIT $2`, ids, len(ids))
	if err != nil {
		r.err = err
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id, tools string
		var e FlowEngine
		if err := rows.Scan(&id, &e.WorkerExitCode, &e.Status, &e.Reason, &e.Runs, &e.ValidRuns, &e.EngineVersion, &e.EngineRevision, &e.ExitKind, &e.BudgetKind,
			&e.LauncherBudget, &e.BudgetAgreement, &e.NoChangeCause, &e.ErrorClass, &e.Iterations, &e.ModelCalls, &e.FailedModelCalls, &e.ToolCalls, &e.ToolOK, &e.ToolErrors, &e.ToolRefused,
			&e.MCPCalls, &e.RefusedWrites, &e.PromptTokens, &e.CompletionTokens, &e.Cached, &e.ModelWaitMs, &e.RunMs, &e.TotalMs, &e.MaxRequestBytes, &e.Files, &tools, &e.ObservedAt); err != nil {
			r.err = err
			return
		}
		if json.Unmarshal([]byte(tools), &e.Tools) != nil || len(e.Tools) > enginetelemetry.MaxTools {
			continue
		}
		admitted := true
		for name := range e.Tools {
			admitted = admitted && enginetelemetry.ToolNameAllowed(name)
		}
		if i, ok := index[id]; ok && admitted {
			e.ObservedAt = e.ObservedAt.UTC()
			j.Executions[i].Engine = &e
		}
	}
	if err := rows.Err(); err != nil {
		r.err = err
	}
}

// reviewFindings attaches each listed review's enumerated findings
// (review_findings, 0086) to its verdict, in ordinal order. It reads every
// finding of the listed reviews, never cut by the row limit: the schema
// holds at most reviewresult.MaxFindings per review, so the read is bounded
// by the listed reviews alone and a review never shows part of its
// findings. A row outside the closed sets (never written by the verifier)
// is skipped.
func (r *flowReader) reviewFindings(j *FlowJournal) {
	if r.err != nil || len(j.Reviews) == 0 {
		return
	}
	index := make(map[string]int, len(j.Reviews))
	ids := make([]string, 0, len(j.Reviews))
	for i, v := range j.Reviews {
		index[v.ID] = i
		ids = append(ids, v.ID)
	}
	rows, err := r.tx.QueryContext(r.ctx, `SELECT f.review_id,f.criterion,f.category,f.severity FROM review_findings f
 WHERE f.review_id=ANY($1::text[]) ORDER BY f.review_id,f.ordinal LIMIT $2`, ids, len(ids)*reviewresult.MaxFindings)
	if err != nil {
		r.err = err
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var f reviewresult.Finding
		if err := rows.Scan(&id, &f.Criterion, &f.Category, &f.Severity); err != nil {
			r.err = err
			return
		}
		if i, ok := index[id]; ok && f.Valid() {
			j.Reviews[i].Findings = append(j.Reviews[i].Findings, f)
		}
	}
	r.err = rows.Err()
}

// deliveries reads the delivery journal: runs created since the window
// start, on the merged candidate's lane when the merge chain is readable.
// With the quarantine clears readable, it also reads whether a queued run is
// held by a quarantine of its module (the claim's own condition), the clears
// made within the window, and the quarantined runs those decide even when
// they were created before the window; and, independent of the window and
// the row limit, the newest quarantined run that still blocks each module
// (blockingQuarantines).
func (r *flowReader) deliveries(j *FlowJournal, clears bool) {
	// A run held for approval (0065) is read even when it was created
	// before the window: it still waits.
	held, scope := `NULL::timestamptz`, `(d.created_at>=$1 OR d.state='awaiting-approval')`
	if clears {
		// Also the runs outside the window that decide a run of it: the
		// blocking quarantine of a module whose queued run is in the window,
		// and a quarantined run cleared within the window.
		scope = `(d.created_at>=$1 OR d.state='awaiting-approval' OR (d.state='quarantined' AND (EXISTS(SELECT 1 FROM delivery_quarantine_clears c WHERE c.run_id=d.id AND c.cleared_at>=$1)
 OR (EXISTS(SELECT 1 FROM delivery_runs h WHERE h.repository=d.repository AND h.module=d.module AND h.state='queued' AND h.created_at>=$1)
 AND d.id IN (SELECT b.id FROM delivery_runs b WHERE b.repository=d.repository AND b.module=d.module AND ` + blockingQuarantine + `)))))`
		held = `CASE WHEN d.state='queued' THEN (SELECT max(b.finished_at) FROM delivery_runs b WHERE b.repository=d.repository AND b.module=d.module AND ` + blockingQuarantine + `) END`
	}
	r.query(`SELECT d.id,d.merge_id,d.merged_at,COALESCE(x.work_item_uuid::text,''),COALESCE(x.attempt,0),d.repository,d.issue_number,d.module,d.source_sha,d.state,d.stage,d.reason,d.cause,
 d.created_at,d.updated_at,d.finished_at,`+held+`
 FROM delivery_runs d LEFT JOIN merge_requests m ON m.id=d.merge_id LEFT JOIN publication_requests p ON p.id=m.publication_id
 LEFT JOIN execution_requests x ON x.id=p.candidate_id WHERE `+scope+` ORDER BY d.created_at DESC LIMIT $2`, func(rows *sql.Rows) error {
		var v FlowDelivery
		var finished, heldSince sql.NullTime
		if err := rows.Scan(&v.ID, &v.MergeID, &v.MergedAt, &v.WorkItem, &v.Attempt, &v.Repository, &v.Issue, &v.Module, &v.Revision, &v.State, &v.Stage, &v.Reason, &v.Cause,
			&v.CreatedAt, &v.UpdatedAt, &finished, &heldSince); err != nil {
			return err
		}
		v.CreatedAt, v.UpdatedAt, v.FinishedAt, v.MergedAt, v.HeldSince = v.CreatedAt.UTC(), v.UpdatedAt.UTC(), timePtr(finished), v.MergedAt.UTC(), timePtr(heldSince)
		j.Deliveries = append(j.Deliveries, v)
		return nil
	})
	r.query(`SELECT e.run_id,e.kind,COALESCE(e.image,''),e.outcome,e.diagnostic,e.created_at,e.completed_at FROM delivery_effects e JOIN delivery_runs d ON d.id=e.run_id
 WHERE `+scope+` ORDER BY e.created_at DESC LIMIT $2`, func(rows *sql.Rows) error {
		var v FlowDeliveryEffect
		var completed sql.NullTime
		if err := rows.Scan(&v.Run, &v.Kind, &v.Image, &v.Outcome, &v.Diagnostic, &v.CreatedAt, &completed); err != nil {
			return err
		}
		v.CreatedAt, v.CompletedAt = v.CreatedAt.UTC(), timePtr(completed)
		j.DeliveryEffects = append(j.DeliveryEffects, v)
		return nil
	})
	if !clears {
		return
	}
	r.query(`SELECT c.run_id,c.cleared_at FROM delivery_quarantine_clears c JOIN delivery_runs d ON d.id=c.run_id
 WHERE (d.created_at>=$1 OR c.cleared_at>=$1) ORDER BY c.cleared_at DESC LIMIT $2`, func(rows *sql.Rows) error {
		var v FlowDeliveryClear
		if err := rows.Scan(&v.Run, &v.ClearedAt); err != nil {
			return err
		}
		v.ClearedAt = v.ClearedAt.UTC()
		j.DeliveryClears = append(j.DeliveryClears, v)
		return nil
	})
	r.blockingQuarantines(j)
}

// blockingQuarantines adds, independent of the window and the per-table
// limit, the newest quarantined run that still blocks each repository and
// module (0064): an old quarantine keeps holding its module on a busy
// install, and the console's blocked list must not lose it to the window
// or the row bound. The newest blocking run of a module is the one a clear
// names (it covers the older ones); at most maxDeliveryQuarantines modules,
// the same bound the operator's list-quarantines applies.
func (r *flowReader) blockingQuarantines(j *FlowJournal) {
	if r.err != nil {
		return
	}
	listed := make(map[string]bool, len(j.Deliveries))
	for _, d := range j.Deliveries {
		listed[d.ID] = true
	}
	rows, err := r.tx.QueryContext(r.ctx, `SELECT DISTINCT ON (b.repository,b.module) b.id,b.merge_id,b.merged_at,
 COALESCE(x.work_item_uuid::text,''),COALESCE(x.attempt,0),b.repository,b.issue_number,b.module,b.source_sha,b.state,b.stage,b.reason,b.cause,
 b.created_at,b.updated_at,b.finished_at
 FROM delivery_runs b LEFT JOIN merge_requests m ON m.id=b.merge_id LEFT JOIN publication_requests p ON p.id=m.publication_id
 LEFT JOIN execution_requests x ON x.id=p.candidate_id WHERE `+blockingQuarantine+`
 ORDER BY b.repository,b.module,b.finished_at DESC,b.id LIMIT $1`, maxDeliveryQuarantines)
	if err != nil {
		r.err = err
		return
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var v FlowDelivery
		var finished sql.NullTime
		if err := rows.Scan(&v.ID, &v.MergeID, &v.MergedAt, &v.WorkItem, &v.Attempt, &v.Repository, &v.Issue, &v.Module, &v.Revision, &v.State, &v.Stage, &v.Reason, &v.Cause,
			&v.CreatedAt, &v.UpdatedAt, &finished); err != nil {
			r.err = err
			return
		}
		n++
		if listed[v.ID] {
			continue
		}
		v.CreatedAt, v.UpdatedAt, v.FinishedAt, v.MergedAt = v.CreatedAt.UTC(), v.UpdatedAt.UTC(), timePtr(finished), v.MergedAt.UTC()
		j.Deliveries = append(j.Deliveries, v)
	}
	if err := rows.Err(); err != nil {
		r.err = err
		return
	}
	if n >= maxDeliveryQuarantines {
		r.truncated = true
	}
}
