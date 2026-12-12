package verificationflow

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"
)

// funcDecl parses file and returns its function name.
func funcDecl(t *testing.T, file, name string) *ast.FuncDecl {
	t.Helper()
	parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range parsed.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == name {
			return fn
		}
	}
	t.Fatal(name, "not found")
	return nil
}

func calls(e ast.Expr, name string) (*ast.CallExpr, bool) {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return nil, false
	}
	id, ok := call.Fun.(*ast.Ident)
	return call, ok && id.Name == name
}

func assignsString(s ast.Stmt, name, value string) bool {
	a, ok := s.(*ast.AssignStmt)
	if !ok || len(a.Lhs) != 1 || len(a.Rhs) != 1 {
		return false
	}
	id, ok := a.Lhs[0].(*ast.Ident)
	lit, isLit := a.Rhs[0].(*ast.BasicLit)
	return ok && isLit && id.Name == name && lit.Value == strconv.Quote(value)
}

// The repository-tests creates are bounded by the claim (createEffect), and
// that path renews the claim only while waiting, so the claim is renewed
// right before its first create (issue #1188): the statements just before
// the config create must be `if renew() != nil { stage = "runs-renew";
// return ... }` and `stage = "config"`. runWithMailbox needs a cluster to
// run, so the wiring is checked on the source, as in
// controller_wiring_test.go.
func TestRepositoryTestsCreatesRenewTheClaimFirst(t *testing.T) {
	run := funcDecl(t, "controller.go", "runWithMailbox")
	found := false
	ast.Inspect(run.Body, func(n ast.Node) bool {
		block, ok := n.(*ast.BlockStmt)
		if !ok {
			return true
		}
		for i, s := range block.List {
			create, ok := s.(*ast.IfStmt)
			if !ok || create.Init == nil {
				continue
			}
			init, ok := create.Init.(*ast.AssignStmt)
			if !ok || len(init.Rhs) != 1 {
				continue
			}
			call, ok := calls(init.Rhs[0], "create")
			if !ok || len(call.Args) != 2 {
				continue
			}
			if kind, ok := call.Args[0].(*ast.BasicLit); !ok || kind.Value != strconv.Quote("config") {
				continue
			}
			// Only the repository-tests config create reads testRuns.
			usesTests := false
			ast.Inspect(call.Args[1], func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && id.Name == "testRuns" {
					usesTests = true
				}
				return true
			})
			if !usesTests {
				continue
			}
			found = true
			if i < 2 || !assignsString(block.List[i-1], "stage", "config") {
				t.Fatal("the repository-tests config create must follow `stage = \"config\"`")
			}
			renew, ok := block.List[i-2].(*ast.IfStmt)
			if !ok || renew.Init != nil {
				t.Fatal("the repository-tests creates must renew the claim first")
			}
			cond, ok := renew.Cond.(*ast.BinaryExpr)
			if !ok || cond.Op != token.NEQ {
				t.Fatal("renew guard")
			}
			if _, ok := calls(cond.X, "renew"); !ok {
				t.Fatal("the repository-tests creates must renew the claim first")
			}
			if len(renew.Body.List) != 2 || !assignsString(renew.Body.List[0], "stage", "runs-renew") {
				t.Fatal("a failed renewal must stop as runs-renew")
			}
			if _, ok := renew.Body.List[1].(*ast.ReturnStmt); !ok {
				t.Fatal("a failed renewal must stop")
			}
		}
		return true
	})
	if !found {
		t.Fatal("repository-tests config create not found")
	}
}
