package verificationflow

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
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
		// Both past at this poll: the limit that expired first names the
		// stop, and a tie goes to runs-deadline.
		"both past, window first":      {now.Add(-time.Second), now.Add(-2 * time.Second), verificationWindowStage},
		"both past, deadline first":    {now.Add(-2 * time.Second), now.Add(-time.Second), "runs-deadline"},
		"both past, equal":             {now.Add(-time.Second), now.Add(-time.Second), "runs-deadline"},
		"window at now, deadline past": {now.Add(-time.Millisecond), now, "runs-deadline"},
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
// expiry less the margin, runsBound is consulted with it first on every pass
// and again right before each import, its stop returned, and the context
// branch returns runsContextStop's stop.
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
	// boundStop is `if next, e := runsBound(time.Now(), deadline, window);
	// e != nil { stage = next; return proof, e }`.
	boundStop := func(s ast.Stmt) bool {
		n, ok := s.(*ast.IfStmt)
		if !ok {
			return false
		}
		init, ok := n.Init.(*ast.AssignStmt)
		if !ok || len(init.Lhs) != 2 || !ident(init.Lhs[0], "next") || !ident(init.Lhs[1], "e") || len(init.Rhs) != 1 {
			return false
		}
		c, ok := call(init.Rhs[0], "runsBound")
		if !ok || len(c.Args) != 3 || !ident(c.Args[1], "deadline") || !ident(c.Args[2], "window") {
			return false
		}
		if now, ok := call(c.Args[0], "Now"); !ok || len(now.Args) != 0 {
			return false
		}
		cond, ok := n.Cond.(*ast.BinaryExpr)
		if !ok || cond.Op != token.NEQ || !ident(cond.X, "e") || !ident(cond.Y, "nil") || len(n.Body.List) != 2 || n.Else != nil {
			return false
		}
		set, ok := n.Body.List[0].(*ast.AssignStmt)
		if !ok || len(set.Lhs) != 1 || !ident(set.Lhs[0], "stage") || len(set.Rhs) != 1 || !ident(set.Rhs[0], "next") {
			return false
		}
		return returnsProofE(n.Body.List[1])
	}
	importCall := func(s ast.Stmt) bool {
		n, ok := s.(*ast.IfStmt)
		if !ok {
			return false
		}
		init, ok := n.Init.(*ast.AssignStmt)
		if !ok || len(init.Rhs) != 1 {
			return false
		}
		c, ok := call(init.Rhs[0], "Import")
		return ok && len(c.Args) == 2
	}
	window, loopTop, beforeImport, contextStop := false, false, false, false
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
		case *ast.ForStmt:
			// for len(finished) < len(testRuns) { runsBound stop first; ... }
			cond, ok := n.Cond.(*ast.BinaryExpr)
			if !ok || cond.Op != token.LSS {
				return true
			}
			if l, ok := call(cond.X, "len"); !ok || len(l.Args) != 1 || !ident(l.Args[0], "finished") {
				return true
			}
			if len(n.Body.List) > 0 && boundStop(n.Body.List[0]) {
				loopTop = true
			}
		case *ast.CaseClause:
			// The import is preceded, in the same case, by a runsBound stop.
			for i, s := range n.Body {
				if importCall(s) && i > 0 && boundStop(n.Body[i-1]) {
					beforeImport = true
				}
			}
		case *ast.CommClause:
			// case <-ctx.Done(): next, e := runsContextStop(parent, ctx); stage = next; return proof, e
			recv, ok := n.Comm.(*ast.ExprStmt)
			if !ok {
				return true
			}
			u, ok := recv.X.(*ast.UnaryExpr)
			if !ok || u.Op != token.ARROW {
				return true
			}
			done, ok := call(u.X, "Done")
			if !ok || len(done.Args) != 0 || !ident(done.Fun.(*ast.SelectorExpr).X, "ctx") || len(n.Body) != 3 {
				return true
			}
			assign, ok := n.Body[0].(*ast.AssignStmt)
			if !ok || len(assign.Lhs) != 2 || !ident(assign.Lhs[1], "e") || len(assign.Rhs) != 1 {
				return true
			}
			c, ok := call(assign.Rhs[0], "runsContextStop")
			if ok && len(c.Args) == 2 && ident(c.Args[0], "parent") && ident(c.Args[1], "ctx") && returnsProofE(n.Body[2]) {
				contextStop = true
			}
		}
		return true
	})
	if !window || !loopTop || !beforeImport || !contextStop {
		t.Fatal("run loop window wiring", window, loopTop, beforeImport, contextStop)
	}
}

// returnsProofE reports whether s is `return proof, e`.
func returnsProofE(s ast.Stmt) bool {
	ret, ok := s.(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 2 {
		return false
	}
	a, okA := ret.Results[0].(*ast.Ident)
	b, okB := ret.Results[1].(*ast.Ident)
	return okA && okB && a.Name == "proof" && b.Name == "e"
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
	// Only the window's own refusal of an evidence wait names the window.
	if stage, err := windowOr(fenceLimitReached{at: window}, window, "candidate-import-fence"); stage != verificationWindowStage || DiagnosticStage(err) != "verification-window" {
		t.Fatal("window refusal", stage, err)
	}
	for name, c := range map[string]struct {
		e    error
		want string
	}{
		// Issue #1861: a refusal that carries its cause names it.
		"no-wait limit":  {fenceLimitReached{at: now}, "runs-renew-no-wait-stale"},
		"claim bound":    {renewalStop{renewClaimBoundStale}, "runs-renew-claim-bound-stale"},
		"changed proof":  {renewalStop{renewProofChanged}, "runs-renew-proof-changed"},
		"lost claim":     {renewalStop{renewClaimLost}, "runs-renew-claim-lost"},
		"untyped stale":  {evidenceStale{wait: time.Minute}, "runs-renew"},
		"failed renewal": {context.DeadlineExceeded, "runs-renew"},
	} {
		if stage, err := windowOr(c.e, window, "runs-renew"); stage != c.want || DiagnosticStage(err) != c.want {
			t.Fatal(name, stage, err)
		}
	}
}

// Issue #1852 review: an evidence wait the window refused (less than
// evidenceClaimReserve and one evidenceRetry pause left before it) names
// verification-window even before the window itself ends; one the claim's
// bound refused, or an authority failure, stays runs-renew, even after the
// window has ended.
func TestFenceWaitTellsTheWindowFromTheClaim(t *testing.T) {
	checks := 0
	stale := staleProofs(time.Hour, -1, nil, &checks)
	// The window ends 10 s from now, inside the reserve; the claim is far.
	window := time.Now().Add(10 * time.Second)
	_, e := fenceWait(context.Background(), windowBound(time.Time{}, window), farClaim, stale)
	if stage, _ := windowOr(e, window, "runs-renew"); stage != verificationWindowStage || checks != 1 || !time.Now().Before(window) {
		t.Fatal("window refusal", stage, e, checks)
	}
	// The claim ends 10 s from now, inside the reserve; the window is far.
	checks = 0
	claimEnd := time.Now().Add(10 * time.Second)
	window = time.Now().Add(time.Hour)
	_, e = fenceWait(context.Background(), windowBound(time.Time{}, window), func() time.Time { return claimEnd }, stale)
	if stage, _ := windowOr(e, window, "runs-renew"); stage != "runs-renew" || checks != 1 || !errors.As(e, new(evidenceStale)) {
		t.Fatal("claim refusal", stage, e, checks)
	}
	// A no-wait limit before the window (runs not all imported) refuses at
	// once under the step's own stage.
	checks = 0
	_, e = fenceWait(context.Background(), windowBound(time.Now(), window), farClaim, stale)
	if stage, _ := windowOr(e, window, "candidate-import-fence"); stage != "candidate-import-fence-no-wait-stale" || checks != 1 {
		t.Fatal("no-wait refusal", stage, e, checks)
	}
	// After the window: a changed proof is an authority stop, not the window.
	window = time.Now().Add(-time.Second)
	_, e = fenceWait(context.Background(), windowBound(time.Time{}, window), farClaim, func() (verification.Command, error) {
		return verification.Command{}, verification.ErrVerification
	})
	if stage, _ := windowOr(e, window, "runs-renew"); stage != "runs-renew" || !errors.Is(e, verification.ErrVerification) {
		t.Fatal("authority failure after the window", stage, e)
	}
	// A stale refusal whose own bound ends first is no limit refusal.
	checks = 0
	_, e = fenceWait(context.Background(), time.Now().Add(time.Hour), farClaim, staleProofs(time.Millisecond, -1, nil, &checks))
	if errors.As(e, new(fenceLimitReached)) || !errors.As(e, new(evidenceStale)) {
		t.Fatal("own bound", e)
	}
	// Fresh evidence passes whatever the limit.
	checks = 0
	if c, e := fenceWait(context.Background(), window, farClaim, staleProofs(time.Hour, 0, nil, &checks)); e != nil || c.CandidateID != "current" {
		t.Fatal("fresh", c, e)
	}
}

// awaitFreshProof marks a refusal its claimUntil bound ended, and only that.
func TestAwaitFreshProofMarksTheLimitRefusal(t *testing.T) {
	checks := 0
	near := func() time.Time { return time.Now().Add(10 * time.Second) }
	_, e := awaitFreshProof(context.Background(), near, staleProofs(time.Hour, -1, nil, &checks))
	if !errors.As(e, new(evidenceWaitLimited)) || !errors.As(e, new(evidenceStale)) || !errors.Is(e, store.ErrObservationUnavailable) {
		t.Fatal("limit refusal", e)
	}
	// The refusal's own bound ends first: no mark.
	_, e = awaitFreshProof(context.Background(), farClaim, staleProofs(time.Millisecond, -1, nil, &checks))
	if errors.As(e, new(evidenceWaitLimited)) || !errors.As(e, new(evidenceStale)) {
		t.Fatal("own bound refusal", e)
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
	// The bound above assumes the handoff leaves the whole 1,800 s. In
	// general the runs get min(MaxCommandAge, expiry - handoff) - margin -
	// prep. With the longest generation budget and a toolchain the window is
	// capped (execution.MaxCommandWindow): a handoff at the claim's end
	// leaves 1,060 s, at the end of the generation lifetime 580 s.
	maxGen, start := executor.MaxGenerationSeconds, executor.ToolchainStartSeconds
	expiry := execution.CommandWindow(maxGen, start, project.MaxVerificationSeconds)
	testSecondsAt := func(handoff time.Duration, prep int) int {
		left := min(verification.MaxCommandAge, expiry-handoff)
		return int((left-verificationWindowStopMargin)/time.Second) - prep - project.RunOverheadSeconds
	}
	claimEnd := time.Duration(maxGen+store.ClaimOverheadSeconds+start) * time.Second
	if expiry != execution.MaxCommandWindow || testSecondsAt(claimEnd, 0) != 400 || testSecondsAt(execution.CommandLifetime(maxGen, start), 0) != -80 {
		t.Fatal("late handoff bound", testSecondsAt(claimEnd, 0), testSecondsAt(execution.CommandLifetime(maxGen, start), 0))
	}
	// At the default budget without a toolchain the latest planned handoff
	// still leaves the whole lifetime, so the guaranteed bound holds.
	expiry = execution.CommandWindow(600, 0, project.MaxVerificationSeconds)
	if testSecondsAt(execution.CommandLifetime(600, 0), 0) != guaranteedTestSeconds(0) {
		t.Fatal("default budget bound", testSecondsAt(execution.CommandLifetime(600, 0), 0))
	}
}
