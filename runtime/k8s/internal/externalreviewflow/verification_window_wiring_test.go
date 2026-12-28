package externalreviewflow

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
	for _, name := range []string{"derive.go"} {
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		windows, budgeted := 0, 0
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			last := call.Args[len(call.Args)-1]
			switch {
			case executionCall(call, "RepairExpiry"):
				// childExpiry hands its verificationSeconds parameter on.
				windows++
				if id, ok := last.(*ast.Ident); ok && id.Name == "verificationSeconds" {
					budgeted++
				}
			case isIdent(call.Fun, "childExpiry"):
				windows++
				if c, ok := last.(*ast.CallExpr); ok && executionCall(c, "VerificationSecondsFor") {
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

func isIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}
