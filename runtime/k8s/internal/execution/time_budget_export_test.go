package execution

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/steptrace"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// A generation that ended on its time budget (#986) with a change is
// exported and captured like a step-budget run: the record and the worker's
// log line carry generationEnded=time-budget and the trace, the export
// receipt keeps the observed code, and the worker-exit observation is the
// durable marker.
func TestTimeBudgetExitWithAChangeIsCapturedWithItsMarker(t *testing.T) {
	f, l, _, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.TimeBudgetExitCode, raw: raw, trace: fixtureTrace()}
	stage := "execution"
	record, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.TimeBudgetExitCode}, &stage)
	if err != nil || stage != "capture" || record.Changes != 1 || record.ExportSHA256 != workspacebundle.Digest(raw) || end.exports != 1 {
		t.Fatal("time-budget candidate not captured", err, stage)
	}
	if record.GenerationEnded != candidate.GenerationEndedTimeBudget {
		t.Fatal("marker", record.GenerationEnded)
	}
	stored, err := steptrace.DecodeRecord(record.Trace)
	if err != nil {
		t.Fatal("trace", record.Trace, err)
	}
	if state := capturedState(record); state != "candidate-captured generationEnded=time-budget trace="+stored.Counts().Attribute() {
		t.Fatal("log line", state)
	}
	if exportReceiptCode(t, f) != candidate.TimeBudgetExitCode {
		t.Fatal("export receipt lost the observed exit")
	}
	if f.Count(t, `SELECT count(*) FROM execution_failures WHERE exit_code=26`) != 1 || f.Count(t, `SELECT count(*) FROM execution_candidates`) != 1 ||
		f.Count(t, `SELECT count(*) FROM execution_lifecycles WHERE phase='candidate-captured'`) != 1 {
		t.Fatal("durable state")
	}
	if f.Count(t, `SELECT count(*) FROM model_budgets WHERE state='stopped' AND stop_reason='candidate-captured'`) != 1 {
		t.Fatal("model budget stayed open")
	}
}

// A time-budget run that left no change is refused by the capture with a
// named reason: the request stops as capture-no-change, with the observed
// exit and the trace counts, and no candidate.
func TestTimeBudgetExitWithoutAChangeStopsAsNoChange(t *testing.T) {
	f, l, _, _, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.TimeBudgetExitCode, raw: l.prepared.Source(), trace: fixtureTrace()}
	stage := "execution"
	record, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.TimeBudgetExitCode}, &stage)
	want := candidate.CaptureStopReason(candidate.RefusalNoChange)
	if err == nil || record.RequestID != "" || DiagnosticStage(err) != want || stage != want || end.exports != 1 {
		t.Fatal("unchanged time-budget run", err, stage)
	}
	if trace := GenerationTraceDiagnostic(err); trace != "n3.r1.l0.s0.q0.e2t-.b0.h0.o0.x1" {
		t.Fatal("stop trace", trace)
	}
	if got := storedStop(t, f, l); got != want {
		t.Fatal("stored stop reason", got)
	}
	if f.Count(t, `SELECT count(*) FROM execution_candidates`) != 0 || f.Count(t, `SELECT count(*) FROM execution_failures WHERE exit_code=26`) != 1 {
		t.Fatal("unchanged time-budget run persisted a candidate or lost its exit")
	}
}

// A time-budget exit ends close to the claim's end. With no room left
// before the capture's own bound it stops as capture-claim-lapsed without
// exporting; otherwise its export is cut to keep that bound. The deadline
// here is the command's (ctx), which the capture keeps like the claim's.
func TestTimeBudgetExportKeepsTheCaptureReserve(t *testing.T) {
	t.Run("no room", func(t *testing.T) {
		f, l, _, raw, pod := exitedWorkerFixture(t)
		candidatePrivileges(t, f.preparationFixture.fixture)
		ctx, cancel := context.WithTimeout(context.Background(), captureBound)
		defer cancel()
		end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.TimeBudgetExitCode, raw: raw}
		stage := "execution"
		_, err := finishGeneration(ctx, f.db, l, end, nonzeroWorkerExit{candidate.TimeBudgetExitCode}, &stage)
		want := candidate.CaptureStopReason(candidate.RefusalClaimLapsed)
		if err == nil || DiagnosticStage(err) != want || stage != want || end.exports != 0 {
			t.Fatal("export without room", err, stage, end.exports)
		}
		if got := storedStop(t, f, l); got != want {
			t.Fatal("stored stop reason", got)
		}
		if f.Count(t, `SELECT count(*) FROM execution_effects WHERE kind='export'`) != 0 || f.Count(t, `SELECT count(*) FROM execution_failures WHERE exit_code=26`) != 1 {
			t.Fatal("durable state")
		}
	})
	t.Run("export deadline", func(t *testing.T) {
		f, l, _, raw, pod := exitedWorkerFixture(t)
		candidatePrivileges(t, f.preparationFixture.fixture)
		until := time.Now().Add(captureBound + 30*time.Second)
		ctx, cancel := context.WithDeadline(context.Background(), until)
		defer cancel()
		end := &deadlineEnd{fakeEnd: fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.TimeBudgetExitCode, raw: raw}}
		stage := "execution"
		finishGeneration(ctx, f.db, l, end, nonzeroWorkerExit{candidate.TimeBudgetExitCode}, &stage)
		if !end.ok || end.deadline.After(until.Add(-captureBound)) {
			t.Fatal("export deadline does not keep the capture reserve", end.deadline, until)
		}
	})
	// A step-budget export keeps the effect's own deadline, as before.
	t.Run("step budget unchanged", func(t *testing.T) {
		f, l, _, raw, pod := exitedWorkerFixture(t)
		candidatePrivileges(t, f.preparationFixture.fixture)
		until := time.Now().Add(captureBound + 30*time.Second)
		ctx, cancel := context.WithDeadline(context.Background(), until)
		defer cancel()
		end := &deadlineEnd{fakeEnd: fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.StepBudgetExitCode, raw: raw}}
		stage := "execution"
		finishGeneration(ctx, f.db, l, end, nonzeroWorkerExit{candidate.StepBudgetExitCode}, &stage)
		if !end.ok || !end.deadline.After(until.Add(-captureBound)) || end.deadline.After(until) {
			t.Fatal("step-budget export lost its deadline", end.deadline, until)
		}
	})
}

// Without a retained observation a time-budget exit stops before export, so
// no candidate lacks its marker.
func TestTimeBudgetExitWithoutARetainedObservationStops(t *testing.T) {
	f, l, _, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.TimeBudgetExitCode, raw: raw, observeErr: errors.New("observation failed")}
	stage := "execution"
	_, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.TimeBudgetExitCode}, &stage)
	if code, recorded := WorkerFailureDiagnostic(err); err == nil || code != candidate.TimeBudgetExitCode || recorded || DiagnosticStage(err) != "worker-exit" {
		t.Fatal("unrecorded time-budget exit continued", err)
	}
	if end.exports != 0 || f.Count(t, `SELECT count(*) FROM execution_candidates`) != 0 {
		t.Fatal("unrecorded time-budget exit exported")
	}
}

// deadlineEnd records the deadline its export ran under.
type deadlineEnd struct {
	fakeEnd
	deadline time.Time
	ok       bool
}

func (e *deadlineEnd) Export(ctx context.Context) ([]byte, int32, error) {
	e.deadline, e.ok = ctx.Deadline()
	return e.fakeEnd.Export(ctx)
}
