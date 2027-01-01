package reviewflow

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"
)

// The review controller needs a cluster to run, so the wiring of a refused
// create into its stop is checked on the source: each config and pod effect's
// failure branch begins with `stage = refusedStage(stage, e)`, where e is the
// effect's error, before it returns (issues #1186 and #1188).
func TestRefusedReviewCreatesNameTheirReasonInTheStop(t *testing.T) {
	parsed, err := parser.ParseFile(token.NewFileSet(), "controller.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var run *ast.FuncDecl
	for _, decl := range parsed.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "run" {
			run = fn
		}
	}
	if run == nil {
		t.Fatal("run not found")
	}
	ident := func(e ast.Expr, name string) bool {
		id, ok := e.(*ast.Ident)
		return ok && id.Name == name
	}
	wired := map[string]bool{}
	ast.Inspect(run.Body, func(n ast.Node) bool {
		branch, ok := n.(*ast.IfStmt)
		if !ok || branch.Init == nil {
			return true
		}
		init, ok := branch.Init.(*ast.AssignStmt)
		if !ok || len(init.Lhs) != 1 || len(init.Rhs) != 1 {
			return true
		}
		call, ok := init.Rhs[0].(*ast.CallExpr)
		if !ok || !ident(call.Fun, "effect") || len(call.Args) != 2 {
			return true
		}
		kind, ok := call.Args[0].(*ast.BasicLit)
		if !ok || (kind.Value != strconv.Quote("config") && kind.Value != strconv.Quote("pod")) {
			return true
		}
		errName, ok := init.Lhs[0].(*ast.Ident)
		if !ok || len(branch.Body.List) == 0 {
			t.Fatal("effect", kind.Value, "error not bound")
		}
		first, ok := branch.Body.List[0].(*ast.AssignStmt)
		if !ok || len(first.Lhs) != 1 || len(first.Rhs) != 1 || !ident(first.Lhs[0], "stage") {
			t.Fatal("effect", kind.Value, "stop does not refine its stage")
		}
		refine, ok := first.Rhs[0].(*ast.CallExpr)
		if !ok || !ident(refine.Fun, "refusedStage") || len(refine.Args) != 2 || !ident(refine.Args[0], "stage") || !ident(refine.Args[1], errName.Name) {
			t.Fatal("effect", kind.Value, "stop must be stage = refusedStage(stage, err)")
		}
		wired[kind.Value] = true
		return true
	})
	if !wired[strconv.Quote("config")] || !wired[strconv.Quote("pod")] {
		t.Fatal("config and pod effects must carry their refusal reason", wired)
	}
}
