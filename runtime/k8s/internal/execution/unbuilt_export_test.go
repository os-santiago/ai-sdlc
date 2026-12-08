package execution

import (
	"context"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/steptrace"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// A clean generation that ended with an unbuilt final edit (the launcher's
// exit 28, #1097) is exported and captured like a livelock run: the record
// and the worker's log line carry generationEnded=unbuilt-final-edit and the
// trace, and the worker-exit observation is the durable marker.
func TestUnbuiltFinalEditExitIsCapturedWithItsMarker(t *testing.T) {
	f, l, _, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.UnbuiltFinalEditExitCode, raw: raw, trace: fixtureTrace()}
	stage := "execution"
	record, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.UnbuiltFinalEditExitCode}, &stage)
	if err != nil || stage != "capture" || record.Changes != 1 || record.ExportSHA256 != workspacebundle.Digest(raw) || end.exports != 1 {
		t.Fatal("unbuilt candidate not captured", err, stage)
	}
	if record.GenerationEnded != candidate.GenerationEndedUnbuiltFinalEdit {
		t.Fatal("marker", record.GenerationEnded)
	}
	stored, err := steptrace.DecodeRecord(record.Trace)
	if err != nil {
		t.Fatal("trace", record.Trace, err)
	}
	if state := capturedState(record); state != "candidate-captured generationEnded=unbuilt-final-edit trace="+stored.Counts().Attribute() {
		t.Fatal("log line", state)
	}
	if exportReceiptCode(t, f) != candidate.UnbuiltFinalEditExitCode {
		t.Fatal("export receipt lost the observed exit")
	}
	if f.Count(t, `SELECT count(*) FROM execution_failures WHERE exit_code=28`) != 1 || f.Count(t, `SELECT count(*) FROM execution_candidates`) != 1 {
		t.Fatal("durable state")
	}
}

// An unchanged workspace with exit 28 (which the launcher never reports: SCC
// exits 10 without a change) stops as the worker exit, without a candidate.
func TestUnbuiltFinalEditExitWithoutAChangeStopsAsTheWorkerExit(t *testing.T) {
	f, l, _, _, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.UnbuiltFinalEditExitCode, raw: l.prepared.Source(), trace: fixtureTrace()}
	stage := "execution"
	record, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.UnbuiltFinalEditExitCode}, &stage)
	if code, recorded := WorkerFailureDiagnostic(err); code != candidate.UnbuiltFinalEditExitCode || !recorded || record.RequestID != "" {
		t.Fatal("unchanged unbuilt exit continued", err, stage)
	}
	if f.Count(t, `SELECT count(*) FROM execution_candidates`) != 0 {
		t.Fatal("unchanged unbuilt exit persisted a candidate")
	}
}
