package verificationflow

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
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
// "comparison-failed". The summarize parameter is never assigned, shadowed
// or addressed in the body, so the name carries the option's value; and the
// deferred stop turns a DecisionError under the live claim into
// "comparison-failed" (from "uncertain") and gives failureToRecord that
// reason and refusal. The helpers themselves are tested in failure_test.go,
// diagnostic_test.go and stop_decision_test.go.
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
	var param *ast.Field
	for _, field := range run.Type.Params.List {
		for _, name := range field.Names {
			if name.Name == "summarize" {
				param = field
			}
		}
	}
	if param == nil {
		t.Fatal("runWithMailbox has no summarize parameter")
	}
	isString := func(e ast.Expr, value string) bool {
		lit, ok := e.(*ast.BasicLit)
		return ok && lit.Kind == token.STRING && lit.Value == strconv.Quote(value)
	}
	calls := map[string]int{}
	forwarded, stopped, uncertain := 0, 0, 0
	ast.Inspect(run.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident:
			if n.Name == "summarize" && (n.Obj == nil || n.Obj.Decl != param) {
				t.Error("summarize must be the parameter, not a shadowing variable")
			}
		case *ast.UnaryExpr:
			if n.Op == token.AND && isIdent(n.X, "summarize") {
				t.Error("summarize must not be addressed")
			}
		case *ast.AssignStmt:
			for _, lhs := range n.Lhs {
				if isIdent(lhs, "summarize") {
					t.Error("summarize must not be assigned")
				}
			}
			if n.Tok == token.DEFINE && len(n.Lhs) == 1 && isIdent(n.Lhs[0], "reason") && len(n.Rhs) == 1 && isString(n.Rhs[0], "uncertain") {
				uncertain++
			}
		case *ast.IfStmt:
			// if errors.As(err, &refused) && <claim check> { reason = "comparison-failed" }
			cond, ok := n.Cond.(*ast.BinaryExpr)
			if !ok || cond.Op != token.LAND || len(n.Body.List) != 1 {
				return true
			}
			as, ok := cond.X.(*ast.CallExpr)
			if !ok || len(as.Args) != 2 {
				return true
			}
			sel, ok := as.Fun.(*ast.SelectorExpr)
			target, isAddress := as.Args[1].(*ast.UnaryExpr)
			if !ok || !isIdent(sel.X, "errors") || sel.Sel.Name != "As" || !isIdent(as.Args[0], "err") || !isAddress || target.Op != token.AND || !isIdent(target.X, "refused") {
				return true
			}
			set, ok := n.Body.List[0].(*ast.AssignStmt)
			if ok && set.Tok == token.ASSIGN && len(set.Lhs) == 1 && isIdent(set.Lhs[0], "reason") && isString(set.Rhs[0], "comparison-failed") {
				stopped++
				// An infrastructure decision (issue #1082) is no refusal.
				infrastructure := false
				ast.Inspect(cond.Y, func(m ast.Node) bool {
					if call, ok := m.(*ast.CallExpr); ok {
						if sel, ok := call.Fun.(*ast.SelectorExpr); ok && isIdent(sel.X, "refused") && sel.Sel.Name == "Infrastructure" {
							infrastructure = true
						}
					}
					return true
				})
				if !infrastructure {
					t.Error("an infrastructure decision must not set the reason to comparison-failed")
				}
			} else {
				t.Error("a DecisionError must set the reason to comparison-failed")
			}
		case *ast.CallExpr:
			fun, ok := n.Fun.(*ast.Ident)
			if !ok {
				return true
			}
			switch fun.Name {
			case "testsPod":
				calls[fun.Name]++
				if len(n.Args) != 9 || !isIdent(n.Args[8], "summarize") || !isIdent(n.Args[4], "cache") || !isIdent(n.Args[5], "overlay") {
					t.Error("testsPod must receive the base cache, the candidate overlay and, as its last argument, the summarize option")
				}
			case "failureToRecord":
				calls[fun.Name]++
				if len(n.Args) != 7 || !isIdent(n.Args[0], "summarize") || !isIdent(n.Args[1], "repairable") || !isIdent(n.Args[2], "reason") || !isIdent(n.Args[3], "refused") {
					t.Error("failureToRecord must receive the summarize and repairable options, the stop reason and the refusal")
				}
			}
		case *ast.BlockStmt:
			for i, stmt := range n.List {
				assign, ok := stmt.(*ast.AssignStmt)
				if !ok || len(assign.Rhs) != 1 || len(assign.Lhs) != 3 {
					continue
				}
				call, ok := assign.Rhs[0].(*ast.CallExpr)
				if !ok || !isIdent(call.Fun, "compareRunsWith") {
					continue
				}
				calls["compareRuns"]++
				// The installation's verification policy and whether the
				// candidate mounted an overlay decide (DecideWith).
				if len(call.Args) != 7 || !isIdent(call.Args[2], "policy") {
					t.Error("compareRunsWith must receive the installation's verification policy")
				} else if mounted, ok := call.Args[3].(*ast.BinaryExpr); !ok || mounted.Op != token.NEQ || !isIdent(mounted.X, "overlay") {
					t.Error(`compareRunsWith must receive overlay != ""`)
				}
				errName, _ := assign.Lhs[2].(*ast.Ident)
				if errName == nil || i+1 == len(n.List) {
					t.Error("compareRuns' error must be checked right after the call")
					continue
				}
				next := i + 1
				// Issue #1102: the only step allowed in between is the
				// reviewer's confirmation of an already-satisfied refusal,
				// gated on verification repair, which may only replace the
				// error with the one reviewAlreadySatisfied returns.
				if review, ok := n.List[next].(*ast.IfStmt); ok && review.Init != nil && next+1 < len(n.List) {
					init, _ := review.Init.(*ast.AssignStmt)
					var gate *ast.CallExpr
					if init != nil && len(init.Rhs) == 1 {
						gate, _ = init.Rhs[0].(*ast.CallExpr)
					}
					if gate == nil || !isIdent(gate.Fun, "alreadySatisfiedRefusal") || len(gate.Args) != 1 || !isIdent(gate.Args[0], errName.Name) {
						t.Error("only the already-satisfied review may follow compareRuns")
						continue
					}
					gated := false
					ast.Inspect(review.Cond, func(m ast.Node) bool {
						if id, ok := m.(*ast.Ident); ok && id.Name == "repairable" {
							gated = true
						}
						return true
					})
					if !gated {
						t.Error("the already-satisfied review must apply only with verification repair")
					}
					last, _ := review.Body.List[len(review.Body.List)-1].(*ast.AssignStmt)
					var reviewed *ast.CallExpr
					if last != nil && len(last.Lhs) == 1 && isIdent(last.Lhs[0], errName.Name) && len(last.Rhs) == 1 {
						reviewed, _ = last.Rhs[0].(*ast.CallExpr)
					}
					if reviewed == nil || !isIdent(reviewed.Fun, "reviewAlreadySatisfied") {
						t.Error("the already-satisfied review must end by replacing the error with its outcome")
					}
					next++
				}
				check, ok := n.List[next].(*ast.IfStmt)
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
	if calls["testsPod"] != 1 || calls["failureToRecord"] != 1 || calls["compareRuns"] != 1 || forwarded != 1 || stopped != 1 || uncertain != 1 {
		t.Fatalf("calls %v, forwarded %d, refusal reasons %d, uncertain defaults %d", calls, forwarded, stopped, uncertain)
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
	if _, ok := failureToRecord(false, false, "comparison-failed", refused, r.VerificationID, r.PayloadDigest, r.CandidateTreeSHA256); ok {
		t.Fatal("recorded with the option off")
	}
	raw, ok := failureToRecord(true, false, "comparison-failed", refused, r.VerificationID, r.PayloadDigest, r.CandidateTreeSHA256)
	if !ok {
		t.Fatal("not recorded with the option on")
	}
	got, err := ParseFailureRecord(raw, r.VerificationID, r.PayloadDigest)
	if err != nil || got.Summary.FailingTests[0] != summary.FailingTests[0] || got.CandidateResultSHA256 != authority.Digest(lines[repositorytests.RunCandidate].Encode()) {
		t.Fatal(got, err)
	}
}

// The overlay resolution is wired before the runs are planned: its result is
// the overlay testsPod receives, it is bounded by overlayBudget with the
// installation's settings, and it is fenced and renews the claim (#1042).
func TestRunWithMailboxResolvesTheOverlayBeforeThePlan(t *testing.T) {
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
	resolved, planned := token.NoPos, token.NoPos
	ast.Inspect(run.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			if len(n.Rhs) != 1 || len(n.Lhs) != 1 {
				return true
			}
			call, ok := n.Rhs[0].(*ast.CallExpr)
			if !ok || !isIdent(call.Fun, "resolveDependencyOverlay") {
				return true
			}
			budget, ok := call.Args[3].(*ast.CallExpr)
			if n.Tok != token.ASSIGN || !isIdent(n.Lhs[0], "overlay") || len(call.Args) != 6 || !isIdent(call.Args[1], "client") || !isIdent(call.Args[2], "request") ||
				!ok || !isIdent(budget.Fun, "overlayBudget") || !isIdent(budget.Args[0], "overlays") || !isIdent(call.Args[4], "fence") || !isIdent(call.Args[5], "renew") {
				t.Error("resolveDependencyOverlay must assign overlay, bounded by overlayBudget(overlays, ...), fenced and renewing")
			}
			if resolved != token.NoPos {
				t.Error("resolveDependencyOverlay called twice")
			}
			resolved = n.Pos()
		case *ast.CallExpr:
			if isIdent(n.Fun, "overlayRequest") && (len(n.Args) != 3 || !isIdent(n.Args[0], "overlays")) {
				t.Error("overlayRequest must receive the installation's overlays option")
			}
			if isIdent(n.Fun, "testsPod") {
				planned = n.Pos()
			}
		}
		return true
	})
	if resolved == token.NoPos || planned == token.NoPos || resolved > planned {
		t.Fatal("the overlay must be resolved before the runs are planned", resolved, planned)
	}
}

// The automated cache fill is wired where a missing sealed cache would stop
// the verification (#1057): only on dependencies-unavailable, with the
// installation's caches option, the verification's pinned source revision
// and repository, bounded by cacheBudget, fenced and renewing, and before
// the runs are planned, so a sealed cache in time becomes the cache testsPod
// receives.
func TestRunWithMailboxFillsTheMissingCacheBeforeThePlan(t *testing.T) {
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
	isSelector := func(e ast.Expr, x, sel string) bool {
		s, ok := e.(*ast.SelectorExpr)
		return ok && isIdent(s.X, x) && s.Sel.Name == sel
	}
	filled, planned := token.NoPos, token.NoPos
	ast.Inspect(run.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.IfStmt:
			cond, ok := n.Cond.(*ast.BinaryExpr)
			if !ok || cond.Op != token.EQL || !isIdent(cond.X, "e") || !isIdent(cond.Y, "stopDependencyUnavailable") {
				return true
			}
			ast.Inspect(n.Body, func(inner ast.Node) bool {
				call, ok := inner.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch {
				case isIdent(call.Fun, "cacheRequest"):
					if len(call.Args) != 6 || !isIdent(call.Args[0], "caches") || !isIdent(call.Args[1], "m") ||
						!isSelector(call.Args[4], "c", "Repository") || !isSelector(call.Args[5], "c", "SourceSHA") {
						t.Error("cacheRequest must receive the caches option, the bound manifest, the repository and the pinned source revision")
					}
				case isIdent(call.Fun, "fillDependencyCache"):
					budget, ok := call.Args[3].(*ast.CallExpr)
					if len(call.Args) != 6 || !isIdent(call.Args[1], "client") || !isIdent(call.Args[2], "request") || !ok ||
						!isIdent(budget.Fun, "cacheBudget") || !isIdent(budget.Args[0], "caches") || !isIdent(call.Args[4], "fence") || !isIdent(call.Args[5], "renew") {
						t.Error("fillDependencyCache must be bounded by cacheBudget(caches, ...), fenced and renewing")
					}
					if filled != token.NoPos {
						t.Error("fillDependencyCache called twice")
					}
					filled = call.Pos()
				}
				return true
			})
		case *ast.CallExpr:
			if isIdent(n.Fun, "testsPod") {
				planned = n.Pos()
			}
		}
		return true
	})
	if filled == token.NoPos || planned == token.NoPos || filled > planned {
		t.Fatal("the missing cache must be filled, on dependencies-unavailable only, before the runs are planned", filled, planned)
	}
}
