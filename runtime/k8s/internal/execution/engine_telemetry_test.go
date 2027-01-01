package execution

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/enginetelemetry"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// reportingEnd is fakeEnd that also reads an engine self-report record:
// record nil reads none.
type reportingEnd struct {
	*fakeEnd
	record  *enginetelemetry.Record
	reports int
	// hang makes the read run until its context ends.
	hang bool
}

func (e *reportingEnd) EngineTelemetry(ctx context.Context) (enginetelemetry.Record, bool) {
	e.reports++
	if e.hang {
		<-ctx.Done()
		return enginetelemetry.Record{}, false
	}
	if e.record == nil {
		return enginetelemetry.Record{}, false
	}
	return *e.record, true
}

// engineRecord is a record of one run whose line is the engine's own
// (testdata), edited by edit and observed exiting with its exitCode.
func engineRecord(t *testing.T, edit func(*enginetelemetry.Summary)) *enginetelemetry.Record {
	t.Helper()
	raw, err := os.ReadFile("../enginetelemetry/testdata/valid-line.json")
	if err != nil {
		t.Fatal(err)
	}
	s, err := enginetelemetry.Parse(bytes.TrimSuffix(raw, []byte("\n")))
	if err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		edit(&s)
	}
	code := s.ExitCode
	r := &enginetelemetry.Record{}
	r.Add(enginetelemetry.Run{Status: enginetelemetry.StatusValid, ObservedExit: &code, ElapsedMs: 3000, Summary: &s})
	return r
}

type engineRow struct {
	status, reason, launcher, agreement, budget, exitKind string
	workerExit, runs, validRuns                           int
	modelCalls, mcp, prompt                               int64
	tools                                                 string
	hasRecord, selfReported                               bool
}

func readEngineRow(t *testing.T, f *lifecycleFixture) (engineRow, bool) {
	t.Helper()
	var r engineRow
	err := f.Admin.Pool.QueryRow(`SELECT status,reason,launcher_budget,budget_agreement,budget_kind,exit_kind,worker_exit_code,runs,valid_runs,model_calls,mcp_calls,prompt_tokens,tools::text,record IS NOT NULL,self_reported FROM execution_engine_metrics`).
		Scan(&r.status, &r.reason, &r.launcher, &r.agreement, &r.budget, &r.exitKind, &r.workerExit, &r.runs, &r.validRuns, &r.modelCalls, &r.mcp, &r.prompt, &r.tools, &r.hasRecord, &r.selfReported)
	if err == sql.ErrNoRows {
		return r, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return r, true
}

// A clean exit's self-report is stored with its export, before the capture,
// and the capture is exactly what it is without one.
func TestCleanExitStoresTheEngineSelfReportBeforeTheCapture(t *testing.T) {
	f, l, _, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &reportingEnd{fakeEnd: &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), raw: raw}, record: engineRecord(t, nil)}
	stage := "execution"
	record, err := finishGeneration(context.Background(), f.db, l, end, nil, &stage)
	if err != nil || stage != "capture" || record.Changes != 1 || record.GenerationEnded != "" {
		t.Fatal("clean capture changed", err, stage)
	}
	row, ok := readEngineRow(t, f)
	if !ok || end.reports != 1 {
		t.Fatal("self-report not stored", end.reports)
	}
	if row.status != "valid" || row.reason != "" || row.workerExit != 0 || row.launcher != "none" || row.agreement != "agree" || row.exitKind != "success" ||
		row.runs != 1 || row.validRuns != 1 || row.modelCalls != 4 || row.prompt != 10700 || !row.hasRecord || !row.selfReported || !strings.Contains(row.tools, `"run_shell": {"ok": 0, "error": 0, "refused": 1}`) {
		t.Fatalf("stored %+v", row)
	}
	if f.Count(t, `SELECT count(*) FROM execution_engine_metrics m JOIN execution_lifecycles l ON l.request_id=m.request_id AND l.pod_uid=m.pod_uid WHERE l.phase='candidate-captured' AND m.observed_at<=l.updated_at`) != 1 {
		t.Fatal("self-report not bound to the attempt's pod before the capture")
	}
}

// The self-report never decides: a step-budget exit whose self-report names
// another budget, or a tampered self-report, captures the same candidate,
// and the launcher's own budget is kept as authoritative beside it.
func TestTheEngineSelfReportNeverGatesTheCapture(t *testing.T) {
	cases := []struct {
		name      string
		record    *enginetelemetry.Record
		status    string
		agreement string
	}{
		{"budget disagrees", engineRecord(t, func(s *enginetelemetry.Summary) {
			s.ExitCode, s.ExitKind, s.BudgetKind = 22, "budget_exceeded", "seconds"
		}), "valid", "disagree"},
		{"budget agrees", engineRecord(t, func(s *enginetelemetry.Summary) {
			s.ExitCode, s.ExitKind, s.BudgetKind = 22, "budget_exceeded", "steps"
		}), "valid", "agree"},
		{"tampered before a valid budget run", func() *enginetelemetry.Record {
			r := &enginetelemetry.Record{}
			r.Add(enginetelemetry.Run{Status: enginetelemetry.StatusTampered, Reason: enginetelemetry.ReasonTimingMismatch})
			r.Add(engineRecord(t, func(s *enginetelemetry.Summary) {
				s.ExitCode, s.ExitKind, s.BudgetKind = 22, "budget_exceeded", "steps"
			}).Runs[0])
			return r
		}(), "tampered", "agree"},
		{"runs dropped", func() *enginetelemetry.Record {
			r := &enginetelemetry.Record{}
			for range enginetelemetry.MaxRuns + 1 {
				r.Add(engineRecord(t, nil).Runs[0])
			}
			return r
		}(), "partial", "unknown"},
		{"distinct tool names in every run", func() *enginetelemetry.Record {
			r := &enginetelemetry.Record{}
			for run := range enginetelemetry.MaxRuns {
				r.Add(engineRecord(t, func(s *enginetelemetry.Summary) {
					s.ExitCode, s.ExitKind, s.BudgetKind = 22, "budget_exceeded", "steps"
					s.Tools.ByTool = map[string]enginetelemetry.ToolCounts{}
					for i := 0; len(s.Tools.ByTool) < enginetelemetry.MaxTools; i++ {
						s.Tools.ByTool[fmt.Sprintf("t%d_%060d", run, i)] = enginetelemetry.ToolCounts{OK: 1}
					}
				}).Runs[0])
			}
			if _, err := r.Encode(); err != nil {
				t.Fatal(err)
			}
			return r
		}(), "valid", "agree"},
		{"tampered", &enginetelemetry.Record{Version: enginetelemetry.RecordVersion, Runs: []enginetelemetry.Run{{Status: enginetelemetry.StatusTampered, Reason: enginetelemetry.ReasonMultiple}}}, "tampered", "unknown"},
		{"no record", nil, "unavailable", "unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, l, _, raw, pod := exitedWorkerFixture(t)
			candidatePrivileges(t, f.preparationFixture.fixture)
			end := &reportingEnd{fakeEnd: &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.StepBudgetExitCode, raw: raw}, record: tc.record}
			stage := "execution"
			record, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.StepBudgetExitCode}, &stage)
			if err != nil || stage != "capture" || record.Changes != 1 || record.GenerationEnded != candidate.GenerationEndedStepBudget {
				t.Fatal("the self-report changed the capture", err, stage)
			}
			row, ok := readEngineRow(t, f)
			if !ok || row.status != tc.status || row.agreement != tc.agreement || row.launcher != "steps" || row.workerExit != int(candidate.StepBudgetExitCode) {
				t.Fatalf("stored %+v", row)
			}
			if tc.record == nil && (row.reason != store.EngineMetricsNoRecord || row.hasRecord) {
				t.Fatalf("an unread record must be stored as no-record: %+v", row)
			}
		})
	}
}

// A worker exit that is not exported (no change) stores its self-report on
// the stop path and stops exactly as before; an end without a reader stores
// nothing.
func TestANoChangeExitStoresTheSelfReportAndStopsAsBefore(t *testing.T) {
	f, l, _, _, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &reportingEnd{fakeEnd: &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: 10, raw: l.prepared.Source()}, record: engineRecord(t, func(s *enginetelemetry.Summary) {
		cause := "writes_refused"
		s.ExitCode, s.ExitKind, s.NoChangeCause = 10, "no_changes", &cause
	})}
	stage := "execution"
	_, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{10}, &stage)
	code, recorded := WorkerFailureDiagnostic(err)
	if code != 10 || !recorded || end.exports != 0 {
		t.Fatal("no-change stop changed", err)
	}
	row, ok := readEngineRow(t, f)
	if !ok || row.status != "valid" || row.workerExit != 10 || row.exitKind != "no_changes" {
		t.Fatalf("stored %+v", row)
	}
	var cause string
	if err := f.Admin.Pool.QueryRow(`SELECT no_change_cause FROM execution_engine_metrics`).Scan(&cause); err != nil || cause != "writes_refused" {
		t.Fatal(cause, err)
	}

	u, ul, _, _, upod := exitedWorkerFixture(t)
	candidatePrivileges(t, u.preparationFixture.fixture)
	unobserved := &reportingEnd{fakeEnd: &fakeEnd{pod: upod, container: "containerd://" + strings.Repeat("b", 64), code: 10, observeErr: errors.New("gone"), raw: ul.prepared.Source()}, record: engineRecord(t, nil)}
	_, _ = finishGeneration(context.Background(), u.db, ul, unobserved, nonzeroWorkerExit{10}, &stage)
	if unobserved.reports != 0 || u.Count(t, `SELECT count(*) FROM execution_engine_metrics`) != 0 {
		t.Fatal("an unobserved worker exit stored a self-report", unobserved.reports)
	}

	g, gl, _, _, gpod := exitedWorkerFixture(t)
	candidatePrivileges(t, g.preparationFixture.fixture)
	plain := &fakeEnd{pod: gpod, container: "containerd://" + strings.Repeat("b", 64), code: 10, raw: gl.prepared.Source()}
	if _, err := finishGeneration(context.Background(), g.db, gl, plain, nonzeroWorkerExit{10}, &stage); err == nil {
		t.Fatal("no-change continued")
	}
	if g.Count(t, `SELECT count(*) FROM execution_engine_metrics`) != 0 {
		t.Fatal("an end without a reader stored a self-report")
	}
}

// The record is written once by the worker under the live claim, read by the
// flow console observer without the pod or the record, and by no other
// component; no role updates or deletes it, and the table's checks hold for
// the owner too.
func TestEngineMetricsAreInsertOnlyAndReadOnlyByTheObserver(t *testing.T) {
	f, l, _, _, _ := exitedWorkerFixture(t)
	passwords := map[string]string{}
	for role := range f.Material.Identities {
		passwords[role] = strings.ReplaceAll(role, "-", "_") + strings.Repeat("q", 40)
	}
	passwords[store.FlowConsoleComponent] = "flow_console" + strings.Repeat("q", 40)
	if err := f.Admin.ProvisionRolesForMode(context.Background(), passwords, "candidate"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var pod string
	if err := f.Admin.Pool.QueryRow(`SELECT pod_uid::text FROM execution_lifecycles WHERE request_id=$1`, l.durable.Claim.ID).Scan(&pod); err != nil {
		t.Fatal(err)
	}
	// rawInsert inserts a minimal row as the worker, bypassing
	// RecordEngineMetrics, and rolls it back: only row security decides.
	rawInsert := func(podUID string) error {
		tx, err := f.db.Pool.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		_, err = tx.Exec(`INSERT INTO execution_engine_metrics(request_id,pod_uid,worker_exit_code,status,reason,runs,valid_runs,engine_version,engine_revision,
 exit_kind,budget_kind,launcher_budget,budget_agreement,no_change_cause,error_class,iterations,model_calls,failed_model_calls,tool_calls,tool_ok,tool_errors,
 tool_refused,mcp_calls,refused_writes,prompt_tokens,completion_tokens,cached_tokens,model_wait_ms,run_ms,total_ms,max_request_bytes,files_written,tools,rewrites)
 VALUES($1,$2,0,'unavailable','no-record',0,0,'','','','','none','unknown','','',0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,'{}','{}')`, l.durable.Claim.ID, podUID)
		return err
	}
	if err := rawInsert(pod); err != nil {
		t.Fatal("the worker cannot insert the row of the attempt it holds", err)
	}
	if rawInsert("00000000-0000-4000-8000-000000000001") == nil {
		t.Fatal("the worker inserted a self-report for another pod")
	}
	var phase string
	if err := f.Admin.Pool.QueryRow(`SELECT phase FROM execution_lifecycles WHERE request_id=$1`, l.durable.Claim.ID).Scan(&phase); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Admin.Pool.Exec(`ALTER TABLE execution_lifecycles DISABLE TRIGGER USER`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Admin.Pool.Exec(`UPDATE execution_lifecycles SET phase='candidate-captured' WHERE request_id=$1`, l.durable.Claim.ID); err != nil {
		t.Fatal(err)
	}
	if rawInsert(pod) == nil {
		t.Error("the worker inserted a self-report after the capture")
	}
	m := enginetelemetry.Summarize(*engineRecord(t, nil), "none")
	if f.db.RecordEngineMetrics(ctx, l.durable, store.EngineMetrics{Metrics: m, Record: engineRecord(t, nil)}) == nil {
		t.Error("a self-report was stored after the capture")
	}
	if _, err := f.Admin.Pool.Exec(`UPDATE execution_lifecycles SET phase=$2 WHERE request_id=$1`, l.durable.Claim.ID, phase); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Admin.Pool.Exec(`ALTER TABLE execution_lifecycles ENABLE TRIGGER USER`); err != nil {
		t.Fatal(err)
	}
	if f.Count(t, `SELECT count(*) FROM execution_engine_metrics`) != 0 {
		t.Fatal("a refused insert left a row")
	}
	if err := f.db.RecordEngineMetrics(ctx, l.durable, store.EngineMetrics{WorkerExitCode: 0, Metrics: m, Record: engineRecord(t, nil)}); err != nil {
		t.Fatal(err)
	}
	var before string
	if err := f.Admin.Pool.QueryRow(`SELECT observed_at::text FROM execution_engine_metrics`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	other := m
	other.ModelCalls = 99
	if err := f.db.RecordEngineMetrics(ctx, l.durable, store.EngineMetrics{WorkerExitCode: 0, Metrics: other, Record: engineRecord(t, nil)}); err != nil {
		t.Fatal("a repeated insert must keep the first row, not fail", err)
	}
	if f.Count(t, `SELECT count(*) FROM execution_engine_metrics WHERE model_calls=4`) != 1 {
		t.Fatal("the first row was replaced")
	}
	for name, bad := range map[string]store.EngineMetrics{
		"status":           {Metrics: enginetelemetry.Metrics{Status: "ok"}, Record: engineRecord(t, nil)},
		"reason":           {Metrics: enginetelemetry.Metrics{Status: "tampered", Reason: "forged"}, Record: engineRecord(t, nil)},
		"record no-record": {Metrics: enginetelemetry.Metrics{Status: "unavailable", Reason: store.EngineMetricsNoRecord}, Record: engineRecord(t, nil)},
		"missing record":   {Metrics: m},
		"exit code":        {WorkerExitCode: 256, Metrics: m, Record: engineRecord(t, nil)},
	} {
		if f.db.RecordEngineMetrics(ctx, l.durable, bad) == nil {
			t.Error("accepted", name)
		}
	}
	for _, statement := range []string{`UPDATE execution_engine_metrics SET model_calls=1`, `DELETE FROM execution_engine_metrics`} {
		if res, err := f.db.Pool.Exec(statement); err == nil {
			if n, _ := res.RowsAffected(); n != 0 {
				t.Fatal("worker modified a self-report", statement)
			}
		}
	}
	open := func(role, password string) *store.DB {
		u, err := url.Parse(os.Getenv("AI_SDLC_TEST_DATABASE_URL"))
		if err != nil {
			t.Fatal(err)
		}
		u.User = url.UserPassword(role, password)
		conn, err := store.Open(ctx, u.String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	console := open(store.FlowConsoleRole, passwords[store.FlowConsoleComponent])
	var status string
	var calls int64
	if err := console.Pool.QueryRow(`SELECT status,model_calls FROM execution_engine_metrics`).Scan(&status, &calls); err != nil || status != "valid" || calls != 4 {
		t.Fatal("observer cannot read the self-report", err)
	}
	journal, err := store.ReadFlowJournal(ctx, console, time.Now().Add(-time.Hour), 1000)
	if err != nil {
		t.Fatal(err)
	}
	var engine *store.FlowEngine
	for _, e := range journal.Executions {
		if e.ID == l.durable.Claim.ID {
			engine = e.Engine
		}
	}
	if engine == nil || engine.Status != "valid" || engine.ModelCalls != 4 || engine.PromptTokens != 10700 || engine.Tools["run_shell"].Refused != 1 || engine.EngineRevision == "" {
		t.Fatalf("the flow journal did not read the self-report: %+v", engine)
	}
	if _, err := f.Admin.Pool.Exec(`UPDATE execution_engine_metrics SET tools='{"mcp__srv__x":{"ok":1,"error":0,"refused":0}}'`); err != nil {
		t.Fatal(err)
	}
	if journal, err = store.ReadFlowJournal(ctx, console, time.Now().Add(-time.Hour), 1000); err != nil {
		t.Fatal(err)
	}
	for _, e := range journal.Executions {
		if e.ID == l.durable.Claim.ID && e.Engine != nil {
			t.Fatal("the flow journal read a self-report with an inadmissible tool name")
		}
	}
	for _, column := range []string{"record", "pod_uid"} {
		if _, err := console.Pool.Exec(`SELECT ` + column + ` FROM execution_engine_metrics`); err == nil {
			t.Fatal("observer reads", column)
		}
	}
	for _, component := range []string{"release-manager", "verifier", "intake"} {
		role := "aisdlc_" + strings.ReplaceAll(component, "-", "_")
		if _, ok := passwords[component]; !ok {
			continue
		}
		conn := open(role, passwords[component])
		if _, err := conn.Pool.Exec(`SELECT status FROM execution_engine_metrics`); err == nil {
			t.Fatal(component, "reads the self-report")
		}
	}
	if err := f.Admin.WithTx(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec(`SET LOCAL ROLE aisdlc_intake`); e != nil {
			return e
		}
		_, e := tx.Exec(`INSERT INTO execution_engine_metrics(request_id) SELECT $1::text WHERE false`, l.durable.Claim.ID)
		return e
	}); err == nil {
		t.Fatal("foreign component inserted a self-report")
	}
	// The owner bypasses row security, not the checks. A neutral edit goes
	// through, so each refusal below is its check's.
	if _, err := f.Admin.Pool.Exec(`UPDATE execution_engine_metrics SET model_calls=model_calls`); err != nil {
		t.Fatal("the owner cannot edit the fixture row", err)
	}
	for name, edit := range map[string]string{
		"valid with reason":      `status='valid',reason='invalid'`,
		"partial without valid":  `status='partial',valid_runs=0,reason='no-line',budget_agreement='unknown'`,
		"unavailable with valid": `status='unavailable',reason='no-line',budget_agreement='unknown'`,
		"no-record with record":  `status='unavailable',valid_runs=0,reason='no-record',budget_agreement='unknown'`,
		"agreement unavailable":  `status='unavailable',valid_runs=0,reason='no-line',budget_agreement='agree'`,
		"not self-reported":      `self_reported=false`,
		"oversize tools":         `tools=jsonb_build_object('x',repeat('a',20000))`,
		"bad revision":           `engine_revision='HEAD'`,
		"bad tool count":         `model_calls=-1`,
	} {
		tx, err := f.Admin.Pool.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`UPDATE execution_engine_metrics SET ` + edit); err == nil {
			t.Error("check admitted", name)
		}
		tx.Rollback()
	}
	// A claim that lapsed while still claimed admits no insert either.
	if _, err := f.Admin.Pool.Exec(`DELETE FROM execution_engine_metrics`); err != nil {
		t.Fatal(err)
	}
	var until time.Time
	if err := f.Admin.Pool.QueryRow(`SELECT claim_until FROM execution_requests WHERE id=$1`, l.durable.Claim.ID).Scan(&until); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{`ALTER TABLE execution_requests DISABLE TRIGGER USER`, `UPDATE execution_requests SET claim_until=clock_timestamp()-interval '1 second' WHERE id=$1`} {
		args := []any{}
		if strings.Contains(statement, "$1") {
			args = append(args, l.durable.Claim.ID)
		}
		if _, err := f.Admin.Pool.Exec(statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	if rawInsert(pod) == nil {
		t.Error("the worker inserted a self-report under a lapsed claim")
	}
	for _, statement := range []string{`UPDATE execution_requests SET claim_until=$2 WHERE id=$1`, `ALTER TABLE execution_requests ENABLE TRIGGER USER`} {
		args := []any{}
		if strings.Contains(statement, "$1") {
			args = append(args, l.durable.Claim.ID, until)
		}
		if _, err := f.Admin.Pool.Exec(statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := rawInsert(pod); err != nil {
		t.Fatal("the restored claim refuses the insert", err)
	}
	if err := f.db.StopExecutionClaim(ctx, l.durable.Claim, "uncertain"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Admin.Pool.Exec(`DELETE FROM execution_engine_metrics`); err != nil {
		t.Fatal(err)
	}
	if f.db.RecordEngineMetrics(ctx, l.durable, store.EngineMetrics{Metrics: m, Record: engineRecord(t, nil)}) == nil {
		t.Fatal("a stopped claim stored a self-report")
	}
	if rawInsert(pod) == nil {
		t.Fatal("the worker inserted a self-report under a stopped claim")
	}
}

// A read that runs out of time still leaves the store room: the attempt is
// recorded as no-record rather than left without a row.
func TestATimedOutReadIsStoredAsNoRecord(t *testing.T) {
	f, l, _, _, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &reportingEnd{fakeEnd: &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64)}, hang: true}
	recordEngineTelemetry(context.Background(), f.db, l, end, 0, time.Now().Add(engineTelemetryRoom+500*time.Millisecond))
	row, ok := readEngineRow(t, f)
	if !ok || end.reports != 1 || row.status != "unavailable" || row.reason != store.EngineMetricsNoRecord || row.hasRecord {
		t.Fatalf("stored %v %+v", ok, row)
	}
}

// Every attempt whose worker started gets an engine row (issue #1702), from
// the launcher's own knowledge: a model call stop that ends before the
// worker's exit is observed stores an unavailable stopped-before-exit row
// without a record, runs or counts; one whose exit was observed stores that
// exit's self-report record (a launcher-stopped run's no-line record, or
// no-record when none can be read). The run's stop is the same either way.
func TestEveryStartedAttemptGetsAnEngineRow(t *testing.T) {
	modelFailurePoll = 5 * time.Millisecond
	t.Cleanup(func() { modelFailurePoll = 500 * time.Millisecond })
	noLine := &enginetelemetry.Record{}
	noLine.Add(enginetelemetry.Run{Status: enginetelemetry.StatusUnavailable, Reason: enginetelemetry.ReasonNoLine, ElapsedMs: 1000})
	cases := []struct {
		scenario, reason string
		workerExit, runs int
		reports          int
		record           *enginetelemetry.Record
	}{
		{"stop-refused", store.EngineMetricsStoppedBeforeExit, 0, 0, 0, noLine},
		{"never-exits", store.EngineMetricsStoppedBeforeExit, 0, 0, 0, noLine},
		{"other-exit", store.EngineMetricsNoRecord, 124, 0, 1, nil},
		{"observation-failed", enginetelemetry.ReasonNoLine, int(candidate.ModelFailureExitCode), 1, 1, noLine},
	}
	for _, c := range cases {
		t.Run(c.scenario, func(t *testing.T) {
			f, l, _, raw, pod := exitedWorkerFixture(t)
			candidatePrivileges(t, f.preparationFixture.fixture)
			failedModelCall(t, f)
			end := &reportingEnd{fakeEnd: &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.ModelFailureExitCode, raw: raw}, record: c.record}
			switch c.scenario {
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
			_, err := finishAfterModelFailure(context.Background(), f.db, l, end, modelFailureStop(), &stage)
			if !isModelFailureStop(err) || end.exports != 0 {
				t.Fatal("the stop changed", err)
			}
			if _, ok := readEngineRow(t, f); ok {
				t.Fatal("a row before the fallback")
			}
			// RunController's deferred fallback, twice: one row at most.
			for range 2 {
				recordEngineFallback(context.Background(), f.db, l, end, claimDeadline(context.Background(), l))
			}
			row, ok := readEngineRow(t, f)
			if !ok || end.reports != c.reports || row.status != "unavailable" || row.reason != c.reason || row.workerExit != c.workerExit || row.runs != c.runs || row.validRuns != 0 ||
				row.modelCalls != 0 || row.launcher != "none" || row.agreement != "unknown" || row.hasRecord != (c.reason != store.EngineMetricsStoppedBeforeExit && c.reason != store.EngineMetricsNoRecord) || !row.selfReported {
				t.Fatalf("stored %v %+v (reports %d)", ok, row, end.reports)
			}
			if f.Count(t, `SELECT count(*) FROM execution_engine_metrics`) != 1 || f.Count(t, `SELECT count(*) FROM execution_candidates`) != 0 {
				t.Fatal("durable state")
			}
		})
	}
}

// An attempt that already stored its row gets no second one from the
// fallback, and the fallback needs the same room as any engine row.
func TestTheEngineFallbackNeverAddsASecondRowOrRunsWithoutRoom(t *testing.T) {
	f, l, _, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	end := &reportingEnd{fakeEnd: &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), raw: raw}, record: engineRecord(t, nil)}
	recordEngineFallback(context.Background(), f.db, l, end, time.Now().Add(engineTelemetryRoom-100*time.Millisecond))
	if _, ok := readEngineRow(t, f); ok || end.reports != 0 {
		t.Fatal("a fallback row without room")
	}
	stage := "execution"
	if _, err := finishGeneration(context.Background(), f.db, l, end, nil, &stage); err != nil {
		t.Fatal(err)
	}
	recordEngineFallback(context.Background(), f.db, l, end, claimDeadline(context.Background(), l))
	row, ok := readEngineRow(t, f)
	if !ok || end.reports != 1 || row.status != "valid" || f.Count(t, `SELECT count(*) FROM execution_engine_metrics`) != 1 {
		t.Fatalf("stored %v %+v (reports %d)", ok, row, end.reports)
	}
}

// A stopped-before-exit row is exactly that: the store and the table refuse
// one with a record, an exit code, runs or counts.
func TestAStoppedBeforeExitRowCarriesNothing(t *testing.T) {
	f, l, _, _, _ := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	ctx := context.Background()
	bad := []store.EngineMetrics{
		{WorkerExitCode: 27, Metrics: store.StoppedBeforeExitMetrics()},
		{Metrics: store.StoppedBeforeExitMetrics(), Record: &enginetelemetry.Record{}},
	}
	withRuns := store.StoppedBeforeExitMetrics()
	withRuns.Runs = 1
	withCounts := store.StoppedBeforeExitMetrics()
	withCounts.ModelCalls = 15
	bad = append(bad, store.EngineMetrics{Metrics: withRuns}, store.EngineMetrics{Metrics: withCounts})
	for i, e := range bad {
		if l.db.RecordEngineMetrics(ctx, l.durable, e) == nil {
			t.Fatal("stored a stopped-before-exit row that carries data", i)
		}
	}
	for _, column := range []string{"worker_exit_code=27", "runs=1", "model_calls=15", "prompt_tokens=1", "launcher_budget='steps'"} {
		if _, err := f.Admin.Pool.Exec(`INSERT INTO execution_engine_metrics(request_id,pod_uid,worker_exit_code,status,reason,runs,valid_runs,engine_version,engine_revision,
 exit_kind,budget_kind,launcher_budget,budget_agreement,no_change_cause,error_class,iterations,model_calls,failed_model_calls,tool_calls,tool_ok,tool_errors,
 tool_refused,mcp_calls,refused_writes,prompt_tokens,completion_tokens,cached_tokens,model_wait_ms,run_ms,total_ms,max_request_bytes,files_written,tools,rewrites)
 SELECT request_id,pod_uid,0,'unavailable','stopped-before-exit',0,0,'','','','','none','unknown','','',0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,'{}','{}'
 FROM execution_lifecycles WHERE request_id=$1`, l.durable.Claim.ID); err != nil {
			t.Fatal("the plain stopped-before-exit row was refused", err)
		}
		if _, err := f.Admin.Pool.Exec(`DELETE FROM execution_engine_metrics`); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Admin.Pool.Exec(`INSERT INTO execution_engine_metrics(request_id,pod_uid,worker_exit_code,status,reason,runs,valid_runs,engine_version,engine_revision,
 exit_kind,budget_kind,launcher_budget,budget_agreement,no_change_cause,error_class,iterations,model_calls,failed_model_calls,tool_calls,tool_ok,tool_errors,
 tool_refused,mcp_calls,refused_writes,prompt_tokens,completion_tokens,cached_tokens,model_wait_ms,run_ms,total_ms,max_request_bytes,files_written,tools,rewrites)
 SELECT request_id,pod_uid,0,'unavailable','stopped-before-exit',0,0,'','','','','none','unknown','','',0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,'{}','{}'
 FROM execution_lifecycles WHERE request_id=$1`, l.durable.Claim.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Admin.Pool.Exec(`UPDATE execution_engine_metrics SET ` + column); err == nil {
			t.Fatal("the table admitted a stopped-before-exit row with", column)
		}
		if _, err := f.Admin.Pool.Exec(`DELETE FROM execution_engine_metrics`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.Admin.Pool.Exec(`INSERT INTO execution_engine_metrics(request_id,pod_uid,worker_exit_code,status,reason,runs,valid_runs,engine_version,engine_revision,
 exit_kind,budget_kind,launcher_budget,budget_agreement,no_change_cause,error_class,iterations,model_calls,failed_model_calls,tool_calls,tool_ok,tool_errors,
 tool_refused,mcp_calls,refused_writes,prompt_tokens,completion_tokens,cached_tokens,model_wait_ms,run_ms,total_ms,max_request_bytes,files_written,tools,rewrites,record)
 SELECT request_id,pod_uid,0,'unavailable','stopped-before-exit',0,0,'','','','','none','unknown','','',0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,'{}','{}','{}'
 FROM execution_lifecycles WHERE request_id=$1`, l.durable.Claim.ID); err == nil {
		t.Fatal("the table admitted a stopped-before-exit row with a record")
	}
}
