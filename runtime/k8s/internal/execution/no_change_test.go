package execution

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/nochange"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/steptrace"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
)

// noChangeEnd is a fakeEnd that also reads the no-change form of the step
// trace (sessionEnd.NoChangeTrace); a nil trace reads none.
type noChangeEnd struct {
	*fakeEnd
	noChange *steptrace.Trace
	reads    int
}

func (e *noChangeEnd) NoChangeTrace(context.Context) (steptrace.Trace, bool) {
	e.reads++
	if e.noChange == nil {
		return steptrace.Trace{}, false
	}
	return *e.noChange, true
}

func noChangeTrace(spec string, refused int) *steptrace.Trace {
	t := &steptrace.Trace{Refused: refused}
	for i := 0; i+1 < len(spec); i += 2 {
		t.Steps = append(t.Steps, steptrace.Step{Class: spec[i], OK: spec[i+1] == 'k'})
	}
	t.Total = len(t.Steps)
	return t
}

// toolRun is a generator tool call journal row: its state and, for a run on
// the generation's source revision with no candidate tree, baseline true.
type toolRun struct {
	state    string
	baseline bool
	revision string // another revision than the source, when set
	tree     bool   // a candidate diff was applied
	pipeline string // the journaled catalog pipeline: maven-build-test unless set; "-" for none (an earlier release)
}

// seedToolRuns journals runs for the generation's allocation as the admin.
func seedToolRuns(t *testing.T, f *lifecycleFixture, allocation string, runs []toolRun) {
	t.Helper()
	var source string
	if err := f.Admin.Pool.QueryRow(`SELECT b.source_sha FROM model_allocations a JOIN model_budgets b ON b.work_item_uuid=a.work_item_uuid WHERE a.id=$1`, allocation).Scan(&source); err != nil {
		t.Fatal(err)
	}
	for i, run := range runs {
		revision, tree, summary, pipeline := "", "", "", ""
		catalog := run.pipeline
		switch catalog {
		case "":
			catalog = project.TektonMavenBuildTest
		case "-":
			catalog = ""
		}
		finished := "clock_timestamp()"
		if run.state == "started" {
			finished = "NULL"
		}
		if run.state == "passed" || run.state == "failed" {
			revision, summary, pipeline = source, strings.Repeat("a", 64), "run-aaaa"
			if run.revision != "" {
				revision = run.revision
			}
			if run.tree {
				tree = strings.Repeat("e", 40)
			}
		}
		if _, err := f.Admin.Pool.Exec(`INSERT INTO tool_calls(allocation_id,sequence,request_sha256,state,pipeline_run,revision,tree,summary_sha256,pipeline,finished_at) VALUES($1,$2,repeat('d',64),$3,$4,$5,$6,$7,$8,`+finished+`)`,
			allocation, i+1, run.state, pipeline, revision, tree, summary, catalog); err != nil {
			t.Fatal(run, err)
		}
	}
}

func storedNoChange(t *testing.T, f *lifecycleFixture) (cause, counts sql.NullString) {
	t.Helper()
	if err := f.Admin.Pool.QueryRow(`SELECT no_change_cause,no_change_counts FROM execution_failures`).Scan(&cause, &counts); err != nil {
		t.Fatal(err)
	}
	return cause, counts
}

// An initial generation that ended without a change (SCC exit 10) keeps its
// no-change diagnostic with the worker-exit observation and carries it to the
// log line (issue #1331): the cause from the fixed set, the turns from the
// model call ledger and the step counts from the untrusted trace. The stop
// itself is unchanged: generation-no-change, recorded, nothing exported.
func TestGenerationNoChangeRecordsItsDiagnostic(t *testing.T) {
	for name, c := range map[string]struct {
		trace     *steptrace.Trace
		tracer    bool
		callLimit int
		runs      []toolRun
		cause     string
		counts    string
	}{
		"inspected and gave up":   {noChangeTrace("rkrksk", 0), true, 0, nil, nochange.ModelGaveUp, "t1.p0.f0.n3.r2.l0.s1.q0.e0.b0.h0.o0.x0.d0"},
		"refused writes":          {noChangeTrace("rkef", 1), true, 0, nil, nochange.WritesRefused, "t1.p0.f0.n2.r1.l0.s0.q0.e1.b0.h0.o0.x1.d1"},
		"no repository reads":     {noChangeTrace("", 0), true, 0, nil, nochange.NoRepositoryReads, "t1.p0.f0.n0.r0.l0.s0.q0.e0.b0.h0.o0.x0.d0"},
		"call allocation spent":   {noChangeTrace("rk", 0), true, 1, nil, nochange.BudgetExhausted, "t1.p0.f0.n1.r1.l0.s0.q0.e0.b0.h0.o0.x0.d0"},
		"writes failed or undone": {noChangeTrace("rkefek", 0), true, 0, nil, nochange.Other, "t1.p0.f0.n3.r1.l0.s0.q0.e2.b0.h0.o0.x1.d0"},
		"unreadable trace":        {nil, true, 0, nil, nochange.Other, "t1.p0.f0.n-"},
		// quarkus-super-heroes#87: the requirement was already delivered;
		// build_test passed on the unchanged baseline and nothing was written.
		"baseline tests pass":                        {noChangeTrace("rkskbk", 0), true, 0, []toolRun{{state: "passed"}}, nochange.BaselineTestsPass, "t1.p1.f0.n3.r1.l0.s1.q0.e0.b1.h0.o0.x0.d0"},
		"a candidate pass is not one":                {noChangeTrace("rkskbk", 0), true, 0, []toolRun{{state: "passed", tree: true}}, nochange.ModelGaveUp, "t1.p0.f0.n3.r1.l0.s1.q0.e0.b1.h0.o0.x0.d0"},
		"an npm-lock-update pass is not a test pass": {noChangeTrace("rkskbk", 0), true, 0, []toolRun{{state: "passed", pipeline: project.TektonNpmLockUpdate}}, nochange.ModelGaveUp, "t1.p0.f0.n3.r1.l0.s1.q0.e0.b1.h0.o0.x0.d0"},
		"a pass without a journaled pipeline":        {noChangeTrace("rkskbk", 0), true, 0, []toolRun{{state: "passed", pipeline: "-"}}, nochange.ModelGaveUp, "t1.p0.f0.n3.r1.l0.s1.q0.e0.b1.h0.o0.x0.d0"},
		"an abandoned run blocks it":                 {noChangeTrace("rkskbk", 0), true, 0, []toolRun{{state: "passed"}, {state: "abandoned"}}, nochange.ModelGaveUp, "t1.p1.f1.n3.r1.l0.s1.q0.e0.b1.h0.o0.x0.d0"},
		"a started run blocks it":                    {noChangeTrace("rkskbk", 0), true, 0, []toolRun{{state: "passed"}, {state: "started"}}, nochange.ModelGaveUp, "t1.p1.f1.n3.r1.l0.s1.q0.e0.b1.h0.o0.x0.d0"},
		"a failed run blocks it":                     {noChangeTrace("rkbkbk", 0), true, 0, []toolRun{{state: "passed"}, {state: "failed"}}, nochange.ModelGaveUp, "t1.p1.f1.n3.r1.l0.s0.q0.e0.b2.h0.o0.x0.d0"},
		"end without a tracer":                       {nil, false, 0, nil, nochange.Other, "t1.p0.f0.n-"},
	} {
		t.Run(name, func(t *testing.T) {
			f, l, scope, raw, pod := exitedWorkerFixture(t)
			candidatePrivileges(t, f.preparationFixture.fixture)
			if c.callLimit > 0 {
				if _, err := f.Admin.Pool.Exec(`UPDATE model_allocations SET max_calls=$1`, c.callLimit); err != nil {
					t.Fatal(err)
				}
			}
			if len(c.runs) > 0 {
				seedToolRuns(t, f, scope.AllocationID, c.runs)
			}
			base := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.NoChangeExitCode, raw: raw}
			var end generationEnd = base
			tracer := &noChangeEnd{fakeEnd: base, noChange: c.trace}
			if c.tracer {
				end = tracer
			}
			stage := "execution"
			_, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.NoChangeExitCode}, &stage)
			code, recorded := WorkerFailureDiagnostic(err)
			if DiagnosticStage(err) != GenerationNoChangeStage || code != candidate.NoChangeExitCode || !recorded || base.exports != 0 {
				t.Fatal("no-change stop changed", err, code, recorded, base.exports)
			}
			if c.tracer && tracer.reads != 1 || base.traces != 0 {
				t.Fatal("trace reads", tracer.reads, base.traces)
			}
			cause, counts, ok := NoChangeDiagnostic(err)
			if !ok || cause != c.cause || counts != c.counts {
				t.Fatal("diagnostic", cause, counts, ok)
			}
			if stored, storedCounts := storedNoChange(t, f); stored.String != c.cause || storedCounts.String != c.counts {
				t.Fatal("stored diagnostic", stored, storedCounts)
			}
			if f.Count(t, `SELECT count(*) FROM execution_failures WHERE exit_code=10`) != 1 || f.Count(t, `SELECT count(*) FROM execution_candidates`) != 0 {
				t.Fatal("durable state")
			}
		})
	}
}

// Only an initial generation's observed exit 10 is diagnosed: another exit,
// a repair's exit 10 or an observation that failed or contradicts the drive
// reads no trace and stores no diagnostic.
func TestOnlyAnInitialGenerationNoChangeIsDiagnosed(t *testing.T) {
	for _, scenario := range []string{"exit-1", "exit-22", "repair", "later-attempt", "observation-error", "different-code"} {
		t.Run(scenario, func(t *testing.T) {
			f, l, _, raw, pod := exitedWorkerFixture(t)
			candidatePrivileges(t, f.preparationFixture.fixture)
			code := int32(candidate.NoChangeExitCode)
			base := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: code, raw: raw}
			switch scenario {
			case "exit-1":
				code, base.code = 1, 1
			case "exit-22":
				code, base.code = 22, 22
			case "repair":
				l.prepared.assignment = repairAssignmentBytes(t, verificationRepairFixture(""))
			case "later-attempt":
				l.prepared.assignment = []byte(`{"attempt":2}`)
			case "observation-error":
				base.observeErr = errors.New("observation failed")
			case "different-code":
				base.code = 124
			}
			end := &noChangeEnd{fakeEnd: base, noChange: noChangeTrace("rk", 0)}
			stage := "execution"
			_, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{code}, &stage)
			if err == nil || end.reads != 0 {
				t.Fatal("diagnosed", err, end.reads)
			}
			if _, _, ok := NoChangeDiagnostic(err); ok {
				t.Fatal("diagnostic on another stop")
			}
			if f.Count(t, `SELECT count(*) FROM execution_failures WHERE no_change_cause IS NOT NULL OR no_change_counts IS NOT NULL`) != 0 {
				t.Fatal("stored a diagnostic")
			}
		})
	}
}

// A diagnostic the store refuses (a worker role without the 0076 column
// grant) never costs the observation: it is recorded without one, and the
// log line still carries the diagnostic.
func TestRefusedDiagnosticKeepsTheObservation(t *testing.T) {
	f, l, _, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	if _, err := f.Admin.Pool.Exec(`REVOKE INSERT(no_change_cause,no_change_counts) ON execution_failures FROM aisdlc_worker`); err != nil {
		t.Fatal(err)
	}
	base := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.NoChangeExitCode, raw: raw}
	end := &noChangeEnd{fakeEnd: base, noChange: noChangeTrace("rk", 0)}
	stage := "execution"
	_, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.NoChangeExitCode}, &stage)
	if _, recorded := WorkerFailureDiagnostic(err); !recorded || DiagnosticStage(err) != GenerationNoChangeStage {
		t.Fatal("observation lost", err)
	}
	if cause, _, ok := NoChangeDiagnostic(err); !ok || cause != nochange.ModelGaveUp {
		t.Fatal("log diagnostic lost", cause, ok)
	}
	if cause, counts := storedNoChange(t, f); cause.Valid || counts.Valid {
		t.Fatal("stored a refused diagnostic", cause, counts)
	}
}

// The store keeps a diagnostic only for exit 10 and only in its exact form,
// and the database refuses anything else even from the owner.
func TestStoredDiagnosticIsBounded(t *testing.T) {
	f, l, _, _, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	ctx := context.Background()
	container := "containerd://" + strings.Repeat("b", 64)
	valid := store.NoChangeDiagnostic{Cause: nochange.ModelGaveUp, Counts: "t1.p0.f0.n1.r1.l0.s0.q0.e0.b0.h0.o0.x0.d0"}
	for name, c := range map[string]struct {
		code       int32
		diagnostic store.NoChangeDiagnostic
	}{
		"another exit":    {22, valid},
		"unknown cause":   {10, store.NoChangeDiagnostic{Cause: "model gave up", Counts: valid.Counts}},
		"malformed count": {10, store.NoChangeDiagnostic{Cause: nochange.Other, Counts: "t1.p0.f0.n1.r2.l0.s0.q0.e0.b0.h0.o0.x0.d0"}},
		"model text":      {10, store.NoChangeDiagnostic{Cause: nochange.Other, Counts: "I could not find the file"}},
		"cause only":      {10, store.NoChangeDiagnostic{Cause: nochange.Other}},
	} {
		if err := f.db.RecordExecutionFailureDiagnosed(ctx, l.durable, pod, container, c.code, c.diagnostic); err == nil {
			t.Fatal("refused diagnostic recorded", name)
		}
	}
	if f.Count(t, `SELECT count(*) FROM execution_failures`) != 0 {
		t.Fatal("a refused diagnostic wrote a row")
	}
	for name, values := range map[string][2]any{
		"unknown cause":  {"gave-up", "t1.p0.f0.n-"},
		"model text":     {nochange.Other, "the model said no"},
		"counts only":    {nil, "t1.p0.f0.n-"},
		"cause only":     {nochange.Other, nil},
		"too long":       {nochange.Other, "t1.p0.f0.n1.r1.l0.s0.q0.e0.b0.h0.o0.x0.d0" + strings.Repeat("0", 20)},
		"another exit 1": {nochange.Other, "t1.p0.f0.n-"},
	} {
		code := 10
		if name == "another exit 1" {
			code = 1
		}
		if _, err := f.Admin.Pool.Exec(`INSERT INTO execution_failures(request_id,pod_uid,container_id,exit_code,no_change_cause,no_change_counts) VALUES($1,$2,$3,$4,$5,$6)`,
			l.durable.Claim.ID, pod, container, code, values[0], values[1]); err == nil {
			t.Fatal("database admitted", name)
		}
	}
	if err := f.db.RecordExecutionFailureDiagnosed(ctx, l.durable, pod, container, 10, valid); err != nil {
		t.Fatal(err)
	}
	// A repeated observation keeps the row first written.
	if err := f.db.RecordExecutionFailureDiagnosed(ctx, l.durable, pod, container, 10, store.NoChangeDiagnostic{Cause: nochange.Other, Counts: "t1.p0.f0.n-"}); err != nil {
		t.Fatal(err)
	}
	if cause, counts := storedNoChange(t, f); cause.String != valid.Cause || counts.String != valid.Counts {
		t.Fatal("stored diagnostic", cause, counts)
	}
}

// The turns come from the model call ledger: calls whose response was
// handed off, never a pending or failed one, with the allocation's limit.
func TestGenerationModelCallsReadsTheLedger(t *testing.T) {
	f, l, scope, _, _ := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	if _, err := f.Admin.Pool.Exec(`INSERT INTO model_calls(allocation_id,sequence,request_sha256,input_bytes,response_limit,expires_at,state)
 VALUES($1,2,repeat('c',64),2,32,$2,'stopped')`, scope.AllocationID, scope.ExpiresAt); err != nil {
		t.Fatal(err)
	}
	// One test pipeline pass on the unchanged source revision counts; a pass
	// on a candidate tree or on another revision, an npm-lock-update pass and
	// a pass journaled without a pipeline do not; the abandoned, failed and
	// timeout runs did not pass (eight rows: the journal's sequence bound).
	seedToolRuns(t, f, scope.AllocationID, []toolRun{{state: "passed"}, {state: "passed", tree: true}, {state: "passed", revision: strings.Repeat("f", 40)},
		{state: "passed", pipeline: project.TektonNpmLockUpdate}, {state: "passed", pipeline: "-"},
		{state: "abandoned"}, {state: "failed"}, {state: "timeout"}})
	calls, ok, err := f.db.GenerationModelCalls(context.Background(), l.durable.Claim.ID)
	if err != nil || !ok || calls.HandedOff != 1 || calls.Limit < 1 || calls.BaselinePasses != 1 || calls.ToolFailures != 3 {
		t.Fatal("ledger", calls, ok, err)
	}
	if _, ok, err := f.db.GenerationModelCalls(context.Background(), "execution-"+strings.Repeat("9", 64)); err != nil || ok {
		t.Fatal("a request without a model allocation", ok, err)
	}
}

// The signed limits are read from the assignment and profile bytes only,
// and anything out of bounds is unknown.
func TestNoChangeLimitsFromSignedInputs(t *testing.T) {
	for raw, want := range map[string]int{`{"modelCalls":24}`: 24, `{}`: 0, `{"modelCalls":-1}`: 0, `{"modelCalls":65}`: 0, `{`: 0} {
		if got := assignmentCallLimit([]byte(raw)); got != want {
			t.Errorf("call limit %s: %d, want %d", raw, got, want)
		}
	}
	for raw, want := range map[string]int{`{"maxSteps":40}`: 40, `{}`: 0, `{"maxSteps":-3}`: 0, `{"maxSteps":10000}`: 0, `[]`: 0} {
		if got := profileStepLimit([]byte(raw)); got != want {
			t.Errorf("step limit %s: %d, want %d", raw, got, want)
		}
	}
}

// With the claim too close to its end to read the journals and the trace
// and still keep noChangeRecordReserve for the record, no diagnostic is
// made: nothing is read, and the observation is recorded as before.
func TestANoChangeNearTheClaimEndRecordsTheObservationOnly(t *testing.T) {
	f, l, scope, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	seedToolRuns(t, f, scope.AllocationID, []toolRun{{state: "passed"}})
	setClaimUntil(t, f, l, time.Now().Add(noChangeRecordReserve+500*time.Millisecond))
	base := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.NoChangeExitCode, raw: raw}
	tracer := &noChangeEnd{fakeEnd: base, noChange: noChangeTrace("rkbk", 0)}
	stage := "execution"
	_, err := finishGeneration(context.Background(), f.db, l, tracer, nonzeroWorkerExit{candidate.NoChangeExitCode}, &stage)
	code, recorded := WorkerFailureDiagnostic(err)
	if DiagnosticStage(err) != GenerationNoChangeStage || code != candidate.NoChangeExitCode || !recorded {
		t.Fatal("no-change stop changed", err, code, recorded)
	}
	if _, _, ok := NoChangeDiagnostic(err); ok || tracer.reads != 0 {
		t.Fatal("diagnosed near the claim end", ok, tracer.reads)
	}
	if cause, counts := storedNoChange(t, f); cause.Valid || counts.Valid {
		t.Fatal("stored diagnostic", cause, counts)
	}
	if f.Count(t, `SELECT count(*) FROM execution_failures WHERE exit_code=10`) != 1 {
		t.Fatal("observation not recorded")
	}
	// With more time the same stop is diagnosed.
	setClaimUntil(t, f, l, time.Now().Add(time.Minute))
	if d, ok := noChangeDiagnostic(context.Background(), f.db, l, tracer); !ok || d.Cause != nochange.BaselineTestsPass || tracer.reads != 1 {
		t.Fatal("diagnostic with time left", d, ok)
	}
}

// The tool journal records each run's catalog pipeline, and a worker role
// provisioned before the pipeline column grant still journals the outcome,
// without the pipeline (which the no-change diagnostic then never counts).
func TestToolJournalRecordsThePipelineOrFallsBack(t *testing.T) {
	f, _, scope, _, _ := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	ctx := context.Background()
	journal := newToolJournal(f.db, scope.AllocationID)
	record := tektontasks.ToolRecord{PipelineRun: "run-aaaa", Revision: strings.Repeat("a", 40), SummarySHA256: strings.Repeat("c", 64), State: "passed", Pipeline: project.TektonMavenBuildTest}
	stored := func(sequence int) (state, pipeline string) {
		t.Helper()
		if err := f.Admin.Pool.QueryRow(`SELECT state,pipeline FROM tool_calls WHERE allocation_id=$1 AND sequence=$2`, scope.AllocationID, sequence).Scan(&state, &pipeline); err != nil {
			t.Fatal(err)
		}
		return state, pipeline
	}
	sequence, err := journal.Begin(ctx, strings.Repeat("d", 64))
	if err != nil {
		t.Fatal(err)
	}
	if err := journal.Finish(ctx, sequence, record); err != nil {
		t.Fatal(err)
	}
	if state, pipeline := stored(sequence); state != "passed" || pipeline != project.TektonMavenBuildTest {
		t.Fatal("journaled", state, pipeline)
	}
	if _, err := f.Admin.Pool.Exec(`REVOKE UPDATE(pipeline) ON tool_calls FROM aisdlc_worker`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.Admin.Pool.Exec(`GRANT UPDATE(pipeline) ON tool_calls TO aisdlc_worker`) })
	if sequence, err = journal.Begin(ctx, strings.Repeat("e", 64)); err != nil {
		t.Fatal(err)
	}
	if err := journal.Finish(ctx, sequence, record); err != nil {
		t.Fatal("outcome lost without the pipeline grant", err)
	}
	if state, pipeline := stored(sequence); state != "passed" || pipeline != "" {
		t.Fatal("journaled without the grant", state, pipeline)
	}
}

// setClaimUntil moves the execution's claim end in the request, its
// lifecycle row and the in-memory lifecycle, which must all match for any
// write under the claim.
func setClaimUntil(t *testing.T, f *lifecycleFixture, l *Lifecycle, until time.Time) {
	t.Helper()
	until = until.Truncate(time.Microsecond)
	for _, update := range []string{`UPDATE execution_requests SET claim_until=$2 WHERE id=$1`, `UPDATE execution_lifecycles SET claim_until=$2 WHERE request_id=$1`} {
		if _, err := f.Admin.Pool.Exec(update, l.durable.Claim.ID, until); err != nil {
			t.Fatal(err)
		}
	}
	l.durable.Claim.Until = until
}
