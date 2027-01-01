package execution

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// failedModelCall leaves the fixture's ledger the way the broker leaves it
// after a provider failure on the generation's second call (#1054): the call
// reserved, dispatched and abandoned (ambiguous, never handed off) and the
// budget stopped on its uncertain outcome (store.StopModelCall).
func failedModelCall(t *testing.T, f *lifecycleFixture) {
	t.Helper()
	if _, err := f.Admin.Pool.Exec(`INSERT INTO model_calls(allocation_id,sequence,request_sha256,input_bytes,response_limit,expires_at,state)
 SELECT id,2,repeat('c',64),2,32,expires_at,'ambiguous' FROM model_allocations`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Admin.Pool.Exec(`UPDATE model_budgets SET state='stopped',stop_reason='uncertain-outcome',reserved_calls=2,reserved_input_bytes=4,reserved_output_bytes=64`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Admin.Pool.Exec(`UPDATE model_allocations SET reserved_calls=2,reserved_input_bytes=4,reserved_output_bytes=64`); err != nil {
		t.Fatal(err)
	}
}

func modelFailureStop() modelRequestStop {
	return modelRequestStop{stop: ControllerError{"model-provider"}, sequence: 2, held: 250 * time.Second, windowLeft: 49 * time.Second}
}

// isModelFailureStop reports the run's original model call stop, with its
// request diagnostics, which every unsalvaged path returns.
func isModelFailureStop(err error) bool {
	sequence, held, left, ok := ModelRequestDiagnostic(err)
	code, _ := WorkerFailureDiagnostic(err)
	return ok && sequence == 2 && held == 250 && left == 49 && DiagnosticStage(err) == "model-provider" && code == 0
}

// A model call that failed at the provider after the generation changed its
// workspace no longer loses the work (#1054): the worker is stopped, its
// model-failure exit retained, the workspace exported and captured with the
// failed call counted, generationEnded=model-failure, and the ledger sealed
// as captured for verification and review.
func TestModelFailureWithAChangeIsCapturedWithItsMarker(t *testing.T) {
	f, l, _, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	failedModelCall(t, f)
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.ModelFailureExitCode, raw: raw, trace: fixtureTrace()}
	stage := "model-provider"
	record, err := finishAfterModelFailure(context.Background(), f.db, l, end, modelFailureStop(), &stage)
	if err != nil || stage != "capture" || record.Changes != 1 || record.ExportSHA256 != workspacebundle.Digest(raw) {
		t.Fatal("model-failure candidate not captured", err, stage)
	}
	if end.stops != 1 || end.exits < 1 || end.exports != 1 {
		t.Fatal("stop, exit or export", end.stops, end.exits, end.exports)
	}
	if record.GenerationEnded != candidate.GenerationEndedModelFailure || record.ModelCalls != 2 {
		t.Fatal("marker or calls", record.GenerationEnded, record.ModelCalls)
	}
	if state := capturedState(record); !strings.HasPrefix(state, "candidate-captured generationEnded=model-failure trace=") {
		t.Fatal("log line", state)
	}
	if exportReceiptCode(t, f) != candidate.ModelFailureExitCode {
		t.Fatal("export receipt lost the observed exit")
	}
	if f.Count(t, `SELECT count(*) FROM execution_failures WHERE exit_code=27`) != 1 || f.Count(t, `SELECT count(*) FROM execution_candidates`) != 1 ||
		f.Count(t, `SELECT count(*) FROM execution_lifecycles WHERE phase='candidate-captured'`) != 1 {
		t.Fatal("durable state")
	}
	if f.Count(t, `SELECT count(*) FROM model_budgets WHERE state='stopped' AND stop_reason='candidate-captured'`) != 1 ||
		f.Count(t, `SELECT count(*) FROM model_calls WHERE sequence=2 AND state='ambiguous' AND response_handed_off_at IS NULL`) != 1 {
		t.Fatal("ledger not sealed as captured, or the failed call changed")
	}
}

// A failed model call that left the workspace unchanged stops as before: the
// model call stop with its request diagnostics, and no candidate.
func TestModelFailureWithoutAChangeStopsAsTheModelCall(t *testing.T) {
	f, l, _, _, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	failedModelCall(t, f)
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.ModelFailureExitCode, raw: l.prepared.Source()}
	stage := "model-provider"
	record, err := finishAfterModelFailure(context.Background(), f.db, l, end, modelFailureStop(), &stage)
	if !isModelFailureStop(err) || record.RequestID != "" || end.exports != 1 {
		t.Fatal("unchanged model failure continued", err, DiagnosticStage(err))
	}
	if f.Count(t, `SELECT count(*) FROM execution_candidates`) != 0 || f.Count(t, `SELECT count(*) FROM model_budgets WHERE stop_reason='uncertain-outcome'`) != 1 {
		t.Fatal("unchanged model failure persisted a candidate or reopened the ledger")
	}
}

// Nothing is exported unless the stopped worker is observed exiting with the
// launcher's model-failure code: a refused stop, a worker that does not exit
// within the bound, another exit code, or an observation that cannot be
// retained all stop as the model call did before #1054.
func TestModelFailureWithoutTheStoppedExitStops(t *testing.T) {
	modelFailurePoll = 5 * time.Millisecond
	t.Cleanup(func() { modelFailurePoll = 500 * time.Millisecond })
	for _, scenario := range []string{"stop-refused", "never-exits", "other-exit", "observation-failed"} {
		t.Run(scenario, func(t *testing.T) {
			f, l, _, raw, pod := exitedWorkerFixture(t)
			candidatePrivileges(t, f.preparationFixture.fixture)
			failedModelCall(t, f)
			end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.ModelFailureExitCode, raw: raw}
			switch scenario {
			case "stop-refused":
				end.stopErr = errors.New("helper refused")
			case "never-exits":
				end.running = true
				modelFailureStopBound = 50 * time.Millisecond
				t.Cleanup(func() { modelFailureStopBound = 30 * time.Second })
			case "other-exit":
				end.code = 124
			case "observation-failed":
				end.observeErr = errors.New("observation failed")
			}
			stage := "model-provider"
			record, err := finishAfterModelFailure(context.Background(), f.db, l, end, modelFailureStop(), &stage)
			if !isModelFailureStop(err) || record.RequestID != "" || end.exports != 0 {
				t.Fatal("model failure continued without its stopped exit", err, end.exports)
			}
			if f.Count(t, `SELECT count(*) FROM execution_candidates`) != 0 || f.Count(t, `SELECT count(*) FROM execution_failures`) != 0 {
				t.Fatal("durable state", scenario)
			}
		})
	}
}

// A worker that exits with the model-failure code without the controller's
// stop (the generated tools can write the stop marker themselves) is not
// exported: it stops as the worker exit it is.
func TestModelFailureCodeWithoutTheControllersStopIsAWorkerExit(t *testing.T) {
	f, l, _, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.ModelFailureExitCode, raw: raw}
	stage := "execution"
	_, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.ModelFailureExitCode}, &stage)
	if code, recorded := WorkerFailureDiagnostic(err); code != candidate.ModelFailureExitCode || !recorded || DiagnosticStage(err) != "worker-exit" {
		t.Fatal("self-stopped worker continued", err)
	}
	if end.exports != 0 || f.Count(t, `SELECT count(*) FROM execution_candidates`) != 0 {
		t.Fatal("self-stopped worker exported")
	}
}

// The store captures a model-failure export only with the failed call's
// durable state: a live ledger (no uncertain call), or a ledger whose failed
// call was handed off, carries a stored response or is not the last, refuses
// the capture even when the controller's path reached it.
func TestModelFailureCaptureRequiresTheFailedCallsLedger(t *testing.T) {
	for _, scenario := range []string{"live-ledger", "handed-off", "stored-response", "not-last", "other-stop"} {
		t.Run(scenario, func(t *testing.T) {
			f, l, _, raw, pod := exitedWorkerFixture(t)
			candidatePrivileges(t, f.preparationFixture.fixture)
			if scenario != "live-ledger" {
				failedModelCall(t, f)
			}
			var mutation string
			switch scenario {
			case "handed-off":
				mutation = `UPDATE model_calls SET state='completed',output_bytes=2,response_sha256=repeat('d',64),response_status=200,response_handed_off_at=clock_timestamp() WHERE sequence=2`
			case "stored-response":
				// An ambiguous call can carry a stored response (#1065): the
				// provider answered but the response was never handed off, so
				// the generation is not a model-failure salvage.
				mutation = `UPDATE model_calls SET output_bytes=2,response_sha256=repeat('d',64),response_status=200 WHERE sequence=2`
			case "not-last":
				mutation = `INSERT INTO model_calls(allocation_id,sequence,request_sha256,input_bytes,response_limit,expires_at,state,output_bytes,response_sha256,response_status,response_handed_off_at)
 SELECT id,3,repeat('e',64),2,32,expires_at,'completed',2,repeat('f',64),200,clock_timestamp() FROM model_allocations`
			case "other-stop":
				mutation = `UPDATE model_budgets SET stop_reason='expired-pending-call'`
			}
			if mutation != "" {
				if _, err := f.Admin.Pool.Exec(mutation); err != nil {
					t.Fatal(err)
				}
			}
			end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.ModelFailureExitCode, raw: raw}
			stage := "model-provider"
			record, err := finishAfterModelFailure(context.Background(), f.db, l, end, modelFailureStop(), &stage)
			if err == nil || record.RequestID != "" || f.Count(t, `SELECT count(*) FROM execution_candidates`) != 0 {
				t.Fatal("capture without the failed call's ledger", scenario, err)
			}
		})
	}
}

// Issue #1634: the model-failure observation keeps the model call stop it
// followed, so the stop comment and the flow console can name the model
// provider (model-provider-rate-limited) instead of a bare worker-exit-27.
// The stop itself, and what the run returns, are unchanged. A worker role
// provisioned before the column grant still records the observation,
// without the stop.
func TestModelFailureKeepsTheModelCallStopWithItsObservation(t *testing.T) {
	for _, scenario := range []struct {
		name, stage, want string
		revoke            bool
	}{
		{"rate-limited", "model-provider-rate-limited", "provider-rate-limited", false},
		{"provider", "model-provider", "provider", false},
		{"deadline", "model-deadline", "deadline", false},
		// Issue #1747: a call the provider never saw (migration 0096).
		{"gateway", "model-gateway", "gateway", false},
		// Issue #1846: answers cut past the truncated turns (migration 0107).
		{"answer-truncated", "model-answer-truncated", "answer-truncated", false},
		{"grant-predates-column", "model-provider-rate-limited", "", true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f, l, _, _, pod := exitedWorkerFixture(t)
			candidatePrivileges(t, f.preparationFixture.fixture)
			failedModelCall(t, f)
			if scenario.revoke {
				if _, err := f.Admin.Pool.Exec(`REVOKE INSERT(model_stop) ON execution_failures FROM aisdlc_worker`); err != nil {
					t.Fatal(err)
				}
			}
			stop := modelFailureStop()
			stop.stop = ControllerError{scenario.stage}
			end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.ModelFailureExitCode, raw: l.prepared.Source()}
			stage := scenario.stage
			record, err := finishAfterModelFailure(context.Background(), f.db, l, end, stop, &stage)
			if record.RequestID != "" || DiagnosticStage(err) != scenario.stage {
				t.Fatal("unchanged model failure continued or lost its stop", err, DiagnosticStage(err))
			}
			var got string
			if err := f.Admin.Pool.QueryRow(`SELECT COALESCE(model_stop,'') FROM execution_failures WHERE exit_code=27`).Scan(&got); err != nil || got != scenario.want {
				t.Fatalf("model stop %q, want %q (%v)", got, scenario.want, err)
			}
		})
	}
	if modelStopOf(ControllerError{"model-publication"}) != "" || modelStopOf(nil) != "" || modelStopOf(errors.New("model-provider")) != "" ||
		modelStopOf(modelFailureStop()) != "provider" {
		t.Fatal("model stop of a stage")
	}
}
