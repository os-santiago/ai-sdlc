package execution

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/steptrace"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// A generation SCC ended on its livelock detection (exit 23, #1023) with a
// change is exported and captured like a step-budget run: the record and the
// worker's log line carry generationEnded=livelock and the trace, the export
// receipt keeps the observed code, and the worker-exit observation is the
// durable marker.
func TestLivelockExitWithAChangeIsCapturedWithItsMarker(t *testing.T) {
	f, l, _, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.LivelockExitCode, raw: raw, trace: fixtureTrace()}
	stage := "execution"
	record, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.LivelockExitCode}, &stage)
	if err != nil || stage != "capture" || record.Changes != 1 || record.ExportSHA256 != workspacebundle.Digest(raw) || end.exports != 1 {
		t.Fatal("livelock candidate not captured", err, stage)
	}
	if record.GenerationEnded != candidate.GenerationEndedLivelock {
		t.Fatal("marker", record.GenerationEnded)
	}
	stored, err := steptrace.DecodeRecord(record.Trace)
	if err != nil {
		t.Fatal("trace", record.Trace, err)
	}
	if state := capturedState(record); state != "candidate-captured generationEnded=livelock trace="+stored.Counts().Attribute() {
		t.Fatal("log line", state)
	}
	if exportReceiptCode(t, f) != candidate.LivelockExitCode {
		t.Fatal("export receipt lost the observed exit")
	}
	if f.Count(t, `SELECT count(*) FROM execution_failures WHERE exit_code=23`) != 1 || f.Count(t, `SELECT count(*) FROM execution_candidates`) != 1 ||
		f.Count(t, `SELECT count(*) FROM execution_lifecycles WHERE phase='candidate-captured'`) != 1 {
		t.Fatal("durable state")
	}
	if f.Count(t, `SELECT count(*) FROM model_budgets WHERE state='stopped' AND stop_reason='candidate-captured'`) != 1 {
		t.Fatal("model budget stayed open")
	}
}

// A livelock that left no change stops as before: a recorded worker exit 23
// with the trace counts, and no candidate. (A repair's unchanged tree is the
// refused candidate's: TestUnchangedComparesTheStartingTrees and
// TestConnectedRepairChildEndedOnALivelockWithoutAChangeStops.)
func TestLivelockExitWithoutAChangeStopsAsTheWorkerExit(t *testing.T) {
	f, l, _, _, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.LivelockExitCode, raw: l.prepared.Source(), trace: fixtureTrace()}
	stage := "execution"
	record, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.LivelockExitCode}, &stage)
	if code, recorded := WorkerFailureDiagnostic(err); code != candidate.LivelockExitCode || !recorded || DiagnosticStage(err) != "worker-exit" || record.RequestID != "" || end.exports != 1 {
		t.Fatal("unchanged livelock continued", err, stage)
	}
	if trace := GenerationTraceDiagnostic(err); trace != "n3.r1.l0.s0.q0.e2t0.b0.h0.o0.x1" {
		t.Fatal("stop trace", trace)
	}
	if f.Count(t, `SELECT count(*) FROM execution_candidates`) != 0 || f.Count(t, `SELECT count(*) FROM execution_failures WHERE exit_code=23`) != 1 {
		t.Fatal("unchanged livelock persisted a candidate or lost its exit")
	}
}

// Without a retained observation a livelock exit stops before export, so no
// candidate lacks its marker.
func TestLivelockExitWithoutARetainedObservationStops(t *testing.T) {
	f, l, _, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.LivelockExitCode, raw: raw, observeErr: errors.New("observation failed")}
	stage := "execution"
	_, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.LivelockExitCode}, &stage)
	if code, recorded := WorkerFailureDiagnostic(err); err == nil || code != candidate.LivelockExitCode || recorded || DiagnosticStage(err) != "worker-exit" {
		t.Fatal("unrecorded livelock exit continued", err)
	}
	if end.exports != 0 || f.Count(t, `SELECT count(*) FROM execution_candidates`) != 0 {
		t.Fatal("unrecorded livelock exit exported")
	}
}
