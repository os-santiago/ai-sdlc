package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// Synthetic SQL establishes the lifecycle, model ledger and call history a
// model-failure generation leaves behind (#1054): the worker Pod exited with
// the launcher's code 27 after its last model call was abandoned unanswered,
// so the store alone must prove no response for it ever reached the worker.
// These bytes are deliberately not authenticated workflow evidence; runtime
// integration tests exercise that separate boundary.
func modelFailureCaptureFixture(t *testing.T) (*DB, *DB, Lifecycle, ModelAllocation, []byte, []byte) {
	t.Helper()
	db, b, a := modelFixture(t, 4)
	worker := repairRoles(t, db)["worker"]
	digest := authority.Digest([]byte(NewID()))
	sourceDigest := authority.Digest([]byte(NewID()))
	token, until := NewID(), time.Now().Add(10*time.Minute).Truncate(time.Microsecond)
	request := "execution-" + digest
	source := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: b.SourceSHA, Files: []workspacebundle.File{{Path: "example.txt", Mode: 0644, Data: []byte("original")}}}
	result := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: b.SourceSHA, Files: []workspacebundle.File{{Path: "example.txt", Mode: 0644, Data: []byte("generated")}}}
	delta, err := candidate.Build(source, result)
	if err != nil {
		t.Fatal(err)
	}
	deltaRaw, err := candidate.Encode(delta)
	if err != nil {
		t.Fatal(err)
	}
	exported, err := workspacebundle.Encode(result)
	if err != nil {
		t.Fatal(err)
	}
	exit := int32(candidate.ModelFailureExitCode)
	receipt, err := json.Marshal(LifecycleResult{UID: a.PodUID, Digest: workspacebundle.Digest(exported), Bytes: len(exported), ExitCode: &exit})
	if err != nil {
		t.Fatal(err)
	}
	seed := fmt.Sprintf(`
INSERT INTO execution_requests(id,work_item_uuid,attempt,repository,authority_revision,payload_digest,payload,receipt,expires_at,state,claim_token,claim_until)
 VALUES('execution-%[2]s','%[1]s',1,'fixture/product','%[2]s','%[2]s','{}','{}',clock_timestamp()+interval '15 minutes','claimed','%[3]s','%[4]s');
INSERT INTO execution_lifecycles(request_id,claim_token,claim_until,binding_digest,source_digest,source_bytes,namespace,pod_name,config_name,phase,pod_uid)
 VALUES('execution-%[2]s','%[3]s','%[4]s','%[2]s','%[5]s',1,'ai-sdlc-executors','executor-%[6]s-1','assignment-%[7]s','export-ready','%[8]s');
INSERT INTO execution_models(request_id,allocation_id,config_digest) VALUES('execution-%[2]s','%[9]s','%[2]s');
INSERT INTO execution_effects(request_id,kind,token,result,completed_at) VALUES('execution-%[2]s','export','%[10]s',$receipt$%[11]s$receipt$,clock_timestamp());
INSERT INTO execution_failures(request_id,pod_uid,container_id,exit_code) VALUES('execution-%[2]s','%[8]s','containerd://%[12]s',27);
INSERT INTO model_calls(allocation_id,sequence,request_sha256,input_bytes,response_limit,expires_at,state,output_bytes,response_sha256,response_status,response_handed_off_at)
 VALUES('%[9]s',1,repeat('a',64),100,1024,clock_timestamp()-interval '1 minute','completed',2,repeat('b',64),200,clock_timestamp()),
 ('%[9]s',2,repeat('c',64),100,1024,clock_timestamp()-interval '1 minute','ambiguous',NULL,NULL,NULL,NULL);
UPDATE model_budgets SET state='stopped',stop_reason='uncertain-outcome',reserved_calls=2,reserved_input_bytes=200,reserved_output_bytes=2048 WHERE work_item_uuid='%[1]s';
UPDATE model_allocations SET reserved_calls=2,reserved_input_bytes=200,reserved_output_bytes=2048 WHERE id='%[9]s';
`, b.WorkItem, digest, token, until.Format(time.RFC3339Nano), sourceDigest, digest[:36], digest[:32], a.PodUID, a.ID, NewID(), receipt, strings.Repeat("d", 64))
	if _, err := db.Pool.Exec(seed); err != nil {
		t.Fatal(err)
	}
	l := Lifecycle{Claim: ExecutionClaim{ID: request, Token: token, Until: until},
		Binding: LifecycleBinding{BindingDigest: digest, SourceDigest: sourceDigest, Namespace: "ai-sdlc-executors", PodName: "executor-" + digest[:36] + "-1", ConfigName: "assignment-" + digest[:32], SourceBytes: 1}}
	return db, worker, l, a, exported, deltaRaw
}

// A model-failure generation's candidate is captured at the store alone when
// its durable state proves it: the retained code-27 worker-exit observation,
// the ledger stopped on the failed call's uncertain outcome, and exactly that
// call — the allocation's last, abandoned unanswered (no stored response, no
// handoff). The record carries the model-failure marker for evaluation only.
func TestModelFailureCaptureBindsTheFailedCallsState(t *testing.T) {
	db, worker, l, a, exported, deltaRaw := modelFailureCaptureFixture(t)
	record, err := worker.CaptureLifecycleCandidate(context.Background(), l, a.ID, exported, deltaRaw)
	if err != nil || record.GenerationEnded != candidate.GenerationEndedModelFailure || record.ModelCalls != 2 || record.PodUID != a.PodUID {
		t.Fatal("model-failure capture", record.GenerationEnded, record.ModelCalls, err)
	}
	var count int
	if err = db.Pool.QueryRow(`SELECT (SELECT count(*) FROM execution_candidates WHERE request_id=$1) +
 (SELECT count(*) FROM model_budgets WHERE state='stopped' AND stop_reason='candidate-captured' AND work_item_uuid=$2) +
 (SELECT count(*) FROM execution_lifecycles WHERE phase='candidate-captured' AND request_id=$1)`, l.Claim.ID, a.WorkItem).Scan(&count); err != nil || count != 3 {
		t.Fatal("capture did not seal candidate, ledger and lifecycle", err)
	}
}

// The capture refuses any durable state that cannot prove the model call
// failed unanswered: a live or differently stopped ledger, a missing or
// mismatched worker-exit observation, a failed call that was handed off, one
// that carries a stored response (ambiguous keeps the undelivered answer), or
// one that is not the allocation's last call.
func TestModelFailureCaptureRefusesUnprovenNoResponse(t *testing.T) {
	for _, scenario := range []string{"live-ledger", "other-stop", "no-observation", "wrong-exit", "handed-off", "stored-response", "not-last"} {
		t.Run(scenario, func(t *testing.T) {
			db, worker, l, a, exported, deltaRaw := modelFailureCaptureFixture(t)
			var mutation string
			switch scenario {
			case "live-ledger":
				mutation = `UPDATE model_budgets SET state='active',stop_reason=''`
			case "other-stop":
				mutation = `UPDATE model_budgets SET stop_reason='expired-pending-call'`
			case "no-observation":
				mutation = `DELETE FROM execution_failures`
			case "wrong-exit":
				mutation = `UPDATE execution_failures SET exit_code=26`
			case "handed-off":
				mutation = `UPDATE model_calls SET state='completed',output_bytes=2,response_sha256=repeat('e',64),response_status=200,response_handed_off_at=clock_timestamp() WHERE sequence=2`
			case "stored-response":
				mutation = `UPDATE model_calls SET output_bytes=2,response_sha256=repeat('e',64),response_status=200 WHERE sequence=2`
			case "not-last":
				mutation = `INSERT INTO model_calls(allocation_id,sequence,request_sha256,input_bytes,response_limit,expires_at,state,output_bytes,response_sha256,response_status,response_handed_off_at)
 VALUES($1,3,repeat('e',64),100,1024,clock_timestamp()-interval '1 minute','completed',2,repeat('f',64),200,clock_timestamp())`
			}
			var err error
			if scenario == "not-last" {
				_, err = db.Pool.Exec(mutation, a.ID)
			} else {
				_, err = db.Pool.Exec(mutation)
			}
			if err != nil {
				t.Fatal(err)
			}
			record, err := worker.CaptureLifecycleCandidate(context.Background(), l, a.ID, exported, deltaRaw)
			if err == nil || record.RequestID != "" {
				t.Fatal("capture without the failed call's proven state", scenario, record.RequestID, err)
			}
			var count int
			if err = db.Pool.QueryRow(`SELECT count(*) FROM execution_candidates WHERE request_id=$1`, l.Claim.ID).Scan(&count); err != nil || count != 0 {
				t.Fatal("refused capture persisted a candidate", scenario, err)
			}
		})
	}
}

// A captured model-failure candidate keeps its work item's repair (#1015):
// the verifier reads the parent's unused capacity although the failed call
// stays abandoned, and that call stays reserved (never refunded). Before
// #1015 the read refused the parent as unobservable on every cycle, so the
// verification repair handoff failed silently until the request expired.
// Any other unanswered call still refuses the read.
func TestModelFailureCandidateKeepsItsRepairAllowance(t *testing.T) {
	for _, scenario := range []string{"model-failure", "not-last", "live-call", "unhanded-completion", "ambiguous-stored-response"} {
		t.Run(scenario, func(t *testing.T) {
			db, worker, l, a, exported, deltaRaw := modelFailureCaptureFixture(t)
			if _, err := worker.CaptureLifecycleCandidate(context.Background(), l, a.ID, exported, deltaRaw); err != nil {
				t.Fatal("capture", err)
			}
			// What the controller's cleanup and stop leave after the capture.
			if _, err := db.Pool.Exec(`UPDATE execution_requests SET state='stopped',stop_reason='candidate-captured' WHERE id=$1;`, l.Claim.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Pool.Exec(`UPDATE execution_lifecycles SET cleanup_state='complete' WHERE request_id=$1`, l.Claim.ID); err != nil {
				t.Fatal(err)
			}
			var mutation string
			switch scenario {
			case "not-last":
				mutation = `INSERT INTO model_calls(allocation_id,sequence,request_sha256,input_bytes,response_limit,expires_at,state,output_bytes,response_sha256,response_status,response_handed_off_at)
 VALUES($1,3,repeat('e',64),100,1024,clock_timestamp()-interval '1 minute','completed',2,repeat('f',64),200,clock_timestamp())`
			case "live-call":
				mutation = `UPDATE model_calls SET state='started' WHERE allocation_id=$1 AND sequence=2`
			case "unhanded-completion":
				mutation = `UPDATE model_calls SET state='completed',output_bytes=2,response_sha256=repeat('e',64),response_status=200 WHERE allocation_id=$1 AND sequence=2`
			// The abandoned-call exemption only applies while the last call
			// carries no stored response: an ambiguous last call with a
			// response_sha256 but no handoff means the answer was retained
			// without delivery proof — unobservable, never the repairable
			// model-failure shape (kills the response_sha256-IS-NULL mutant).
			case "ambiguous-stored-response":
				mutation = `UPDATE model_calls SET output_bytes=2,response_sha256=repeat('e',64),response_status=200 WHERE allocation_id=$1 AND sequence=2`
			}
			if mutation != "" {
				if _, err := db.Pool.Exec(mutation, a.ID); err != nil {
					t.Fatal(err)
				}
			}
			verifier := repairRoles(t, db)["verifier"]
			allowance, err := verifier.ReadRepairAllowance(context.Background(), a.WorkItem, l.Claim.ID, a.ID, 1)
			if scenario != "model-failure" {
				if !errors.Is(err, ErrObservationUnavailable) {
					t.Fatal("repair allowance over an unproven call", scenario, allowance, err)
				}
				return
			}
			// The fixture's budget (4 calls, 100000 bytes each way) less both
			// reserved calls, the abandoned one included.
			if err != nil || allowance.Limits != (ModelLimits{2, 100000 - 200, 100000 - 2048}) || allowance.ResponseLimit != 1024 {
				t.Fatal("model-failure parent's repair allowance", allowance, err)
			}
		})
	}
}

// The orchestrator derives the child through LockRepairParent inside its
// signed inbox transaction (#1015, #1295): it takes the sealed parent's budget
// lock and reads the same allowance the verifier observed, including the
// model-failure exemption for the one abandoned last call. The lock outlives
// the read — a second lock waits until the transaction ends — and a parent
// whose last call it cannot prove unanswered, or whose work item stopped
// running, derives nothing.
func TestModelFailureParentLocksItsRepairAllowance(t *testing.T) {
	for _, scenario := range []string{"model-failure", "ambiguous-stored-response", "not-running"} {
		t.Run(scenario, func(t *testing.T) {
			db, worker, l, a, exported, deltaRaw := modelFailureCaptureFixture(t)
			if _, err := worker.CaptureLifecycleCandidate(context.Background(), l, a.ID, exported, deltaRaw); err != nil {
				t.Fatal("capture", err)
			}
			// What the controller's cleanup and stop leave after the capture.
			if _, err := db.Pool.Exec(`UPDATE execution_requests SET state='stopped',stop_reason='candidate-captured' WHERE id=$1;`, l.Claim.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Pool.Exec(`UPDATE execution_lifecycles SET cleanup_state='complete' WHERE request_id=$1`, l.Claim.ID); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "ambiguous-stored-response":
				if _, err := db.Pool.Exec(`UPDATE model_calls SET output_bytes=2,response_sha256=repeat('e',64),response_status=200 WHERE allocation_id=$1 AND sequence=2`, a.ID); err != nil {
					t.Fatal(err)
				}
			case "not-running":
				if _, err := db.Pool.Exec(`UPDATE work_items SET status='completed' WHERE uuid=$1`, a.WorkItem); err != nil {
					t.Fatal(err)
				}
			}
			ctx := context.Background()
			orch := repairRoles(t, db)["orchestrator"]
			tx, err := orch.Pool.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			allowance, err := LockRepairParent(ctx, tx, a.WorkItem, l.Claim.ID, a.ID, 1)
			if scenario != "model-failure" {
				want := ErrObservationUnavailable
				if scenario == "not-running" {
					want = ErrExecution
				}
				if !errors.Is(err, want) {
					t.Fatal("locked a parent it cannot derive", scenario, allowance, err)
				}
				return
			}
			if err != nil || allowance.Limits != (ModelLimits{2, 100000 - 200, 100000 - 2048}) || allowance.ResponseLimit != 1024 {
				t.Fatal("model-failure parent's locked allowance", allowance, err)
			}
			// The retained lock covers the derivation: a second parent's lock
			// attempt can only wait for this transaction to end.
			wait, stopWait := context.WithTimeout(ctx, 2*time.Second)
			_, blocked := orch.Pool.ExecContext(wait, `SELECT public.lock_repair_parent_budget($1)`, a.WorkItem)
			stopWait()
			if blocked == nil {
				t.Fatal("second parent lock acquired inside the derivation")
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			free, stopFree := context.WithTimeout(ctx, 2*time.Second)
			defer stopFree()
			if _, err := orch.Pool.ExecContext(free, `SELECT public.lock_repair_parent_budget($1)`, a.WorkItem); err != nil {
				t.Fatal("parent lock not released when the transaction ended", err)
			}
		})
	}
}
