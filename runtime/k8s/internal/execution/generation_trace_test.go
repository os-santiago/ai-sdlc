package execution

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/steptrace"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

func fixtureTrace() *steptrace.Trace {
	return &steptrace.Trace{Total: 3, Steps: []steptrace.Step{{Class: steptrace.ClassRead, OK: true, In: 1, Out: 2}, {Class: steptrace.ClassEdit, OK: false, In: 1}, {Class: steptrace.ClassEdit, OK: true, In: 1, Out: 1}}}
}

// A captured candidate keeps the trace its generation's end read, in the
// stored grammar, and the worker's log line names its counts.
func TestCapturedCandidateKeepsItsStepTrace(t *testing.T) {
	f, l, _, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.StepBudgetExitCode, raw: raw, trace: fixtureTrace()}
	stage := "execution"
	record, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.StepBudgetExitCode}, &stage)
	if err != nil || end.traces != 1 {
		t.Fatal("capture", err, end.traces)
	}
	stored, err := steptrace.DecodeRecord(record.Trace)
	if err != nil || stored.Total != 3 || len(stored.Steps) != 3 {
		t.Fatal("record trace", record.Trace, err)
	}
	var column string
	if err = f.Admin.Pool.QueryRow(`SELECT generation_trace FROM execution_candidates`).Scan(&column); err != nil || column != record.Trace {
		t.Fatal("stored trace", column, err)
	}
	if state := capturedState(record); state != "candidate-captured generationEnded=step-budget trace="+stored.Counts().Attribute() {
		t.Fatal("log line", state)
	}
}

// A trace that cannot be read leaves the candidate without one and changes
// nothing else.
func TestCandidateWithoutATraceIsCapturedAsBefore(t *testing.T) {
	f, l, _, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), raw: raw}
	stage := "execution"
	record, err := finishGeneration(context.Background(), f.db, l, end, nil, &stage)
	if err != nil || record.Trace != "" || end.traces != 1 || capturedState(record) != "candidate-captured" {
		t.Fatal("untraced capture", err, record.Trace)
	}
	if f.Count(t, `SELECT count(*) FROM execution_candidates WHERE generation_trace IS NULL`) != 1 {
		t.Fatal("untraced candidate stored a trace")
	}
}

// A step-budget run that left no change stops as before; its stop carries the
// trace counts for the worker's log line only.
func TestUnchangedStepBudgetStopCarriesItsTrace(t *testing.T) {
	f, l, _, _, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.StepBudgetExitCode, raw: l.prepared.Source(), trace: fixtureTrace()}
	stage := "execution"
	_, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.StepBudgetExitCode}, &stage)
	if code, recorded := WorkerFailureDiagnostic(err); code != candidate.StepBudgetExitCode || !recorded {
		t.Fatal("unchanged run continued", err)
	}
	if trace := GenerationTraceDiagnostic(err); trace != "n3.r1.l0.s0.q0.e2t0.b0.h0.o0.x1" {
		t.Fatal("stop trace", trace)
	}
	if GenerationTraceDiagnostic(ControllerError{"export"}) != "" {
		t.Fatal("other stops carry a trace")
	}
}

// The trace is read only while the claim keeps the capture's own bound.
func TestTraceIsSkippedWhenTheClaimHasNoRoomForIt(t *testing.T) {
	f, l, _, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	l.durable.Claim.Until = time.Now().Add(captureBound)
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), raw: raw, trace: fixtureTrace()}
	stage := "execution"
	finishGeneration(context.Background(), f.db, l, end, nil, &stage)
	if end.traces != 0 {
		t.Fatal("trace read into the capture margin")
	}
}

// The command's lifetime can end before the claim: the trace then keeps the
// capture's bound before that deadline instead.
func TestTraceIsSkippedWhenTheCommandHasNoRoomForIt(t *testing.T) {
	f, l, _, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	ctx, cancel := context.WithTimeout(context.Background(), captureBound)
	defer cancel()
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), raw: raw, trace: fixtureTrace()}
	stage := "execution"
	finishGeneration(ctx, f.db, l, end, nil, &stage)
	if end.traces != 0 {
		t.Fatal("trace read into the command's capture margin")
	}
}

// The store refuses a trace outside the grammar, and so does the database.
func TestStoreRefusesAMalformedTrace(t *testing.T) {
	f, l, _, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), raw: raw}
	stage := "execution"
	if _, err := finishGeneration(context.Background(), f.db, l, end, nil, &stage); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.CaptureLifecycleCandidateTraced(context.Background(), store.Lifecycle{}, "", raw, nil, nil, "1:0:src/Private.java"); err == nil {
		t.Fatal("malformed trace accepted")
	}
	for _, bad := range []string{"1:0:src/x", "1:0:rk0", "01:0:rk00", "1:100:rk00", "1:0:" + strings.Repeat("rk00", steptrace.MaxSteps+1)} {
		if _, err := f.Admin.Pool.Exec(`UPDATE execution_candidates SET generation_trace=$1`, bad); err == nil {
			t.Fatal("database accepted", bad)
		}
	}
	// The largest record steptrace writes (64 steps, #1003) is admitted.
	for _, good := range []string{"9999:64:" + strings.Repeat("hf44", steptrace.MaxSteps), "1:0:rk00"} {
		if _, err := f.Admin.Pool.Exec(`UPDATE execution_candidates SET generation_trace=$1`, good); err != nil {
			t.Fatal("database refused a valid trace", good, err)
		}
	}
}

func TestTraceRecordWithoutAManifestHasUnknownTestFiles(t *testing.T) {
	if traceRecord(nil, "os-santiago/none", "", candidate.Delta{}) != "" {
		t.Fatal("no trace recorded one")
	}
	recorded := traceRecord(fixtureTrace(), "os-santiago/none", strings.Repeat("a", 64), candidate.Delta{Changes: []candidate.Change{{Path: "src/test/AppTest.java"}}})
	if r, err := steptrace.DecodeRecord(recorded); err != nil || r.TestFiles != steptrace.UnknownTestFiles {
		t.Fatal("unbound manifest", recorded, err)
	}
	if strings.Contains(recorded, "AppTest") {
		t.Fatal("trace carries a path")
	}
}

// A trace the previous release's transfer helper cut at
// steptrace.LegacyMaxSteps during a rolling upgrade decodes through the
// legacy-aware reader but fails the strict Record.Encode; the candidate still
// keeps it verbatim (#1005).
func TestTraceRecordKeepsALegacyCut(t *testing.T) {
	trace, err := steptrace.Decode("60:" + strings.Repeat("rk00", steptrace.LegacyMaxSteps))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = (steptrace.Record{Trace: trace, TestFiles: 0}).Encode(); err == nil {
		t.Fatal("strict encoder wrote the legacy cut")
	}
	recorded := traceRecord(&trace, "os-santiago/none", strings.Repeat("a", 64), candidate.Delta{Changes: []candidate.Change{{Path: "src/test/AppTest.java"}}})
	stored, err := steptrace.DecodeRecord(recorded)
	if err != nil || stored.Total != 60 || len(stored.Steps) != steptrace.LegacyMaxSteps || stored.TestFiles != steptrace.UnknownTestFiles {
		t.Fatal("legacy cut dropped", recorded, err)
	}
}

// The whole capture keeps that cut: it is journaled with the candidate in the
// stored grammar, which the database check admits.
func TestCapturedCandidateKeepsALegacyCutTrace(t *testing.T) {
	f, l, _, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	legacy, err := steptrace.Decode("60:" + strings.Repeat("rk00", steptrace.LegacyMaxSteps))
	if err != nil {
		t.Fatal(err)
	}
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.StepBudgetExitCode, raw: raw, trace: &legacy}
	stage := "execution"
	record, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.StepBudgetExitCode}, &stage)
	if err != nil || end.traces != 1 {
		t.Fatal("capture", err, end.traces)
	}
	stored, err := steptrace.DecodeRecord(record.Trace)
	if err != nil || stored.Total != 60 || len(stored.Steps) != steptrace.LegacyMaxSteps {
		t.Fatal("record trace", record.Trace, err)
	}
	var column string
	if err = f.Admin.Pool.QueryRow(`SELECT generation_trace FROM execution_candidates`).Scan(&column); err != nil || column != record.Trace {
		t.Fatal("stored trace", column, err)
	}
	if state := capturedState(record); state != "candidate-captured generationEnded=step-budget trace="+stored.Counts().Attribute() {
		t.Fatal("log line", state)
	}
}
