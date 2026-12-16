package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/steptrace"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// fakeEnd is the original worker's end as the controller observes it.
type fakeEnd struct {
	pod, container string
	code           int32
	observeErr     error
	// scc is the launcher's SCC termination record the observation reads.
	scc       executor.SCCTermination
	raw       []byte
	exports   int
	exportErr error
	// trace is the step trace the end reads; nil reads none.
	trace  *steptrace.Trace
	traces int
	// The stop after a failed model call (#1054): stopErr refuses it,
	// running keeps the worker from exiting, and exits counts observations.
	stopErr      error
	stops, exits int
	running      bool
}

func (e *fakeEnd) StopWorker(context.Context) error {
	e.stops++
	return e.stopErr
}

func (e *fakeEnd) WorkerExit(context.Context) (int32, bool, error) {
	e.exits++
	if e.running {
		return 0, false, nil
	}
	return e.code, true, nil
}

func (e *fakeEnd) Trace(context.Context) (steptrace.Trace, bool) {
	e.traces++
	if e.trace == nil {
		return steptrace.Trace{}, false
	}
	return *e.trace, true
}

func (e *fakeEnd) WorkerFailure(context.Context) (string, string, int32, executor.SCCTermination, error) {
	return e.pod, e.container, e.code, e.scc, e.observeErr
}

func (e *fakeEnd) Export(context.Context) ([]byte, int32, error) {
	e.exports++
	if e.exportErr != nil {
		return nil, e.code, e.exportErr
	}
	return e.raw, e.code, nil
}

func exportReceiptCode(t *testing.T, f *lifecycleFixture) int32 {
	t.Helper()
	var value []byte
	if err := f.Admin.Pool.QueryRow(`SELECT result FROM execution_effects WHERE kind='export'`).Scan(&value); err != nil {
		t.Fatal(err)
	}
	var receipt store.LifecycleResult
	if json.Unmarshal(value, &receipt) != nil || receipt.ExitCode == nil {
		t.Fatal("export receipt")
	}
	return *receipt.ExitCode
}

// A generation that ended on its tool-step budget with a change is exported
// and captured like a clean exit, and carries the bounded marker in both the
// returned record and the durable worker-exit observation.
func TestStepBudgetExitWithAChangeIsCapturedWithItsMarker(t *testing.T) {
	f, l, _, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.StepBudgetExitCode, raw: raw}
	stage := "execution"
	record, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.StepBudgetExitCode}, &stage)
	if err != nil || stage != "capture" || record.Changes != 1 || record.ExportSHA256 != workspacebundle.Digest(raw) {
		t.Fatal("step-budget candidate not captured", err, stage)
	}
	if record.GenerationEnded != candidate.GenerationEndedStepBudget || end.exports != 1 {
		t.Fatal("marker", record.GenerationEnded, end.exports)
	}
	if exportReceiptCode(t, f) != candidate.StepBudgetExitCode {
		t.Fatal("export receipt lost the observed exit")
	}
	if f.Count(t, `SELECT count(*) FROM execution_failures WHERE exit_code=25`) != 1 || f.Count(t, `SELECT count(*) FROM execution_candidates`) != 1 || f.Count(t, `SELECT count(*) FROM execution_lifecycles WHERE phase='candidate-captured'`) != 1 {
		t.Fatal("durable state")
	}
	if f.Count(t, `SELECT count(*) FROM model_budgets WHERE state='stopped' AND stop_reason='candidate-captured'`) != 1 {
		t.Fatal("model budget stayed open")
	}
}

// A clean exit is unchanged: captured without a marker and without a
// worker-exit observation.
func TestCleanExitIsCapturedWithoutAMarker(t *testing.T) {
	f, l, _, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), raw: raw}
	stage := "execution"
	record, err := finishGeneration(context.Background(), f.db, l, end, nil, &stage)
	if err != nil || record.GenerationEnded != "" || record.Changes != 1 {
		t.Fatal("clean capture", err, record.GenerationEnded)
	}
	if f.Count(t, `SELECT count(*) FROM execution_failures`) != 0 {
		t.Fatal("clean exit recorded a failure")
	}
}

// A step-budget run that left no change stops as a worker exit, with its
// observation retained and no candidate.
func TestStepBudgetExitWithoutAChangeStops(t *testing.T) {
	f, l, _, _, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.StepBudgetExitCode, raw: l.prepared.Source()}
	stage := "execution"
	record, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.StepBudgetExitCode}, &stage)
	code, recorded := WorkerFailureDiagnostic(err)
	if err == nil || record.RequestID != "" || DiagnosticStage(err) != "worker-exit" || code != candidate.StepBudgetExitCode || !recorded {
		t.Fatal("unchanged step-budget run continued", err)
	}
	if f.Count(t, `SELECT count(*) FROM execution_candidates`) != 0 || f.Count(t, `SELECT count(*) FROM execution_failures WHERE exit_code=25`) != 1 {
		t.Fatal("unchanged step-budget run persisted a candidate")
	}
}

// Every other nonzero exit stops before export exactly as before: the
// launcher's kill (124), an unclassified budget (22, which the launcher
// no longer passes through for a generation), provider and authentication
// errors and crashes (1). SCC's livelock exit (23) is exported like a
// step-budget run since #1023 (livelock_export_test.go). SCC's no-change
// exit (10) of this initial generation stops before export too, named
// generation-no-change since #1327.
func TestOtherNonzeroExitsStopBeforeExport(t *testing.T) {
	for _, code := range []int32{124, 22, 20, 21, 1, 10} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			f, l, _, raw, pod := exitedWorkerFixture(t)
			candidatePrivileges(t, f.preparationFixture.fixture)
			end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: code, raw: raw}
			stage := "execution"
			record, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{code}, &stage)
			observed, recorded := WorkerFailureDiagnostic(err)
			want := "worker-exit"
			if code == candidate.NoChangeExitCode {
				want = GenerationNoChangeStage
			}
			if err == nil || record.RequestID != "" || observed != code || !recorded || DiagnosticStage(err) != want {
				t.Fatal("nonzero exit continued", err)
			}
			if end.exports != 0 || f.Count(t, `SELECT count(*) FROM execution_effects WHERE kind='export'`) != 0 || f.Count(t, `SELECT count(*) FROM execution_candidates`) != 0 {
				t.Fatal("nonzero exit exported")
			}
		})
	}
}

// A collapsed worker exit carries the launcher's record of SCC's original
// termination to the stop's diagnostic (issue #1030), unchanged in every
// other respect; an observation that failed or contradicts the drive carries
// none.
func TestWorkerExitCarriesSCCTermination(t *testing.T) {
	record := executor.SCCTermination{Label: "signal:SIGSEGV", Tail: "Error: provider [redacted]"}
	for _, scenario := range []string{"observed", "observation-error", "different-code"} {
		t.Run(scenario, func(t *testing.T) {
			f, l, _, raw, pod := exitedWorkerFixture(t)
			candidatePrivileges(t, f.preparationFixture.fixture)
			end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: 1, raw: raw, scc: record}
			switch scenario {
			case "observation-error":
				end.observeErr = errors.New("observation failed")
			case "different-code":
				end.code = 124
			}
			stage := "execution"
			_, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{1}, &stage)
			code, recorded := WorkerFailureDiagnostic(err)
			if err == nil || code != 1 || DiagnosticStage(err) != "worker-exit" || end.exports != 0 || recorded != (scenario == "observed") {
				t.Fatal("worker exit changed", err, code, recorded)
			}
			got, ok := SCCTerminationDiagnostic(err)
			if scenario == "observed" && (!ok || got != record) || scenario != "observed" && (ok || got != executor.SCCTermination{}) {
				t.Fatal("unexpected SCC termination", got, ok)
			}
		})
	}
	if _, ok := SCCTerminationDiagnostic(ControllerError{"export"}); ok {
		t.Fatal("a stop that is not a worker exit carried an SCC termination")
	}
}

// Without a retained observation (or with one that contradicts the drive),
// a step-budget exit stops before export, so no candidate lacks its marker.
func TestStepBudgetExitWithoutARetainedObservationStops(t *testing.T) {
	for _, scenario := range []string{"observation-error", "different-code", "foreign-pod"} {
		t.Run(scenario, func(t *testing.T) {
			f, l, _, raw, pod := exitedWorkerFixture(t)
			candidatePrivileges(t, f.preparationFixture.fixture)
			end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.StepBudgetExitCode, raw: raw}
			switch scenario {
			case "observation-error":
				end.observeErr = errors.New("observation failed")
			case "different-code":
				end.code = 22
			case "foreign-pod":
				end.pod = store.NewID()
			}
			stage := "execution"
			_, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.StepBudgetExitCode}, &stage)
			if code, recorded := WorkerFailureDiagnostic(err); err == nil || code != candidate.StepBudgetExitCode || recorded {
				t.Fatal("unrecorded step-budget exit continued", err)
			}
			if end.exports != 0 || f.Count(t, `SELECT count(*) FROM execution_candidates`) != 0 {
				t.Fatal("unrecorded step-budget exit exported")
			}
		})
	}
}

// The candidate bounds of a clean exit apply unchanged: an export with more
// changes than a delta admits is refused at capture.
func TestStepBudgetCandidateKeepsTheCaptureBounds(t *testing.T) {
	f, l, _, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	bundle, err := workspacebundle.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	for n := range candidate.MaxChanges {
		bundle.Files = append(bundle.Files, workspacebundle.File{Path: fmt.Sprintf("extra-%02d.txt", n), Mode: 0644, Data: []byte("unvalidated\n")})
	}
	if raw, err = workspacebundle.Encode(bundle); err != nil {
		t.Fatal(err)
	}
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.StepBudgetExitCode, raw: raw}
	stage := "execution"
	record, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.StepBudgetExitCode}, &stage)
	var stopped ControllerError
	if err == nil || record.RequestID != "" || !errors.As(err, &stopped) || stopped.Stage != "capture-delta-build" {
		t.Fatal("oversized step-budget candidate captured", err)
	}
	if f.Count(t, `SELECT count(*) FROM execution_candidates`) != 0 {
		t.Fatal("oversized candidate persisted")
	}
}

// The store accepts a nonzero export receipt only for an exported code (step
// budget, time budget or livelock) and only with its retained worker-exit observation for the same Pod
// and code.
func TestCaptureAcceptsOnlyAnObservedStepBudgetReceipt(t *testing.T) {
	for _, scenario := range []string{"unclassified-budget", "kill", "unobserved", "other-observation", "time-budget-unobserved", "time-budget-step-observation", "livelock-unobserved", "livelock-step-observation"} {
		t.Run(scenario, func(t *testing.T) {
			f, l, _, raw, pod := exitedWorkerFixture(t)
			candidatePrivileges(t, f.preparationFixture.fixture)
			code := int32(candidate.StepBudgetExitCode)
			switch scenario {
			case "unclassified-budget":
				code = 22
			case "time-budget-unobserved":
				code = candidate.TimeBudgetExitCode
			case "time-budget-step-observation":
				code = candidate.TimeBudgetExitCode
				if err := f.db.RecordExecutionFailure(context.Background(), l.durable, pod, "containerd://"+strings.Repeat("b", 64), candidate.StepBudgetExitCode); err != nil {
					t.Fatal(err)
				}
			case "livelock-unobserved":
				code = candidate.LivelockExitCode
			case "livelock-step-observation":
				code = candidate.LivelockExitCode
				if err := f.db.RecordExecutionFailure(context.Background(), l.durable, pod, "containerd://"+strings.Repeat("b", 64), candidate.StepBudgetExitCode); err != nil {
					t.Fatal(err)
				}
			case "kill":
				code = 124
			case "other-observation":
				if err := f.db.RecordExecutionFailure(context.Background(), l.durable, pod, "containerd://"+strings.Repeat("b", 64), 22); err != nil {
					t.Fatal(err)
				}
			}
			if err := l.RunEffect(context.Background(), "export", func(context.Context, EffectInput) (store.LifecycleResult, error) {
				return store.LifecycleResult{UID: pod, Digest: workspacebundle.Digest(raw), Bytes: len(raw), ExitCode: &code}, nil
			}); err != nil {
				t.Fatal(err)
			}
			if record, err := l.CaptureCandidate(context.Background(), raw); err == nil || record.RequestID != "" {
				t.Fatal("nonzero receipt captured", scenario)
			}
			if f.Count(t, `SELECT count(*) FROM execution_candidates`) != 0 {
				t.Fatal("nonzero receipt persisted")
			}
		})
	}
}

// Unchanged compares only trees, with no clock: an export equal to the
// original source or to the workspace's starting tree (a repair's rejected
// candidate) is unchanged; any other tree, or an undecodable export, is not.
func TestUnchangedComparesTheStartingTrees(t *testing.T) {
	sha := strings.Repeat("a", 40)
	encode := func(content string) []byte {
		raw, err := workspacebundle.Encode(workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: sha, Files: []workspacebundle.File{{Path: "file.txt", Mode: 0644, Data: []byte(content)}}})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	original, parent, changed := encode("original\n"), encode("rejected candidate\n"), encode("repaired\n")
	l := &Lifecycle{prepared: Prepared{originalSource: original, source: parent}}
	for name, tc := range map[string]struct {
		raw  []byte
		want bool
	}{"original": {original, true}, "parent": {parent, true}, "changed": {changed, false}, "undecodable": {[]byte("{}"), false}, "empty": {nil, false}} {
		if l.Unchanged(tc.raw) != tc.want {
			t.Fatal(name)
		}
	}
}

// A failed export through the real lifecycle effect keeps its named step
// (audit of #810: RunEffect replaces the operation's error).
func TestFailedExportNamesItsStep(t *testing.T) {
	f, l, _, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), raw: raw, exportErr: podtransport.ExportFailureForTest("before")}
	stage := "execution"
	_, err := finishGeneration(context.Background(), f.db, l, end, nil, &stage)
	if err == nil || stage != "export-before" || DiagnosticStage(err) != "export-before" {
		t.Fatalf("stage %q diagnostic %q err %v", stage, DiagnosticStage(err), err)
	}
}

// A first attempt whose profile allows a repair runs on the budget minus the
// repair reserve (#955), and its signed assignment carries that allocation:
// the mailbox's call limit (executor.CallLimit, #957) ends the generation on
// its step budget before the call ledger can refuse a call, while SCC keeps
// the profile's steps. A first attempt that spends its whole allocation
// that way is captured with the step-budget marker, leaving the reserve for
// the repair.
func TestFirstAttemptAtItsCallAllocationIsCaptured(t *testing.T) {
	f, l, scope, raw, pod := exitedWorkerFixture(t, func(f *fixture) { f.maxRepairs = 1 })
	candidatePrivileges(t, f.preparationFixture.fixture)
	a, err := executor.ParseAssignment(l.prepared.assignment, workspacebundle.Digest(l.prepared.assignment), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	profile, err := executor.ParseProfile(l.prepared.profile, a.ProfileSHA256)
	if err != nil {
		t.Fatal(err)
	}
	var allocation, budget int
	if err = f.Admin.Pool.QueryRow(`SELECT a.max_calls,b.max_calls FROM model_allocations a JOIN model_budgets b USING(work_item_uuid) WHERE a.id=$1`, scope.AllocationID).Scan(&allocation, &budget); err != nil {
		t.Fatal(err)
	}
	reserve := store.RepairReserve(fixtureModelPolicy.Limits, fixtureModelPolicy.ResponseLimit)
	if a.ModelCalls != allocation || executor.CallLimit(a) != allocation || budget != fixtureModelPolicy.Limits.Calls || allocation != budget-reserve.Calls || reserve.Calls < 1 {
		t.Fatal("call limit", a.ModelCalls, allocation, budget, profile.MaxSteps)
	}
	// The whole allocation, never a refusal: the mailbox publishes no call
	// beyond it.
	for sequence := 2; sequence <= allocation; sequence++ {
		if _, err = f.Admin.Pool.Exec(`INSERT INTO model_calls(allocation_id,sequence,request_sha256,input_bytes,response_limit,expires_at,state,output_bytes,response_sha256,response_status,response_handed_off_at)
 VALUES($1,$2,repeat('a',64),2,32,$3,'completed',2,repeat('b',64),200,clock_timestamp())`, scope.AllocationID, sequence, scope.ExpiresAt); err != nil {
			t.Fatal(err)
		}
	}
	for _, table := range []string{"model_budgets", "model_allocations"} {
		if _, err = f.Admin.Pool.Exec(`UPDATE `+table+` SET reserved_calls=$1,reserved_input_bytes=2*$1,reserved_output_bytes=32*$1`, allocation); err != nil {
			t.Fatal(err)
		}
	}
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.StepBudgetExitCode, raw: raw}
	stage := "execution"
	record, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.StepBudgetExitCode}, &stage)
	if err != nil || stage != "capture" || record.GenerationEnded != candidate.GenerationEndedStepBudget || record.ModelCalls != allocation {
		t.Fatal("first attempt at its call allocation not captured", err, stage, record.GenerationEnded, record.ModelCalls)
	}
	if f.Count(t, `SELECT count(*) FROM model_budgets WHERE state='stopped' AND stop_reason='candidate-captured' AND max_calls-reserved_calls>=`+fmt.Sprint(reserve.Calls)) != 1 {
		t.Fatal("repair reserve not left")
	}
}
