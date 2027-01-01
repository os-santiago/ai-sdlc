package store

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/nochange"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

var failureContainerID = regexp.MustCompile(`^[a-z0-9-]{1,32}://[a-f0-9]{32,128}$`)

// RecordExecutionFailure retains a bounded observation before containment cleanup.
// It does not capture a candidate, renew authority or reopen an attempt by
// itself. One code is also a precondition: a candidate exported after the
// launcher's step-budget or time-budget exit, or SCC's livelock exit
// (candidate.ExportedExitCode), or the launcher's model-failure exit after the
// controller's own stop (candidate.ModelFailureExitCode), is captured only
// when this observation exists for the same request and Pod, so the row is
// that candidate's durable marker (see CaptureLifecycleCandidate). A
// model-failure row also lets the ledger its failed call stopped prove that
// lifecycle's export and capture (ReadLifecycleModel). Repeating
// the identical observation preserves its original database timestamp.
func (db *DB) RecordExecutionFailure(ctx context.Context, l Lifecycle, podUID, containerID string, code int32) error {
	return db.RecordExecutionFailureDiagnosed(ctx, l, podUID, containerID, code, NoChangeDiagnostic{})
}

// NoChangeDiagnostic is the operator-only diagnostic of an initial
// generation that ended without proposing a change (issue #1331): a cause
// from nochange.Causes and its counts in nochange.Counts.Attribute form. The
// zero value is none.
type NoChangeDiagnostic struct {
	Cause, Counts string
}

func (d NoChangeDiagnostic) valid() bool {
	if d == (NoChangeDiagnostic{}) {
		return true
	}
	_, ok := nochange.ParseAttribute(d.Counts)
	return ok && nochange.KnownCause(d.Cause)
}

// nullable is the diagnostic's column values, NULL for none.
func (d NoChangeDiagnostic) nullable() (cause, counts sql.NullString) {
	if d == (NoChangeDiagnostic{}) {
		return cause, counts
	}
	return sql.NullString{String: d.Cause, Valid: true}, sql.NullString{String: d.Counts, Valid: true}
}

// RecordExecutionFailureDiagnosed is RecordExecutionFailure that also keeps a
// no-change diagnostic with the observation, only for SCC's no-change exit
// (10). The diagnostic grants and decides nothing; the observation is the
// same durable marker either way. A repeated observation keeps the row first
// written, diagnostic included: only the pod, container and code must match.
func (db *DB) RecordExecutionFailureDiagnosed(ctx context.Context, l Lifecycle, podUID, containerID string, code int32, diagnostic NoChangeDiagnostic) error {
	if !diagnostic.valid() || (diagnostic != NoChangeDiagnostic{} && code != candidate.NoChangeExitCode) {
		return ErrExecution
	}
	if diagnostic == (NoChangeDiagnostic{}) {
		return db.recordExecutionFailure(ctx, l, podUID, containerID, code, `INSERT INTO execution_failures(request_id,pod_uid,container_id,exit_code) VALUES($1,$2,$3,$4) ON CONFLICT(request_id) DO NOTHING`)
	}
	cause, counts := diagnostic.nullable()
	return db.recordExecutionFailure(ctx, l, podUID, containerID, code, `INSERT INTO execution_failures(request_id,pod_uid,container_id,exit_code,no_change_cause,no_change_counts) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT(request_id) DO NOTHING`, cause, counts)
}

// ModelStops are the model call stops a model-failure observation may name
// (execution_failures.model_stop, migration 0091, issue #1634): the
// modelbroker.ModelFailureStage values, after which the controller stops the
// worker itself. "provider-rate-limited" is a provider that still refused
// the call with HTTP 429 once the gateway's retry window or the call's
// budget was spent; "provider" any other provider failure or a gateway
// deadline; "provider-request-too-large" a request the upstream cannot take;
// "deadline" a call whose deadline left no time to dispatch it; "gateway"
// (migration 0096, issue #1747) a call the worker's model gateway refused
// before forwarding it, or whose request never reached the gateway, which
// the model provider never saw; "answer-truncated" (migration 0107, issue
// #1846) a model answer cut at its token limit once the generation had
// spent its truncated turns (modelbroker.MaxTruncatedTurns).
var ModelStops = []string{"provider", "provider-request-too-large", "provider-rate-limited", "deadline", "gateway", "answer-truncated"}

// RecordExecutionFailureModelStop is RecordExecutionFailure that also names
// the model call stop (ModelStops) after which the controller stopped the
// worker, only for the launcher's model-failure exit
// (candidate.ModelFailureExitCode). Like the no-change diagnostic it grants
// and decides nothing: the stop comment and the flow console read it to name
// the model provider as the cause. A repeated observation keeps the row
// first written.
func (db *DB) RecordExecutionFailureModelStop(ctx context.Context, l Lifecycle, podUID, containerID string, code int32, stop string) error {
	if code != candidate.ModelFailureExitCode || !slices.Contains(ModelStops, stop) {
		return ErrExecution
	}
	return db.recordExecutionFailure(ctx, l, podUID, containerID, code, `INSERT INTO execution_failures(request_id,pod_uid,container_id,exit_code,model_stop) VALUES($1,$2,$3,$4,$5) ON CONFLICT(request_id) DO NOTHING`, stop)
}

// SyntaxLocation is the operator-only diagnostic of a syntax-refused exit
// (candidate.SyntaxRefusedExitCode: 29, issue #1831, or a launcher budget's
// 30 or 31, issue #1865): the first unparseable
// changed file's repository path (project.CleanPath, at most
// MaxSyntaxPathBytes) and its 1-based line (0 when the parser named none).
// It comes from the launcher's untrusted termination record: it grants and
// decides nothing, and only names the file for the operator.
type SyntaxLocation struct {
	Path string
	Line int
}

// MaxSyntaxPathBytes bounds SyntaxLocation.Path (migration 0106's check).
const MaxSyntaxPathBytes = 512

// MaxSyntaxLine bounds SyntaxLocation.Line (migration 0106's check).
const MaxSyntaxLine = 10_000_000

// Valid reports a location the store keeps.
func (s SyntaxLocation) Valid() bool {
	return len(s.Path) <= MaxSyntaxPathBytes && project.CleanPath(s.Path) == nil && s.Line >= 0 && s.Line <= MaxSyntaxLine
}

// RecordExecutionFailureSyntax is RecordExecutionFailure that also keeps the
// location of the first unparseable changed file
// (execution_failures.syntax_path and syntax_line, migration 0106), only for
// the launcher's syntax-refused exits (29, and since migration 0110 the
// budgets' 30 and 31). Like the no-change diagnostic it grants
// and decides nothing; the observation is the same durable marker either
// way. A repeated observation keeps the row first written.
func (db *DB) RecordExecutionFailureSyntax(ctx context.Context, l Lifecycle, podUID, containerID string, code int32, location SyntaxLocation) error {
	if !candidate.SyntaxRefusedExitCode(code) || !location.Valid() {
		return ErrExecution
	}
	return db.recordExecutionFailure(ctx, l, podUID, containerID, code, `INSERT INTO execution_failures(request_id,pod_uid,container_id,exit_code,syntax_path,syntax_line) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT(request_id) DO NOTHING`, location.Path, location.Line)
}

// recordExecutionFailure runs one observation insert (request, pod,
// container and code first, then its optional diagnostic values) under the
// lifecycle's current start-ready claim, and checks the row kept matches.
func (db *DB) recordExecutionFailure(ctx context.Context, l Lifecycle, podUID, containerID string, code int32, insert string, diagnostic ...any) error {
	if !lifecycleUUID.MatchString(podUID) || !failureContainerID.MatchString(containerID) || code < 1 || code > 255 {
		return ErrExecution
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		phase, _, originalPod, err := lockLifecycle(ctx, tx, l)
		if err != nil || phase != "start-ready" || originalPod != podUID {
			return ErrExecution
		}
		if _, err = tx.ExecContext(ctx, insert, append([]any{l.Claim.ID, podUID, containerID, code}, diagnostic...)...); err != nil {
			return ErrExecution
		}
		var matches bool
		if tx.QueryRowContext(ctx, `SELECT pod_uid=$2 AND container_id=$3 AND exit_code=$4 FROM execution_failures WHERE request_id=$1`, l.Claim.ID, podUID, containerID, code).Scan(&matches) != nil || !matches {
			return ErrExecution
		}
		return lifecycleCurrent(ctx, tx, l.Claim)
	})
}

// GenerationCalls is what the platform's own records say about one
// generation's model calls and generator tool runs (issue #1331): the model
// calls whose response was handed off to the generator and the allocation's
// call limit (the model call ledger), and, from the tool call journal, the
// test pipeline runs that passed on the unchanged base revision (a passed
// maven-build-test run, as journaled, with no candidate tree at the
// generation's source revision) and the tool runs of any pipeline that did
// not pass (failed, error, timeout, still started or abandoned: an unknown
// outcome is not a pass). None of it is the generator's own report.
type GenerationCalls struct {
	HandedOff, Limit             int
	BaselinePasses, ToolFailures int
}

// GenerationModelCalls reads an execution request's GenerationCalls. ok is
// false when the request has no model allocation.
func (db *DB) GenerationModelCalls(ctx context.Context, requestID string) (calls GenerationCalls, ok bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err = db.Pool.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM model_calls c WHERE c.allocation_id=a.id AND c.response_handed_off_at IS NOT NULL),a.max_calls,
 (SELECT count(*) FROM tool_calls t WHERE t.allocation_id=a.id AND t.state='passed' AND t.pipeline=$2 AND t.tree='' AND t.revision=b.source_sha),
 (SELECT count(*) FROM tool_calls t WHERE t.allocation_id=a.id AND t.state<>'passed')
 FROM execution_models m JOIN model_allocations a ON a.id=m.allocation_id JOIN model_budgets b ON b.work_item_uuid=a.work_item_uuid WHERE m.request_id=$1`, requestID, project.TektonMavenBuildTest).Scan(&calls.HandedOff, &calls.Limit, &calls.BaselinePasses, &calls.ToolFailures)
	if errors.Is(err, sql.ErrNoRows) {
		return GenerationCalls{}, false, nil
	}
	if err != nil {
		return GenerationCalls{}, false, ErrExecution
	}
	return calls, true, nil
}
