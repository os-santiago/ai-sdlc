package store

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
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
	if !lifecycleUUID.MatchString(podUID) || !failureContainerID.MatchString(containerID) || code < 1 || code > 255 ||
		!diagnostic.valid() || (diagnostic != NoChangeDiagnostic{} && code != candidate.NoChangeExitCode) {
		return ErrExecution
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		phase, _, originalPod, err := lockLifecycle(ctx, tx, l)
		if err != nil || phase != "start-ready" || originalPod != podUID {
			return ErrExecution
		}
		if diagnostic == (NoChangeDiagnostic{}) {
			_, err = tx.ExecContext(ctx, `INSERT INTO execution_failures(request_id,pod_uid,container_id,exit_code) VALUES($1,$2,$3,$4) ON CONFLICT(request_id) DO NOTHING`, l.Claim.ID, podUID, containerID, code)
		} else {
			cause, counts := diagnostic.nullable()
			_, err = tx.ExecContext(ctx, `INSERT INTO execution_failures(request_id,pod_uid,container_id,exit_code,no_change_cause,no_change_counts) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT(request_id) DO NOTHING`, l.Claim.ID, podUID, containerID, code, cause, counts)
		}
		if err != nil {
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
