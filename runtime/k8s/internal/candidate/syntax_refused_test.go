package candidate

import "testing"

// Issue #1865: a candidate the final syntax gate refused keeps the launcher
// budget that ended its generation in the exit code (30 for the time
// budget, 31 for the step budget); every other refused exit is 29. None of
// the three is exported, a budget code or a captured generation end.
func TestSyntaxRefusedExitKeepsTheBudget(t *testing.T) {
	for code, want := range map[int32]int32{
		TimeBudgetExitCode:       TimeBudgetSyntaxExitCode,
		StepBudgetExitCode:       StepBudgetSyntaxExitCode,
		0:                        SyntaxInvalidExitCode,
		LivelockExitCode:         SyntaxInvalidExitCode,
		ModelFailureExitCode:     SyntaxInvalidExitCode,
		UnbuiltFinalEditExitCode: SyntaxInvalidExitCode,
	} {
		if got := SyntaxRefusedExit(code); got != want {
			t.Fatal(code, got, want)
		}
	}
	for code, stage := range map[int32]string{
		SyntaxInvalidExitCode:    "generation-syntax",
		TimeBudgetSyntaxExitCode: "engine-budget-seconds",
		StepBudgetSyntaxExitCode: "engine-budget-steps",
		TimeBudgetExitCode:       "",
		StepBudgetExitCode:       "",
		UnbuiltFinalEditExitCode: "",
		32:                       "",
		0:                        "",
	} {
		if SyntaxRefusedStage(code) != stage || SyntaxRefusedExitCode(code) != (stage != "") {
			t.Fatal(code, SyntaxRefusedStage(code))
		}
		if stage != "" && (ExportedExitCode(code) || BudgetExitCode(code) || GenerationEnded(code) != "") {
			t.Fatal("a syntax-refused exit is exported", code)
		}
	}
}
