package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/steptrace"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// CandidateRecord identifies unvalidated bytes, not acceptance or publication.
type CandidateRecord struct {
	RequestID, AllocationID, PodUID, SourceSHA                       string
	SourceTreeSHA256, CandidateTreeSHA256, ExportSHA256, DeltaSHA256 string
	ExportBytes, Changes, ModelCalls                                 int
	// GenerationEnded is empty for a clean generator exit,
	// candidate.GenerationEndedStepBudget when the generator ended on its
	// tool-step budget, candidate.GenerationEndedTimeBudget when it ended
	// on its time budget, candidate.GenerationEndedLivelock when SCC ended
	// it on its livelock detection, candidate.GenerationEndedModelFailure
	// when the launcher stopped it after a failed model call and
	// candidate.GenerationEndedUnbuiltFinalEdit when it finished with an
	// edit no passing build_test covered (issue #1097). It is derived from the durable export receipt and the
	// retained worker-exit observation, for evaluation only.
	GenerationEnded string
	// Trace is the stored generation step trace (steptrace.Record.Encode),
	// empty when none was read. It is evaluation data only and grants
	// nothing.
	Trace string
	// Format is the format step's evidence (candidateformat.Evidence,
	// issue #1512) for a manifest with a formatter, empty otherwise. The
	// capture returns it with the record; it is not stored yet.
	Format string
}

// ExternalReviewDeclaration is what an external review repair child
// journals with its candidate: the round's sanitized items, exactly the bytes
// externalreview.EncodeItems writes (and the round's feedback digest binds),
// and the canonical IDs its generator declared addressed
// (externalreview.EncodeAddressed). Every other candidate has none.
type ExternalReviewDeclaration struct {
	Items     []byte
	Addressed string
}

// CaptureLifecycleCandidate serializes capture with every model reservation.
// It closes the whole work budget, without refund, in the same transaction as
// the immutable delta and lifecycle phase. No prior result is ever adopted.
func (db *DB) CaptureLifecycleCandidate(ctx context.Context, l Lifecycle, allocationID string, export []byte, delta []byte) (CandidateRecord, error) {
	return db.CaptureLifecycleCandidateDeclared(ctx, l, allocationID, export, delta, nil)
}

// CaptureLifecycleCandidateDeclared is CaptureLifecycleCandidate with the
// declaration an external review repair child records. The declaration is
// required exactly for such a child (its committed external_repair_executions
// row) and its items must be the ones its round's feedback digest binds.
func (db *DB) CaptureLifecycleCandidateDeclared(ctx context.Context, l Lifecycle, allocationID string, export []byte, delta []byte, declaration *ExternalReviewDeclaration) (CandidateRecord, error) {
	return db.CaptureLifecycleCandidateTraced(ctx, l, allocationID, export, delta, declaration, "")
}

// CaptureLifecycleCandidateTraced is CaptureLifecycleCandidateDeclared with
// the generation's step trace (steptrace.Record.Encode), or "" for none. A
// trace outside its grammar refuses the capture; the database checks the same
// grammar.
func (db *DB) CaptureLifecycleCandidateTraced(ctx context.Context, l Lifecycle, allocationID string, export []byte, delta []byte, declaration *ExternalReviewDeclaration, trace string) (CandidateRecord, error) {
	d, err := candidate.Decode(delta)
	if err != nil || len(export) < 1 || len(export) > workspacebundle.MaxWireBytes || !modelUUID.MatchString(allocationID) {
		return CandidateRecord{}, ErrExecution
	}
	var traced sql.NullString
	if trace != "" {
		if _, e := steptrace.DecodeRecord(trace); e != nil {
			return CandidateRecord{}, ErrExecution
		}
		traced = sql.NullString{String: trace, Valid: true}
	}
	var items []byte
	var addressed sql.NullString
	if declaration != nil {
		if len(declaration.Items) < 2 || len(declaration.Items) > 16384 || len(declaration.Addressed) < 2 || len(declaration.Addressed) > 2048 {
			return CandidateRecord{}, ErrExecution
		}
		items, addressed = declaration.Items, sql.NullString{String: declaration.Addressed, Valid: true}
	}
	result := CandidateRecord{RequestID: l.Claim.ID, AllocationID: allocationID, SourceSHA: d.SourceSHA, SourceTreeSHA256: d.SourceTreeSHA256, CandidateTreeSHA256: d.CandidateTreeSHA256,
		ExportSHA256: workspacebundle.Digest(export), ExportBytes: len(export), DeltaSHA256: workspacebundle.Digest(delta), Changes: len(d.Changes), Trace: trace}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err = db.WithTx(ctx, func(tx *sql.Tx) error {
		phase, _, pod, e := lockLifecycle(ctx, tx, l)
		if e != nil || phase != "export-ready" {
			return ErrExecution
		}
		result.PodUID = pod
		var receiptRaw []byte
		if tx.QueryRowContext(ctx, `SELECT result FROM execution_effects WHERE request_id=$1 AND kind='export' AND completed_at IS NOT NULL FOR UPDATE`, l.Claim.ID).Scan(&receiptRaw) != nil {
			return ErrExecution
		}
		var receipt LifecycleResult
		if json.Unmarshal(receiptRaw, &receipt) != nil || receipt.UID != pod || receipt.ExitCode == nil || receipt.Digest != result.ExportSHA256 || receipt.Bytes != result.ExportBytes {
			return ErrExecution
		}
		modelFailure := false
		switch *receipt.ExitCode {
		case 0:
		case candidate.ModelFailureExitCode:
			// A generation the launcher stopped after a failed model call
			// (#1054) is captured only with its model-failure exit retained
			// for the same Pod, and only with that failed call's durable
			// state, checked with the ledger below.
			var observed bool
			if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM execution_failures WHERE request_id=$1 AND pod_uid=$2 AND exit_code=$3)`, l.Claim.ID, pod, *receipt.ExitCode).Scan(&observed) != nil || !observed {
				return ErrExecution
			}
			result.GenerationEnded = candidate.GenerationEnded(*receipt.ExitCode)
			modelFailure = true
		case candidate.StepBudgetExitCode, candidate.TimeBudgetExitCode, candidate.LivelockExitCode, candidate.UnbuiltFinalEditExitCode:
			// A budget exit (step or time), a livelock exit or an
			// unbuilt-final-edit exit is captured only with its
			// worker-exit observation already retained for the same Pod and
			// code, so the durable diagnostic always marks the candidate.
			var observed bool
			if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM execution_failures WHERE request_id=$1 AND pod_uid=$2 AND exit_code=$3)`, l.Claim.ID, pod, *receipt.ExitCode).Scan(&observed) != nil || !observed {
				return ErrExecution
			}
			result.GenerationEnded = candidate.GenerationEnded(*receipt.ExitCode)
		default:
			return ErrExecution
		}
		ledger, e := lockModel(ctx, tx, allocationID)
		if e != nil {
			return ErrExecution
		}
		// A model-failure generation's live ledger was stopped by its failed
		// call's uncertain outcome (StopModelCall), and by nothing else.
		if modelFailure {
			column, key := ledger.budgetKey()
			var reason string
			if ledger.state != "stopped" || tx.QueryRowContext(ctx, `SELECT stop_reason FROM `+ledger.budgetTable()+` WHERE `+column+`=$1`, key).Scan(&reason) != nil || reason != "uncertain-outcome" {
				return ErrExecution
			}
		} else if ledger.state != "active" {
			return ErrExecution
		}
		var work string
		if tx.QueryRowContext(ctx, `SELECT b.work_item_uuid
 FROM execution_models e JOIN model_allocations a ON a.id=e.allocation_id JOIN model_budgets b ON b.work_item_uuid=a.work_item_uuid
 JOIN execution_requests r ON r.id=e.request_id JOIN work_items w ON w.uuid=r.work_item_uuid
 WHERE e.request_id=$1 AND a.id=$2 AND a.pod_uid=$3 AND b.source_sha=$4
 AND w.status='running' AND r.work_item_uuid=a.work_item_uuid AND r.repository=b.repository AND r.attempt=a.attempt
 `, l.Claim.ID, allocationID, pod, d.SourceSHA).Scan(&work) != nil || work != ledger.workItem {
			return ErrExecution
		}
		// Every call was answered and handed off, except, for a model-failure
		// generation, exactly its failed call: this allocation's last call,
		// abandoned (stopped or ambiguous), carrying no stored response and
		// never handed off, so no response for it ever reached the worker.
		var pending, failed int
		if tx.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER (WHERE c.state<>'completed' OR c.response_handed_off_at IS NULL),
 count(*) FILTER (WHERE c.allocation_id=$3::uuid AND c.state IN ('stopped','ambiguous') AND c.response_handed_off_at IS NULL
 AND c.response_sha256 IS NULL
  AND c.sequence=(SELECT max(last.sequence) FROM model_calls last WHERE last.allocation_id=$3::uuid))
 FROM model_calls c JOIN model_allocations a ON a.id=c.allocation_id WHERE a.work_item_uuid=$1
 AND (($2 AND a.id=$3::uuid) OR (NOT $2 AND NOT EXISTS(SELECT 1 FROM repair_model_budgets rb WHERE rb.allocation_id=a.id) AND NOT EXISTS(SELECT 1 FROM external_repair_model_budgets xb WHERE xb.allocation_id=a.id)))`, work, ledger.derived, allocationID).Scan(&result.ModelCalls, &pending, &failed) != nil || result.ModelCalls < 1 || result.ModelCalls > 128 {
			return ErrExecution
		}
		if (!modelFailure && pending != 0) || (modelFailure && (pending != 1 || failed != 1)) {
			return ErrExecution
		}
		// An external review repair child, and only one, records its
		// declaration, bound to its round's items.
		// The round is read only for a child: without the feature the worker
		// has no grant on it.
		var child bool
		if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM external_repair_executions WHERE child_request_id=$1)`, l.Claim.ID).Scan(&child) != nil || child != (declaration != nil) {
			return ErrExecution
		}
		if declaration != nil {
			var bound bool
			if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM external_repair_executions x JOIN external_review_rounds r ON r.id=x.round_id
 WHERE x.child_request_id=$1 AND r.feedback_sha256=encode(sha256($2::bytea),'hex'))`, l.Claim.ID, items).Scan(&bound) != nil || !bound {
				return ErrExecution
			}
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO execution_candidates(request_id,allocation_id,pod_uid,source_sha,source_tree_sha256,candidate_tree_sha256,export_sha256,export_bytes,delta_sha256,delta,changes,model_calls,external_review_items,external_review_addressed,generation_trace)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`, result.RequestID, result.AllocationID, result.PodUID, result.SourceSHA, result.SourceTreeSHA256, result.CandidateTreeSHA256, result.ExportSHA256, result.ExportBytes, result.DeltaSHA256, delta, result.Changes, result.ModelCalls, items, addressed, traced); e != nil {
			return ErrExecution
		}
		column, key := ledger.budgetKey()
		if _, e = tx.ExecContext(ctx, `UPDATE `+ledger.budgetTable()+` SET state='stopped',stop_reason='candidate-captured' WHERE `+column+`=$1`, key); e != nil {
			return ErrExecution
		}
		if _, e = tx.ExecContext(ctx, `UPDATE execution_lifecycles SET phase='candidate-captured',updated_at=clock_timestamp() WHERE request_id=$1`, l.Claim.ID); e != nil {
			return ErrExecution
		}
		var current bool
		if tx.QueryRowContext(ctx, `SELECT LEAST($1::timestamptz,$2::timestamptz)>clock_timestamp()`, ledger.budgetExpiry, ledger.allocationExpiry).Scan(&current) != nil || !current {
			return ErrExecution
		}
		return lifecycleCurrent(ctx, tx, l.Claim)
	})
	if err != nil {
		return CandidateRecord{}, ErrExecution
	}
	return result, nil
}
