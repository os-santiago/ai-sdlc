package repairflow

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"
)

// Issue #1852: every signed execution window this package mints goes
// through execution.RepairExpiryFor with the command's repository and the
// policy's project digest, so it carries that manifest's verification budget (the
// helper's own tests in internal/execution assert the value it adds).
func TestExecutionWindowCarriesTheVerificationBudget(t *testing.T) {
	for _, name := range []string{"derive.go", "verification.go"} {
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		windows, bound := 0, 0
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			for _, other := range []string{"CommandWindow", "RepairExpiry", "CommandLifetime"} {
				if executionCall(call, other) {
					t.Fatal(name, "window minted without the bound manifest", other)
				}
			}
			if !executionCall(call, "RepairExpiryFor") {
				return true
			}
			windows++
			if len(call.Args) > 2 && types.ExprString(call.Args[1]) == "c.Repository" && types.ExprString(call.Args[2]) == "in.Policy.ProjectSHA256" {
				bound++
			}
			return true
		})
		if windows == 0 || bound != windows {
			t.Fatal(name, "window without the repository's bound manifest", windows, bound)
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
