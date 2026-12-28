package repairflow

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// Issue #1852: every signed execution window this package mints carries the
// bound manifest's verification budget (execution.VerificationSecondsFor),
// so the verification runs fit the window the command hands them.
func TestExecutionWindowCarriesTheVerificationBudget(t *testing.T) {
	for _, name := range []string{"derive.go", "verification.go"} {
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		windows, budgeted := 0, 0
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || !executionCall(call, "RepairExpiry") {
				return true
			}
			windows++
			if len(call.Args) > 0 {
				if last, ok := call.Args[len(call.Args)-1].(*ast.CallExpr); ok && executionCall(last, "VerificationSecondsFor") {
					budgeted++
				}
			}
			return true
		})
		if windows == 0 || budgeted != windows {
			t.Fatal(name, "window without the verification budget", windows, budgeted)
		}
	}
}

func executionCall(call *ast.CallExpr, name string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "execution"
}
