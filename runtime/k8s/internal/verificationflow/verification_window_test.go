package verificationflow

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
)

// Issue #1852: runs still going when the command's window is about to end
// stop as verification-window, an infrastructure outcome recorded on the
// uncertain stop with its decision, never as runs-context or a refusal.
func TestRunsBoundNamesTheWindow(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	for name, c := range map[string]struct {
		deadline, window time.Time
		want             string
	}{
		"both ahead":                  {now.Add(time.Minute), now.Add(time.Minute), ""},
		"at the deadline":             {now, now.Add(time.Minute), ""},
		"past the run budget":         {now.Add(-time.Millisecond), now.Add(time.Minute), "runs-deadline"},
		"run budget first":            {now.Add(-time.Millisecond), now.Add(-time.Millisecond), "runs-deadline"},
		"at the window end":           {now.Add(time.Minute), now, verificationWindowStage},
		"past the window end":         {now.Add(time.Minute), now.Add(-time.Second), verificationWindowStage},
		"just before the window ends": {now.Add(time.Minute), now.Add(time.Millisecond), ""},
	} {
		stage, err := runsBound(now, c.deadline, c.window)
		if stage != c.want || (err == nil) != (c.want == "") {
			t.Fatal(name, stage, err)
		}
		if err != nil && DiagnosticStage(err) != c.want {
			t.Fatal(name, "diagnostic", DiagnosticStage(err))
		}
	}
	if verificationWindowStage != "verification-window" || repositorytests.VerificationWindow != "verification-window" {
		t.Fatal("stop name")
	}
}

func TestWindowStopIsAnInfrastructureStop(t *testing.T) {
	err := windowStop()
	refused, ok := err.(DecisionError)
	if !ok || !refused.Infrastructure() || refused.AlreadySatisfied() || refusalReason(refused.Reason) {
		t.Fatal("window stop is not an infrastructure stop", err)
	}
	// Recorded on the uncertain stop with its decision, never as a refusal.
	if stopDecision("uncertain", refused) != "verification-window" || stopDecision("comparison-failed", refused) != "" {
		t.Fatal("window stop decision")
	}
	// No failure record, so no repair.
	if _, ok := failureToRecord(true, true, "uncertain", refused, "verification-x", "digest", "tree"); ok {
		t.Fatal("window stop recorded a failure")
	}
	if got := DiagnosticStage(err); got != "verification-window" {
		t.Fatal("diagnostic", got)
	}
	if got := DiagnosticStage(cleanupAfter{cause: ControllerError{"cleanup"}, stage: verificationWindowStage}); got != "cleanup-after-verification-window" {
		t.Fatal("stage lost after a failed cleanup", got)
	}
	// The stop leaves room to clean up (30 s) and record the stop (3 s)
	// while the request is live, plus a poll tick and clock skew.
	if verificationWindowStopMargin != 60*time.Second {
		t.Fatal("margin", verificationWindowStopMargin)
	}
}

// The run-phase context's own deadline (the command's expiry) names the
// window; the caller's cancellation or deadline (a shutdown) stays
// runs-context.
func TestRunsContextStopTellsTheWindowFromTheCaller(t *testing.T) {
	expired := func(parent context.Context) context.Context {
		ctx, cancel := context.WithDeadline(parent, time.Now().Add(-time.Second))
		t.Cleanup(cancel)
		return ctx
	}
	if stage, err := runsContextStop(context.Background(), expired(context.Background())); stage != verificationWindowStage || DiagnosticStage(err) != "verification-window" {
		t.Fatal("window", stage, err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if stage, err := runsContextStop(cancelled, expired(cancelled)); stage != "runs-context" || DiagnosticStage(err) != "runs-context" {
		t.Fatal("shutdown", stage, err)
	}
	ended := expired(context.Background())
	if stage, _ := runsContextStop(ended, expired(ended)); stage != "runs-context" {
		t.Fatal("caller deadline", stage)
	}
	child, stop := context.WithCancel(context.Background())
	stop()
	if stage, _ := runsContextStop(context.Background(), child); stage != "runs-context" {
		t.Fatal("cancelled run context", stage)
	}
}

// runWithMailbox reaches its run loop only with a signed chain, a database
// and a Kubernetes API with pod exec, so its wiring is checked on the source
// (as in controller_wiring_test.go): the loop's window is the command's
// expiry less the margin, runsBound is consulted with it on every pass and
// its stop returned, and the context branch returns runsContextStop's stop.
func TestRunLoopWiresTheWindow(t *testing.T) {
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
	ident := func(e ast.Expr, name string) bool {
		id, ok := e.(*ast.Ident)
		return ok && id.Name == name
	}
	call := func(e ast.Expr, name string) (*ast.CallExpr, bool) {
		c, ok := e.(*ast.CallExpr)
		if !ok {
			return nil, false
		}
		if ident(c.Fun, name) {
			return c, true
		}
		if s, ok := c.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == name {
			return c, true
		}
		return nil, false
	}
	window, bound, contextStop := false, false, false
	ast.Inspect(run.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			// window := time.UnixMilli(c.ExpiresAt).Add(-verificationWindowStopMargin)
			if len(n.Lhs) == 1 && ident(n.Lhs[0], "window") && len(n.Rhs) == 1 {
				if add, ok := call(n.Rhs[0], "Add"); ok && len(add.Args) == 1 {
					neg, ok := add.Args[0].(*ast.UnaryExpr)
					base, isCall := add.Fun.(*ast.SelectorExpr).X.(*ast.CallExpr)
					if ok && neg.Op == token.SUB && ident(neg.X, "verificationWindowStopMargin") && isCall && len(base.Args) == 1 {
						if sel, ok := base.Args[0].(*ast.SelectorExpr); ok && ident(sel.X, "c") && sel.Sel.Name == "ExpiresAt" {
							window = true
						}
					}
				}
			}
			// next, e := runsContextStop(parent, ctx)
			if len(n.Rhs) == 1 {
				if c, ok := call(n.Rhs[0], "runsContextStop"); ok && len(c.Args) == 2 && ident(c.Args[0], "parent") && ident(c.Args[1], "ctx") {
					contextStop = true
				}
			}
		case *ast.IfStmt:
			// if next, e := runsBound(time.Now(), deadline, window); e != nil { stage = next; return proof, e }
			init, ok := n.Init.(*ast.AssignStmt)
			if !ok || len(init.Rhs) != 1 {
				return true
			}
			c, ok := call(init.Rhs[0], "runsBound")
			if !ok || len(c.Args) != 3 || !ident(c.Args[1], "deadline") || !ident(c.Args[2], "window") {
				return true
			}
			if len(n.Body.List) != 2 {
				return true
			}
			ret, ok := n.Body.List[1].(*ast.ReturnStmt)
			if ok && len(ret.Results) == 2 && ident(ret.Results[1], "e") {
				bound = true
			}
		}
		return true
	})
	if !window || !bound || !contextStop {
		t.Fatal("run loop window wiring", window, bound, contextStop)
	}
}

// Every evidence wait in the runs' loop is bounded by the window, and a
// no-wait limit stays no-wait; a step that failed at or after the window's
// end names the window, before it its own stage.
func TestLoopStepsAreBoundedByTheWindow(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	window := now.Add(time.Minute)
	if got := windowBound(time.Time{}, window); !got.Equal(window) {
		t.Fatal("claim-bound wait not cut at the window", got)
	}
	if got := windowBound(now, window); !got.Equal(now) {
		t.Fatal("no-wait limit widened", got)
	}
	if got := windowBound(now.Add(time.Hour), window); !got.Equal(window) {
		t.Fatal("later limit not cut at the window", got)
	}
	if stage, err := windowOr(now, window, "runs-renew"); stage != "runs-renew" || DiagnosticStage(err) != "runs-renew" {
		t.Fatal("step before the window", stage, err)
	}
	for _, at := range []time.Time{window, window.Add(time.Second)} {
		if stage, err := windowOr(at, window, "candidate-import-fence"); stage != verificationWindowStage || DiagnosticStage(err) != "verification-window" {
			t.Fatal("step at the window", stage, err)
		}
	}
}

// What the window guarantees the runs (the auditor's boundary, issue
// #1852): the verification command lives at most verification.MaxCommandAge
// from the handoff, the runs stop verificationWindowStopMargin before it,
// and the pods start only after the source fetch, the dependency cache and
// overlay and the creates (prep). The candidate pod's worst-case deadline
// (project.RunOverheadSeconds of pulls, import wait and margin, plus
// repeat x timeoutSeconds) therefore fits only when it is at most
// MaxCommandAge - margin - prep: repeat x timeoutSeconds <= 1,140 s - prep
// without services or analysis. 600 x 2 (1,200 s of test time, a 1,800 s
// deadline) is NOT guaranteed: it fits only when the pulls and import wait
// actually take less than their 540 s allowance, by at least prep + the
// 60 s pod margin it does not use. Budgets above that stop as
// verification-window, a named infrastructure stop.
func TestVerificationLifetimeBoundsTheGuaranteedTestTime(t *testing.T) {
	runsAt := func(prep int) int {
		return int((verification.MaxCommandAge-verificationWindowStopMargin)/time.Second) - prep
	}
	guaranteedTestSeconds := func(prep int) int { return runsAt(prep) - project.RunOverheadSeconds }
	if runsAt(0) != 1740 || guaranteedTestSeconds(0) != 1140 || guaranteedTestSeconds(120) != 1020 {
		t.Fatal("guaranteed bound", runsAt(0), guaranteedTestSeconds(0))
	}
	for _, c := range []struct {
		timeout, repeat int
		fits            bool
	}{{600, 1, true}, {570, 2, true}, {300, 3, true}, {380, 3, true}, {600, 2, false}, {400, 3, false}, {600, 3, false}} {
		v := project.Verification{TimeoutSeconds: c.timeout, Repeat: c.repeat}
		deadline := repositorytests.DeadlineSeconds(repositorytests.RunCandidate, v)
		if (deadline <= runsAt(0)) != c.fits {
			t.Fatal("guaranteed fit", c.timeout, c.repeat, deadline)
		}
	}
	// 600 x 2 needs its pulls and import wait to use at most this much of
	// their allowance, with no preparation at all.
	v := project.Verification{TimeoutSeconds: 600, Repeat: 2}
	if slack := runsAt(0) - v.Repeat*v.TimeoutSeconds - repositorytests.MarginSeconds; slack != 480 {
		t.Fatal("600 x 2 pull and import allowance", slack)
	}
}
