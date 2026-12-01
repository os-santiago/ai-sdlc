package verificationflow

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
)

// runWithMailbox needs a signed verification chain, a database and a
// Kubernetes API with pod exec to reach its repository-tests stages, so its
// wiring is checked on the source instead (issues #882 and #889): the
// installation's summarize option, not a literal, reaches the pod plan and
// the recording decision, and a compareRuns error (a DecisionError refusal)
// is returned unchanged, so the deferred stop records it as
// "comparison-failed". The helpers themselves are tested in failure_test.go
// and diagnostic_test.go.
func TestRunWithMailboxWiresSummarizeAndForwardsTheDecision(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "controller.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var run *ast.FuncDecl
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "runWithMailbox" {
			run = fn
		}
	}
	if run == nil {
		t.Fatal("runWithMailbox not found")
	}
	isIdent := func(e ast.Expr, name string) bool {
		id, ok := e.(*ast.Ident)
		return ok && id.Name == name
	}
	calls := map[string]int{}
	forwarded := 0
	ast.Inspect(run.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			fun, ok := n.Fun.(*ast.Ident)
			if !ok {
				return true
			}
			switch fun.Name {
			case "testsPod":
				calls[fun.Name]++
				if len(n.Args) != 8 || !isIdent(n.Args[7], "summarize") {
					t.Error("testsPod must receive the summarize option as its last argument")
				}
			case "failureToRecord":
				calls[fun.Name]++
				if len(n.Args) == 0 || !isIdent(n.Args[0], "summarize") {
					t.Error("failureToRecord must receive the summarize option as its first argument")
				}
			}
		case *ast.BlockStmt:
			for i, stmt := range n.List {
				assign, ok := stmt.(*ast.AssignStmt)
				if !ok || len(assign.Rhs) != 1 || len(assign.Lhs) != 3 {
					continue
				}
				call, ok := assign.Rhs[0].(*ast.CallExpr)
				if !ok || !isIdent(call.Fun, "compareRuns") {
					continue
				}
				calls["compareRuns"]++
				errName, _ := assign.Lhs[2].(*ast.Ident)
				if errName == nil || i+1 == len(n.List) {
					t.Error("compareRuns' error must be checked right after the call")
					continue
				}
				check, ok := n.List[i+1].(*ast.IfStmt)
				if !ok || check.Init != nil || len(check.Body.List) != 1 {
					t.Error("compareRuns' error must be checked right after the call")
					continue
				}
				cond, ok := check.Cond.(*ast.BinaryExpr)
				ret, isReturn := check.Body.List[0].(*ast.ReturnStmt)
				if ok && cond.Op == token.NEQ && isIdent(cond.X, errName.Name) && isIdent(cond.Y, "nil") &&
					isReturn && len(ret.Results) == 2 && isIdent(ret.Results[1], errName.Name) {
					forwarded++
				} else {
					t.Error("compareRuns' error must be returned unchanged")
				}
			}
		}
		return true
	})
	if calls["testsPod"] != 1 || calls["failureToRecord"] != 1 || calls["compareRuns"] != 1 || forwarded != 1 {
		t.Fatalf("calls %v, forwarded %d", calls, forwarded)
	}
}

// End to end through the decision the controller wires: a candidate failure
// that compareRuns returns, forwarded unchanged and stopped under the live
// claim, records its summary only with the option on.
func TestCandidateFailureFromCompareRunsRecordsItsSummaryOnlyWithTheOption(t *testing.T) {
	summary := &repositorytests.FailureSummary{FailingTests: []string{"io.V.VillainTest.testHello"}, CompilerErrors: []repositorytests.SourceLocation{}}
	lines := map[string]repositorytests.Run{repositorytests.RunBaseline: {ExitCode: 0}, repositorytests.RunCross: {ExitCode: 1}, repositorytests.RunCandidate: {ExitCode: 1, Failure: summary}}
	collect := func(run string) ([]repositorytests.Run, []byte, error) {
		return []repositorytests.Run{lines[run]}, lines[run].Encode(), nil
	}
	_, _, err := compareRuns(project.Verification{Repeat: 1, TestGlobs: []string{"src/test/**"}}, []repositorytests.Change{{Path: "src/test/A.java"}}, collect,
		func() error { return nil }, func(string) {})
	var refused DecisionError
	if !errors.As(err, &refused) {
		t.Fatal("not refused", err)
	}
	r := failureRecordFixture()
	if _, ok := failureToRecord(false, "comparison-failed", refused, r.VerificationID, r.PayloadDigest, r.CandidateTreeSHA256); ok {
		t.Fatal("recorded with the option off")
	}
	raw, ok := failureToRecord(true, "comparison-failed", refused, r.VerificationID, r.PayloadDigest, r.CandidateTreeSHA256)
	if !ok {
		t.Fatal("not recorded with the option on")
	}
	got, err := ParseFailureRecord(raw, r.VerificationID, r.PayloadDigest)
	if err != nil || got.Summary.FailingTests[0] != summary.FailingTests[0] || got.CandidateResultSHA256 != authority.Digest(lines[repositorytests.RunCandidate].Encode()) {
		t.Fatal(got, err)
	}
}
