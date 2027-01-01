package execution

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/enginetelemetry"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Issue #1865 (run 10, lane context-peer#47, attempt 2): SCC ended a review
// repair on its seconds budget in the middle of a multi-step edit, the final
// syntax gate refused the half-edited file, and the launcher's exit 29 hid
// the budget: the stop read generation-syntax and the engine row
// seconds.none.disagree. The launcher now exits 30 (time budget) or 31 (step
// budget): the attempt stops as engine-budget-seconds or engine-budget-steps,
// is never exported or verified, keeps the syntax location as its detail,
// and its engine row keeps the launcher's budget, agreeing with SCC.
func TestEngineBudgetSyntaxExitStopsByItsBudgetWithTheSyntaxDetail(t *testing.T) {
	for _, c := range []struct {
		name     string
		code     int32
		stage    string
		launcher string
		reported string
	}{
		{"seconds", candidate.TimeBudgetSyntaxExitCode, EngineBudgetSecondsStage, "seconds", "seconds"},
		{"steps", candidate.StepBudgetSyntaxExitCode, EngineBudgetStepsStage, "steps", "steps"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, l, _, raw, pod := exitedWorkerFixture(t)
			candidatePrivileges(t, f.preparationFixture.fixture)
			end := &reportingEnd{fakeEnd: &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: c.code, raw: raw,
				scc: executor.SCCTermination{Label: "exit:22", SyntaxPath: "src/context_peer/autoupdate.py", SyntaxLine: 121}},
				record: engineRecord(t, func(s *enginetelemetry.Summary) {
					s.ExitCode, s.ExitKind, s.BudgetKind = 22, "budget_exceeded", c.reported
				})}
			stage := "execution"
			record, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{c.code}, &stage)
			if code, recorded := WorkerFailureDiagnostic(err); record.RequestID != "" || code != c.code || !recorded || DiagnosticStage(err) != c.stage {
				t.Fatal("budget syntax exit continued or was misnamed", err, DiagnosticStage(err))
			}
			if end.exports != 0 || f.Count(t, `SELECT count(*) FROM execution_candidates`) != 0 || f.Count(t, `SELECT count(*) FROM verification_requests`) != 0 {
				t.Fatal("a candidate the syntax gate refused was exported or reached verification")
			}
			var got string
			if err := f.Admin.Pool.QueryRow(`SELECT exit_code||':'||COALESCE(syntax_path,'')||':'||COALESCE(syntax_line,-1) FROM execution_failures`).Scan(&got); err != nil ||
				got != strings.Join([]string{strconv.Itoa(int(c.code)), "src/context_peer/autoupdate.py", "121"}, ":") {
				t.Fatal("observation", got, err)
			}
			if path, line, ok := GenerationSyntaxDiagnostic(err); !ok || path != "src/context_peer/autoupdate.py" || line != 121 {
				t.Fatal("syntax detail", path, line, ok)
			}
			row, ok := readEngineRow(t, f)
			if !ok || row.launcher != c.launcher || row.agreement != enginetelemetry.BudgetAgree || row.budget != c.reported || row.workerExit != int(c.code) {
				t.Fatalf("engine row %+v", row)
			}
		})
	}
}

// A schema without migration 0110 refuses the location for exit 30; the
// observation is still recorded, without it, and the stop keeps its name.
func TestEngineBudgetSyntaxExitWithoutMigrationKeepsTheObservation(t *testing.T) {
	f, l, _, raw, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	// The package's tests share one database: restore the current check
	// (0110's) when this test ends, so later tests still see it.
	var current string
	if err := f.Admin.Pool.QueryRow(`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='execution_failures_syntax_check'`).Scan(&current); err != nil || !strings.Contains(current, "30") {
		t.Fatal("current syntax check", current, err)
	}
	t.Cleanup(func() {
		if _, err := f.Admin.Pool.Exec(`ALTER TABLE execution_failures DROP CONSTRAINT execution_failures_syntax_check; ALTER TABLE execution_failures ADD CONSTRAINT execution_failures_syntax_check ` + current); err != nil {
			t.Error("restore syntax check", err)
		}
	})
	if _, err := f.Admin.Pool.Exec(`ALTER TABLE execution_failures DROP CONSTRAINT execution_failures_syntax_check;
ALTER TABLE execution_failures ADD CONSTRAINT execution_failures_syntax_check CHECK ((syntax_path IS NULL) = (syntax_line IS NULL) AND (syntax_path IS NULL OR exit_code = 29))`); err != nil {
		t.Fatal(err)
	}
	end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.TimeBudgetSyntaxExitCode, raw: raw,
		scc: executor.SCCTermination{Label: "exit:22", SyntaxPath: "src/a.py", SyntaxLine: 3}}
	stage := "execution"
	_, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.TimeBudgetSyntaxExitCode}, &stage)
	if code, recorded := WorkerFailureDiagnostic(err); code != candidate.TimeBudgetSyntaxExitCode || !recorded || DiagnosticStage(err) != EngineBudgetSecondsStage {
		t.Fatal("observation lost without 0110", err)
	}
	if f.Count(t, `SELECT count(*) FROM execution_failures WHERE exit_code=30 AND syntax_path IS NULL`) != 1 || end.exports != 0 {
		t.Fatal("observation not kept without its location")
	}
}

// The stage, the telemetry budget and the location filter for every
// syntax-refused code and their neighbours.
func TestSyntaxRefusedStagesAndLauncherBudgets(t *testing.T) {
	for code, want := range map[int32]struct{ stage, budget string }{
		candidate.SyntaxInvalidExitCode:    {GenerationSyntaxStage, "none"},
		candidate.TimeBudgetSyntaxExitCode: {EngineBudgetSecondsStage, "seconds"},
		candidate.StepBudgetSyntaxExitCode: {EngineBudgetStepsStage, "steps"},
		candidate.TimeBudgetExitCode:       {"", "seconds"},
		candidate.StepBudgetExitCode:       {"", "steps"},
		candidate.UnbuiltFinalEditExitCode: {"", "none"},
		32:                                 {"", "none"},
	} {
		if got := workerExitStage([]byte(`{"attempt":2,"repair":null}`), code); got != want.stage {
			t.Fatal("stage", code, got)
		}
		if got := launcherBudget(code); got != want.budget {
			t.Fatal("launcher budget", code, got)
		}
	}
	for _, stage := range []string{EngineBudgetSecondsStage, EngineBudgetStepsStage} {
		if DiagnosticStage(ControllerError{stage}) != stage {
			t.Fatal("diagnostic stage", stage)
		}
	}
	// The location is named only on the stop its code names.
	misnamed := workerFailure{code: candidate.TimeBudgetSyntaxExitCode, stage: GenerationSyntaxStage, scc: executor.SCCTermination{Label: "exit:22", SyntaxPath: "src/a.py", SyntaxLine: 3}}
	if _, _, ok := GenerationSyntaxDiagnostic(misnamed); ok {
		t.Fatal("location named on a stop its code does not name")
	}
}

// Issue #1865, the repair budget policy: a review repair child derived with
// its own window (RepairExpiry) keeps the generation budget of a fresh
// generation, so SCC gets the same --max-seconds as the first attempt, even
// when its pod starts at the worst case the lifecycle claim reserves.
func TestReviewRepairKeepsTheFreshGenerationBudget(t *testing.T) {
	derived := time.Date(2026, 12, 29, 16, 15, 0, 0, time.UTC)
	start := time.Duration(store.ClaimReadinessSeconds+store.ClaimLauncherSeconds) * time.Second
	for _, c := range []struct{ maxSeconds, callSeconds, scc int }{
		{600, 0, 600},
		{900, 330, 900 - 112},
		{1800, 600, 1575},
	} {
		profile := executor.Profile{Version: executor.ProfileVersion, MaxSeconds: c.maxSeconds, CallSeconds: c.callSeconds}
		if executor.SCCSeconds(profile) != c.scc {
			t.Fatal("first attempt's SCC budget", c.maxSeconds, executor.SCCSeconds(profile))
		}
		expiry := RepairExpiry(derived, c.maxSeconds, 0, 0)
		seconds, ok := executor.RepairGenerationSeconds(c.maxSeconds, expiry, derived.Add(start))
		if !ok || seconds != c.maxSeconds {
			t.Fatal("repair generation cut", c.maxSeconds, seconds, ok)
		}
		// The whole budget holds until the generation would end inside the
		// capture margin before the child's expiry, and is cut second by
		// second after that, never earlier.
		last := time.UnixMilli(expiry).Add(-time.Duration(c.maxSeconds+executor.CaptureSeconds) * time.Second)
		if !last.After(derived.Add(start)) {
			t.Fatal("the child's window does not cover a worst-case start", c.maxSeconds)
		}
		if s, ok := executor.RepairGenerationSeconds(c.maxSeconds, expiry, last); !ok || s != c.maxSeconds {
			t.Fatal("repair cut before the capture margin", c.maxSeconds, s, ok)
		}
		if s, ok := executor.RepairGenerationSeconds(c.maxSeconds, expiry, last.Add(time.Second)); !ok || s != c.maxSeconds-1 {
			t.Fatal("repair not cut inside the capture margin", c.maxSeconds, s, ok)
		}
		repaired := profile
		repaired.MaxSeconds = seconds
		if executor.SCCSeconds(repaired) != c.scc {
			t.Fatal("repair SCC budget differs from the first attempt's", c.maxSeconds, executor.SCCSeconds(repaired))
		}
	}
}

// The store keeps a location for exits 29, 30 and 31 only, and the database
// (migration 0110) admits exactly those codes, even from the owner.
func TestStoredSyntaxLocationAdmitsTheBudgetCodesOnly(t *testing.T) {
	f, l, _, _, pod := exitedWorkerFixture(t)
	candidatePrivileges(t, f.preparationFixture.fixture)
	ctx := context.Background()
	container := "containerd://" + strings.Repeat("b", 64)
	location := store.SyntaxLocation{Path: "src/a.py", Line: 3}
	for _, code := range []int32{candidate.TimeBudgetExitCode, candidate.StepBudgetExitCode, 32, candidate.LivelockExitCode} {
		if err := f.db.RecordExecutionFailureSyntax(ctx, l.durable, pod, container, code, location); err == nil {
			t.Fatal("location recorded for", code)
		}
		if _, err := f.Admin.Pool.Exec(`INSERT INTO execution_failures(request_id,pod_uid,container_id,exit_code,syntax_path,syntax_line) VALUES($1,$2,$3,$4,'src/a.py',3)`,
			l.durable.Claim.ID, pod, container, code); err == nil || !strings.Contains(err.Error(), "23514") {
			t.Fatal("database admitted, or refused for another reason:", code, err)
		}
	}
	for _, code := range []int32{candidate.SyntaxInvalidExitCode, candidate.TimeBudgetSyntaxExitCode, candidate.StepBudgetSyntaxExitCode} {
		if _, err := f.Admin.Pool.Exec(`INSERT INTO execution_failures(request_id,pod_uid,container_id,exit_code,syntax_path,syntax_line) VALUES($1,$2,$3,$4,'src/a.py',3)`,
			l.durable.Claim.ID, pod, container, code); err != nil {
			t.Fatal("database refused", code, err)
		}
		if _, err := f.Admin.Pool.Exec(`DELETE FROM execution_failures`); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.db.RecordExecutionFailureSyntax(ctx, l.durable, pod, container, candidate.StepBudgetSyntaxExitCode, location); err != nil {
		t.Fatal(err)
	}
	if f.Count(t, `SELECT count(*) FROM execution_failures WHERE exit_code=31 AND syntax_path='src/a.py' AND syntax_line=3`) != 1 {
		t.Fatal("location not kept for exit 31")
	}
}
