package execution

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
)

func repairAssignmentBytes(t *testing.T, r *repair.Assignment) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"attempt": 2, "repair": r})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func verificationRepairFixture(refusal string) *repair.Assignment {
	r := &repair.Assignment{Reference: repair.Reference{ParentCandidateID: "execution-" + strings.Repeat("1", 64),
		VerificationID: "verification-" + strings.Repeat("3", 64), FailureSHA256: strings.Repeat("8", 64),
		ParentTreeSHA256: strings.Repeat("6", 64), OriginalTreeSHA256: strings.Repeat("7", 64)}, RemainingCalls: 3}
	if refusal != "" {
		r.Refusal = refusal
	} else {
		r.VerificationFailure = &failuresummary.Summary{FailingTests: []string{"io.quarkus.sample.HeroServiceTests.countHeroes"}, CompilerErrors: []failuresummary.Location{}}
	}
	return r
}

// A verification repair that SCC ended without a change (exit 10) is named
// repair-no-change; every other exit, and exit 10 of any other generation,
// keeps the generic worker-exit stage (#980).
func TestVerificationRepairWithoutAChangeIsNamed(t *testing.T) {
	failed := repairAssignmentBytes(t, verificationRepairFixture(""))
	missing := repairAssignmentBytes(t, verificationRepairFixture("no-test-change"))
	review := repairAssignmentBytes(t, &repair.Assignment{Reference: repair.Reference{ParentReviewID: "review-" + strings.Repeat("2", 64)}, Feedback: "x"})
	for name, c := range map[string]struct {
		assignment []byte
		code       int32
		want       string
	}{
		"candidate-failed repair, no change": {failed, candidate.NoChangeExitCode, repair.NoChangeStage},
		"missing-tests repair, no change":    {missing, candidate.NoChangeExitCode, repair.NoChangeStage},
		"candidate-failed repair, exit 22":   {failed, 22, ""},
		"step budget":                        {failed, candidate.StepBudgetExitCode, ""},
		"review repair, no change":           {review, candidate.NoChangeExitCode, ""},
		"original generation, no change":     {[]byte(`{"attempt":1}`), candidate.NoChangeExitCode, ""},
		"undecodable assignment":             {[]byte(`{`), candidate.NoChangeExitCode, ""},
	} {
		if got := workerExitStage(c.assignment, c.code); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	for _, err := range []error{workerFailure{code: 10, recorded: true, stage: repair.NoChangeStage},
		cleanupFailure{cause: workerFailure{code: 10, recorded: true, stage: repair.NoChangeStage}}} {
		code, recorded := WorkerFailureDiagnostic(err)
		if DiagnosticStage(err) != "repair-no-change" || code != 10 || !recorded {
			t.Fatal("repair-no-change diagnostic", DiagnosticStage(err), code, recorded)
		}
	}
	if (workerFailure{code: 10, stage: repair.NoChangeStage}).Error() != "execution controller stopped: repair-no-change" {
		t.Fatal("error text")
	}
}

// finishGeneration names the stop from the signed assignment, after the exit
// observation is retained, and still exports nothing.
func TestFinishGenerationStopsAVerificationRepairWithoutAChange(t *testing.T) {
	for _, c := range []struct {
		assignment func(*testing.T) []byte
		want       string
	}{
		{func(t *testing.T) []byte { return repairAssignmentBytes(t, verificationRepairFixture("")) }, "repair-no-change"},
		{nil, "worker-exit"},
	} {
		f, l, _, raw, pod := exitedWorkerFixture(t)
		candidatePrivileges(t, f.preparationFixture.fixture)
		if c.assignment != nil {
			l.prepared.assignment = c.assignment(t)
		}
		end := &fakeEnd{pod: pod, container: "containerd://" + strings.Repeat("b", 64), code: candidate.NoChangeExitCode, raw: raw}
		stage := "execution"
		_, err := finishGeneration(context.Background(), f.db, l, end, nonzeroWorkerExit{candidate.NoChangeExitCode}, &stage)
		code, recorded := WorkerFailureDiagnostic(err)
		if DiagnosticStage(err) != c.want || code != candidate.NoChangeExitCode || !recorded || end.exports != 0 {
			t.Fatal("stop", c.want, DiagnosticStage(err), code, recorded, end.exports)
		}
		if f.Count(t, `SELECT count(*) FROM execution_failures WHERE exit_code=10`) != 1 {
			t.Fatal("exit observation not retained")
		}
	}
}
